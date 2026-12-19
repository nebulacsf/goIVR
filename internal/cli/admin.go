package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"goivr/internal/store"
)

// This file holds the write-side operator commands: `reset` (mass state change
// per campaign) and `set-state` (one lead). Both only touch leads.state and
// leads.updated_at: call_logs and webhook_queue are the audit trail and are
// never modified or deleted here.

func newResetCmd(a *app) *cobra.Command {
	var (
		campaignRef       string
		listRef           string
		includeInterested bool
		stateFlags        []string
		force             bool
		dryRun            bool
	)
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Send the leads of a campaign back to PENDING so it can run again",
		Long: `Moves the selected leads of a campaign back to PENDING so the next
` + "`goivr run`" + ` dials them again.

INTERESTED_1 is preserved by default: a callee who already pressed 1 must not be
called (and sent a second webhook) by accident. Pass --include-interested to
reset those leads too.

Only leads.state and leads.updated_at change. attempts, last_uniqueid and
interested_at are history and stay as they are, and call_logs / webhook_queue
are never deleted: the audit trail of the previous run survives the reset. A
lead that presses 1 again after a reset therefore produces a NEW webhook row.

The command refuses to run while the campaign has leads in
DIALING/RINGING/IN_CALL, because an active dialer holds them in memory and
flipping them to PENDING would dial them twice; stop the run first, or pass
--force if you know the states are stale. --dry-run prints the same breakdown
without writing anything.`,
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
			opts := store.ResetOptions{
				CampaignID:        c.ID,
				States:            states,
				IncludeInterested: includeInterested,
				Force:             force,
				DryRun:            dryRun,
			}
			if strings.TrimSpace(listRef) != "" {
				l, err := st.ResolveList(ctx, c.ID, listRef)
				if err != nil {
					return err
				}
				opts.ListID = l.ID
			}
			res, err := st.ResetLeads(ctx, opts)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			mode := "reset"
			if dryRun {
				mode = "dry run"
			}
			fmt.Fprintf(out, "%s: campaign=%s (id %d)\n\n", mode, c.Name, c.ID)

			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "STATE\tLEADS\tACTION")
			for _, st := range store.AllLeadStates() {
				n, ok := res.ByState[st]
				if !ok {
					continue
				}
				action := "-> PENDING"
				if !res.Applied && dryRun {
					action = "would go to PENDING"
				}
				fmt.Fprintf(w, "%s\t%d\t%s\n", st, n, action)
			}
			if err := w.Flush(); err != nil {
				return err
			}

			fmt.Fprintf(out, "\nleads moved: %d\n", res.Total)
			fmt.Fprintf(out, "leads kept:  %d\n", res.Kept)
			fmt.Fprintf(out, "preserved:   call_logs=%d webhooks_pending=%d webhooks_dead=%d\n",
				res.CallLogs, res.WebhooksPending, res.WebhooksDead)
			if dryRun {
				fmt.Fprintln(out, "\nnothing written (--dry-run)")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required)")
	cmd.Flags().StringVar(&listRef, "list", "", "only reset the leads of this list (name or id inside --campaign)")
	cmd.Flags().BoolVar(&includeInterested, "include-interested", false, "also send INTERESTED_1 leads back to PENDING")
	cmd.Flags().StringSliceVar(&stateFlags, "state", nil, "only reset these states, repeatable or comma separated")
	cmd.Flags().BoolVar(&force, "force", false, "reset even if leads are DIALING/RINGING/IN_CALL")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the breakdown without writing")
	return cmd
}

func newSetStateCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		listRef     string
		phoneFlag   string
		leadIDFlag  string
		stateFlag   string
		dryRun      bool
	)
	cmd := &cobra.Command{
		Use:   "set-state",
		Short: "Force the state of a single lead",
		Long: `Overwrites the state of one lead, identified by --lead-id or by an exact
--phone inside --campaign. It is the way to give one number another chance
without touching the rest of the list: put a BUSY or a FAILED lead back in
PENDING and the next run dials it again.

DIALING/RINGING/IN_CALL cannot be set by hand: they belong to the AMI
correlator, which is the only writer that knows whether a channel is still up.

--phone must match a single lead exactly (the number as stored, or an
equivalent spelling that normalises to it); a partial match is an error because
it would be an ambiguous write. Only leads.state and leads.updated_at change.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if stateFlag == "" {
				return fmt.Errorf("--state is required")
			}
			newState := store.LeadState(strings.ToUpper(strings.TrimSpace(stateFlag)))
			if !newState.Valid() {
				return fmt.Errorf("unknown lead state %q (valid: %s)", stateFlag, leadStateList())
			}
			ctx := commandContext(cmd)

			lead, err := resolveOneLead(ctx, st, campaignRef, listRef, phoneFlag, leadIDFlag)
			if err != nil {
				return err
			}
			previous := lead.State

			out := cmd.OutOrStdout()
			if previous == newState {
				fmt.Fprintf(out, "lead %d (%s) is already %s: nothing to do\n", lead.ID, lead.Phone, newState)
				return nil
			}
			if dryRun {
				fmt.Fprintf(out, "dry run: lead %d (%s) %s -> %s (nothing written)\n",
					lead.ID, lead.Phone, previous, newState)
				return nil
			}
			if err := st.SetLeadState(ctx, lead.ID, newState); err != nil {
				return err
			}
			fmt.Fprintf(out, "lead %d (%s) %s -> %s\n", lead.ID, lead.Phone, previous, newState)
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "campaign id or name (required with --phone)")
	cmd.Flags().StringVar(&listRef, "list", "", "narrow the phone match to this list (name or id inside --campaign)")
	cmd.Flags().StringVar(&phoneFlag, "phone", "", "exact phone number of the lead")
	cmd.Flags().StringVar(&leadIDFlag, "lead-id", "", "numeric lead id (alternative to --phone)")
	cmd.Flags().StringVar(&stateFlag, "state", "", "new state (required)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the change without writing")
	return cmd
}

// resolveOneLead finds the single lead a write command targets. Either the id
// or the campaign+phone pair must identify exactly one row. With list-scoped
// dedup the same number may legitimately exist in several lists of a campaign,
// so an ambiguous match names those lists instead of just failing.
func resolveOneLead(ctx context.Context, st *store.Store, campaignRef, listRef, phone, leadID string) (*store.Lead, error) {
	if strings.TrimSpace(leadID) != "" {
		id, err := parseInt64(leadID)
		if err != nil {
			return nil, err
		}
		lead, err := st.LeadByID(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("no lead with id %d", id)
		}
		return lead, err
	}
	if strings.TrimSpace(phone) == "" {
		return nil, fmt.Errorf("--phone or --lead-id is required")
	}
	if campaignRef == "" {
		return nil, fmt.Errorf("--campaign is required with --phone")
	}
	c, err := st.ResolveCampaign(ctx, campaignRef)
	if err != nil {
		return nil, err
	}
	leads, err := st.LeadsByPhone(ctx, c.ID, normalizeQueryPhone(phone))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(listRef) != "" {
		l, err := st.ResolveList(ctx, c.ID, listRef)
		if err != nil {
			return nil, err
		}
		filtered := leads[:0]
		for _, lead := range leads {
			if lead.ListID == l.ID {
				filtered = append(filtered, lead)
			}
		}
		leads = filtered
	}
	switch len(leads) {
	case 0:
		return nil, fmt.Errorf("no lead with phone %s in campaign %s", phone, c.Name)
	case 1:
		return &leads[0], nil
	default:
		names := make([]string, 0, len(leads))
		for _, l := range leads {
			names = append(names, fmt.Sprintf("%s (id %d, lead %d)", l.ListName, l.ListID, l.ID))
		}
		return nil, fmt.Errorf("phone %s matches %d leads in campaign %s: %s; narrow with --list or use --lead-id",
			phone, len(leads), c.Name, strings.Join(names, ", "))
	}
}
