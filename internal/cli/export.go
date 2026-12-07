package cli

import (
	"encoding/csv"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/spf13/cobra"
)

func newExportCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		outPath     string
		onlyInter   bool
	)
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export campaign results to a CSV file",
		Long: `Writes one row per lead with its current state. With --only-interested the
file contains just the leads that pressed 1, which is the usual input for a
follow-up campaign or a CRM import.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if campaignRef == "" {
				return fmt.Errorf("--campaign is required")
			}
			if outPath == "" {
				return fmt.Errorf("--out is required")
			}
			ctx := cmd.Context()
			if ctx == nil {
				ctx = rootContext()
			}
			c, err := st.ResolveCampaign(ctx, campaignRef)
			if err != nil {
				return err
			}
			rows, err := st.ExportRows(ctx, c.ID, onlyInter)
			if err != nil {
				return err
			}

			f, err := os.Create(outPath)
			if err != nil {
				return err
			}
			defer f.Close()

			w := csv.NewWriter(f)
			header := []string{"phone", "name", "state", "attempts", "interested_at", "last_uniqueid"}
			if err := w.Write(header); err != nil {
				return err
			}
			for _, r := range rows {
				interestedAt := ""
				if r.InterestedAt != nil {
					interestedAt = r.InterestedAt.Format(time.RFC3339)
				}
				if err := w.Write([]string{
					r.Phone, r.Name, string(r.State), strconv.Itoa(r.Attempts), interestedAt, r.LastUniqueid,
				}); err != nil {
					return err
				}
			}
			w.Flush()
			if err := w.Error(); err != nil {
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%d rows written to %s\n", len(rows), outPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().StringVar(&outPath, "out", "", "destination CSV file (required)")
	cmd.Flags().BoolVar(&onlyInter, "only-interested", false, `export only leads in state INTERESTED_1`)
	return cmd
}
