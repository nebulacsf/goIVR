package cli

import (
	"context"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"goivr/internal/store"
)

// This file holds the `lists` command tree: the daily workflow of a campaign.
// A campaign is permanent configuration; a list is one upload of leads. The
// operator publishes today's list with `import --list <name> --create-list`
// and retires yesterday's with `lists pause --campaign X --all-but-last`.

func newListsCmd(a *app) *cobra.Command {
	var campaignRef string
	cmd := &cobra.Command{
		Use:   "lists",
		Short: "Show the lists of a campaign with their status and lead counters",
		Long: `Prints one row per list of a campaign: its status, where it came from and the
lead counters of ` + "`status`" + `.

Only ACTIVE lists are dialed. A PAUSED list keeps its leads and can be resumed;
an ARCHIVED list is kept for the record. Pausing a list while a run is in flight
stops it taking new leads on the next claim; the calls already up drain normally.

With --campaign omitted every list of every campaign is printed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			var campaignID int64
			if strings.TrimSpace(campaignRef) != "" {
				c, err := st.ResolveCampaign(ctx, campaignRef)
				if err != nil {
					return err
				}
				campaignID = c.ID
			}
			rows, err := st.ListRows(ctx, campaignID)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(rows) == 0 {
				fmt.Fprintln(out, "no lists yet: run `goivr import --campaign <name> --list <list> --create-list --file leads.csv`")
				return nil
			}
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tCAMPAIGN\tLIST\tSTATUS\tLEADS\tPENDING\tINTERESTED\tCALLS\tCREATED\tSOURCE")
			for _, l := range rows {
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%s\t%s\n",
					l.ID, l.CampaignName, l.Name, l.Status, l.Total, l.Pending, l.Interested,
					l.Calls, formatTime(l.CreatedAt), l.Source)
			}
			return w.Flush()
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (default: every campaign)")

	cmd.AddCommand(
		newListsCreateCmd(a),
		newListsStatusCmd(a, "pause", "Stop dialing a list without deleting it", store.ListPaused,
			`Moves the selected lists to PAUSED. Their PENDING leads stay in the database but
no run claims them any more, so a campaign that has only paused lists left ends its
run while `+"`status`"+` still shows PENDING > 0.

A `+"`run`"+` already in flight stops taking leads from the list on its next claim and
drains the calls that are already up: nothing has to be restarted.`),
		newListsStatusCmd(a, "activate", "Resume a paused or archived list", store.ListActive,
			`Moves the selected lists back to ACTIVE, so their PENDING leads are dialed again
by the next run. This is how yesterday's list is resumed instead of re-importing it.`),
		newListsStatusCmd(a, "archive", "Retire a list for the record", store.ListArchived,
			`Moves the selected lists to ARCHIVED: kept with their leads and counters, never
dialed again. It is the normal end of a finished list, and the alternative to
`+"`lists delete`"+` when you want to keep the lead rows.`),
		newListsDeleteCmd(a),
	)
	return cmd
}

func newListsCreateCmd(a *app) *cobra.Command {
	var campaignRef, listName, source string
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create an empty ACTIVE list in a campaign",
		Long: `Creates an ACTIVE list inside a campaign. Importing into it is a separate step:
` + "`goivr import --campaign X --list NAME --create-list --file leads.csv`" + ` creates it
on the fly, so this command is only for preparing a list before its CSV exists.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if campaignRef == "" {
				return fmt.Errorf("--campaign is required")
			}
			if strings.TrimSpace(listName) == "" {
				return fmt.Errorf("--list is required")
			}
			ctx := commandContext(cmd)
			c, err := st.ResolveCampaign(ctx, campaignRef)
			if err != nil {
				return err
			}
			l, err := st.CreateList(ctx, c.ID, listName, source)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "list %s (id %d) created in campaign %s (id %d), status %s\n",
				l.Name, l.ID, c.Name, c.ID, l.Status)
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().StringVar(&listName, "list", "", "name of the new list (required)")
	cmd.Flags().StringVar(&source, "source", "", "free text describing where the leads come from")
	return cmd
}

// listTargetFlags are the three ways a status command picks its lists.
type listTargetFlags struct {
	listRef    string
	all        bool
	allButLast bool
}

// resolve picks the lists a status command operates on. The selection is always
// inside one campaign, because a list name is only unique there.
//
// Only the headers are read (ListHeaders, no counters): flipping a list status
// is a single-row UPDATE, and paying the dashboard aggregate to find out which
// rows to flip is what made `lists pause` take seconds on a large table.
func (t listTargetFlags) resolve(ctx context.Context, st *store.Store, campaignID int64) ([]store.List, error) {
	all, err := st.ListHeaders(ctx, campaignID)
	if err != nil {
		return nil, err
	}
	switch {
	case t.all:
		return all, nil
	case t.allButLast:
		if len(all) <= 1 {
			return nil, fmt.Errorf("--all-but-last needs at least two lists in the campaign")
		}
		return all[:len(all)-1], nil
	case strings.TrimSpace(t.listRef) != "":
		l, err := st.ResolveList(ctx, campaignID, t.listRef)
		if err != nil {
			return nil, err
		}
		return []store.List{*l}, nil
	default:
		return nil, fmt.Errorf("pick the lists with --list <name>, --all or --all-but-last")
	}
}

func newListsStatusCmd(a *app, name, short string, status store.ListStatus, long string) *cobra.Command {
	var (
		campaignRef string
		targets     listTargetFlags
		dryRun      bool
	)
	cmd := &cobra.Command{
		Use:   name,
		Short: short,
		Long:  long + "\n\n--dry-run prints what would change and writes nothing.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if campaignRef == "" {
				return fmt.Errorf("--campaign is required")
			}
			ctx := commandContext(cmd)
			c, err := st.ResolveCampaign(ctx, campaignRef)
			if err != nil {
				return err
			}
			lists, err := targets.resolve(ctx, st, c.ID)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			// Decide first, write once: the status flip is one transaction, so the
			// output is printed from the state already read and the whole batch
			// either applies or fails together.
			todo := make([]store.List, 0, len(lists))
			for _, l := range lists {
				if l.Status == status {
					fmt.Fprintf(out, "list %s (id %d) is already %s\n", l.Name, l.ID, status)
					continue
				}
				if dryRun {
					fmt.Fprintf(out, "dry run: list %s (id %d) %s -> %s (nothing written)\n",
						l.Name, l.ID, l.Status, status)
					continue
				}
				todo = append(todo, l)
			}
			changed := 0
			if len(todo) > 0 {
				ids := make([]int64, 0, len(todo))
				for _, l := range todo {
					ids = append(ids, l.ID)
				}
				if _, err := st.SetListsStatus(ctx, ids, status); err != nil {
					return err
				}
				for _, l := range todo {
					fmt.Fprintf(out, "list %s (id %d) %s -> %s\n", l.Name, l.ID, l.Status, status)
				}
				changed = len(todo)
			}
			if !dryRun && changed > 0 && status != store.ListActive {
				fmt.Fprintf(out, "\n%d list(s) are no longer dialed; the next `goivr run --campaign %s` claims nothing from them\n",
					changed, c.Name)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().StringVar(&targets.listRef, "list", "", "list name or id inside --campaign")
	cmd.Flags().BoolVar(&targets.all, "all", false, "every list of the campaign")
	cmd.Flags().BoolVar(&targets.allButLast, "all-but-last", false, "every list but the most recent one (daily retirement)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the changes without writing")
	return cmd
}

func newListsDeleteCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		listRef     string
		force       bool
		dryRun      bool
	)
	cmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete a list and its leads, keeping call_logs and pending webhooks",
		Long: `Deletes a list and, by cascade, its leads. call_logs and webhook_queue carry the
phone, the name and the list id inside the row and hold no foreign key to leads, so
the call history and the webhooks still pending for interested leads survive the
delete untouched and keep being delivered.

A list with INTERESTED_1 leads is refused unless --force is given: those rows are
what ` + "`export --only-interested`" + ` prints. ` + "`lists archive`" + ` is usually the better
answer for a list that has already worked.

--dry-run prints how many leads, calls and pending webhooks are involved and writes
nothing.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if campaignRef == "" {
				return fmt.Errorf("--campaign is required")
			}
			if strings.TrimSpace(listRef) == "" {
				return fmt.Errorf("--list is required: delete is never implicit")
			}
			ctx := commandContext(cmd)
			c, err := st.ResolveCampaign(ctx, campaignRef)
			if err != nil {
				return err
			}
			l, err := st.ResolveList(ctx, c.ID, listRef)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()

			if dryRun {
				imp, err := st.ListDeleteImpact(ctx, l.ID)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "dry run: campaign=%s (id %d) list=%s (id %d), status %s\n",
					c.Name, c.ID, l.Name, l.ID, l.Status)
				fmt.Fprintf(out, "leads removed:      %d (pending %d, interested %d)\n",
					imp.Leads, imp.Pending, imp.Interested)
				fmt.Fprintf(out, "call_logs kept:     %d\n", imp.Calls)
				fmt.Fprintf(out, "webhooks kept:      %d pending\n", imp.WebhooksPending)
				if imp.Interested > 0 && !force {
					fmt.Fprintf(out, "\nrefused without --force: the list has %d INTERESTED_1 lead(s)\n", imp.Interested)
				}
				fmt.Fprintln(out, "\nnothing written (--dry-run)")
				return nil
			}

			// The cascade of a large list takes minutes, and this line is what
			// the operator (and the captured output of the TUI) reads while it
			// runs: the list is marked DELETING first, so saying it here matches
			// what the database already shows to every other reader.
			fmt.Fprintf(out, "marking list %s (id %d) as DELETING, then removing its leads…\n", l.Name, l.ID)
			imp, err := st.DeleteList(ctx, l.ID, force)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "list %s (id %d) deleted from campaign %s (id %d)\n", l.Name, l.ID, c.Name, c.ID)
			fmt.Fprintf(out, "leads removed:  %d\n", imp.Leads)
			fmt.Fprintf(out, "call_logs kept: %d\n", imp.Calls)
			fmt.Fprintf(out, "webhooks kept:  %d pending\n", imp.WebhooksPending)
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().StringVar(&listRef, "list", "", "list name or id inside --campaign (required)")
	cmd.Flags().BoolVar(&force, "force", false, "delete even when the list has INTERESTED_1 leads")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the impact without writing")
	return cmd
}
