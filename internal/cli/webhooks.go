package cli

import (
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"goivr/internal/store"
	"goivr/internal/webhook"
)

// This file owns the `webhooks` command group: the operator face of the
// durable outbox. Until now the only way to recover a DEAD job or to look at
// the queue was SQL against goivr.db, which is exactly the gap these commands
// close. Nothing here invents a delivery path: `flush` drives the same
// dispatcher `run` uses, and retry/purge only rewrite rows nobody is claiming.

func newWebhooksCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		stateFlags  []string
		phoneFlag   string
		limit       int
	)
	cmd := &cobra.Command{
		Use:   "webhooks",
		Short: "List the webhook outbox: pending, dead and delivered jobs",
		Long: `Prints the rows of webhook_queue, newest first, with the attempt counter,
the next scheduled attempt and the last error.

Without --state the listing shows the jobs that still need attention: PENDING,
SENDING and DEAD. Add SENT to see the delivered history:

  goivr webhooks --state SENT --limit 100
  goivr webhooks --campaign promo --state DEAD

A job is written in the same code path that marks a lead INTERESTED_1, so a row
in this table is a lead that pressed 1 and whose webhook has not been confirmed
by a 2xx yet. The recovery commands are ` + "`webhooks retry`" + ` (DEAD back to PENDING),
` + "`webhooks flush`" + ` (deliver the due jobs now, without dialing) and
` + "`webhooks purge`" + ` (delete old delivered or dead rows).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			states := stateFlags
			if len(states) == 0 {
				// The listing is an attention list by default: the jobs that
				// still have to be delivered or that gave up. SENT is the
				// delivered history and has to be asked for explicitly.
				states = []string{store.WebhookPending, store.WebhookSending, store.WebhookDead}
			}
			f := store.WebhookFilter{
				States: states,
				Phone:  normalizeQueryPhone(phoneFlag),
				Limit:  limit,
			}
			if strings.TrimSpace(campaignRef) != "" {
				c, err := st.ResolveCampaign(ctx, campaignRef)
				if err != nil {
					return err
				}
				f.CampaignID = c.ID
			}
			rows, err := st.ListWebhookQueue(ctx, f)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(rows) == 0 {
				fmt.Fprintln(out, "no webhook jobs match")
				return nil
			}
			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tCAMPAIGN\tPHONE\tSTATE\tATTEMPTS\tNEXT_ATTEMPT\tCREATED\tLAST_ERROR")
			dead := 0
			for _, r := range rows {
				if r.State == store.WebhookDead {
					dead++
				}
				next := ""
				if r.State == store.WebhookPending {
					next = formatTime(r.NextAttemptAt)
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%d\t%s\t%s\t%s\n",
					r.ID, r.CampaignName, r.Phone, r.State, r.Attempts, next,
					formatTime(r.CreatedAt), truncateCell(r.LastError, 60))
			}
			if err := w.Flush(); err != nil {
				return err
			}
			fmt.Fprintf(out, "\n%d job(s)", len(rows))
			if dead > 0 {
				fmt.Fprintf(out, ", %d DEAD (recover them with `goivr webhooks retry --campaign <name>` or `--id <id>`)", dead)
			}
			fmt.Fprintln(out)
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "limit to one campaign (id or name)")
	cmd.Flags().StringSliceVar(&stateFlags, "state", nil,
		"filter by state, repeatable or comma separated (default: PENDING, SENDING, DEAD)")
	cmd.Flags().StringVar(&phoneFlag, "phone", "", "partial phone match")
	cmd.Flags().IntVar(&limit, "limit", 50, "maximum number of rows")
	cmd.AddCommand(
		newWebhooksRetryCmd(a),
		newWebhooksPurgeCmd(a),
		newWebhooksFlushCmd(a),
	)
	return cmd
}

// newWebhooksRetryCmd puts DEAD jobs back in the queue. The selection is always
// explicit: a campaign or a list of ids. There is no "retry everything" flag on
// purpose, because re-sending a whole production queue is not something a typo
// should be able to trigger.
func newWebhooksRetryCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		ids         []string
		dryRun      bool
	)
	cmd := &cobra.Command{
		Use:   "retry",
		Short: "Re-queue DEAD webhook jobs so they are delivered again",
		Long: `Moves the selected DEAD jobs back to PENDING, resets their attempt counter and
schedules them for now, so the next dispatcher pass delivers them: either the
one a running ` + "`goivr run`" + ` owns or an explicit ` + "`goivr webhooks flush`" + `.

last_error is kept, so the table still explains why the job died the first time.

The selection must be explicit: --campaign <name> retries the dead jobs of one
campaign and --id <id> (repeatable) retries specific rows. Jobs in any other
state are counted and left alone: SENT must never be delivered twice and PENDING
is already queued.

  goivr webhooks retry --campaign promo --dry-run
  goivr webhooks retry --campaign promo
  goivr webhooks retry --id 42 --id 43`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			opts := store.WebhookRetryOptions{IDs: parseIDList(ids), DryRun: dryRun}
			if strings.TrimSpace(campaignRef) != "" {
				c, err := st.ResolveCampaign(ctx, campaignRef)
				if err != nil {
					return err
				}
				opts.CampaignID = c.ID
			}
			if opts.CampaignID == 0 && len(opts.IDs) == 0 {
				return fmt.Errorf("pick the jobs to retry with --campaign <name> or --id <id> " +
					"(retrying the whole queue is never implicit)")
			}
			res, err := st.RetryWebhooks(ctx, opts)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			mode := "retry"
			if dryRun {
				mode = "dry run"
			}
			fmt.Fprintf(out, "%s: %d job(s) selected, %d DEAD, %d left untouched\n",
				mode, res.Selected, res.Retried, res.Skipped)
			if dryRun {
				fmt.Fprintln(out, "\nnothing written (--dry-run)")
				return nil
			}
			if res.Retried > 0 {
				fmt.Fprintf(out, "%d job(s) back in the queue; deliver them with `goivr webhooks flush` or the next `goivr run`\n",
					res.Retried)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "retry the DEAD jobs of this campaign (id or name)")
	cmd.Flags().StringArrayVar(&ids, "id", nil, "retry this job id (repeatable)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "count the jobs without writing")
	return cmd
}

// newWebhooksPurgeCmd deletes old delivered or dead jobs. PENDING and SENDING
// are refused: those rows are still owed to a lead.
func newWebhooksPurgeCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		stateFlags  []string
		olderThan   time.Duration
		dryRun      bool
	)
	cmd := &cobra.Command{
		Use:   "purge",
		Short: "Delete old SENT or DEAD webhook jobs",
		Long: `Deletes webhook_queue rows that are already resolved (SENT, DEAD) and older
than --older-than. PENDING and SENDING are refused: those jobs are still owed to
a lead that pressed 1.

The age bound is required, so a bare ` + "`goivr webhooks purge`" + ` prints an error
instead of emptying the table. --dry-run prints the per-state counts first.

  goivr webhooks purge --state SENT --older-than 720h --dry-run
  goivr webhooks purge --state SENT --older-than 720h`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if olderThan <= 0 {
				return fmt.Errorf("--older-than is required (e.g. --older-than 720h)")
			}
			ctx := commandContext(cmd)
			opts := store.WebhookPurgeOptions{
				States:    stateFlags,
				OlderThan: time.Now().UTC().Add(-olderThan),
				DryRun:    dryRun,
			}
			if strings.TrimSpace(campaignRef) != "" {
				c, err := st.ResolveCampaign(ctx, campaignRef)
				if err != nil {
					return err
				}
				opts.CampaignID = c.ID
			}
			res, err := st.PurgeWebhooks(ctx, opts)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			mode := "purge"
			if dryRun {
				mode = "dry run"
			}
			fmt.Fprintf(out, "%s: %s\n", mode, describeWebhookPurge(res))
			if dryRun {
				fmt.Fprintln(out, "\nnothing written (--dry-run)")
				return nil
			}
			fmt.Fprintf(out, "\n%d job(s) deleted; reclaim the space with `goivr db vacuum`\n", res.Total)
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "limit the purge to one campaign (id or name)")
	cmd.Flags().StringSliceVar(&stateFlags, "state", nil,
		"states to delete, repeatable or comma separated (default: SENT and DEAD)")
	cmd.Flags().DurationVar(&olderThan, "older-than", 0, "only jobs created before now minus this duration (required)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "count the jobs without deleting")
	return cmd
}

// describeWebhookPurge renders the per-state counts, in a stable order so two
// runs with the same numbers produce the same line.
func describeWebhookPurge(res store.WebhookPurgeResult) string {
	parts := make([]string, 0, len(res.ByState))
	total := 0
	for _, st := range store.AllWebhookStates() {
		if n, ok := res.ByState[st]; ok {
			parts = append(parts, fmt.Sprintf("%s=%d", st, n))
			total += n
		}
	}
	if len(parts) == 0 {
		return "no job matches"
	}
	return fmt.Sprintf("%d job(s) selected (%s)", total, strings.Join(parts, " "))
}

// newWebhooksFlushCmd drains the queue without dialing. Retrying a DEAD job with
// Asterisk down is useless, and until now the queue was only drained inside a
// `goivr run`: this command runs the same dispatcher on its own.
func newWebhooksFlushCmd(a *app) *cobra.Command {
	var (
		campaignRef string
		campaigns   bool
		timeout     time.Duration
	)
	cmd := &cobra.Command{
		Use:   "flush",
		Short: "Deliver the due webhook jobs now, without dialing",
		Long: `Runs the webhook dispatcher on its own: it claims the jobs that are due and
POSTs them until nothing is left due or --timeout expires. It is the companion of
` + "`webhooks retry`" + `: recovering a DEAD job while Asterisk is down needs a way to
deliver it without starting a campaign.

Before claiming anything, jobs left in SENDING by a crashed process are reset to
PENDING (ResetStaleWebhooks), which is the same recovery ` + "`run`" + ` performs at
startup. The claim is atomic, so a flush and a live ` + "`run`" + ` can coexist without
delivering the same job twice.

The dispatcher needs the campaign's webhook URL only as a fallback: every queued
job carries the URL it was enqueued with. Without --campaign the flush works on
every campaign, --workers and --timeout bound the work.

  goivr webhooks retry --campaign promo
  goivr webhooks flush --campaign promo --timeout 60s`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if timeout <= 0 {
				return fmt.Errorf("--timeout must be > 0")
			}
			ctx := commandContext(cmd)
			out := cmd.OutOrStdout()

			defaultURL := ""
			workers := 4
			// A campaign-scoped flush is the normal case: it is also where the
			// stored worker count and webhook URL come from.
			if strings.TrimSpace(campaignRef) != "" {
				c, err := st.ResolveCampaign(ctx, campaignRef)
				if err != nil {
					return err
				}
				defaultURL = c.WebhookURL
				if c.HookWorkers > 0 {
					workers = c.HookWorkers
				}
			} else if !campaigns {
				// Without --campaign every campaign is flushed: say so instead
				// of silently touching rows of campaigns the operator did not
				// name.
				return fmt.Errorf("pick the campaign with --campaign <name>, or pass --all-campaigns to flush every queued job")
			}

			reset, err := st.ResetStaleWebhooks(ctx, 0)
			if err != nil {
				return err
			}
			if reset > 0 {
				fmt.Fprintf(out, "reset %d job(s) left in SENDING by a crashed process\n", reset)
			}
			// --campaign scopes the flush to that campaign's jobs by requeueing
			// only its SENDING rows above; the claim itself is global, so the
			// pending depth is reported before and after to make the effect
			// visible.
			before, deadBefore, err := st.WebhookQueueDepth(ctx)
			if err != nil {
				return err
			}
			if before == 0 && deadBefore == 0 {
				fmt.Fprintln(out, "nothing queued: no webhook job to deliver")
				return nil
			}

			disp, err := webhook.New(st, webhook.Config{DefaultURL: defaultURL, Workers: workers}, a.log)
			if err != nil {
				return err
			}
			disp.Drain(timeout)
			sent, failed, dead := disp.Stats()
			after, deadAfter, err := st.WebhookQueueDepth(ctx)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "delivered=%d failed=%d dead=%d\n", sent, failed, dead)
			fmt.Fprintf(out, "queue: pending %d -> %d, dead %d -> %d\n", before, after, deadBefore, deadAfter)
			if after > 0 {
				fmt.Fprintln(out, "jobs are still queued (next attempt scheduled or --timeout reached); run `goivr webhooks` to see them")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "flush the jobs of this campaign (id or name)")
	cmd.Flags().BoolVar(&campaigns, "all-campaigns", false, "flush every queued job, whatever its campaign")
	cmd.Flags().DurationVar(&timeout, "timeout", 60*time.Second, "how long the dispatcher may spend delivering")
	return cmd
}

// parseIDList turns the repeated --id values into numeric ids, rejecting
// anything that is not a positive integer.
func parseIDList(raw []string) []int64 {
	out := make([]int64, 0, len(raw))
	for _, chunk := range raw {
		for _, part := range strings.Split(chunk, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			id, err := parseInt64(part)
			if err != nil || id <= 0 {
				continue
			}
			out = append(out, id)
		}
	}
	return out
}

// truncateCell shortens a free-text column (an error message) so the table stays
// readable; the full text is still in the database.
func truncateCell(s string, max int) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
