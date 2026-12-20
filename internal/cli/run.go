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
		allowDup    bool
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

Once you confirm, the run prints nothing else unless --debug or --log-level
info is passed: a normal run is silent from the first call to the last, which is
what a background, screen or systemd invocation needs. Counting what happened is
` + "`goivr status`" + `'s job.

The run ends when no PENDING lead is left; Ctrl-C (SIGINT), SIGTERM or
` + "`goivr stop`" + ` from another process stops originating new calls and waits up to
the configured drain-timeout for the active channels, then drains the webhook
queue and exits.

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
			// Archived is the one lifecycle state that must refuse to dial: the
			// campaign is kept for the record and reading it still works, but a
			// run would resurrect a campaign the operator retired.
			if camp.Status == store.CampaignStatusArchived {
				return fmt.Errorf("campaign %q is ARCHIVED: activate it first with `goivr campaigns activate --campaign %s`",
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
				// The auto-reset policy travels in the snapshot so a `setup`
				// that changes it while the run dials is applied in hot.
				AutoReset:      camp.AutoReset,
				AutoResetLimit: camp.AutoResetLimit,
				MaxAttempts:    camp.MaxAttempts,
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
			// Two `run` processes on the same campaign duplicate calls: the
			// channel cap is per process, and the startup revert would reopen
			// the leads the other one has in flight. Refuse before asking for
			// confirmation, unless the operator explicitly opts in.
			dup, err := otherLiveRun(commandContext(cmd), st, camp.ID)
			if err != nil {
				a.log.Debug("could not read run heartbeats", "err", err)
			}
			if dup != nil {
				if !allowDup {
					return fmt.Errorf("campaign %q is already being dialed by pid %d (heartbeat %s ago, %d channel(s) in use): "+
						"two runs on the same campaign dial the same leads twice and double --max-channels, "+
						"stop it first with `goivr stop --campaign %s` or pass --allow-duplicate-run to override",
						camp.Name, dup.PID, formatAge(time.Since(dup.HeartbeatAt)), dup.SlotsUsed, camp.Name)
				}
				fmt.Fprintf(cmd.ErrOrStderr(),
					"warning: pid %d is already dialing campaign %s; --allow-duplicate-run given, so up to %d real channels may be in use\n"+
						"         hint: leads in flight now keep their channel; only leads idle for more than %s are reverted at startup\n",
					dup.PID, camp.Name, 2*camp.MaxChannels, runHeartbeatTTL)
				if err := warnDuplicateRuns(commandContext(cmd), st, a.log, camp.ID); err != nil {
					a.log.Debug("could not read run heartbeats", "err", err)
				}
			}

			stats, statErr := st.CampaignStats(commandContext(cmd), camp.ID)
			active, activeErr := st.ActiveLists(commandContext(cmd), camp.ID)
			if activeErr != nil {
				return activeErr
			}
			// With no ACTIVE list there is nothing a run could claim: saying so
			// here is far clearer than printing a zero PENDING count and exiting.
			if len(active) == 0 {
				return fmt.Errorf("campaign %q has no ACTIVE list: activate or import one first "+
					"(goivr import --campaign %s --list <name> --create-list --file leads.csv, or goivr lists activate --campaign %s --list <name>)",
					camp.Name, camp.Name, camp.Name)
			}
			_, parked, err := st.PendingOutsideActiveLists(commandContext(cmd), camp.ID)
			if err != nil {
				a.log.Debug("could not count parked pending leads", "err", err)
			}
			printRunSummary(out, camp, stats, statErr, dialCfg, amiCfg.Addr(), maskSecret(amiSecret))
			printListBreakdown(out, active, parked)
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
			sigCtx, stopSig := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stopSig()
			// runCtx is cancelled by either a signal or a stop mark written by
			// `goivr stop` in another process. Both paths end in the same
			// graceful shutdown: stop originating, drain, flush webhooks.
			startedAt := time.Now().UTC()
			ctx, stopRun := context.WithCancel(sigCtx)
			defer stopRun()

			// One durable row per execution, opened before anything is dialed so
			// the history exists even when the run aborts on its first call. It
			// also closes the orphaned rows of this campaign (a process that was
			// killed leaves finished_at NULL) as CRASHED.
			runRow, orphans, err := st.BeginRun(commandContext(cmd), camp, os.Getpid(),
				dialCfg.CPS, dialCfg.MaxChannels, startedAt, runHeartbeatTTL)
			if err != nil {
				return err
			}
			if orphans > 0 {
				a.log.Warn("executions left open by a dead process were closed as CRASHED", "count", orphans)
			}
			dialCfg.RunID = runRow.ID
			// finish records how this execution ended. It is called on the happy
			// path and, through the deferred fallback below, on every early
			// return, so no exit can leave the row open claiming to be RUNNING.
			var (
				liveDialer *dialer.Dialer
				runClosed  bool
			)
			finish := func(status store.RunStatus, reason, by string) {
				if runClosed {
					return
				}
				runClosed = true
				outcome := store.RunOutcome{Status: status, StopReason: reason, StopBy: by, FinishedAt: time.Now().UTC()}
				if liveDialer != nil {
					o, i, c := liveDialer.Stats()
					outcome.Originated, outcome.Interested, outcome.Completed = int(o), int(i), int(c)
					outcome.AutoResets = int(liveDialer.AutoResets())
				}
				finCtx, cancelFin := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancelFin()
				if err := st.FinishRun(finCtx, runRow.ID, outcome); err != nil {
					a.log.Debug("could not close the run row", "run_id", runRow.ID, "err", err)
				}
			}
			defer func() {
				if !runClosed {
					finish(store.RunFailed, "aborted before dialing", "")
				}
			}()

			// A mark left behind by a previous run must not abort this one.
			if err := st.ClearStopRequest(ctx, camp.ID); err != nil {
				a.log.Debug("could not clear a stale stop request", "err", err)
			}
			stopWatchDone := make(chan struct{})
			go func() {
				defer close(stopWatchDone)
				watchStopRequest(ctx, st, camp.ID, startedAt, stopRun, a)
			}()
			defer func() { <-stopWatchDone }()

			// Only leads idle for longer than the heartbeat TTL are reopened: a
			// lead the other process claimed seconds ago is still on a channel
			// and must not be dialed again.
			reverted, err := st.RevertTransientStates(ctx, camp.ID, time.Now().UTC().Add(-runHeartbeatTTL))
			if err != nil {
				return err
			}
			if reverted > 0 {
				a.log.Warn("leads left mid-call by a previous run were reverted to PENDING", "count", reverted)
			}
			// Retry policy: with max_attempts > 0 the leads that ended BUSY or
			// NO_ANSWER without spending their budget go back to the queue, so
			// the next pass of this run dials them again. The backoff is "one
			// execution", which needs no per-lead clock.
			if camp.MaxAttempts > 0 && len(camp.RetryOutcomes) > 0 {
				retried, rerr := st.RevertRetryable(ctx, camp.ID, camp.RetryOutcomes, camp.MaxAttempts,
					time.Now().UTC().Add(-runHeartbeatTTL))
				if rerr != nil {
					return rerr
				}
				if retried > 0 {
					a.log.Info("retry policy applied: leads back in the queue",
						"count", retried, "max_attempts", camp.MaxAttempts,
						"outcomes", store.FormatRetryOutcomes(camp.RetryOutcomes))
				}
			}
			if _, err := st.ResetStaleWebhooks(ctx, camp.ID); err != nil {
				a.log.Warn("could not reset stale webhook jobs", "err", err)
			}
			if _, err := st.PruneRunStates(ctx, camp.ID, time.Now().UTC().Add(-runHeartbeatTTL)); err != nil {
				a.log.Debug("could not prune stale run heartbeats", "err", err)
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
			liveDialer = d

			// From here on the run is silent unless --debug or --log-level asks
			// otherwise: the review above is the whole output of a normal run.
			if a.debug {
				fmt.Fprintf(out, "dialing campaign %s (id %d) via %s at %.2f cps, max %d channels\n",
					camp.Name, camp.ID, client.Addr(), dialCfg.CPS, dialCfg.MaxChannels)
			}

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

			if a.debug {
				final, statErr := st.CampaignStats(context.Background(), camp.ID)
				if statErr == nil {
					fmt.Fprintf(out, "finished: total=%d pending=%d in_progress=%d pressed1=%d no_answer=%d busy=%d failed=%d\n",
						final.Total, final.Pending, final.InProgress, final.Interested,
						final.NoAnswer, final.Busy, final.Failed)
				}
			}
			// How this execution ended: derived from the same facts the operator
			// sees, never guessed. The stop mark is read before it is cleared,
			// because it is the only place that knows who asked for the stop.
			stopBy, _ := stopInfoFor(st, camp.ID, startedAt)
			// The mark was consumed: leaving it would stop the next run.
			clearCtx, cancelClear := context.WithTimeout(context.Background(), 5*time.Second)
			if err := st.ClearStopRequest(clearCtx, camp.ID); err != nil {
				a.log.Debug("could not clear the consumed stop request", "err", err)
			}
			cancelClear()

			// When the run stopped because it used every auto-reset pass the
			// campaign allows, the history must say so instead of the generic
			// "no pending leads left": the two end for opposite reasons.
			note := ""
			if liveDialer != nil && liveDialer.AutoResetLimitReached() {
				note = fmt.Sprintf("auto-reset limit reached (%d)", liveDialer.AutoResets())
			}
			status, reason := runOutcome(runErr, ctx.Err(), stopBy, note)
			finish(status, reason, stopBy)
			if runErr != nil {
				return runErr
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().BoolVar(&yes, "yes", false, "start without asking for confirmation (for systemd and cron)")
	cmd.Flags().BoolVar(&allowDup, "allow-duplicate-run", false,
		"start even when another run is already dialing this campaign (duplicates calls; --max-channels stays per process)")

	return cmd
}

// stopInfoFor reads the stop mark of a campaign and reports who asked for it
// and why. Only a mark issued after startedAt belongs to this run: a row left
// behind by a killed process is ignored, exactly like watchStopRequest does.
func stopInfoFor(st *store.Store, campaignID int64, startedAt time.Time) (by, reason string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	reqs, err := st.ListStopRequests(ctx, campaignID)
	if err != nil {
		return "", ""
	}
	for _, r := range reqs {
		if r.RequestedAt.After(startedAt) {
			return r.RequestedBy, r.Reason
		}
	}
	return "", ""
}

// runOutcome turns the facts of a finished run into the status and the reason
// recorded in `runs`. It is a pure function of the error, the context state and
// the stop mark, so the history can never disagree with the exit code.
func runOutcome(runErr, ctxErr error, stopBy, note string) (store.RunStatus, string) {
	switch {
	case runErr != nil:
		return store.RunFailed, firstNonEmpty(note, runErr.Error())
	case stopBy != "":
		return store.RunStopped, "stop requested by " + stopBy
	case ctxErr != nil:
		return store.RunStopped, "stopped by signal"
	default:
		return store.RunCompleted, firstNonEmpty(note, "no pending leads left")
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// stopPollInterval is how often an active run asks SQLite whether somebody ran
// `goivr stop`. Two seconds is short enough to feel immediate and rare enough to
// be invisible in the WAL load of a busy campaign.
const stopPollInterval = 2 * time.Second

// watchStopRequest turns a stop mark written by `goivr stop` into a context
// cancellation, which is the same path a SIGTERM takes: the dialer stops
// originating, drains live channels and the webhook queue, and the command
// exits 0. It blocks until ctx is done, so the caller can wait for it before
// clearing the mark.
//
// Only a mark newer than startedAt is obeyed, so a row left behind by a run
// that was killed can never stop the next one.
func watchStopRequest(ctx context.Context, st *store.Store, campaignID int64, startedAt time.Time, cancel context.CancelFunc, a *app) {
	ticker := time.NewTicker(stopPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			requested, err := st.StopRequestedSince(ctx, campaignID, startedAt)
			if err != nil {
				a.log.Debug("could not read the stop request", "err", err)
				continue
			}
			if !requested {
				continue
			}
			a.log.Debug("stop request received from another process, draining")
			cancel()
			return
		}
	}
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

// printListBreakdown shows which lists this run will dial and how many PENDING
// leads are parked in lists it will not touch. Without it a campaign whose only
// PENDING leads live in paused lists looks stuck: `run` ends immediately while
// `status` still reports PENDING > 0.
func printListBreakdown(out io.Writer, active []store.List, parked int) {
	names := make([]string, 0, len(active))
	for _, l := range active {
		names = append(names, fmt.Sprintf("%s (id %d)", l.Name, l.ID))
	}
	fmt.Fprintf(out, "  active lists:    %d: %s\n", len(active), strings.Join(names, ", "))
	if parked > 0 {
		fmt.Fprintf(out, "  parked pending:  %d lead(s) in PAUSED/ARCHIVED lists, not dialed by this run\n", parked)
	}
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
	rows, err := st.ExportRows(context.Background(), campaignID, 0, false)
	if err != nil {
		return "<unavailable: " + err.Error() + ">"
	}
	if len(rows) == 0 {
		return "no leads imported yet, would be " + cfg.Channel("<phone>")
	}
	return rows[0].Phone + " -> " + cfg.Channel(rows[0].Phone)
}
