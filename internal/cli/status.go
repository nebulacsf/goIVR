package cli

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"goivr/internal/store"
)

// statusRateWindow is the lookback of the historical call rate taken from
// call_logs. It answers "how many dial attempts finished in the last N minutes"
// even when no `run` is active.
const statusRateWindow = 5 * time.Minute

// statusView is everything printStatus needs. It is a value so the render can be
// exercised by a test without a terminal, a store or a dialer.
type statusView struct {
	Campaign *store.Campaign
	Stats    store.Stats
	// Runs holds every run_state row of the campaign, freshest first; Fresh is
	// how many of them have a heartbeat young enough to belong to a live
	// process.
	Runs  []store.RunState
	Fresh int

	// Rate is the call_logs aggregate of the lookback window.
	Rate   store.CallRate
	Window time.Duration

	// Observed is the CPS measured between two refreshes of --watch (delta of
	// the originated counter). ObservedSet is false on the first sample and in
	// the one-shot mode, where there is no previous sample to subtract.
	Observed    float64
	ObservedSet bool

	// Hooks are the webhook_queue depths. They are global counters: the queue is
	// not filtered by campaign here.
	HooksPending int
	HooksDead    int

	Now time.Time
}

func newStatusCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		watch       bool
		interval    time.Duration
	)
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the progress of a campaign and its live channel usage",
		Long: `Prints a snapshot of the campaign taken from SQLite. It needs no AMI
connection, so it is safe to run while a dialer is working on the same
database (WAL mode lets readers and writers coexist).

The lead counters are split into the three transient states, because they mean
different things:

  DIALING    claimed from SQLite, may not own a channel yet
  RINGING    Asterisk created the channel and it is ringing
  IN_CALL    the callee answered

Only RINGING + IN_CALL are real live calls. The dialer claims a whole batch
(--batch-size, 2x max-channels by default) and marks it DIALING before pushing
each lead through the channel semaphore, so DIALING can be higher than
--max-channels without a single extra call being made.

--watch refreshes the view every --interval and adds the counters that only
exist inside the ` + "`run`" + ` process: channels actually occupied, in-flight calls,
CPS configured and CPS observed (measured between two refreshes). Those come
from the run_state heartbeat the dialer persists every 5 s. A heartbeat older
than 15 s marks a dead process, and more than one fresh heartbeat means several
` + "`run`" + ` processes are dialing the same campaign: --max-channels is per process,
so the real channel count doubles.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if campaignRef == "" {
				return fmt.Errorf("--campaign is required")
			}
			if watch && interval <= 0 {
				return fmt.Errorf("--interval must be > 0")
			}
			out := cmd.OutOrStdout()
			ctx := commandContext(cmd)

			render := func(prev *statusSample) (*statusSample, error) {
				now := time.Now().UTC()
				c, err := st.ResolveCampaign(ctx, campaignRef)
				if err != nil {
					return nil, err
				}
				stats, err := st.CampaignStats(ctx, c.ID)
				if err != nil {
					return nil, err
				}
				runs, fresh, err := liveRunStates(ctx, st, c.ID, now)
				if err != nil {
					return nil, err
				}
				rate, err := st.CallRateSince(ctx, c.ID, now.Add(-statusRateWindow))
				if err != nil {
					return nil, err
				}
				pendingHooks, deadHooks, err := st.WebhookQueueDepth(ctx)
				if err != nil {
					return nil, err
				}

				v := statusView{
					Campaign:     c,
					Stats:        stats,
					Runs:         runs,
					Fresh:        fresh,
					Rate:         rate,
					Window:       statusRateWindow,
					HooksPending: pendingHooks,
					HooksDead:    deadHooks,
					Now:          now,
				}
				next := &statusSample{at: now, originated: freshOriginated(runs, now)}
				if prev != nil {
					if dt := now.Sub(prev.at).Seconds(); dt > 0.5 {
						v.Observed = float64(next.originated-prev.originated) / dt
						v.ObservedSet = true
					}
				}
				if watch && isTerminal(out) {
					fmt.Fprint(out, "\x1b[H\x1b[2J")
				}
				printStatus(out, v)
				return next, nil
			}

			if !watch {
				_, err := render(nil)
				return err
			}

			// Copied from `run`: Ctrl-C must stop the watch loop cleanly instead
			// of printing a stack trace.
			ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			var prev *statusSample
			for {
				next, err := render(prev)
				if err != nil {
					return err
				}
				prev = next
				select {
				case <-ctx.Done():
					return nil
				case <-ticker.C:
				}
			}
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().BoolVar(&watch, "watch", false, "refresh the view until Ctrl-C")
	cmd.Flags().DurationVar(&interval, "interval", 5*time.Second, "refresh interval for --watch")
	return cmd
}

// statusSample is the previous refresh, kept only to derive the observed CPS from
// the delta of the originated counter.
type statusSample struct {
	at         time.Time
	originated int
}

// freshOriginated sums the originated counter of the live runs only: a stale row
// belongs to a killed process and its counter would make the delta jump.
func freshOriginated(runs []store.RunState, now time.Time) int {
	total := 0
	for _, r := range runs {
		if now.Sub(r.HeartbeatAt) <= runHeartbeatTTL {
			total += r.Originated
		}
	}
	return total
}

// isTerminal reports whether out is a character device. Screen clearing is only
// safe there; a redirected output or a test buffer gets appended blocks instead
// of an escape sequence.
func isTerminal(out io.Writer) bool {
	f, ok := out.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// channelCap is the channel ceiling to compare the live calls against: the
// running cap when a heartbeat exists, the configured one otherwise.
func (v statusView) channelCap() int {
	if v.Fresh > 0 {
		for _, r := range v.Runs {
			if v.Now.Sub(r.HeartbeatAt) <= runHeartbeatTTL {
				return liveCap(r, v.Campaign)
			}
		}
	}
	return v.Campaign.MaxChannels
}

// liveCap prefers the semaphore size the process reports, falling back to the
// campaign row when the run was started with a different configuration.
func liveCap(r store.RunState, c *store.Campaign) int {
	if r.MaxChannels > 0 {
		return r.MaxChannels
	}
	return c.MaxChannels
}

// printStatus renders the whole view. Every block is derived from the store
// snapshot except the run block, which needs the heartbeat.
func printStatus(out io.Writer, v statusView) {
	c := v.Campaign
	if v.Now.IsZero() {
		v.Now = time.Now().UTC()
	}
	fmt.Fprintf(out, "campaign: %s (id %d)\n", c.Name, c.ID)
	fmt.Fprintf(out, "created:  %s\n", c.CreatedAt.Format("2006-01-02 15:04:05Z"))
	fmt.Fprintf(out, "sampled:  %s\n\n", v.Now.Format("2006-01-02 15:04:05Z"))

	batch := c.BatchSize
	if batch <= 0 {
		batch = c.MaxChannels * 2
	}
	fmt.Fprintln(out, "configuration")
	fmt.Fprintf(out, "  cps:           %s\n", formatCPS(c.CPS))
	fmt.Fprintf(out, "  max-channels:  %d (per process)\n", c.MaxChannels)
	fmt.Fprintf(out, "  batch-size:    %d (claims ahead of the channel semaphore)\n", batch)
	fmt.Fprintf(out, "  call-timeout:  %s\n\n", formatSeconds(c.CallTimeout))

	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "LEADS\tCOUNT\tSHARE")
	row := func(label string, count int) {
		share := 0.0
		if v.Stats.Total > 0 {
			share = float64(count) / float64(v.Stats.Total) * 100
		}
		fmt.Fprintf(w, "%s\t%d\t%.1f%%\n", label, count, share)
	}
	row("total", v.Stats.Total)
	row("pending", v.Stats.Pending)
	row("in progress (DIALING+RINGING+IN_CALL)", v.Stats.InProgress)
	row("  in queue, no channel yet (DIALING)", v.Stats.Dialing)
	row("  ringing (RINGING)", v.Stats.Ringing)
	row("  answered (IN_CALL)", v.Stats.InCall)
	row("pressed 1", v.Stats.Interested)
	row("answered, no 1", v.Stats.AnsweredNoDtm)
	row("no answer", v.Stats.NoAnswer)
	row("busy", v.Stats.Busy)
	row("failed", v.Stats.Failed)
	fmt.Fprintf(w, "webhooks queued (all campaigns)\t%d\t\n", v.HooksPending)
	fmt.Fprintf(w, "webhooks dead (all campaigns)\t%d\t\n", v.HooksDead)
	if err := w.Flush(); err != nil {
		return
	}

	live := v.Stats.Ringing + v.Stats.InCall
	cap := v.channelCap()
	fmt.Fprintf(out, "\nlive calls (RINGING+IN_CALL): %d of %d channels\n", live, cap)
	fmt.Fprintf(out, "claims waiting for a channel (DIALING): %d\n", v.Stats.Dialing)
	if v.Stats.Dialing > cap {
		// Expected, not a problem: the batch is claimed ahead of the semaphore.
		fmt.Fprintf(out, "  (%d > %d is normal: the batch is claimed before the channel is free)\n",
			v.Stats.Dialing, cap)
	}

	printRuns(out, v)
	printRate(out, v)
	printWarnings(out, v, live, cap)
}

// printRuns renders the run_state heartbeats, marking the dead ones.
func printRuns(out io.Writer, v statusView) {
	fmt.Fprintln(out, "\nrun processes")
	if len(v.Runs) == 0 {
		fmt.Fprintln(out, "  none: no `goivr run` has published a heartbeat (never started, or finished cleanly)")
		return
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  PID\tSTATE\tAGE\tCHANNELS\tIN_FLIGHT\tORIGINATED\tINTERESTED\tCOMPLETED")
	for _, r := range v.Runs {
		age := v.Now.Sub(r.HeartbeatAt)
		state := "live"
		if age > runHeartbeatTTL {
			state = "STALE"
		}
		fmt.Fprintf(w, "  %d\t%s\t%s\t%d/%d\t%d\t%d\t%d\t%d\n",
			r.PID, state, age.Round(time.Second), r.SlotsUsed, liveCap(r, v.Campaign),
			r.InFlight, r.Originated, r.Interested, r.Completed)
	}
	_ = w.Flush()
}

// printRate shows the CPS the campaign is configured with, the one measured
// between two refreshes and the attempts that finished inside the window.
func printRate(out io.Writer, v statusView) {
	fmt.Fprintln(out, "\nrate")
	fmt.Fprintf(out, "  cps configured:   %s\n", formatCPS(v.Campaign.CPS))
	if v.ObservedSet {
		fmt.Fprintf(out, "  cps observed:     %.2f (originated between refreshes)\n", v.Observed)
	} else if v.Fresh > 0 {
		fmt.Fprintln(out, "  cps observed:     measuring (needs a second refresh: use --watch)")
	} else {
		fmt.Fprintln(out, "  cps observed:     no live run to measure")
	}
	fmt.Fprintf(out, "  attempts in last %s: %d\n", formatSeconds(v.Window), v.Rate.Total)
	if len(v.Rate.ByOutcome) > 0 {
		outcomes := make([]string, 0, len(v.Rate.ByOutcome))
		for outcome := range v.Rate.ByOutcome {
			outcomes = append(outcomes, outcome)
		}
		sort.Strings(outcomes)
		parts := make([]string, 0, len(outcomes))
		for _, outcome := range outcomes {
			label := outcome
			if label == "" {
				label = "(empty)"
			}
			parts = append(parts, fmt.Sprintf("%s=%d", label, v.Rate.ByOutcome[outcome]))
		}
		for _, line := range wrapParts(parts, 72) {
			fmt.Fprintf(out, "    %s\n", line)
		}
	}
}

// printWarnings states the three situations where the counters above lie about
// the real concurrency.
func printWarnings(out io.Writer, v statusView, live, cap int) {
	var warnings []string
	if v.Fresh == 0 && len(v.Runs) > 0 {
		warnings = append(warnings, fmt.Sprintf("no live run: %d stale heartbeat(s) from a killed process, cleaned by the next `run`", len(v.Runs)))
	}
	if v.Fresh > 1 {
		warnings = append(warnings, fmt.Sprintf("%d run processes on this campaign: --max-channels is per process, so up to %d real channels", v.Fresh, v.Fresh*cap))
	}
	if live > cap {
		warnings = append(warnings, fmt.Sprintf("live calls (%d) exceed max-channels (%d): another process may be dialing, or AMI events are missing (check read=all)", live, cap))
	}
	if len(warnings) == 0 {
		return
	}
	fmt.Fprintln(out, "\nwarnings")
	for _, w := range warnings {
		fmt.Fprintf(out, "  - %s\n", w)
	}
}

// wrapParts joins key=value fragments into lines of at most width bytes.
func wrapParts(parts []string, width int) []string {
	var (
		lines []string
		line  string
	)
	for _, p := range parts {
		if line == "" {
			line = p
			continue
		}
		if len(line)+len(p)+2 > width {
			lines = append(lines, line)
			line = p
			continue
		}
		line += "  " + p
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

// formatCPS renders a call rate, spelling out the disabled cap instead of
// printing a misleading 0.00.
func formatCPS(cps float64) string {
	if cps <= 0 {
		return "unlimited (0)"
	}
	return fmt.Sprintf("%.2f", cps)
}

// formatSeconds renders a duration as seconds, which is the unit the campaign
// row stores.
func formatSeconds(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	return d.Round(time.Second).String()
}
