package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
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
		listName    string
		fileFlags   []string
		create      bool
		createList  bool
		replace     bool
		force       bool
		warnOverlap bool
		minDigits   int
		dryRun      bool
	)
	cmd := &cobra.Command{
		Use:   "import [flags] [file.csv ...]",
		Short: "Import phone numbers from one or more CSV files into a list of a campaign",
		Long: `Reads one or more CSV files and inserts their phone numbers into a list of a
campaign.

Files are passed as positional arguments — a shell glob such as leads/*.csv is
expanded by the shell before goivr sees it — or with --file, which is repeatable
and kept for compatibility. Every file is parsed on its own, so each one has its
own header detection and its own count of malformed rows.

Format: one phone per line in the first column; an optional second column holds
the lead name. A header row is detected and skipped automatically (its first
cell contains no digits). Numbers are normalised (spaces, dashes and parentheses
are dropped) and de-duplicated across all files and against numbers that already
exist in the target list, so importing the same files twice is harmless.

--list names the list the numbers land in. It defaults to the campaign's own
name, which is the list the v4 -> v5 migration creates, so a script that never
passes --list keeps working unchanged. Pass --list 2026-06-01 --create-list to
publish today's list, and retire yesterday's with
` + "`goivr lists pause --campaign promo --all-but-last`" + `.

Numbers already present in another ACTIVE list of the same campaign are called
twice in the same run; the importer counts them and warns, but never blocks,
because whether that is wrong is a business decision.

--replace empties the target list before the CSV is inserted, so the file
becomes the whole content of the list instead of being added to it. This is how
today's list is reloaded under the same name. The list itself survives — its id,
name, status and source stay — and so do its INTERESTED_1 leads: a callee who
already pressed 1 is never dialed again (nor sent a second webhook) by a reload,
and a phone that comes back in the new CSV is counted as a duplicate instead of
being revived as PENDING. call_logs and webhook_queue are never touched.

--replace refuses to run while the list has leads in DIALING/RINGING/IN_CALL,
because an active dialer holds them in memory: stop the run with
` + "`goivr stop`" + ` first, or pass --force if you know the states are stale.
--dry-run reports how many leads would be removed and how many INTERESTED_1
would be kept, without writing anything.`,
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
			// An archived campaign is kept for the record: reading it still
			// works, but new leads would never be dialed.
			if c.Status == store.CampaignStatusArchived {
				return fmt.Errorf("campaign %q is ARCHIVED: activate it first with `goivr campaigns activate --campaign %s`",
					c.Name, c.Name)
			}

			// The default target is the list named after the campaign: it is the
			// list the v5 migration creates, so existing scripts keep landing on
			// the same row without --list.
			target := strings.TrimSpace(listName)
			isDefault := target == ""
			if isDefault {
				target = c.Name
			}
			source := strings.Join(paths, ",")
			list, err := pickImportList(ctx, st, c.ID, target, source, isDefault, createList, dryRun)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			multi := len(results) > 1

			overlap := store.ListOverlap{}
			if warnOverlap {
				phones := make([]string, 0, totalLeads)
				for _, r := range results {
					for _, l := range r.leads {
						phones = append(phones, l.Phone)
					}
				}
				if overlap, err = st.CountOverlapWithActiveLists(ctx, c.ID, list.ID, phones); err != nil {
					a.log.Debug("could not count list overlap", "err", err)
				}
			}

			// --replace empties the list before the insert loop below, so the CSV
			// becomes the whole content of the list instead of being added to
			// it. The list row survives, and so do its INTERESTED_1 leads.
			// Nothing is written when the list does not exist yet (nothing to
			// clear) and nothing is written in --dry-run.
			clear := store.ListClearResult{}
			if replace && list.ID != 0 {
				clear, err = st.ClearListLeads(ctx, store.ListClearOptions{
					ListID: list.ID,
					Force:  force,
					DryRun: dryRun,
				})
				if err != nil {
					return err
				}
			}

			if dryRun {
				fmt.Fprintf(out, "dry run: %d leads parsed, %d rows skipped", totalLeads, totalSkipped)
				if multi {
					fmt.Fprintf(out, " in %d files", len(results))
				}
				fmt.Fprintf(out, ", campaign %s (id %d), list %s (id %d)\n", c.Name, c.ID, list.Name, list.ID)
				if replace {
					if list.ID == 0 {
						fmt.Fprintln(out, "  replace: the list does not exist yet, nothing to clear")
					} else {
						fmt.Fprintf(out, "  replace: would remove %d leads, keep %d INTERESTED_1\n",
							clear.Removed, clear.KeptInterested)
					}
				}
				if multi {
					for _, r := range results {
						fmt.Fprintf(out, "  %s: parsed %d, malformed %d\n", r.path, len(r.leads), len(r.skipped))
					}
				}
				printOverlap(out, overlap)
				return nil
			}

			inserted, duplicates := 0, 0
			for i := range results {
				r := &results[i]
				if len(r.leads) == 0 {
					continue
				}
				n, d, err := st.ImportLeads(ctx, c.ID, list.ID, r.leads)
				if err != nil {
					return err
				}
				r.inserted, r.duplicates = n, d
				inserted += n
				duplicates += d
			}

			fmt.Fprintf(out, "campaign: %s (id %d)\n", c.Name, c.ID)
			fmt.Fprintf(out, "list: %s (id %d)\n", list.Name, list.ID)
			if replace {
				fmt.Fprintf(out, "leads removed by --replace: %d\n", clear.Removed)
				fmt.Fprintf(out, "INTERESTED_1 kept: %d\n", clear.KeptInterested)
			}
			if multi {
				fmt.Fprintf(out, "files: %d\n", len(results))
			}
			fmt.Fprintf(out, "inserted: %d\n", inserted)
			fmt.Fprintf(out, "duplicates skipped: %d\n", duplicates)
			if totalSkipped > 0 {
				fmt.Fprintf(out, "malformed rows skipped: %d\n", totalSkipped)
			}
			printOverlap(out, overlap)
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
	cmd.Flags().StringVar(&listName, "list", "", "list to import into (default: a list named after the campaign)")
	cmd.Flags().BoolVar(&createList, "create-list", false, "create --list when it does not exist")
	cmd.Flags().BoolVar(&replace, "replace", false, "empty the list before inserting, keeping the list and its INTERESTED_1 leads")
	cmd.Flags().BoolVar(&force, "force", false, "with --replace: clear even if leads are DIALING/RINGING/IN_CALL")
	cmd.Flags().BoolVar(&warnOverlap, "warn-overlap", true, "warn when numbers also exist in another ACTIVE list of the campaign")
	cmd.Flags().StringArrayVar(&fileFlags, "file", nil, "CSV file with phone numbers, repeatable (paths can also be positional arguments)")
	cmd.Flags().BoolVar(&create, "create", false, "create the campaign when it does not exist")
	cmd.Flags().IntVar(&minDigits, "min-digits", 6, "reject numbers with fewer digits than this")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "parse and report without writing to the database")
	return cmd
}

// pickImportList resolves the list the import lands in. Three cases:
//
//   - the list exists: it is used as is, whatever its status (importing into a
//     paused list is how you top up yesterday's list without reactivating it);
//   - the list is missing and --create-list was given: it is created ACTIVE;
//   - the list is missing and this is the default target (no --list): the
//     campaign-named list is created on the fly, which is what keeps a script
//     written before lists existed working unchanged.
//
// Any other missing list is an error that names the flag that would create it.
func pickImportList(ctx context.Context, st *store.Store, campaignID int64, name, source string, isDefault, createList, dryRun bool) (*store.List, error) {
	existing, err := st.ListByName(ctx, campaignID, name)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	if !isDefault && !createList {
		return nil, fmt.Errorf("campaign has no list %q (add --create-list to create it, or see `goivr lists --campaign`): %w", name, err)
	}
	if dryRun {
		// Nothing may be written: report the list that would be created.
		return &store.List{CampaignID: campaignID, Name: name, Status: store.ListActive}, nil
	}
	return st.EnsureList(ctx, campaignID, name, source)
}

// printOverlap reports numbers that another ACTIVE list of the same campaign is
// already going to call. It only warns: the store allows the duplicate.
func printOverlap(out io.Writer, o store.ListOverlap) {
	if o.Shared == 0 {
		return
	}
	fmt.Fprintf(out, "warning: %d number(s) also exist in other ACTIVE list(s) of this campaign: %s\n",
		o.Shared, strings.Join(o.Lists, ", "))
	fmt.Fprintln(out, "         both lists will call them in the same run; `goivr lists pause` the one you do not want dialed")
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
