package cli

import (
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"goivr/internal/store"
)

// This file owns the `runs` command group: the durable history of executions.
// run_state is the heartbeat `status` polls while a process dials and it is
// deleted on exit; the `runs` table keeps one row per execution forever (or
// until `db prune`), which is what lets an operator ask "what did yesterday's
// run do and who stopped it".

func newRunsCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		statusFlag  string
		limit       int
	)
	cmd := &cobra.Command{
		Use:   "runs",
		Short: "List the recorded executions of every campaign",
		Long: `Prints one row per ` + "`goivr run`" + ` execution, newest first, with its derived
status, duration and the counters the dialer reported.

The status of a row that never finished is derived, never stored: a run whose
heartbeat is older than 15 s belongs to a process that died and is shown as
CRASHED. The next ` + "`run`" + ` of that campaign closes it for good.

  goivr runs
  goivr runs --campaign promo --limit 20
  goivr runs --status CRASHED
  goivr runs show --id 12`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			f := store.RunFilter{Limit: limit}
			if strings.TrimSpace(campaignRef) != "" {
				c, err := st.ResolveCampaign(ctx, campaignRef)
				if err != nil {
					return err
				}
				f.CampaignID = c.ID
			}
			if s := strings.ToUpper(strings.TrimSpace(statusFlag)); s != "" {
				status := store.RunStatus(s)
				if !status.Valid() {
					return fmt.Errorf("unknown run status %q (valid: RUNNING, COMPLETED, STOPPED, FAILED, CRASHED)", statusFlag)
				}
				f.Status = status
			}
			now := time.Now().UTC()
			runs, err := st.ListRuns(ctx, f, now, runHeartbeatTTL)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(runs) == 0 {
				fmt.Fprintln(out, "no executions recorded yet: a `goivr run` writes one row here")
				return nil
			}
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tCAMPAIGN\tSTATUS\tSTARTED\tDURATION\tORIGINATED\tPRESSED1\tCOMPLETED\tREASON")
			for _, r := range runs {
				name := r.CampaignName
				if name == "" {
					name = "-"
				}
				reason := r.StopReason
				if r.StopBy != "" {
					if reason != "" {
						reason += " "
					}
					reason += "(" + r.StopBy + ")"
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\n",
					r.ID, name, r.EffectiveStatus(now, runHeartbeatTTL),
					formatTime(r.StartedAt), r.Duration(now).Round(time.Second),
					r.Originated, r.Interested, r.Completed, truncateCell(reason, 48))
			}
			if err := w.Flush(); err != nil {
				return err
			}
			fmt.Fprintf(out, "\n%d execution(s)\n", len(runs))
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "only executions of this campaign (id or name)")
	cmd.Flags().StringVar(&statusFlag, "status", "", "only executions with this status (RUNNING, COMPLETED, STOPPED, FAILED, CRASHED)")
	cmd.Flags().IntVar(&limit, "limit", 20, "maximum number of rows")
	cmd.AddCommand(newRunsShowCmd(a))
	return cmd
}

func newRunsShowCmd(a *app) *cobra.Command {
	var runID int64
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Show one execution in detail, with the calls it produced",
		Long: `Prints one row of ` + "`runs`" + ` in full: when it started and ended, how it ended and
who stopped it, the configuration it dialed with and how many dial attempts of
call_logs fall inside its time window.

The call count is a window query on call_logs (started_at between the run start
and its end), which is the honest answer for an execution that has finished and
was never given a run_id column in the audit trail.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if runID <= 0 {
				return fmt.Errorf("--id is required (see `goivr runs`)")
			}
			ctx := commandContext(cmd)
			r, err := st.RunByID(ctx, runID)
			if err != nil {
				return err
			}
			now := time.Now().UTC()
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "run %d: campaign %s (id %d)\n", r.ID, orDash(r.CampaignName), r.CampaignID)
			fmt.Fprintf(out, "  status:      %s\n", r.EffectiveStatus(now, runHeartbeatTTL))
			fmt.Fprintf(out, "  pid:         %d\n", r.PID)
			fmt.Fprintf(out, "  started:     %s\n", formatTime(r.StartedAt))
			if r.FinishedAt != nil {
				fmt.Fprintf(out, "  finished:    %s\n", formatTime(*r.FinishedAt))
			} else {
				fmt.Fprintf(out, "  finished:    - (still open)\n")
			}
			fmt.Fprintf(out, "  duration:    %s\n", r.Duration(now).Round(time.Second))
			fmt.Fprintf(out, "  heartbeat:   %s\n", formatTime(r.HeartbeatAt))
			fmt.Fprintf(out, "  originated:  %d\n", r.Originated)
			fmt.Fprintf(out, "  pressed 1:   %d\n", r.Interested)
			fmt.Fprintf(out, "  completed:   %d\n", r.Completed)
			fmt.Fprintf(out, "  auto-resets: %d\n", r.AutoResets)
			fmt.Fprintf(out, "  cps:         %s\n", formatCPS(r.CPS))
			fmt.Fprintf(out, "  max-channel: %d\n", r.MaxChannels)
			if r.StopReason != "" {
				fmt.Fprintf(out, "  reason:      %s\n", r.StopReason)
			}
			if r.StopBy != "" {
				fmt.Fprintf(out, "  stopped by:  %s\n", r.StopBy)
			}

			// The call_logs window: same campaign, started between the run start
			// and its end (or now, for an open row).
			end := now
			if r.FinishedAt != nil {
				end = *r.FinishedAt
			}
			window, err := st.ListCallLogs(ctx, store.CallLogFilter{
				CampaignID: r.CampaignID,
				Since:      r.StartedAt.UTC().Format(time.RFC3339),
				Until:      end.UTC().Add(time.Second).Format(time.RFC3339),
				Limit:      100000,
			})
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "\ncalls in this window: %d\n", len(window))
			if len(window) > 0 {
				byOutcome := map[string]int{}
				for _, c := range window {
					byOutcome[c.Outcome]++
				}
				w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
				fmt.Fprintln(w, "OUTCOME\tCALLS")
				for _, o := range sortedKeys(byOutcome) {
					fmt.Fprintf(w, "%s\t%d\n", o, byOutcome[o])
				}
				if err := w.Flush(); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().Int64Var(&runID, "id", 0, "run id to show (required)")
	return cmd
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// sortedKeys returns the keys of a string-keyed map in ascending order, so a
// report that groups by outcome prints the same lines twice.
func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
