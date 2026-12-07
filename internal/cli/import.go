package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

func newImportCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		file        string
		create      bool
		minDigits   int
		dryRun      bool
	)
	cmd := &cobra.Command{
		Use:   "import",
		Short: "Import phone numbers from a CSV file into a campaign",
		Long: `Reads a CSV file and inserts its phone numbers into a campaign.

Format: one phone per line in the first column; an optional second column holds
the lead name. A header row is detected and skipped automatically (its first
cell contains no digits). Numbers are normalised (spaces, dashes and parentheses
are dropped) and de-duplicated both inside the file and against numbers that
already exist in the campaign, so importing the same file twice is harmless.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if campaignRef == "" {
				return fmt.Errorf("--campaign is required")
			}
			if file == "" {
				return fmt.Errorf("--file is required")
			}
			f, err := os.Open(file)
			if err != nil {
				return err
			}
			defer f.Close()

			leads, skipped, err := ParseLeadsCSV(f, minDigits)
			if err != nil {
				return err
			}
			if len(leads) == 0 {
				return fmt.Errorf("no usable phone numbers found in %s (%d rows skipped)", file, len(skipped))
			}

			ctx := cmd.Context()
			if ctx == nil {
				ctx = rootContext()
			}

			c, err := st.CampaignByName(ctx, campaignRef)
			if err != nil {
				if !create {
					return fmt.Errorf("campaign %q does not exist (add --create to create it): %w", campaignRef, err)
				}
				if c, err = st.EnsureCampaign(ctx, campaignRef); err != nil {
					return err
				}
			}

			if dryRun {
				fmt.Fprintf(cmd.OutOrStdout(), "dry run: %d leads parsed, %d rows skipped, campaign %s (id %d)\n",
					len(leads), len(skipped), c.Name, c.ID)
				return nil
			}

			inserted, duplicates, err := st.ImportLeads(ctx, c.ID, leads)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "campaign: %s (id %d)\n", c.Name, c.ID)
			fmt.Fprintf(out, "inserted: %d\n", inserted)
			fmt.Fprintf(out, "duplicates skipped: %d\n", duplicates)
			if len(skipped) > 0 {
				fmt.Fprintf(out, "malformed rows skipped: %d\n", len(skipped))
				for i, s := range skipped {
					if i >= 10 {
						fmt.Fprintf(out, "  ... and %d more\n", len(skipped)-i)
						break
					}
					fmt.Fprintf(out, "  %q\n", s)
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().StringVar(&file, "file", "", "CSV file with phone numbers (required)")
	cmd.Flags().BoolVar(&create, "create", false, "create the campaign when it does not exist")
	cmd.Flags().IntVar(&minDigits, "min-digits", 6, "reject numbers with fewer digits than this")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "parse and report without writing to the database")
	return cmd
}
