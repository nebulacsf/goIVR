package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"goivr/internal/ami"
	"goivr/internal/dialer"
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

		amiHost   string
		amiPort   int
		amiUser   string
		amiSecret string

		batchSize  int
		originator string
		dryRun     bool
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
PENDING at startup, because no AMI channel outlives the process that created it.`,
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
			contextName = firstNonEmpty(contextName, camp.Context, "ivr-marca1")
			exten = firstNonEmpty(exten, camp.Exten, "s")
			webhookURL = firstNonEmpty(webhookURL, camp.WebhookURL)

			if trunk == "" {
				return fmt.Errorf("--trunk is required (e.g. PJSIP/troncal_salida)")
			}
			// The dry run only inspects the effective configuration, so it is
			// allowed without credentials.
			if dryRun {
				fmt.Fprintf(cmd.OutOrStdout(),
					"dry run: campaign=%s trunk=%s context=%s exten=%s cps=%.2f max-channels=%d webhook=%q ami=%s@%s:%d\n",
					camp.Name, trunk, contextName, exten, cps, maxChannels, webhookURL, amiUser, amiHost, amiPort)
				return nil
			}
			if amiUser == "" {
				return fmt.Errorf("--ami-user is required")
			}
			if amiSecret == "" {
				return fmt.Errorf("--ami-secret is required (or set GOIVR_AMI_SECRET)")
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
				Context:      contextName,
				Exten:        exten,
				CPS:          cps,
				MaxChannels:  maxChannels,
				BatchSize:    batchSize,
				DrainTimeout: drainTime,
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
	cmd.Flags().IntVar(&batchSize, "batch-size", 0, "leads claimed from SQLite per query (default: 2x max-channels)")
	cmd.Flags().StringVar(&originator, "originator", "", "caller id presented on the calls, e.g. 5551234567")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the effective configuration and exit")
	cmd.Flags().StringVar(&amiHost, "ami-host", "127.0.0.1", "Asterisk manager host")
	cmd.Flags().IntVar(&amiPort, "ami-port", 5038, "Asterisk manager port")
	cmd.Flags().StringVar(&amiUser, "ami-user", "goivr", "Asterisk manager user")
	cmd.Flags().StringVar(&amiSecret, "ami-secret", os.Getenv("GOIVR_AMI_SECRET"),
		"Asterisk manager secret (defaults to $GOIVR_AMI_SECRET)")

	return cmd
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
