package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"goivr/internal/ami"
	"goivr/internal/dialer"
	"goivr/internal/store"
	"goivr/internal/webhook"
)

func newRunCmd(a *app) *cobra.Command {
	var (
		campaignRef string

		cps         float64
		maxChannels int
		trunk       string
		contextName string
		exten       string

		webhookURL string
		workers    int
		drainTime  time.Duration
		callTime   time.Duration

		amiHost   string
		amiPort   int
		amiUser   string
		amiSecret string

		batchSize    int
		originator   string
		numberPrefix string
		dryRun       bool
	)
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Start dialing the pending leads of a campaign",
		Long: `Dials every PENDING lead of a campaign through Asterisk AMI.

Flags win over the parameters stored in the campaign row: trunk, context, exten
and webhook URL are persisted the first time you pass them, so a later run can
repeat them from the database. The run ends when no PENDING lead is left; Ctrl-C
(SIGINT) or SIGTERM stops originating new calls and waits up to --drain-timeout
for the active channels, then drains the webhook queue and exits.

Leads stuck in DIALING/RINGING/IN_CALL from a previous crash are reverted to
PENDING at startup, because no AMI channel outlives the process that created it.

--call-timeout closes any call that has not reached a final state after that
long, marking it FAILED. It is the safety net for a lost AMI event, a filtered
event subscription or a failed correlation: without it such a call would keep
its channel slot until the process exits.

If Asterisk refuses the Originate itself (unknown trunk, absent context or
extension, peer not registered) there is no channel and no event at all. goivr
then reverts the lead to PENDING, frees the channel slot and stops the run with
exit code 1, printing Asterisk's own message: it is a configuration error, so
it must not burn the rest of the lead list.

--number-prefix is applied while building the dial string
(<trunk>/<prefix><phone>) and is NOT stored in the campaign: pass it on every
run that needs it. The number kept in SQLite is always the imported one.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if campaignRef == "" {
				return fmt.Errorf("--campaign is required")
			}

			// The CLI manages its own lifecycle here: the signal context is
			// what drives the graceful shutdown, so the root context (which is
			// cancelled by cobra on nothing) is not used for the run itself.
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			camp, err := st.ResolveCampaign(ctx, campaignRef)
			if err != nil {
				return err
			}
			// Stored parameters act as defaults; explicit flags override them.
			trunk = firstNonEmpty(trunk, camp.Trunk)
			// The prefix ends up inside the dial string, so normalise it once
			// here: the dry-run report then matches the real Originate.
			numberPrefix = strings.TrimSpace(numberPrefix)
			contextName = firstNonEmpty(contextName, camp.Context, "ivr-marca1")
			exten = firstNonEmpty(exten, camp.Exten, "s")
			webhookURL = firstNonEmpty(webhookURL, camp.WebhookURL)

			if trunk == "" {
				return fmt.Errorf("--trunk is required (e.g. PJSIP/troncal_salida)")
			}
			// The dry run only inspects the effective configuration, so it is
			// allowed without credentials.
			if dryRun {
				// Show the dial string of one real lead: it is the fastest way
				// to confirm the trunk, the number prefix and the stored number
				// line up before spending a real call.
				sample := dryRunDialString(st, camp.ID, dialer.Config{Trunk: trunk, NumberPrefix: numberPrefix})
				fmt.Fprintf(cmd.OutOrStdout(),
					"dry run: campaign=%s trunk=%s number-prefix=%q originator=%q context=%s exten=%s cps=%.2f max-channels=%d webhook=%q ami=%s@%s:%d\n",
					camp.Name, trunk, numberPrefix, originator, contextName, exten, cps, maxChannels, webhookURL, amiUser, amiHost, amiPort)
				fmt.Fprintf(cmd.OutOrStdout(), "dry run: channel sample %s\n", sample)
				return nil
			}
			if amiUser == "" {
				return fmt.Errorf("--ami-user is required")
			}
			if amiSecret == "" {
				return fmt.Errorf("--ami-secret is required (or set GOIVR_AMI_SECRET)")
			}
			// Without an explicit caller id Asterisk presents whatever the peer
			// default is, which is often "Anonymous"; many carriers challenge
			// that INVITE with 401/407 and the call never leaves the PBX. It is
			// only a warning: some peers set callerid= and never need the flag.
			if originator == "" {
				a.log.Warn("no --originator: calls are presented with Asterisk's default caller id (often Anonymous) and carriers may reject the INVITE with 401/407",
					"hint", `pass --originator <number> or '--originator "Name" <number>'`)
			}

			if err := st.SaveCampaignParams(ctx, camp.ID, trunk, contextName, exten, webhookURL); err != nil {
				a.log.Warn("could not persist campaign parameters", "err", err)
			}
			reverted, err := st.RevertTransientStates(ctx, camp.ID)
			if err != nil {
				return err
			}
			if reverted > 0 {
				a.log.Warn("leads left mid-call by a previous run were reverted to PENDING", "count", reverted)
			}
			if _, err := st.ResetStaleWebhooks(ctx); err != nil {
				a.log.Warn("could not reset stale webhook jobs", "err", err)
			}

			// Webhook dispatcher: independent context so it keeps delivering
			// while the dialer drains, and is stopped explicitly at the end.
			hookCtx, stopHooks := context.WithCancel(context.Background())
			dispatcher, err := webhook.New(st, webhook.Config{DefaultURL: webhookURL, Workers: workers}, a.log)
			if err != nil {
				stopHooks()
				return err
			}
			dispatcher.Start(hookCtx)

			client := ami.New(ami.Config{
				Host:     amiHost,
				Port:     amiPort,
				Username: amiUser,
				Secret:   amiSecret,
			}, a.log)

			connCtx, stopConn := context.WithCancel(context.Background())
			connErr := make(chan error, 1)
			go func() { connErr <- client.Run(connCtx) }()

			waitCtx, cancelWait := context.WithTimeout(ctx, 30*time.Second)
			err = client.WaitConnected(waitCtx)
			cancelWait()
			if err != nil {
				stopConn()
				stopHooks()
				dispatcher.Wait()
				return fmt.Errorf("could not reach AMI at %s: %w", client.Addr(), err)
			}

			d, err := dialer.New(dialer.Config{
				CampaignID:   camp.ID,
				Trunk:        trunk,
				NumberPrefix: numberPrefix,
				Context:      contextName,
				Exten:        exten,
				CPS:          cps,
				MaxChannels:  maxChannels,
				BatchSize:    batchSize,
				DrainTimeout: drainTime,
				CallTimeout:  callTime,
				Originator:   originator,
			}, st, client, a.log)
			if err != nil {
				stopConn()
				stopHooks()
				dispatcher.Wait()
				return err
			}
			d.SetWebhookURL(webhookURL)

			fmt.Fprintf(cmd.OutOrStdout(),
				"dialing campaign %s (id %d) via %s at %.2f cps, max %d channels\n",
				camp.Name, camp.ID, client.Addr(), cps, maxChannels)

			runErr := d.Run(ctx)

			// Stop the AMI client, then give the outbox its last chance.
			stopConn()
			select {
			case err := <-connErr:
				if err != nil && !errors.Is(err, context.Canceled) {
					a.log.Warn("ami client stopped with error", "err", err)
				}
			case <-time.After(5 * time.Second):
			}

			stopHooks()
			dispatcher.Wait()
			dispatcher.Drain(30 * time.Second)

			stats, statErr := st.CampaignStats(context.Background(), camp.ID)
			if statErr == nil {
				fmt.Fprintf(cmd.OutOrStdout(),
					"finished: total=%d pending=%d in_progress=%d pressed1=%d no_answer=%d busy=%d failed=%d\n",
					stats.Total, stats.Pending, stats.InProgress, stats.Interested,
					stats.NoAnswer, stats.Busy, stats.Failed)
			}
			if runErr != nil {
				return runErr
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().Float64Var(&cps, "cps", 1, "maximum calls per second (0 disables the limit)")
	cmd.Flags().IntVar(&maxChannels, "max-channels", 10, "maximum simultaneous channels")
	cmd.Flags().StringVar(&trunk, "trunk", "", "outbound trunk, e.g. PJSIP/troncal_salida")
	cmd.Flags().StringVar(&contextName, "context", "", "dialplan context (default: campaign value or ivr-marca1)")
	cmd.Flags().StringVar(&exten, "exten", "", "dialplan extension (default: campaign value or s)")
	cmd.Flags().StringVar(&webhookURL, "webhook", "", "URL that receives a POST for every lead that presses 1")
	cmd.Flags().IntVar(&workers, "webhook-workers", 4, "parallel webhook deliveries")
	cmd.Flags().DurationVar(&drainTime, "drain-timeout", 60*time.Second, "how long to wait for active calls on shutdown")
	cmd.Flags().DurationVar(&callTime, "call-timeout", 120*time.Second, "close a call as FAILED when no final AMI event arrives within this window")
	cmd.Flags().IntVar(&batchSize, "batch-size", 0, "leads claimed from SQLite per query (default: 2x max-channels)")
	cmd.Flags().StringVar(&originator, "originator", "", "caller id presented on the calls, e.g. 5551234567")
	cmd.Flags().StringVar(&numberPrefix, "number-prefix", "",
		`literal prepended to each phone when building the dial string, e.g. "69" for Vicidial's SIP/Concentratrunk3/69... route (not persisted)`)
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the effective configuration and exit")
	cmd.Flags().StringVar(&amiHost, "ami-host", "127.0.0.1", "Asterisk manager host")
	cmd.Flags().IntVar(&amiPort, "ami-port", 5038, "Asterisk manager port")
	cmd.Flags().StringVar(&amiUser, "ami-user", "goivr", "Asterisk manager user")
	cmd.Flags().StringVar(&amiSecret, "ami-secret", os.Getenv("GOIVR_AMI_SECRET"),
		"Asterisk manager secret (defaults to $GOIVR_AMI_SECRET)")

	return cmd
}

// dryRunDialString renders the channel goivr would send for the first lead of
// the campaign, so --dry-run proves that trunk, number prefix and stored number
// line up before a real call is spent.
func dryRunDialString(st *store.Store, campaignID int64, cfg dialer.Config) string {
	rows, err := st.ExportRows(context.Background(), campaignID, false)
	if err != nil {
		return "<unavailable: " + err.Error() + ">"
	}
	if len(rows) == 0 {
		return "no leads imported yet, would be " + cfg.Channel("<phone>")
	}
	return rows[0].Phone + " -> " + cfg.Channel(rows[0].Phone)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
