package cli

import (
	"errors"
	"fmt"
	"io"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"goivr/internal/store"
)

// statusRateWindow is the lookback of the historical call rate taken from
// call_logs. It answers "how many dial attempts finished in the last N minutes"
// even when no `run` is active.
const statusRateWindow = 5 * time.Minute

// causesCacheTTL bounds how often the hangup-cause ranking is recomputed. The
// frame is redrawn every few seconds; a GROUP BY over the whole campaign does
// not need to run that often on a 20 000 lead campaign.
const causesCacheTTL = 30 * time.Second

// statusView is everything the renderer needs. It is a value so a frame can be
// exercised by a test without a terminal, a store or a dialer.
type statusView struct {
	Campaign *store.Campaign
	Stats    store.Stats

	// Runs holds every run_state row of the campaign, freshest first; Fresh is
	// how many of them have a heartbeat young enough to belong to a live
	// process.
	Runs  []store.RunState
	Fresh int

	// Finalized is Total - Pending - InProgress: every lead that reached a
	// terminal state. Answered is the subset the callee actually picked up.
	Finalized int
	Answered  int

	// Rate is the call_logs aggregate of the lookback window.
	Rate   store.CallRate
	Window time.Duration

	// Observed is the CPS measured between two refreshes (delta of the
	// originated counter); FinalizedPerSec is the delta of Finalized, which is
	// the honest throughput because it also counts closes without a call_logs
	// row. Both need a previous sample and are unset in one-shot mode.
	Observed         float64
	ObservedSet      bool
	FinalizedPerSec  float64
	FinalizedRateSet bool

	// Eta is the remaining time at the current finalization rate. EtaSet is
	// false when there is nothing to extrapolate from.
	Eta    time.Duration
	EtaSet bool

	// Causes is the hangup-cause ranking, refreshed at most every
	// causesCacheTTL. CausesAt is when it was computed.
	Causes   []store.HangupCauseStat
	CausesAt time.Time

	// Hooks are the webhook_queue depths. They are global counters: the queue is
	// not filtered by campaign here.
	HooksPending int
	HooksDead    int

	// Lists is the per-list breakdown of the campaign. It matters because a run
	// only dials ACTIVE lists: PENDING leads parked in PAUSED ones make the run
	// end while the counters still show PENDING > 0.
	Lists []store.ListSummary

	// LastRun is the most recent execution of the campaign, live or finished.
	// It is the durable counterpart of Runs, which only exists while a process
	// is alive: `goivr runs` prints the same row with the whole history.
	LastRun *store.Run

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
		Short: "Show the progress of a campaign, its live channels and its rates",
		Long: `Prints a dashboard of one campaign. It needs no AMI connection, so it is safe
to run while a dialer is working on the same database (WAL mode lets readers and
writers coexist).

The lead counters are split into what is happening now and what already ended:

  LIVE      DIALING (claimed, may not own a channel yet), RINGING, IN_CALL
  OUTCOMES  pressed 1, answered without 1, no answer, busy, failed

Only RINGING + IN_CALL are real live calls. The dialer claims a whole batch
(--batch-size, 2x max-channels by default) and marks it DIALING before pushing
each lead through the channel semaphore, so DIALING can be far higher than
--max-channels without a single extra call being made.

--watch redraws the same frame in place every --interval, like top: the header
never scrolls away. It also adds the counters that only exist inside the ` + "`run`" + `
process (channels actually occupied, in-flight calls, CPS observed) read from the
run_state heartbeat the dialer persists every 5 s. A heartbeat older than 15 s
marks a dead process, and more than one fresh heartbeat means several ` + "`run`" + `
processes are dialing the same campaign, which doubles the real channel count
because --max-channels is per process.

When stdout is not a terminal (a pipe, a log file, CI) the screen is not
redrawn: --watch appends one compact line per sample and prints the full frame
once, on exit.`,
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
			width := terminalWidth()

			// causes is cached across refreshes: the ranking changes far more
			// slowly than the counters around it.
			var (
				causes       []store.HangupCauseStat
				causesAt     time.Time
				causesFailed int
				causesInit   bool
			)

			collect := func(prev *statusSample) (statusView, *statusSample, error) {
				now := time.Now().UTC()
				c, err := st.ResolveCampaign(commandContext(cmd), campaignRef)
				if err != nil {
					return statusView{}, nil, err
				}
				stats, err := st.CampaignStats(commandContext(cmd), c.ID)
				if err != nil {
					return statusView{}, nil, err
				}
				runs, fresh, err := liveRunStates(commandContext(cmd), st, c.ID, now)
				if err != nil {
					return statusView{}, nil, err
				}
				rate, err := st.CallRateSince(commandContext(cmd), c.ID, now.Add(-statusRateWindow))
				if err != nil {
					return statusView{}, nil, err
				}
				pendingHooks, deadHooks, err := st.WebhookQueueDepth(commandContext(cmd))
				if err != nil {
					return statusView{}, nil, err
				}
				lists, err := st.ListRows(commandContext(cmd), c.ID)
				if err != nil {
					return statusView{}, nil, err
				}
				if !causesInit || stats.Failed != causesFailed || now.Sub(causesAt) >= causesCacheTTL {
					causes, err = st.TopHangupCauses(commandContext(cmd), c.ID, 3)
					if err != nil {
						return statusView{}, nil, err
					}
					causesAt, causesFailed, causesInit = now, stats.Failed, true
				}

				finalized := stats.Total - stats.Pending - stats.InProgress
				if finalized < 0 {
					finalized = 0
				}
				// The durable history is best-effort: a database that never ran
				// (or a row pruned by `db prune`) must not break the dashboard.
				lastRun, err := st.LastRun(commandContext(cmd), c.ID)
				if err != nil {
					if !errors.Is(err, store.ErrNotFound) {
						a.log.Debug("could not read the last run", "err", err)
					}
					lastRun = nil
				}
				v := statusView{
					Campaign:     c,
					Stats:        stats,
					Runs:         runs,
					Fresh:        fresh,
					Finalized:    finalized,
					Answered:     stats.Interested + stats.AnsweredNoDtm,
					Rate:         rate,
					Window:       statusRateWindow,
					Causes:       causes,
					CausesAt:     causesAt,
					HooksPending: pendingHooks,
					HooksDead:    deadHooks,
					Lists:        lists,
					LastRun:      lastRun,
					Now:          now,
				}
				next := &statusSample{at: now, originated: freshOriginated(runs, now), finalized: finalized}
				if prev != nil {
					if dt := now.Sub(prev.at).Seconds(); dt > 0.5 {
						v.Observed = float64(next.originated-prev.originated) / dt
						v.ObservedSet = true
						if delta := next.finalized - prev.finalized; delta >= 0 {
							v.FinalizedPerSec = float64(delta) / dt
							v.FinalizedRateSet = true
						}
					}
				}
				if !v.FinalizedRateSet && v.Window > 0 {
					// One-shot mode has no previous sample: fall back to the
					// call_logs window, which is the best available estimate.
					v.FinalizedPerSec = float64(v.Rate.Total) / v.Window.Seconds()
					v.FinalizedRateSet = v.FinalizedPerSec > 0
				}
				if stats.Pending == 0 {
					v.Eta, v.EtaSet = 0, true
				} else if v.FinalizedRateSet && v.FinalizedPerSec > 0 {
					seconds := float64(stats.Pending) / v.FinalizedPerSec
					v.Eta, v.EtaSet = time.Duration(seconds*float64(time.Second)), true
				}
				return v, next, nil
			}

			if !watch {
				v, _, err := collect(nil)
				if err != nil {
					return err
				}
				printStatus(out, v, width)
				return nil
			}

			// Copied from `run`: Ctrl-C must stop the watch loop cleanly instead
			// of printing a stack trace.
			ctx, stop := signal.NotifyContext(commandContext(cmd), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			interactive := isInteractive(out)
			f := newFrame(out, width)
			ticker := time.NewTicker(interval)
			defer ticker.Stop()

			var (
				prev    *statusSample
				last    statusView
				hasLast bool
			)
			for {
				v, next, err := collect(prev)
				if err != nil {
					if interactive {
						f.finish()
					}
					return err
				}
				prev, last, hasLast = next, v, true
				if interactive {
					f.draw(buildStatusLines(v, width))
				} else {
					fmt.Fprintln(out, compactStatusLine(v))
				}
				select {
				case <-ctx.Done():
					if interactive {
						f.finish()
					} else if hasLast {
						// Keep the whole report in the log, once.
						printStatus(out, last, width)
					}
					return nil
				case <-ticker.C:
				}
			}
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().BoolVar(&watch, "watch", false, "redraw the dashboard until Ctrl-C")
	cmd.Flags().DurationVar(&interval, "interval", 5*time.Second, "refresh interval for --watch")
	return cmd
}

// statusSample is the previous refresh, kept to derive the observed CPS and the
// finalization rate from the delta of two counters.
type statusSample struct {
	at         time.Time
	originated int
	finalized  int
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

// asr is the Answer Seizure Ratio of the finalized attempts: how many of the
// calls that ended were actually picked up.
func (v statusView) asr() float64 {
	if v.Finalized == 0 {
		return 0
	}
	return float64(v.Answered) / float64(v.Finalized)
}

// conversion is the share of answered calls that pressed 1, which is the only
// useful denominator for a lead: over the whole list it always looks tiny.
func (v statusView) conversion() float64 {
	if v.Answered == 0 {
		return 0
	}
	return float64(v.Stats.Interested) / float64(v.Answered)
}

// printStatus writes the whole frame as plain lines, which is what a redirected
// output, a test or the last sample of a compact watch gets.
func printStatus(out io.Writer, v statusView, width int) {
	if width <= 0 {
		width = defaultWidth
	}
	for _, line := range buildStatusLines(v, width) {
		fmt.Fprintln(out, line)
	}
}

// compactStatusLine is the one-line form used by --watch when stdout is not a
// terminal: it keeps the file grep-able instead of repeating a 15-line block.
func compactStatusLine(v statusView) string {
	eta := "unknown"
	if v.EtaSet {
		if v.Stats.Pending == 0 {
			eta = "done"
		} else {
			eta = formatETA(v.Eta)
		}
	}
	cps := "n/a"
	if v.ObservedSet {
		cps = fmt.Sprintf("%.2f", v.Observed)
	}
	return fmt.Sprintf("%s campaign=%s finalized=%s/%s live=%d/%d cps=%s asr=%s eta=%s",
		v.Now.Format("2006-01-02T15:04:05Z"), v.Campaign.Name,
		humanCount(v.Finalized), humanCount(v.Stats.Total),
		v.Stats.Ringing+v.Stats.InCall, v.channelCap(),
		cps, percent(v.asr()), eta)
}

// buildStatusLines lays the view out as a fixed frame: a two-line header, the
// progress bar, the live pipeline, the outcomes and the health block with the
// actionable ratios.
func buildStatusLines(v statusView, width int) []string {
	if v.Now.IsZero() {
		v.Now = time.Now().UTC()
	}
	c := v.Campaign
	lines := make([]string, 0, 24)

	// --- header (2 lines) -------------------------------------------------
	name := c.Name
	if runeLen(name) > 32 {
		name = truncate(name, 32)
	}
	lines = append(lines, truncate(fmt.Sprintf("GOIVR MONITOR │ %s (id: %d) │ Created: %s │ Sampled: %s",
		name, c.ID, c.CreatedAt.Format("15:04:05Z"), v.Now.Format("15:04:05Z")), width))
	lines = append(lines, truncate(fmt.Sprintf("Config: CPS=%.1f (obs: %s) │ MaxCh=%d │ Batch=%d │ Timeout=%s │ %s",
		c.CPS, observedCPS(v), c.MaxChannels, batchSize(c), formatSeconds(c.CallTimeout), runSummary(v)), width))
	if last := lastRunLine(v); last != "" {
		lines = append(lines, truncate(last, width))
	}
	lines = append(lines, "")

	// --- progress ---------------------------------------------------------
	done := 0.0
	if v.Stats.Total > 0 {
		done = float64(v.Finalized) / float64(v.Stats.Total)
	}
	eta := "ETA unknown"
	switch {
	case v.Stats.Pending == 0 && v.Stats.Total > 0:
		eta = "done"
	case v.EtaSet:
		eta = "ETA ~" + formatETA(v.Eta)
	}
	progressPrefix := "PROGRESS  ["
	progressSuffix := fmt.Sprintf("] %s  (%s / %s finalized │ %s)",
		percent(done), humanCount(v.Finalized), humanCount(v.Stats.Total), eta)
	lines = append(lines, barLine(progressPrefix, progressSuffix, done, width))
	lines = append(lines, "")

	// --- live pipeline ----------------------------------------------------
	live := v.Stats.Ringing + v.Stats.InCall
	cap := v.channelCap()
	occ := 0.0
	if cap > 0 {
		occ = float64(live) / float64(cap)
	}
	lines = append(lines, fmt.Sprintf("LIVE PIPELINE (%s active claims)", humanCount(v.Stats.InProgress)))
	lines = append(lines, barLine("  Channels: [",
		fmt.Sprintf("] %d/%d (%s)   Queue waiting channel: %s",
			live, cap, percent(occ), humanCount(v.Stats.Dialing)), occ, width))
	lines = append(lines, fmt.Sprintf("  Ringing:  %s   │  In IVR (Answered): %s",
		humanCount(v.Stats.Ringing), humanCount(v.Stats.InCall)))
	if v.Stats.Dialing > cap {
		// Expected, not a problem: the batch is claimed before a slot is free.
		lines = append(lines, truncate(fmt.Sprintf(
			"  Queue ahead of the semaphore: %s claims vs %d channels (normal: the batch is claimed first)",
			humanCount(v.Stats.Dialing), cap), width))
	}
	lines = append(lines, "")

	// --- outcomes + health (two columns) ----------------------------------
	// Labels stay short on purpose: the two columns share one row, and a long
	// label on the left is what pushes the actionable ratios off the screen.
	health := []string{
		fmt.Sprintf("ASR (Answer Rate):   %s", percent(v.asr())),
		fmt.Sprintf("Conversion (of ans): %s", percent(v.conversion())),
		fmt.Sprintf("Observed CPS:        %s", strings.TrimSpace(cpsLine(v))),
		fmt.Sprintf("Webhooks Queued:     %s", humanCount(v.HooksPending)),
		fmt.Sprintf("Webhooks Dead:       %s", humanCount(v.HooksDead)),
	}
	outcomes := []string{
		fmt.Sprintf("[★] Pressed 1:       %s (%s ans / %s tot)",
			humanCount(v.Stats.Interested), percent(v.conversion()), percent(share(v.Stats.Interested, v.Stats.Total))),
		fmt.Sprintf("[·] Answered (no 1): %s (%s)",
			humanCount(v.Stats.AnsweredNoDtm), percent(share(v.Stats.AnsweredNoDtm, v.Stats.Total))),
		fmt.Sprintf("[·] No Answer:       %s (%s)",
			humanCount(v.Stats.NoAnswer), percent(share(v.Stats.NoAnswer, v.Stats.Total))),
		fmt.Sprintf("[·] Busy:            %s (%s)",
			humanCount(v.Stats.Busy), percent(share(v.Stats.Busy, v.Stats.Total))),
		fmt.Sprintf("[!] Failed:          %s (%s fin)",
			humanCount(v.Stats.Failed), percent(share(v.Stats.Failed, v.Finalized))),
	}
	leftWidth := width * 48 / 100
	if leftWidth < 34 {
		leftWidth = 34
	}
	if leftWidth > 50 {
		leftWidth = 50
	}
	const gap = "  "
	rightWidth := width - leftWidth - len(gap)
	headLine := pad(fmt.Sprintf("OUTCOMES (Finalized: %s)", humanCount(v.Finalized)), leftWidth) +
		gap + fmt.Sprintf("HEALTH & RATES (Last %s: %s)", shortWindow(v.Window), humanCount(v.Rate.Total))
	lines = append(lines, truncate(headLine, width))
	for i := 0; i < len(outcomes) || i < len(health); i++ {
		left, right := "", ""
		if i < len(outcomes) {
			left = outcomes[i]
		}
		if i < len(health) {
			right = health[i]
		}
		// Truncate each column before joining so the right one is never cut
		// mid-number by the frame width.
		lines = append(lines, pad(truncate("  "+left, leftWidth), leftWidth)+gap+truncate(right, rightWidth))
	}
	// The cause ranking needs the whole width: three causes with their share do
	// not fit in a half column, and it is the line that decides whether the
	// problem is the data or the carrier.
	lines = append(lines, truncate("  Top Causes: "+causeSummary(v.Causes, v.Stats.Failed), width))

	if block := listBlock(v.Lists); len(block) > 0 {
		lines = append(lines, "")
		for _, l := range block {
			lines = append(lines, truncate(l, width))
		}
	}

	if warnings := statusWarnings(v, live, cap); len(warnings) > 0 {
		lines = append(lines, "")
		for _, w := range warnings {
			lines = append(lines, truncate("⚠ "+w, width))
		}
	}
	return lines
}

// listBlock renders the per-list breakdown of the campaign. It is the answer to
// "why did the run end with PENDING > 0": those leads belong to a list that is
// not ACTIVE, so no run claims them.
func listBlock(lists []store.ListSummary) []string {
	if len(lists) == 0 {
		return nil
	}
	out := make([]string, 0, len(lists)+1)
	out = append(out, "LISTS")
	for _, l := range lists {
		out = append(out, fmt.Sprintf("  %-28s %-8s leads=%s pending=%s pressed1=%s calls=%s",
			truncate(l.Name, 28), l.Status, humanCount(l.Total), humanCount(l.Pending),
			humanCount(l.Interested), humanCount(l.Calls)))
	}
	return out
}

// statusWarnings lists the situations where the counters misrepresent the real
// concurrency.
func statusWarnings(v statusView, live, cap int) []string {
	var out []string
	if v.Fresh == 0 && len(v.Runs) > 0 {
		out = append(out, fmt.Sprintf("no live run: %d stale heartbeat(s) from a killed process, cleaned by the next `run`", len(v.Runs)))
	}
	if v.Fresh > 1 {
		out = append(out, fmt.Sprintf("%d run processes on this campaign: --max-channels is per process, so up to %d real channels", v.Fresh, v.Fresh*cap))
	}
	if live > cap {
		out = append(out, fmt.Sprintf("live calls (%d) exceed max-channels (%d): another process may be dialing, or AMI events are missing (check read=all)", live, cap))
	}
	// A `setup` written while the campaign dials is stored immediately but the
	// run applies it on its next heartbeat tick, and some fields need a new
	// `run` altogether. Show the gap instead of implying it is already live.
	if v.Fresh > 0 && v.Campaign != nil {
		for _, r := range v.Runs {
			if v.Now.Sub(r.HeartbeatAt) > runHeartbeatTTL {
				continue
			}
			if r.MaxChannels != 0 && r.MaxChannels != v.Campaign.MaxChannels {
				out = append(out, fmt.Sprintf("stored max-channels (%d) differs from the live run's (%d, pid %d): applied by the next heartbeat tick, or restart `run` if it does not converge",
					v.Campaign.MaxChannels, r.MaxChannels, r.PID))
			}
			break
		}
	}
	return out
}

// lastRunLine renders the durable record of the most recent execution, which is
// what `goivr runs` prints in full. It is empty when the campaign never ran, so
// the header keeps its shape on a fresh database.
func lastRunLine(v statusView) string {
	r := v.LastRun
	if r == nil {
		return ""
	}
	status := r.EffectiveStatus(v.Now, runHeartbeatTTL)
	statusText := string(status)
	if status == store.RunRunning && r.Status != store.RunRunning {
		statusText = string(r.Status)
	}
	parts := []string{
		fmt.Sprintf("Last run: #%d %s", r.ID, statusText),
		fmt.Sprintf("started %s", r.StartedAt.Format("15:04:05Z")),
		fmt.Sprintf("dur %s", r.Duration(v.Now).Round(time.Second)),
		fmt.Sprintf("originated %s", humanCount(r.Originated)),
		fmt.Sprintf("pressed1 %s", humanCount(r.Interested)),
	}
	if r.StopReason != "" {
		parts = append(parts, "reason: "+r.StopReason)
	}
	return strings.Join(parts, " │ ")
}

// runSummary renders the PID block of the header: one process, several of them,
// or none at all. The durable run id travels with the PID so the header and
// `goivr runs` can be matched by eye.
func runSummary(v statusView) string {
	if len(v.Runs) == 0 {
		return "PID=— (no live run)"
	}
	live := make([]store.RunState, 0, len(v.Runs))
	for _, r := range v.Runs {
		if v.Now.Sub(r.HeartbeatAt) <= runHeartbeatTTL {
			live = append(live, r)
		}
	}
	if len(live) == 0 {
		return fmt.Sprintf("PID=— (%d stale heartbeat(s))", len(v.Runs))
	}
	first := live[0]
	s := fmt.Sprintf("PID=%d (up %s)", first.PID, (v.Now.Sub(first.StartedAt)).Round(time.Second))
	if extra := len(live) - 1; extra > 0 {
		s += fmt.Sprintf(" +%d more (!)", extra)
	}
	return s
}

// observedCPS renders the CPS measured between two refreshes, or why it is not
// available.
func observedCPS(v statusView) string {
	if v.ObservedSet {
		return fmt.Sprintf("%.1f", v.Observed)
	}
	if v.Fresh > 0 {
		return "measuring"
	}
	return "n/a"
}

// cpsLine renders the "observed / configured" pair of the health block.
func cpsLine(v statusView) string {
	if v.ObservedSet {
		return fmt.Sprintf("%.2f / %s", v.Observed, formatCPS(v.Campaign.CPS))
	}
	if v.Fresh > 0 {
		return fmt.Sprintf("measuring / %s", formatCPS(v.Campaign.CPS))
	}
	return fmt.Sprintf("n/a / %s", formatCPS(v.Campaign.CPS))
}

// causeSummary renders the top hangup causes, each with its share over the
// failed attempts. It is the block that tells a dirty lead list apart from a
// saturated trunk.
func causeSummary(causes []store.HangupCauseStat, failed int) string {
	if len(causes) == 0 {
		return "none yet"
	}
	parts := make([]string, 0, len(causes))
	for _, c := range causes {
		value := c.Value
		if runeLen(value) > 18 {
			value = truncate(value, 18)
		}
		parts = append(parts, fmt.Sprintf("%s(%s)", value, percent(share(c.Count, failed))))
	}
	return strings.Join(parts, " ")
}

// batchSize is the effective claim size: the configured one, or the dialer
// default of 2x the channel cap when setup left it at 0.
func batchSize(c *store.Campaign) int {
	if c.BatchSize > 0 {
		return c.BatchSize
	}
	return c.MaxChannels * 2
}

// share is a safe count/total ratio.
func share(count, total int) float64 {
	if total <= 0 {
		return 0
	}
	return float64(count) / float64(total)
}

// shortWindow renders the lookback window for the block header.
func shortWindow(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dm", int(d.Minutes()))
}

// formatCPS renders a call rate, spelling out the disabled cap instead of
// printing a misleading 0.00.
func formatCPS(cps float64) string {
	if cps <= 0 {
		return "unlimited"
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
