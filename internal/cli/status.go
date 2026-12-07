package cli

import (
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

func newStatusCmd(a *app) *cobra.Command {
	var campaignRef string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the progress of a campaign",
		Long: `Prints a snapshot of the campaign taken from SQLite. It needs no AMI
connection, so it is safe to run while a dialer is working on the same
database (WAL mode lets readers and writers coexist).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if campaignRef == "" {
				return fmt.Errorf("--campaign is required")
			}
			ctx := cmd.Context()
			if ctx == nil {
				ctx = rootContext()
			}
			c, err := st.ResolveCampaign(ctx, campaignRef)
			if err != nil {
				return err
			}
			stats, err := st.CampaignStats(ctx, c.ID)
			if err != nil {
				return err
			}
			pendingHooks, deadHooks, err := st.WebhookQueueDepth(ctx)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "campaign: %s (id %d)\n", c.Name, c.ID)
			fmt.Fprintf(out, "created:  %s\n\n", c.CreatedAt.Format("2006-01-02 15:04:05Z"))

			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "METRIC\tCOUNT\tSHARE")
			row := func(label string, count int) {
				share := 0.0
				if stats.Total > 0 {
					share = float64(count) / float64(stats.Total) * 100
				}
				fmt.Fprintf(w, "%s\t%d\t%.1f%%\n", label, count, share)
			}
			row("total", stats.Total)
			row("pending", stats.Pending)
			row("in progress", stats.InProgress)
			row("pressed 1", stats.Interested)
			row("answered, no 1", stats.AnsweredNoDtm)
			row("no answer", stats.NoAnswer)
			row("busy", stats.Busy)
			row("failed", stats.Failed)
			fmt.Fprintf(w, "webhooks queued\t%d\t\n", pendingHooks)
			fmt.Fprintf(w, "webhooks dead\t%d\t\n", deadHooks)
			return w.Flush()
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	return cmd
}
