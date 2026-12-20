package cli

import (
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"goivr/internal/store"
)

// This file owns the `db` command group: the maintenance face of the SQLite
// file. Until now the retention recipe and the hot backup were two blocks of
// documentation the operator had to retype (`DELETE FROM call_logs ...; VACUUM`
// and `sqlite3 .backup`), and the binary is self-contained on purpose, so the
// tooling lives here instead of in an external sqlite3 session.
//
// Nothing in this group touches leads, campaigns or lists: it inspects the file,
// copies it and deletes old rows from the append-only tables only, always with
// an explicit bound.

func newDBCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "db",
		Short: "Inspect, check, back up and trim the SQLite database",
		Long: `Maintenance of the goivr database file itself.

  db status   size, free pages, journal mode, row counts and what needs attention
  db check    SQLite's own quick_check plus the schema coherence check
  db backup   a consistent hot copy (VACUUM INTO), never overwriting the target
  db prune    delete old call_logs, webhook_queue and runs rows with an explicit bound
  db vacuum   give back the free pages left behind by db prune

None of them touches leads, campaigns or lists.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}
	cmd.AddCommand(
		newDBStatusCmd(a),
		newDBCheckCmd(a),
		newDBBackupCmd(a),
		newDBPruneCmd(a),
		newDBVacuumCmd(a),
	)
	return cmd
}

func newDBStatusCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Report the size, the free pages and the row counts of the database",
		Long: `Prints the health snapshot of the SQLite file: how big it is on disk, how much
of it is free pages that ` + "`db vacuum`" + ` can give back, the journal mode, the schema
version, one row count per table and the counters that need attention (webhooks
still owed, webhooks that gave up, executions left open by a killed process).

It is a read-only report: safe while a ` + "`goivr run`" + ` is dialing.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			stats, err := st.DBStats(commandContext(cmd), runHeartbeatTTL, time.Now().UTC())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "database:       %s\n", stats.Path)
			fmt.Fprintf(out, "schema version: %d\n", stats.SchemaVersion)
			fmt.Fprintf(out, "size:           %s (%d pages x %d bytes)\n",
				humanBytes(stats.SizeBytes), stats.PageCount, stats.PageSize)
			fmt.Fprintf(out, "in use:         %s\n", humanBytes(stats.BytesInUse()))
			fmt.Fprintf(out, "reclaimable:    %s (%d free pages; `goivr db vacuum`)\n",
				humanBytes(stats.Reclaimable()), stats.FreelistCount)
			if stats.WALBytes > 0 {
				fmt.Fprintf(out, "wal sidecar:    %s (folded in by the next checkpoint)\n", humanBytes(stats.WALBytes))
			}
			fmt.Fprintf(out, "journal mode:   %s\n", strings.ToUpper(stats.JournalMode))

			w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(out, "\nTABLE\tROWS")
			for _, t := range stats.Tables {
				fmt.Fprintf(w, "%s\t%d\n", t.Name, t.Count)
			}
			if err := w.Flush(); err != nil {
				return err
			}

			fmt.Fprintf(out, "\nwebhooks:       %d queued, %d dead\n", stats.HooksPending, stats.HooksDead)
			fmt.Fprintf(out, "executions:     %d open, %d orphaned (heartbeat expired)\n", stats.RunsOpen, stats.OrphanRuns)
			fmt.Fprintf(out, "heartbeats:     %d orphaned\n", stats.OrphanStates)
			if stats.HooksDead > 0 {
				fmt.Fprintf(out, "\n%d dead webhook(s): look at them with `goivr webhooks --state DEAD` "+
					"and recover them with `goivr webhooks retry --campaign <name>`\n", stats.HooksDead)
			}
			return nil
		},
	}
	return cmd
}

func newDBCheckCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "check",
		Short: "Run SQLite's integrity check and the schema coherence check",
		Long: `Runs PRAGMA quick_check and PRAGMA foreign_key_check on the database file and
reports whether the schema is complete for this binary (every column the current
release expects must exist).

A healthy database prints "ok" and exits 0. Anything else is printed and makes
the command exit 1, so it can be used from a cron job or a health probe.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			out := cmd.OutOrStdout()

			lines, err := st.QuickCheck(ctx)
			if err != nil {
				return err
			}
			report, err := st.CheckSchema(ctx)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "quick_check: %s\n", strings.Join(lines, "; "))
			fmt.Fprintf(out, "schema version: %d\n", report.Version)
			if len(report.Missing) > 0 {
				fmt.Fprintf(out, "missing columns: %s\n", strings.Join(report.Missing, ", "))
			} else {
				fmt.Fprintln(out, "missing columns: none")
			}
			fmt.Fprintf(out, "foreign key violations: %d\n", report.ForeignKeyViolations)

			healthy := len(lines) == 1 && strings.EqualFold(strings.TrimSpace(lines[0]), "ok") &&
				len(report.Missing) == 0 && report.ForeignKeyViolations == 0
			if !healthy {
				return fmt.Errorf("database check failed: see the report above")
			}
			fmt.Fprintln(out, "\nok")
			return nil
		},
	}
	return cmd
}

func newDBBackupCmd(a *app) *cobra.Command {
	var outPath string
	cmd := &cobra.Command{
		Use:   "backup",
		Short: "Write a consistent copy of the database to a file",
		Long: `Copies the database with SQLite's VACUUM INTO: a consistent snapshot that works
with WAL and with a live writer, and needs no external sqlite3 binary. It is the
command that replaces ` + "`sqlite3 goivr.db \".backup copia.db\"`" + `.

The destination must not exist: a backup that silently overwrites yesterday's
copy is not a backup, so an existing file makes the command fail instead.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			if strings.TrimSpace(outPath) == "" {
				return fmt.Errorf("--out is required (path of the backup to write)")
			}
			size, err := st.BackupTo(commandContext(cmd), outPath)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "backup written: %s (%s)\n", outPath, humanBytes(size))
			return nil
		},
	}
	cmd.Flags().StringVar(&outPath, "out", "", "path of the backup file to write (required, must not exist)")
	return cmd
}

func newDBPruneCmd(a *app) *cobra.Command {
	var (
		callsBefore    time.Duration
		webhooksBefore time.Duration
		runsBefore     time.Duration
		webhookStates  []string
		campaignRef    string
		dryRun         bool
		yes            bool
	)
	cmd := &cobra.Command{
		Use:   "prune",
		Short: "Delete old call_logs, webhook_queue and runs rows with an explicit bound",
		Long: `The retention command. It deletes rows from the append-only historical tables
only, and only the ones older than an explicit bound:

  --calls-before 30d      call_logs rows finished before that age
  --webhooks-before 90d   webhook_queue rows created before that age (SENT/DEAD only)
  --runs-before 90d       closed runs finished before that age

` + "`goivr db prune`" + ` without any bound prints an error: a bare invocation cannot empty the
history. The command always reports what it found first and only deletes with
--yes; --dry-run stops after the counts. PENDING and SENDING webhooks are never
pruned, because those jobs are still owed to a lead that pressed 1, and an open
run row is never pruned because it is the only thing that can still be closed
with the reason it ended for.

  goivr db prune --calls-before 720h
  goivr db prune --calls-before 720h --yes
  goivr db prune --runs-before 2160h --webhooks-before 2160h --yes
  goivr db vacuum            # reclaim the freed pages afterwards`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			out := cmd.OutOrStdout()
			now := time.Now().UTC()

			opts := store.PruneOptions{
				WebhookStates: webhookStates,
				// The first pass is always a count: the operator sees the
				// numbers before anything is deleted.
				DryRun: true,
			}
			if callsBefore > 0 {
				opts.CallsBefore = now.Add(-callsBefore)
			}
			if webhooksBefore > 0 {
				opts.WebhooksBefore = now.Add(-webhooksBefore)
			}
			if runsBefore > 0 {
				opts.RunsBefore = now.Add(-runsBefore)
			}
			if opts.CallsBefore.IsZero() && opts.WebhooksBefore.IsZero() && opts.RunsBefore.IsZero() {
				return fmt.Errorf("pick at least one bound: --calls-before <dur>, --webhooks-before <dur> or --runs-before <dur>")
			}
			if strings.TrimSpace(campaignRef) != "" {
				c, err := st.ResolveCampaign(ctx, campaignRef)
				if err != nil {
					return err
				}
				opts.CampaignID = c.ID
			}
			preview, err := st.PruneHistory(ctx, opts)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "prune would delete: call_logs=%d webhooks=%d runs=%d\n",
				preview.Calls, preview.Webhooks, preview.Runs)
			if dryRun || !yes {
				if preview.Total() == 0 {
					fmt.Fprintln(out, "nothing to prune")
					return nil
				}
				fmt.Fprintln(out, "\nnothing written: pass --yes to delete these rows")
				return nil
			}
			if preview.Total() == 0 {
				fmt.Fprintln(out, "nothing to prune")
				return nil
			}
			opts.DryRun = false
			res, err := st.PruneHistory(ctx, opts)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "deleted: call_logs=%d webhooks=%d runs=%d\n", res.Calls, res.Webhooks, res.Runs)
			fmt.Fprintf(out, "\nreclaim the space with `goivr db vacuum`\n")
			return nil
		},
	}
	cmd.Flags().DurationVar(&callsBefore, "calls-before", 0, "delete call_logs rows finished before now minus this duration")
	cmd.Flags().DurationVar(&webhooksBefore, "webhooks-before", 0, "delete webhook_queue rows created before now minus this duration")
	cmd.Flags().DurationVar(&runsBefore, "runs-before", 0, "delete closed runs finished before now minus this duration")
	cmd.Flags().StringSliceVar(&webhookStates, "webhook-state", nil,
		"limit the webhook purge to these states, repeatable or comma separated (default: SENT and DEAD)")
	cmd.Flags().StringVar(&campaignRef, "campaign", "", "limit the prune to one campaign (id or name)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "count what would be deleted and stop there")
	cmd.Flags().BoolVar(&yes, "yes", false, "delete the rows the report announced")
	return cmd
}

func newDBVacuumCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "vacuum",
		Short: "Rewrite the database file to give back the free pages",
		Long: `Runs VACUUM: the space freed by ` + "`db prune`" + ` or by deleted lists and campaigns is only
marked as reusable until the file is rewritten. It is safe with a live writer,
but it needs as much free disk as the database occupies and it cannot run inside
a transaction, so ` + "`db vacuum`" + ` reports the sizes before starting.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			st, err := a.requireStore()
			if err != nil {
				return err
			}
			ctx := commandContext(cmd)
			out := cmd.OutOrStdout()
			before, err := st.DBStats(ctx, runHeartbeatTTL, time.Now().UTC())
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "size before: %s (%s reclaimable)\n",
				humanBytes(before.SizeBytes), humanBytes(before.Reclaimable()))
			if err := st.Vacuum(ctx); err != nil {
				return err
			}
			after, err := st.DBStats(ctx, runHeartbeatTTL, time.Now().UTC())
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "size after:  %s (%s reclaimed)\n",
				humanBytes(after.SizeBytes), humanBytes(before.SizeBytes-after.SizeBytes))
			return nil
		},
	}
	return cmd
}

// humanBytes renders a byte count with one decimal in the unit that reads best,
// so a 20 MB database and a 900 KB one are both legible.
func humanBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}
