package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"goivr/internal/store"
)

// This file holds the read-only operator commands: `campaigns`, `leads`,
// `calls` and `lookup`. All of them print a tab-aligned table on stdout and use
// no AMI connection, so they are safe while a dialer is writing to the same
// database (WAL mode).

// runHeartbeatTTL is how long a run_state row is still believed to belong to a
// live process. The dialer refreshes it every 5 s, so three missed beats mean
// the process was killed.
const runHeartbeatTTL = 15 * time.Second

// liveRunStates returns the heartbeats of one campaign, freshest first, and
// reports how many of them are fresh. Stale rows belong to killed processes and
// are never shown as a live run.
func liveRunStates(ctx context.Context, st *store.Store, campaignID int64, now time.Time) (all []store.RunState, fresh int, err error) {
	rows, err := st.ListRunStates(ctx, campaignID)
	if err != nil {
		return nil, 0, err
	}
	for _, r := range rows {
		if now.Sub(r.HeartbeatAt) <= runHeartbeatTTL {
			fresh++
		}
	}
	return rows, fresh, nil
}

// warnDuplicateRuns logs a warning when another fresh heartbeat exists for the
// campaign: two dialers mean up to 2 x --max-channels real channels, because
// the semaphore lives inside each process. Stale rows are pruned here, at
// startup, which is also how the previous crash's ghost disappears.
func warnDuplicateRuns(ctx context.Context, st *store.Store, _ *slog.Logger, campaignID int64) error {
	now := time.Now().UTC()
	rows, err := st.ListRunStates(ctx, campaignID)
	if err != nil {
		return err
	}
	self := os.Getpid()
	for _, r := range rows {
		if r.PID == self {
			continue
		}
		if now.Sub(r.HeartbeatAt) <= runHeartbeatTTL {
			// Straight to stderr: the default level is error, and a duplicated
			// run doubles the real channel count, so this must stay visible.
			fmt.Fprintf(os.Stderr,
				"warning: another goivr run is already dialing this campaign: each process has its own --max-channels semaphore other_pid=%d heartbeat_at=%s their_channels=%d\n",
				r.PID, r.HeartbeatAt.Format("2006-01-02 15:04:05Z"), r.SlotsUsed)
		}
	}
	if _, err := st.PruneRunStates(ctx, campaignID, now.Add(-runHeartbeatTTL)); err != nil {
		return err
	}
	return nil
}

// otherLiveRun returns the freshest heartbeat of a run process that is not this
// one, or nil when this campaign has no other live dialer. It is the check that
// lets `run` refuse to start a second process on a campaign that is already
// being dialed: the semaphore is per process, so two runs dial the same leads
// twice and double the real channel count.
func otherLiveRun(ctx context.Context, st *store.Store, campaignID int64) (*store.RunState, error) {
	now := time.Now().UTC()
	rows, err := st.ListRunStates(ctx, campaignID)
	if err != nil {
		return nil, err
	}
	self := os.Getpid()
	for i := range rows {
		r := rows[i]
		if r.PID == self {
			continue
		}
		if now.Sub(r.HeartbeatAt) <= runHeartbeatTTL {
			return &r, nil
		}
	}
	return nil, nil
}

// formatAge renders how long ago a heartbeat was written, at the resolution that
// matters for a 15 s liveness check.
func formatAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if d < time.Second {
		return "0s"
	}
	return d.Round(time.Second).String()
}

// commandContext returns cmd.Context() or, when cobra was driven without one,
// the root background context.
func commandContext(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return rootContext()
}

// parseStates turns the repeated/comma-separated --state values into store
// states, rejecting anything the schema does not know.
func parseStates(raw []string) ([]store.LeadState, error) {
	var out []store.LeadState
	for _, chunk := range raw {
		for _, part := range strings.Split(chunk, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			st := store.LeadState(strings.ToUpper(part))
			if !st.Valid() {
				return nil, fmt.Errorf("unknown lead state %q (valid: %s)", part, leadStateList())
			}
			out = append(out, st)
		}
	}
	return out, nil
}

// leadStateList renders the valid states for error messages.
func leadStateList() string {
	return joinStates(store.AllLeadStates())
}

func joinStates(states []store.LeadState) string {
	names := make([]string, len(states))
	for i, st := range states {
		names[i] = string(st)
	}
	return strings.Join(names, ", ")
}

// normalizeQueryPhone applies the same normalisation as the importer, so
// `600 111 222` finds `+34600111222` instead of returning nothing.
func normalizeQueryPhone(raw string) string {
	if p, ok := normalizePhone(raw); ok {
		return p
	}
	return strings.TrimSpace(raw)
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02 15:04:05")
}

func newCampaignsCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "campaigns",
		Short: "List every campaign with its lead, call and webhook counters",
		Long: `Prints one row per campaign with the lead counters of ` + "`status`" + ` plus the
number of dial attempts recorded in call_logs and the webhook queue depth.

It is the multi-campaign view: use it to pick the campaign you then pass to
--campaign in the other commands.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			rows, err := st.ListCampaigns(commandContext(cmd))
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(rows) == 0 {
				fmt.Fprintln(out, "no campaigns yet: run `goivr import --campaign <name> --create --file leads.csv`")
				return nil
			}
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tNAME\tSTATUS\tCREATED\tCONFIGURED\tLEADS\tPENDING\tIN_PROGRESS\tINTERESTED\tANSWERED\tNO_ANSWER\tBUSY\tFAILED\tCALLS\tHOOKS\tLAST_RUN")
			for _, c := range rows {
				configured := "no"
				if c.Configured {
					configured = "yes"
				}
				lastRun := "-"
				if c.LastRunAt != nil {
					lastRun = formatTime(*c.LastRunAt)
					if c.LastRunStatus != "" {
						lastRun += " " + c.LastRunStatus
					}
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\n",
					c.ID, c.Name, c.Status, formatTime(c.CreatedAt), configured, c.Total, c.Pending, c.InProgress,
					c.Interested, c.AnsweredNoDtm, c.NoAnswer, c.Busy, c.Failed, c.Calls,
					c.HooksPending+c.HooksDead, lastRun)
			}
			return w.Flush()
		},
	}
	cmd.AddCommand(
		newCampaignsCreateCmd(a),
		newCampaignsDeleteCmd(a),
		newCampaignsRenameCmd(a),
		newCampaignsCloneCmd(a),
		newCampaignsStatusCmd(a, "archive", "Keep the campaign for the record and stop dialing it", store.CampaignStatusArchived),
		newCampaignsStatusCmd(a, "activate", "Bring an archived campaign back into service", store.CampaignStatusActive),
	)
	return cmd
}

// newCampaignsRenameCmd changes the name of a campaign. It only rewrites the
// campaigns row: lists, leads, call_logs and webhook_queue hang off the id or
// carry their own campaign_name snapshot, so the audit trail keeps the name the
// campaign had when the call happened.
func newCampaignsRenameCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		to          string
	)
	cmd := &cobra.Command{
		Use:   "rename",
		Short: "Rename a campaign, keeping its lists, leads and history",
		Long: `Renames a campaign. Only the campaigns row changes: lists and leads are attached
by id, so they follow the new name.

The audit trail is not rewritten: call_logs and webhook_queue keep the
campaign_name snapshot they were written with, and the reports show the current
name of the campaign a row still belongs to. A row whose campaign was deleted
keeps showing the old snapshot, which is why the column is never emptied.

It fails when the target name already exists, instead of merging two campaigns.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if strings.TrimSpace(campaignRef) == "" {
				return fmt.Errorf("--campaign is required")
			}
			if strings.TrimSpace(to) == "" {
				return fmt.Errorf("--to is required (the new campaign name)")
			}
			ctx := commandContext(cmd)
			c, err := st.ResolveCampaign(ctx, campaignRef)
			if err != nil {
				return err
			}
			if c.Name == strings.TrimSpace(to) {
				fmt.Fprintf(cmd.OutOrStdout(), "campaign %s already has that name: nothing to do\n", c.Name)
				return nil
			}
			if err := st.RenameCampaign(ctx, c.ID, to); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "campaign %s (id %d) renamed to %s\n", c.Name, c.ID, strings.TrimSpace(to))
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name to rename (required)")
	cmd.Flags().StringVar(&to, "to", "", "new campaign name (required)")
	return cmd
}

// newCampaignsCloneCmd copies the configuration of a campaign into a new one.
// It never copies lists or leads: the clone is an empty campaign with the same
// trunk, CPS, webhook and AMI wiring, which is the starting point for a second
// campaign that dials with the same settings.
func newCampaignsCloneCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		to          string
		dryRun      bool
	)
	cmd := &cobra.Command{
		Use:   "clone",
		Short: "Create a new campaign with the configuration of another one",
		Long: `Copies the configuration row of a campaign (trunk, context, exten, CPS, channel
cap, number prefix, caller id, timeouts, webhook and AMI endpoint) into a new
campaign. Safety limits and the retry policy travel with it.

No lists, no leads and no history are copied: the clone starts empty and has to
be imported into. The AMI secret is copied as well, so the clone can dial
immediately; keep the database file 0600 as always.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if strings.TrimSpace(campaignRef) == "" {
				return fmt.Errorf("--campaign is required")
			}
			newName := strings.TrimSpace(to)
			if newName == "" {
				return fmt.Errorf("--to is required (the name of the new campaign)")
			}
			ctx := commandContext(cmd)
			src, err := st.ResolveCampaign(ctx, campaignRef)
			if err != nil {
				return err
			}
			if _, err := st.CampaignByName(ctx, newName); err == nil {
				return fmt.Errorf("campaign %q already exists", newName)
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			out := cmd.OutOrStdout()
			if dryRun {
				fmt.Fprintf(out, "dry run: campaign %s -> %s (lists and leads are never copied)\n", src.Name, newName)
				printCampaignConfig(out, src, "would be copied")
				fmt.Fprintln(out, "\nnothing written (--dry-run)")
				return nil
			}
			clone := *src
			clone.ID = 0
			clone.Name = newName
			clone.CreatedAt = time.Time{}
			clone.ConfiguredAt = nil
			clone.Status = store.CampaignStatusActive
			saved, err := st.UpsertCampaignConfig(ctx, &clone)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "campaign %s (id %d) cloned from %s (id %d)\n", saved.Name, saved.ID, src.Name, src.ID)
			fmt.Fprintf(out, "import leads with: goivr import --campaign %s --list <name> --create-list --file leads.csv\n", saved.Name)
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign to copy the configuration from (id or name, required)")
	cmd.Flags().StringVar(&to, "to", "", "name of the new campaign (required)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the configuration that would be copied and exit")
	return cmd
}

// newCampaignsStatusCmd is the shared implementation of `campaigns archive` and
// `campaigns activate`: both only move campaigns.status, and archiving is the
// one the operator has to be careful with, so it refuses while a run is live.
func newCampaignsStatusCmd(a *app, name, short string, status store.CampaignStatus) *cobra.Command {
	var (
		campaignRef string
		dryRun      bool
	)
	cmd := &cobra.Command{
		Use:   name,
		Short: short,
		Long: fmt.Sprintf(`Moves a campaign to %s.

Archiving keeps every list, lead, call_logs and webhook_queue row: it only
refuses to dial (goivr run) and to accept new imports. Every read command keeps
working, so the history of an archived campaign stays inspectable. Activating
brings it back into service.

A campaign with a live goivr run refuses to be archived: stop it first with
'goivr stop --campaign <name>'. --dry-run reports the change without writing.`, status),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if strings.TrimSpace(campaignRef) == "" {
				return fmt.Errorf("--campaign is required")
			}
			ctx := commandContext(cmd)
			c, err := st.ResolveCampaign(ctx, campaignRef)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if c.Status == status {
				fmt.Fprintf(out, "campaign %s is already %s: nothing to do\n", c.Name, status)
				return nil
			}
			if status == store.CampaignStatusArchived {
				if _, fresh, err := liveRunStates(ctx, st, c.ID, time.Now().UTC()); err != nil {
					return err
				} else if fresh > 0 {
					return fmt.Errorf("campaign %q has %d live `goivr run` heartbeat(s): stop it first with `goivr stop --campaign %s`",
						c.Name, fresh, c.Name)
				}
			}
			if dryRun {
				fmt.Fprintf(out, "dry run: campaign %s (id %d) %s -> %s (nothing written)\n", c.Name, c.ID, c.Status, status)
				return nil
			}
			if err := st.SetCampaignStatus(ctx, c.ID, status); err != nil {
				return err
			}
			fmt.Fprintf(out, "campaign %s (id %d) %s -> %s\n", c.Name, c.ID, c.Status, status)
			if status == store.CampaignStatusArchived {
				fmt.Fprintln(out, "lists, leads, call_logs and webhook_queue are kept; `run` and `import` refuse it until it is activated again")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the change without writing")
	return cmd
}

// newCampaignsCreateCmd creates the campaign row without configuring it. It is
// the "empty campaign" step: `setup` still has to fill trunk, CPS, webhook and
// AMI, because a campaign that cannot dial is a better default than one that
// dials with whatever happened to be in the environment.
func newCampaignsCreateCmd(a *app) *cobra.Command {
	var campaignRef string
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create an empty campaign",
		Long: `Creates the campaign row with its schema defaults and nothing else. It is the
step before ` + "`goivr setup`" + `: configuring the trunk, the CPS, the webhook and the AMI
credentials is a separate command, so a campaign can exist and appear in
` + "`goivr campaigns`" + ` before it is ready to dial.

It fails when a campaign with that name already exists: re-running it would
silently reset nothing, which is worse than an error that points at ` + "`setup`" + `.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			name := strings.TrimSpace(campaignRef)
			if name == "" {
				return fmt.Errorf("--campaign is required")
			}
			ctx := commandContext(cmd)
			if _, err := st.CampaignByName(ctx, name); err == nil {
				return fmt.Errorf("campaign %q already exists: use `goivr setup --campaign %s` to configure it", name, name)
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			c, err := st.EnsureCampaign(ctx, name)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(),
				"campaign %s (id %d) created; configure it with `goivr setup --campaign %s`\n",
				c.Name, c.ID, c.Name)
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "name of the new campaign (required)")
	return cmd
}

// newCampaignsDeleteCmd deletes a campaign and its workload (lists and leads),
// keeping the call history. Two guards stand in front of it: a fresh run_state
// heartbeat refuses the delete outright, and INTERESTED_1 leads need --force.
func newCampaignsDeleteCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		force       bool
		dryRun      bool
	)
	cmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete a campaign and its lists and leads, keeping call_logs and pending webhooks",
		Long: `Deletes a campaign with its lists and leads. Since schema v6 call_logs and
webhook_queue hold no foreign key to campaigns and carry campaign_name as a
snapshot, so the call history and the webhooks still pending for interested
leads survive the delete untouched and keep being delivered.

A campaign with a live ` + "`goivr run`" + ` (a fresh run_state heartbeat) is refused: stop it
first with ` + "`goivr stop --campaign <name>`" + `. A campaign with INTERESTED_1 leads is
refused unless --force is given, because those rows are what
` + "`export --only-interested`" + ` prints.

--dry-run prints how many lists, leads, calls and pending webhooks are involved
and writes nothing.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if strings.TrimSpace(campaignRef) == "" {
				return fmt.Errorf("--campaign is required: delete is never implicit")
			}
			ctx := commandContext(cmd)
			c, err := st.ResolveCampaign(ctx, campaignRef)
			if err != nil {
				return err
			}
			_, fresh, err := liveRunStates(ctx, st, c.ID, time.Now().UTC())
			if err != nil {
				return err
			}
			if fresh > 0 {
				return fmt.Errorf(
					"campaign %q has %d live `goivr run` heartbeat(s): stop it first with `goivr stop --campaign %s`",
					c.Name, fresh, c.Name)
			}
			out := cmd.OutOrStdout()

			if dryRun {
				imp, err := st.CampaignDeleteImpact(ctx, c.ID)
				if err != nil {
					return err
				}
				fmt.Fprintf(out, "dry run: campaign=%s (id %d)\n", c.Name, c.ID)
				fmt.Fprintf(out, "lists removed:      %d\n", imp.Lists)
				fmt.Fprintf(out, "leads removed:      %d (pending %d, interested %d)\n",
					imp.Leads, imp.Pending, imp.Interested)
				fmt.Fprintf(out, "call_logs kept:     %d\n", imp.Calls)
				fmt.Fprintf(out, "webhooks kept:      %d pending\n", imp.WebhooksPending)
				if imp.Interested > 0 && !force {
					fmt.Fprintf(out, "\nrefused without --force: the campaign has %d INTERESTED_1 lead(s)\n", imp.Interested)
				}
				fmt.Fprintln(out, "\nnothing written (--dry-run)")
				return nil
			}

			imp, err := st.DeleteCampaign(ctx, c.ID, force)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "campaign %s (id %d) deleted\n", c.Name, c.ID)
			fmt.Fprintf(out, "lists removed:  %d\n", imp.Lists)
			fmt.Fprintf(out, "leads removed:  %d\n", imp.Leads)
			fmt.Fprintf(out, "call_logs kept: %d\n", imp.Calls)
			fmt.Fprintf(out, "webhooks kept:  %d pending\n", imp.WebhooksPending)
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().BoolVar(&force, "force", false, "delete even when the campaign has INTERESTED_1 leads")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the impact without writing")
	return cmd
}

func newLeadsCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		listRef     string
		stateFlags  []string
		phoneFlag   string
		limit       int
	)
	cmd := &cobra.Command{
		Use:   "leads",
		Short: "List the leads of a campaign, optionally filtered by state or phone",
		Long: `Prints the leads of one campaign with their state, attempt counter and last
channel uniqueid.

--phone is a partial match on the stored number: ` + "`--phone 600111`" + ` finds
` + "`+34600111222`" + `. Use ` + "`goivr lookup`" + ` when you want the full history of a
number (lead row, call_logs and webhook_queue).`,
		Args: cobra.NoArgs,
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
			states, err := parseStates(stateFlags)
			if err != nil {
				return err
			}
			f := store.LeadFilter{CampaignID: c.ID, States: states, Limit: limit}
			if strings.TrimSpace(listRef) != "" {
				l, err := st.ResolveList(ctx, c.ID, listRef)
				if err != nil {
					return err
				}
				f.ListID = l.ID
			}
			if strings.TrimSpace(phoneFlag) != "" {
				f.Phone = normalizeQueryPhone(phoneFlag)
			}
			rows, err := st.ListLeads(ctx, f)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(rows) == 0 {
				fmt.Fprintf(out, "no leads match in campaign %s\n", c.Name)
				return nil
			}
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tPHONE\tNAME\tLIST\tSTATE\tATTEMPTS\tINTERESTED_AT\tUPDATED\tUNIQUEID")
			for _, l := range rows {
				interested := ""
				if l.InterestedAt != nil {
					interested = formatTime(*l.InterestedAt)
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n",
					l.ID, l.Phone, l.Name, l.ListName, l.State, l.Attempts, interested,
					formatTime(l.UpdatedAt), l.LastUniqueid)
			}
			if err := w.Flush(); err != nil {
				return err
			}
			fmt.Fprintf(out, "\n%d lead(s)\n", len(rows))
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().StringVar(&listRef, "list", "", "only leads of this list (name or id inside --campaign)")
	cmd.Flags().StringSliceVar(&stateFlags, "state", nil, "filter by state, repeatable or comma separated")
	cmd.Flags().StringVar(&phoneFlag, "phone", "", "partial phone match")
	cmd.Flags().IntVar(&limit, "limit", 50, "maximum number of rows")
	return cmd
}

func newCallsCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		listRef     string
		phoneFlags  []string
		outcome     string
		since       string
		limit       int
	)
	cmd := &cobra.Command{
		Use:   "calls",
		Short: "Show the dial attempts recorded in call_logs",
		Long: `Prints call_logs rows, most recent first: one row per dial attempt with its
outcome, hangup cause, uniqueid and duration.

call_logs is the append-only audit trail: a reset never deletes it, so this is
the command that shows what really happened to a number even after its lead was
sent back to PENDING.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			f := store.CallLogFilter{Outcome: outcome, Since: since, Limit: limit}
			if campaignRef != "" {
				c, err := st.ResolveCampaign(ctx, campaignRef)
				if err != nil {
					return err
				}
				f.CampaignID = c.ID
				if strings.TrimSpace(listRef) != "" {
					l, err := st.ResolveList(ctx, c.ID, listRef)
					if err != nil {
						return err
					}
					f.ListID = l.ID
				}
			} else if strings.TrimSpace(listRef) != "" {
				return fmt.Errorf("--list needs --campaign: list names are only unique inside a campaign")
			}
			if len(phoneFlags) == 0 {
				return a.printCalls(cmd, st, f, "")
			}
			for _, phone := range phoneFlags {
				if err := a.printCalls(cmd, st, f, normalizeQueryPhone(phone)); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (default: all campaigns)")
	cmd.Flags().StringVar(&listRef, "list", "", "only calls logged against this list (name or id inside --campaign)")
	cmd.Flags().StringSliceVar(&phoneFlags, "phone", nil, "partial phone match, repeatable")
	cmd.Flags().StringVar(&outcome, "outcome", "", "filter by outcome, e.g. BUSY or ORIGINATE_REJECTED")
	cmd.Flags().StringVar(&since, "since", "", "only calls started on or after this date (YYYY-MM-DD or RFC3339)")
	cmd.Flags().IntVar(&limit, "limit", 100, "maximum number of rows")
	return cmd
}

// printCalls renders one call_logs table. phone is already normalised and may
// be empty, in which case no phone filter is applied.
func (a *app) printCalls(cmd *cobra.Command, st *store.Store, f store.CallLogFilter, phone string) error {
	f.Phone = phone
	rows, err := st.ListCallLogs(commandContext(cmd), f)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if phone != "" {
		fmt.Fprintf(out, "phone: %s\n", phone)
	}
	if len(rows) == 0 {
		fmt.Fprintln(out, "no calls match")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "STARTED\tCAMPAIGN\tLIST\tPHONE\tOUTCOME\tCAUSE\tDURATION\tUNIQUEID")
	for _, r := range rows {
		duration := ""
		if !r.StartedAt.IsZero() && !r.FinishedAt.IsZero() {
			duration = r.FinishedAt.Sub(r.StartedAt).Round(time.Second).String()
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			formatTime(r.StartedAt), r.CampaignName, r.ListName, r.Phone, r.Outcome, r.HangupCause, duration, r.Uniqueid)
	}
	return w.Flush()
}

func newLookupCmd(a *app) *cobra.Command {
	var (
		phoneFlags  []string
		campaignRef string
		listRef     string
		limit       int
	)
	cmd := &cobra.Command{
		Use:   "lookup",
		Short: "Show the full history of one or more phone numbers",
		Long: `Prints, for each number, the lead row (per campaign), every dial attempt in
call_logs and every webhook_queue row generated for it.

This is the command to answer "what happened with this number?" without
touching SQLite by hand. --phone is a partial match after normalisation, so
` + "`--phone 600 111 222`" + ` finds ` + "`+34600111222`" + `.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if len(phoneFlags) == 0 {
				return fmt.Errorf("--phone is required")
			}
			ctx := commandContext(cmd)
			var (
				campaignID int64
				listID     int64
			)
			if campaignRef != "" {
				c, err := st.ResolveCampaign(ctx, campaignRef)
				if err != nil {
					return err
				}
				campaignID = c.ID
				if strings.TrimSpace(listRef) != "" {
					l, err := st.ResolveList(ctx, c.ID, listRef)
					if err != nil {
						return err
					}
					listID = l.ID
				}
			} else if strings.TrimSpace(listRef) != "" {
				return fmt.Errorf("--list needs --campaign: list names are only unique inside a campaign")
			}
			out := cmd.OutOrStdout()
			for i, raw := range phoneFlags {
				phone := normalizeQueryPhone(raw)
				if i > 0 {
					fmt.Fprintln(out)
				}
				if err := printLookup(cmd, st, campaignID, listID, phone, limit); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringSliceVar(&phoneFlags, "phone", nil, "phone number to audit, repeatable (required)")
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "limit the report to one campaign (default: all)")
	cmd.Flags().StringVar(&listRef, "list", "", "limit the report to one list of --campaign")
	cmd.Flags().IntVar(&limit, "limit", 50, "maximum call_logs and webhook rows per section")
	return cmd
}

func printLookup(cmd *cobra.Command, st *store.Store, campaignID, listID int64, phone string, limit int) error {
	out := cmd.OutOrStdout()
	ctx := commandContext(cmd)
	leads, err := st.ListLeads(ctx, store.LeadFilter{CampaignID: campaignID, ListID: listID, Phone: phone, Limit: limit})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "== phone %s ==\n", phone)
	if len(leads) == 0 {
		fmt.Fprintln(out, "no lead matches this number")
	} else {
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "LEAD_ID\tCAMPAIGN\tLIST\tNAME\tSTATE\tATTEMPTS\tINTERESTED_AT\tUNIQUEID")
		for _, l := range leads {
			interested := ""
			if l.InterestedAt != nil {
				interested = formatTime(*l.InterestedAt)
			}
			fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n",
				l.ID, l.CampaignName, l.ListName, l.Name, l.State, l.Attempts, interested, l.LastUniqueid)
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}

	// Phone and outcome come from the snapshot inside call_logs, so this section
	// still answers after the list (and therefore the lead) was deleted.
	calls, err := st.ListCallLogs(ctx, store.CallLogFilter{CampaignID: campaignID, ListID: listID, Phone: phone, Limit: limit})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\ncalls: %d\n", len(calls))
	if len(calls) > 0 {
		w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "STARTED\tCAMPAIGN\tLIST\tOUTCOME\tCAUSE\tDURATION\tUNIQUEID")
		for _, c := range calls {
			duration := ""
			if !c.StartedAt.IsZero() && !c.FinishedAt.IsZero() {
				duration = c.FinishedAt.Sub(c.StartedAt).Round(time.Second).String()
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				formatTime(c.StartedAt), c.CampaignName, c.ListName, c.Outcome, c.HangupCause, duration, c.Uniqueid)
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}

	hooks, err := st.ListWebhookRows(ctx, campaignID, phone, limit)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\nwebhooks: %d\n", len(hooks))
	if len(hooks) == 0 {
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tCAMPAIGN\tLIST\tSTATE\tATTEMPTS\tCREATED\tSENT\tLAST_ERROR")
	for _, h := range hooks {
		sent := ""
		if h.SentAt != nil {
			sent = formatTime(*h.SentAt)
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n",
			h.ID, h.CampaignName, h.ListName, h.State, h.Attempts, formatTime(h.CreatedAt), sent, h.LastError)
	}
	return w.Flush()
}

// parseInt64 parses a numeric flag such as --lead-id.
func parseInt64(raw string) (int64, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid number %q", raw)
	}
	return v, nil
}
