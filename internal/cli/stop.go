package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"goivr/internal/store"
)

// stopWaitPollInterval is how often `stop` re-reads run_state while waiting for
// the target runs to drain. One second is fast enough to feel immediate and slow
// enough to be invisible in the SQLite WAL load of a running campaign. It is
// separate from stopPollInterval, which is how often the run itself looks for
// the mark.
const stopWaitPollInterval = time.Second

// stopTarget is one campaign with live runs that has to be asked to stop.
type stopTarget struct {
	CampaignID int64
	Name       string
	PID        []int
}

func newStopCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		timeout     time.Duration
		dryRun      bool
	)
	cmd := &cobra.Command{
		Use:   "stop",
		Short: "Ask a running `goivr run` to stop and drain its calls",
		Long: `Stops a ` + "`goivr run`" + ` from another process, without signals and without touching
the PID: it writes a stop mark in SQLite (table stop_request) that the run polls
every couple of seconds. On seeing it the run does exactly what a SIGTERM does:
stops originating, waits up to its --drain-timeout for the live channels, drains
the webhook queue and exits with code 0.

Targets are discovered through run_state, the same heartbeat ` + "`goivr status`" + `
reads. With --campaign only that campaign is stopped; without it, every campaign
that has a live run. A campaign with no fresh heartbeat is reported and skipped,
so a stale row from a killed process never produces a bogus stop.

The command waits until --timeout (90s by default, above the 60s drain-timeout)
for the heartbeat to disappear and reports which PIDs exited and which did not.
It never escalates to SIGKILL: a run that refuses to drain means live calls are
still being waited for, and killing it would strand them in a transient state.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			out := cmd.OutOrStdout()

			targets, err := collectStopTargets(ctx, st, campaignRef, time.Now().UTC())
			if err != nil {
				return err
			}
			if len(targets) == 0 {
				if campaignRef != "" {
					fmt.Fprintf(out, "campaign %s has no live run: nothing to stop\n", campaignRef)
				} else {
					fmt.Fprintln(out, "no live run to stop")
				}
				return nil
			}

			if dryRun {
				writeTargets(out, targets)
				return nil
			}

			who := stopRequestedBy()
			for _, t := range targets {
				if err := st.RequestStop(ctx, t.CampaignID, time.Now().UTC(), who, "goivr stop"); err != nil {
					return err
				}
				fmt.Fprintf(out, "stop requested for campaign %s (id %d): pid %s\n", t.Name, t.CampaignID, joinPIDs(t.PID))
			}

			still := waitForRuns(ctx, st, targets, timeout)
			for _, t := range targets {
				alive := still[t.CampaignID]
				stopped := subtractPIDs(t.PID, alive)
				if len(stopped) > 0 {
					fmt.Fprintf(out, "campaign %s (id %d): pid %s stopped\n", t.Name, t.CampaignID, joinPIDs(stopped))
				}
				if len(alive) > 0 {
					fmt.Fprintf(out, "campaign %s (id %d): pid %s still running after %s (draining)\n",
						t.Name, t.CampaignID, joinPIDs(alive), timeout)
				}
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (default: every campaign with a live run)")
	cmd.Flags().DurationVar(&timeout, "timeout", 90*time.Second, "how long to wait for the run to drain and exit")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "show which runs would be stopped without writing the mark")
	return cmd
}

// collectStopTargets resolves who has to stop: the named campaign, or every
// campaign with at least one fresh heartbeat. Stale rows are ignored on purpose:
// they belong to processes that are already gone.
func collectStopTargets(ctx context.Context, st *store.Store, campaignRef string, now time.Time) ([]stopTarget, error) {
	if campaignRef != "" {
		camp, err := st.ResolveCampaign(ctx, campaignRef)
		if err != nil {
			return nil, err
		}
		rows, fresh, err := liveRunStates(ctx, st, camp.ID, now)
		if err != nil {
			return nil, err
		}
		if fresh == 0 {
			return nil, nil
		}
		return []stopTarget{{CampaignID: camp.ID, Name: camp.Name, PID: freshPIDs(rows, now)}}, nil
	}

	rows, fresh, err := liveRunStates(ctx, st, 0, now)
	if err != nil {
		return nil, err
	}
	if fresh == 0 {
		return nil, nil
	}
	names, err := campaignNames(ctx, st)
	if err != nil {
		return nil, err
	}
	byCampaign := make(map[int64][]int)
	for _, r := range rows {
		if now.Sub(r.HeartbeatAt) > runHeartbeatTTL {
			continue
		}
		byCampaign[r.CampaignID] = append(byCampaign[r.CampaignID], r.PID)
	}
	targets := make([]stopTarget, 0, len(byCampaign))
	for id, pids := range byCampaign {
		sort.Ints(pids)
		targets = append(targets, stopTarget{CampaignID: id, Name: names[id], PID: pids})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].CampaignID < targets[j].CampaignID })
	return targets, nil
}

// campaignNames maps id to name, so the report can say "promo" instead of "1".
// It reads only the campaigns table: the counters ListCampaigns aggregates are
// not printed here and, with millions of leads, paying for them just to resolve
// a name is what made `goivr stop` slow.
func campaignNames(ctx context.Context, st *store.Store) (map[int64]string, error) {
	return st.CampaignNames(ctx)
}

// freshPIDs keeps only the pids whose heartbeat is young enough to be a live
// process. The list is sorted so the report and the tests are deterministic.
func freshPIDs(rows []store.RunState, now time.Time) []int {
	pids := make([]int, 0, len(rows))
	for _, r := range rows {
		if now.Sub(r.HeartbeatAt) <= runHeartbeatTTL {
			pids = append(pids, r.PID)
		}
	}
	sort.Ints(pids)
	return pids
}

// waitForRuns polls run_state until every target heartbeat is gone or stale, or
// until timeout. It returns, per campaign, the pids that were still alive at the
// deadline; an empty map means everything exited in time.
func waitForRuns(ctx context.Context, st *store.Store, targets []stopTarget, timeout time.Duration) map[int64][]int {
	deadline := time.Now().Add(timeout)
	for {
		alive := make(map[int64][]int)
		now := time.Now().UTC()
		for _, t := range targets {
			rows, _, err := liveRunStates(ctx, st, t.CampaignID, now)
			if err != nil {
				// A read failure must not turn into a false "still running":
				// keep the previous state and let the loop retry.
				alive[t.CampaignID] = t.PID
				continue
			}
			remaining := subtractPIDs(t.PID, freshPIDs(rows, now))
			if len(remaining) > 0 {
				alive[t.CampaignID] = remaining
			}
		}
		if len(alive) == 0 || !time.Now().Before(deadline) {
			return alive
		}
		select {
		case <-ctx.Done():
			return alive
		case <-time.After(stopWaitPollInterval):
		}
	}
}

// subtractPIDs returns the elements of all that are not in gone, preserving the
// order of all.
func subtractPIDs(all, gone []int) []int {
	if len(gone) == 0 {
		return all
	}
	set := make(map[int]struct{}, len(gone))
	for _, pid := range gone {
		set[pid] = struct{}{}
	}
	out := make([]int, 0, len(all))
	for _, pid := range all {
		if _, ok := set[pid]; !ok {
			out = append(out, pid)
		}
	}
	return out
}

// joinPIDs renders a pid list for the operator report.
func joinPIDs(pids []int) string {
	if len(pids) == 0 {
		return "-"
	}
	parts := make([]string, len(pids))
	for i, pid := range pids {
		parts[i] = fmt.Sprintf("%d", pid)
	}
	return strings.Join(parts, ", ")
}

// stopRequestedBy stamps who asked for the stop. It is informational only: `run`
// compares timestamps, never identities, so a missing user or hostname cannot
// prevent a stop.
func stopRequestedBy() string {
	user := strings.TrimSpace(os.Getenv("USER"))
	if user == "" {
		user = strings.TrimSpace(os.Getenv("LOGNAME"))
	}
	host, _ := os.Hostname()
	switch {
	case user != "" && host != "":
		return user + "@" + host
	case host != "":
		return host
	case user != "":
		return user
	default:
		return "goivr stop"
	}
}

// writeTargets is the --dry-run renderer, kept separate so a test can assert the
// exact operator-facing text without running the command.
func writeTargets(out io.Writer, targets []stopTarget) {
	for _, t := range targets {
		fmt.Fprintf(out, "would stop campaign %s (id %d): pid %s\n", t.Name, t.CampaignID, joinPIDs(t.PID))
	}
	fmt.Fprintln(out, "\nnothing written (--dry-run)")
}
