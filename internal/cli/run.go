package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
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
		yes         bool
	)
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Dial the pending leads of a campaign with its stored configuration",
		Long: `Dials every PENDING lead of a campaign through Asterisk AMI using only the
configuration stored by ` + "`goivr setup`" + `: trunk, context, exten, CPS, channel cap,
number prefix, caller id, webhook and AMI endpoint. ` + "`run`" + ` accepts no dialing
flags, so what you review with ` + "`goivr setup --dry-run`" + ` is exactly what runs.

Before originating anything it prints the effective configuration, the campaign
counters and the channel it would send for one real lead, then asks for
confirmation: answer y (or yes) to start. With --yes the report is printed but
the prompt is skipped, which is what a systemd unit or a cron job needs. When
stdin is not interactive and --yes was not passed, the command fails instead of
silently doing nothing.

The run ends when no PENDING lead is left; Ctrl-C (SIGINT) or SIGTERM stops
originating new calls and waits up to the configured drain-timeout for the
active channels, then drains the webhook queue and exits.

Leads stuck in DIALING/RINGING/IN_CALL from a previous crash are reverted to
PENDING at startup, because no AMI channel outlives the process that created it.

The call-timeout closes any call that has not reached a final state after the
configured window, marking it FAILED. It is the safety net for a lost AMI event,
a filtered event subscription or a failed correlation: without it such a call
would keep its channel slot until the process exits.

If Asterisk refuses the Originate itself (unknown trunk, absent context or
extension, peer not registered) there is no channel and no event at all. goivr
then reverts the lead to PENDING, frees the channel slot and stops the run with
exit code 1, printing Asterisk's own message: it is a configuration error, so
it must not burn the rest of the lead list.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if campaignRef == "" {
				return fmt.Errorf("--campaign is required")
			}

			camp, err := st.ResolveCampaign(commandContext(cmd), campaignRef)
			if err != nil {
				return fmt.Errorf("%w\nconfigure the campaign first: goivr setup --campaign %s --trunk <trunk>", err, campaignRef)
			}
			if strings.TrimSpace(camp.Trunk) == "" {
				return fmt.Errorf("campaign %q has no configuration yet: run `goivr setup --campaign %s --trunk <trunk> ...` before dialing",
					camp.Name, camp.Name)
			}
			// The stored secret wins; the environment variable stays as a
			// fallback so units that already export it keep working.
			amiSecret := camp.AMI.Secret
			if strings.TrimSpace(amiSecret) == "" {
				amiSecret = os.Getenv("GOIVR_AMI_SECRET")
			}
			if strings.TrimSpace(amiSecret) == "" {
				return fmt.Errorf("campaign %q has no AMI secret: run `goivr setup --campaign %s --ami-secret <secret>` (or export GOIVR_AMI_SECRET)",
					camp.Name, camp.Name)
			}

			dialCfg := dialer.Config{
				CampaignID:   camp.ID,
				Trunk:        camp.Trunk,
				NumberPrefix: camp.NumberPrefix,
				Context:      camp.Context,
				Exten:        camp.Exten,
				CPS:          camp.CPS,
				MaxChannels:  camp.MaxChannels,
				BatchSize:    camp.BatchSize,
				DrainTimeout: camp.DrainTimeout,
				CallTimeout:  camp.CallTimeout,
				Originator:   camp.Originator,
				// status --watch polls every 5 s, so the heartbeat has to be at
				// least as fresh as the view.
				HeartbeatInterval: 5 * time.Second,
			}
			amiCfg := ami.Config{
				Host:     camp.AMI.Host,
				Port:     camp.AMI.Port,
				Username: camp.AMI.User,
				Secret:   amiSecret,
			}
			hookCfg := webhook.Config{DefaultURL: camp.WebhookURL, Workers: camp.HookWorkers}

			out := cmd.OutOrStdout()
			stats, statErr := st.CampaignStats(commandContext(cmd), camp.ID)
			printRunSummary(out, camp, stats, statErr, dialCfg, amiCfg.Addr(), maskSecret(amiSecret))
			// Show the dial string of one real lead: it is the fastest way to
			// confirm the trunk, the number prefix and the stored number line
			// up before spending a real call.
			fmt.Fprintf(out, "\nchannel sample: %s\n", reportDialString(st, camp.ID, dialCfg))

			if !yes {
				ok, err := confirmRun(cmd.InOrStdin(), out)
				if err != nil {
					return err
				}
				if !ok {
					fmt.Fprintln(out, "aborted: nothing dialed")
					return nil
				}
			}

			// The CLI manages its own lifecycle here: the signal context is
			// what drives the graceful shutdown, so the root context (which is
			// cancelled by cobra on nothing) is not used for the run itself.
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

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
			// A second `run` on the same campaign doubles the real channel count
			// (the semaphore is per process) and reverts the first one's
			// transient leads. Say so in the log, not only in `status`.
			if err := warnDuplicateRuns(ctx, st, a.log, camp.ID); err != nil {
				a.log.Debug("could not read run heartbeats", "err", err)
			}

			// Webhook dispatcher: independent context so it keeps delivering
			// while the dialer drains, and is stopped explicitly at the end.
			hookCtx, stopHooks := context.WithCancel(context.Background())
			dispatcher, err := webhook.New(st, hookCfg, a.log)
			if err != nil {
				stopHooks()
				return err
			}
			dispatcher.Start(hookCtx)

			client := ami.New(amiCfg, a.log)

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

			d, err := dialer.New(dialCfg, st, client, a.log)
			if err != nil {
				stopConn()
				stopHooks()
				dispatcher.Wait()
				return err
			}
			d.SetWebhookURL(camp.WebhookURL)

			fmt.Fprintf(out, "dialing campaign %s (id %d) via %s at %.2f cps, max %d channels\n",
				camp.Name, camp.ID, client.Addr(), dialCfg.CPS, dialCfg.MaxChannels)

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

			final, statErr := st.CampaignStats(context.Background(), camp.ID)
			if statErr == nil {
				fmt.Fprintf(out, "finished: total=%d pending=%d in_progress=%d pressed1=%d no_answer=%d busy=%d failed=%d\n",
					final.Total, final.Pending, final.InProgress, final.Interested,
					final.NoAnswer, final.Busy, final.Failed)
			}
			if runErr != nil {
				return runErr
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().BoolVar(&yes, "yes", false, "start without asking for confirmation (for systemd and cron)")

	return cmd
}

// printRunSummary renders the stored configuration plus the campaign counters.
// It is the review step that replaces the old --dry-run flag.
func printRunSummary(out io.Writer, c *store.Campaign, stats store.Stats, statErr error, cfg dialer.Config, amiAddr, secretState string) {
	printCampaignConfig(out, c, "stored by setup")
	fmt.Fprintf(out, "  ami address:     %s\n", amiAddr)
	fmt.Fprintf(out, "  ami secret:      %s\n", secretState)
	if statErr != nil {
		fmt.Fprintf(out, "  leads:           unavailable: %v\n", statErr)
		return
	}
	fmt.Fprintf(out, "  leads:           total=%d pending=%d in_progress=%d pressed1=%d no_answer=%d busy=%d failed=%d\n",
		stats.Total, stats.Pending, stats.InProgress, stats.Interested,
		stats.NoAnswer, stats.Busy, stats.Failed)
}

// confirmRun asks for the start confirmation. It accepts y/yes in any
// capitalisation, treats anything else as "no", and returns an error on EOF or
// on a non-interactive stdin so a systemd unit without --yes fails loudly
// instead of printing "aborted" and exiting 0.
func confirmRun(in io.Reader, out io.Writer) (bool, error) {
	fmt.Fprint(out, "start dialing? [y/N]: ")
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return false, fmt.Errorf("could not read the confirmation: %w", err)
		}
		fmt.Fprintln(out)
		return false, errors.New("no confirmation read from stdin: pass --yes to run without a prompt")
	}
	switch strings.ToLower(strings.TrimSpace(scanner.Text())) {
	case "y", "yes":
		return true, nil
	default:
		return false, nil
	}
}

// reportDialString renders the channel goivr would send for the first lead of
// the campaign, so the review before dialing proves that trunk, number prefix
// and stored number line up before a real call is spent.
func reportDialString(st *store.Store, campaignID int64, cfg dialer.Config) string {
	rows, err := st.ExportRows(context.Background(), campaignID, false)
	if err != nil {
		return "<unavailable: " + err.Error() + ">"
	}
	if len(rows) == 0 {
		return "no leads imported yet, would be " + cfg.Channel("<phone>")
	}
	return rows[0].Phone + " -> " + cfg.Channel(rows[0].Phone)
}
