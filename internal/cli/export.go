package cli

import (
	"context"
	"encoding/csv"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"goivr/internal/store"
)

// The two spellings a --since/--until value accepts. The storage layout is
// RFC3339 UTC text, so a normalised bound compares correctly as a plain
// string both in SQL and against the other bound.
const (
	exportDayLayout  = "2006-01-02"
	exportTimeLayout = time.RFC3339
)

func newExportCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		listRef     string
		outPath     string
		onlyInter   bool
		since       string
		until       string
	)
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export campaign leads or a date range of call logs to a CSV file",
		Long: `Two modes, picked by the flags:

Leads mode (default): one row per lead of a campaign with its current state.
With --only-interested the file contains just the leads that pressed 1, which
is the usual input for a follow-up campaign or a CRM import. --campaign is
required.

Call-log mode (--since and/or --until): one row per dial attempt recorded in
call_logs, every column of the table plus campaign, phone and duration, in
chronological order and with no row cap. --campaign is optional here; without
it the dump crosses every campaign, which is the daily history an external
analysis consumes:

  goivr export --since $(date -d yesterday +%F) --until $(date -d yesterday +%F) --out ayer.csv

A bare YYYY-MM-DD means a whole UTC day: --since becomes its T00:00:00Z and
--until the next midnight (exclusive), so the same date on both flags exports
that day complete. A full RFC3339 timestamp gives an exact window instead.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)

			// Call-log mode: the date flags turn the command into a call_logs
			// dump instead of the lead snapshot.
			if since != "" || until != "" {
				return a.runExportCallLogs(cmd, st, ctx, exportCallOptions{
					campaignRef: campaignRef,
					listRef:     listRef,
					outPath:     outPath,
					since:       since,
					until:       until,
					onlyInter:   onlyInter,
				})
			}

			if campaignRef == "" {
				return fmt.Errorf("--campaign is required")
			}
			if outPath == "" {
				return fmt.Errorf("--out is required")
			}
			c, err := st.ResolveCampaign(ctx, campaignRef)
			if err != nil {
				return err
			}
			var listID int64
			if strings.TrimSpace(listRef) != "" {
				l, err := st.ResolveList(ctx, c.ID, listRef)
				if err != nil {
					return err
				}
				listID = l.ID
			}
			rows, err := st.ExportRows(ctx, c.ID, listID, onlyInter)
			if err != nil {
				return err
			}

			f, err := os.Create(outPath)
			if err != nil {
				return err
			}
			defer f.Close()

			w := csv.NewWriter(f)
			header := []string{"phone", "name", "state", "attempts", "interested_at", "last_uniqueid", "list"}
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
					r.ListName,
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
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required without --since/--until, optional with them)")
	cmd.Flags().StringVar(&listRef, "list", "", "only leads and calls of this list (name or id inside --campaign)")
	cmd.Flags().StringVar(&outPath, "out", "", "destination CSV file (required; overwritten)")
	cmd.Flags().BoolVar(&onlyInter, "only-interested", false, `export only leads in state INTERESTED_1`)
	cmd.Flags().StringVar(&since, "since", "", "export call_logs instead of leads: attempts started on or after this date (YYYY-MM-DD or RFC3339)")
	cmd.Flags().StringVar(&until, "until", "", "with --since: attempts started before this date (a bare day means its next midnight, exclusive)")
	return cmd
}

// exportCallOptions carries the call-log mode flags from the cobra command to
// the helpers below, so they can be exercised without cobra.
type exportCallOptions struct {
	campaignRef string
	listRef     string
	outPath     string
	since       string
	until       string
	onlyInter   bool
}

// runExportCallLogs dumps the call_logs of the requested window, optionally
// narrowed to one campaign.
func (a *app) runExportCallLogs(cmd *cobra.Command, st *store.Store, ctx context.Context, o exportCallOptions) error {
	if o.onlyInter {
		return fmt.Errorf("--only-interested filters leads, not call rows: drop it when exporting by date")
	}
	if o.outPath == "" {
		return fmt.Errorf("--out is required")
	}
	since, until, err := exportCallWindow(o.since, o.until)
	if err != nil {
		return err
	}

	f := store.CallLogFilter{Since: since, Until: until}
	if o.campaignRef != "" {
		c, err := st.ResolveCampaign(ctx, o.campaignRef)
		if err != nil {
			return err
		}
		f.CampaignID = c.ID
		if strings.TrimSpace(o.listRef) != "" {
			l, err := st.ResolveList(ctx, c.ID, o.listRef)
			if err != nil {
				return err
			}
			f.ListID = l.ID
		}
	} else if strings.TrimSpace(o.listRef) != "" {
		return fmt.Errorf("--list needs --campaign: list names are only unique inside a campaign")
	}
	rows, err := st.ExportCallLogs(ctx, f)
	if err != nil {
		return err
	}
	if err := writeCallLogsCSV(o.outPath, rows); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%d rows written to %s\n", len(rows), o.outPath)
	return nil
}

// exportCallWindow validates and normalises the --since/--until pair into
// storage-layout bounds. A bare day means its whole UTC day: since becomes the
// day's midnight, until the next one, exclusive. A full RFC3339 timestamp is
// canonicalised to UTC and used exactly as given. The returned strings compare
// correctly as plain text because the layout is fixed-width UTC.
func exportCallWindow(since, until string) (string, string, error) {
	s, err := parseExportBound("since", since)
	if err != nil {
		return "", "", err
	}
	u, err := parseExportBound("until", until)
	if err != nil {
		return "", "", err
	}
	if len(s) == 10 {
		s += "T00:00:00Z"
	}
	if len(u) == 10 {
		day, err := time.Parse(exportDayLayout, u)
		if err != nil {
			return "", "", fmt.Errorf("--until: %q is not a date (YYYY-MM-DD) nor an RFC3339 timestamp", until)
		}
		u = day.AddDate(0, 0, 1).Format(exportDayLayout) + "T00:00:00Z"
	}
	if s != "" && u != "" && s >= u {
		return "", "", fmt.Errorf("--since %s is not before --until %s", since, until)
	}
	return s, u, nil
}

// parseExportBound validates one date flag: a bare YYYY-MM-DD is kept as typed
// (exportCallWindow completes it), a full timestamp becomes UTC storage layout.
func parseExportBound(name, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if len(raw) == 10 {
		if _, err := time.Parse(exportDayLayout, raw); err != nil {
			return "", fmt.Errorf("--%s: %q is not a date (YYYY-MM-DD) nor an RFC3339 timestamp", name, raw)
		}
		return raw, nil
	}
	t, err := time.Parse(exportTimeLayout, raw)
	if err != nil {
		return "", fmt.Errorf("--%s: %q is not a date (YYYY-MM-DD) nor an RFC3339 timestamp", name, raw)
	}
	return t.UTC().Format(exportTimeLayout), nil
}

// writeCallLogsCSV dumps one row per dial attempt: every call_logs column
// plus campaign, phone, name and the duration in whole seconds, which is the
// signal an external analysis uses to tell a short voicemail from a human.
func writeCallLogsCSV(path string, rows []store.CallLogRow) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	w := csv.NewWriter(f)
	header := []string{
		"id", "campaign", "campaign_id", "list", "list_id", "lead_id", "phone", "name",
		"action_id", "uniqueid", "outcome", "hangup_cause",
		"started_at", "finished_at", "duration_s",
	}
	if err := w.Write(header); err != nil {
		return err
	}
	for _, r := range rows {
		duration := ""
		if !r.StartedAt.IsZero() && !r.FinishedAt.IsZero() {
			duration = strconv.FormatInt(int64(r.FinishedAt.Sub(r.StartedAt).Round(time.Second).Seconds()), 10)
		}
		if err := w.Write([]string{
			strconv.FormatInt(r.ID, 10),
			r.CampaignName,
			strconv.FormatInt(r.CampaignID, 10),
			r.ListName,
			strconv.FormatInt(r.ListID, 10),
			strconv.FormatInt(r.LeadID, 10),
			r.Phone,
			r.LeadName,
			r.ActionID,
			r.Uniqueid,
			r.Outcome,
			r.HangupCause,
			r.StartedAt.Format(exportTimeLayout),
			r.FinishedAt.Format(exportTimeLayout),
			duration,
		}); err != nil {
			return err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return err
	}
	return f.Close()
}
