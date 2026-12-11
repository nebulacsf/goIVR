package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"goivr/internal/store"
)

// leadFileResult keeps the outcome of one CSV so the summary can show where the
// numbers came from and how many rows each file contributed.
type leadFileResult struct {
	path       string
	leads      []store.LeadInput
	skipped    []string
	inserted   int
	duplicates int
}

func newImportCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		fileFlags   []string
		create      bool
		minDigits   int
		dryRun      bool
	)
	cmd := &cobra.Command{
		Use:   "import [flags] [file.csv ...]",
		Short: "Import phone numbers from one or more CSV files into a campaign",
		Long: `Reads one or more CSV files and inserts their phone numbers into a campaign.

Files are passed as positional arguments — a shell glob such as leads/*.csv is
expanded by the shell before goivr sees it — or with --file, which is repeatable
and kept for compatibility. Every file is parsed on its own, so each one has its
own header detection and its own count of malformed rows.

Format: one phone per line in the first column; an optional second column holds
the lead name. A header row is detected and skipped automatically (its first
cell contains no digits). Numbers are normalised (spaces, dashes and parentheses
are dropped) and de-duplicated across all files and against numbers that already
exist in the campaign, so importing the same files twice is harmless.`,
		Args: cobra.MinimumNArgs(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if campaignRef == "" {
				return fmt.Errorf("--campaign is required")
			}
			paths, err := leadPaths(args, fileFlags)
			if err != nil {
				return err
			}
			if len(paths) == 0 {
				return fmt.Errorf("no CSV files given (pass them as arguments or use --file)")
			}

			// Every file is read before anything is written: a bad path or a
			// broken CSV aborts the import without touching the database.
			results, err := collectLeads(paths, minDigits)
			if err != nil {
				return err
			}
			totalLeads, totalSkipped := 0, 0
			for _, r := range results {
				totalLeads += len(r.leads)
				totalSkipped += len(r.skipped)
			}
			if totalLeads == 0 {
				return fmt.Errorf("no usable phone numbers found in %s (%d rows skipped)",
					strings.Join(paths, ", "), totalSkipped)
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

			out := cmd.OutOrStdout()
			multi := len(results) > 1

			if dryRun {
				fmt.Fprintf(out, "dry run: %d leads parsed, %d rows skipped", totalLeads, totalSkipped)
				if multi {
					fmt.Fprintf(out, " in %d files", len(results))
				}
				fmt.Fprintf(out, ", campaign %s (id %d)\n", c.Name, c.ID)
				if multi {
					for _, r := range results {
						fmt.Fprintf(out, "  %s: parsed %d, malformed %d\n", r.path, len(r.leads), len(r.skipped))
					}
				}
				return nil
			}

			inserted, duplicates := 0, 0
			for i := range results {
				r := &results[i]
				if len(r.leads) == 0 {
					continue
				}
				n, d, err := st.ImportLeads(ctx, c.ID, r.leads)
				if err != nil {
					return err
				}
				r.inserted, r.duplicates = n, d
				inserted += n
				duplicates += d
			}

			fmt.Fprintf(out, "campaign: %s (id %d)\n", c.Name, c.ID)
			if multi {
				fmt.Fprintf(out, "files: %d\n", len(results))
			}
			fmt.Fprintf(out, "inserted: %d\n", inserted)
			fmt.Fprintf(out, "duplicates skipped: %d\n", duplicates)
			if totalSkipped > 0 {
				fmt.Fprintf(out, "malformed rows skipped: %d\n", totalSkipped)
			}
			if multi {
				fmt.Fprintln(out, "per file:")
				for _, r := range results {
					fmt.Fprintf(out, "  %s: parsed %d, inserted %d, duplicates %d, malformed %d\n",
						r.path, len(r.leads), r.inserted, r.duplicates, len(r.skipped))
				}
			}
			if totalSkipped > 0 {
				shown := 0
			rows:
				for _, r := range results {
					for _, s := range r.skipped {
						if shown >= 10 {
							fmt.Fprintf(out, "  ... and %d more\n", totalSkipped-shown)
							break rows
						}
						if multi {
							fmt.Fprintf(out, "  %s: %q\n", r.path, s)
						} else {
							fmt.Fprintf(out, "  %q\n", s)
						}
						shown++
					}
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().StringArrayVar(&fileFlags, "file", nil, "CSV file with phone numbers, repeatable (paths can also be positional arguments)")
	cmd.Flags().BoolVar(&create, "create", false, "create the campaign when it does not exist")
	cmd.Flags().IntVar(&minDigits, "min-digits", 6, "reject numbers with fewer digits than this")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "parse and report without writing to the database")
	return cmd
}

// leadPaths merges the positional arguments with --file, keeps the order, drops
// repeated paths and expands globs the shell did not resolve (quoted pattern,
// cron, Windows). A wildcard that matches nothing is an explicit error instead
// of a silent no-op.
func leadPaths(args, flags []string) ([]string, error) {
	var out []string
	seen := make(map[string]struct{}, len(args)+len(flags))
	for _, raw := range append(append([]string{}, args...), flags...) {
		path := strings.TrimSpace(raw)
		if path == "" {
			continue
		}
		matches := []string{path}
		if _, statErr := os.Stat(path); statErr != nil && strings.ContainsAny(path, "*?[") {
			expanded, err := filepath.Glob(path)
			if err != nil {
				return nil, fmt.Errorf("invalid file pattern %q: %w", path, err)
			}
			if len(expanded) == 0 {
				return nil, fmt.Errorf("no files match %q", path)
			}
			matches = expanded
		}
		for _, m := range matches {
			if _, ok := seen[m]; ok {
				continue
			}
			seen[m] = struct{}{}
			out = append(out, m)
		}
	}
	return out, nil
}

// collectLeads parses every path and returns one result per file. Files without
// usable numbers are not an error; the caller decides whether the whole batch
// ended up empty.
func collectLeads(paths []string, minDigits int) ([]leadFileResult, error) {
	results := make([]leadFileResult, 0, len(paths))
	for _, path := range paths {
		leads, skipped, err := parseLeadFile(path, minDigits)
		if err != nil {
			return nil, err
		}
		results = append(results, leadFileResult{path: path, leads: leads, skipped: skipped})
	}
	return results, nil
}

func parseLeadFile(path string, minDigits int) ([]store.LeadInput, []string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	leads, skipped, err := ParseLeadsCSV(f, minDigits)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return leads, skipped, nil
}
