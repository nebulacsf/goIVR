package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// This file owns `goivr db`: the maintenance side of the SQLite file. Nothing
// here touches leads, campaigns or lists: it inspects the file, makes a safe
// hot copy and deletes old rows from the append-only historical tables
// (call_logs, webhook_queue and runs) with an explicit age or state bound.

// TableCount is the row count of one table, as `db status` prints it.
type TableCount struct {
	Name  string
	Count int
}

// DBStats is the health snapshot behind `goivr db status` and the TUI
// maintenance screen.
type DBStats struct {
	Path string
	// SizeBytes is the size of the main database file on disk; WALBytes is the
	// size of the -wal sidecar, which is what a checkpoint has not folded in
	// yet. Both come from the filesystem, not from SQLite, so a database no
	// process is writing reports 0 for the WAL.
	SizeBytes int64
	WALBytes  int64
	// PageCount, PageSize and FreelistCount are SQLite's own view: the file is
	// PageCount*PageSize bytes and FreelistCount pages of that are free, which
	// is the space `db vacuum` gives back.
	PageCount     int
	PageSize      int
	FreelistCount int
	JournalMode   string
	SchemaVersion int
	Tables        []TableCount
	// HooksPending, HooksDead and RunsOpen are the operationally interesting
	// counters: jobs still owed to a lead, jobs that gave up and executions
	// whose row was never closed.
	HooksPending int
	HooksDead    int
	RunsOpen     int
	// OrphanRuns counts the open rows whose heartbeat already expired: they
	// belong to a process that is gone and will be closed as CRASHED by the
	// next run of that campaign.
	OrphanRuns int
	// OrphanStates counts the heartbeats in run_state that expired as well.
	OrphanStates int
	// MissingIndexes lists the indexes of the plan the file does not have yet:
	// the answer to "do I still owe a `goivr db update`", which is otherwise
	// invisible and shows up only as a dashboard that takes seconds.
	MissingIndexes []string
	Taken          time.Time
}

// BytesInUse is the part of the file that holds data: PageCount - FreelistCount
// pages. The difference with SizeBytes is what `VACUUM` can reclaim.
func (s DBStats) BytesInUse() int64 {
	used := s.PageCount - s.FreelistCount
	if used < 0 {
		used = 0
	}
	return int64(used) * int64(s.PageSize)
}

// Reclaimable is the space a VACUUM gives back, in bytes.
func (s DBStats) Reclaimable() int64 {
	return int64(s.FreelistCount) * int64(s.PageSize)
}

// DBStats reads the health snapshot of the database. ttl is the heartbeat
// window used to tell an open run from a dead one, so `db status` and
// `goivr status` cannot disagree about what is orphaned.
func (s *Store) DBStats(ctx context.Context, ttl time.Duration, now time.Time) (DBStats, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	out := DBStats{Path: s.path, Taken: now.UTC()}

	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&out.SchemaVersion); err != nil {
		return out, fmt.Errorf("store: db stats: read user_version: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&out.PageCount); err != nil {
		return out, fmt.Errorf("store: db stats: read page_count: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&out.PageSize); err != nil {
		return out, fmt.Errorf("store: db stats: read page_size: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&out.FreelistCount); err != nil {
		return out, fmt.Errorf("store: db stats: read freelist_count: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&out.JournalMode); err != nil {
		return out, fmt.Errorf("store: db stats: read journal_mode: %w", err)
	}

	if info, err := os.Stat(s.path); err == nil {
		out.SizeBytes = info.Size()
	}
	if info, err := os.Stat(s.path + "-wal"); err == nil {
		out.WALBytes = info.Size()
	}

	tables := []string{"campaigns", "lists", "leads", "call_logs", "webhook_queue", "runs", "run_state", "stop_request"}
	for _, t := range tables {
		var n int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+t).Scan(&n); err != nil {
			return out, fmt.Errorf("store: db stats: count %s: %w", t, err)
		}
		out.Tables = append(out.Tables, TableCount{Name: t, Count: n})
	}

	if err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(state IN ('PENDING','SENDING')), 0), COALESCE(SUM(state = 'DEAD'), 0)
		 FROM webhook_queue`).Scan(&out.HooksPending, &out.HooksDead); err != nil {
		return out, fmt.Errorf("store: db stats: count webhooks: %w", err)
	}

	cutoff := now.Add(-ttl).UTC().Format(timeLayout)
	if err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(finished_at IS NULL), 0),
		        COALESCE(SUM(finished_at IS NULL AND heartbeat_at < ?), 0)
		 FROM runs`, cutoff).Scan(&out.RunsOpen, &out.OrphanRuns); err != nil {
		return out, fmt.Errorf("store: db stats: count runs: %w", err)
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM run_state WHERE heartbeat_at < ?`, cutoff).Scan(&out.OrphanStates); err != nil {
		return out, fmt.Errorf("store: db stats: count run_state: %w", err)
	}
	// Missing indexes are reported here so the lack of a `goivr db update`
	// after an upgrade shows up in `db status` instead of as a dashboard that
	// silently takes seconds. The check reads sqlite_master, so it is cheap.
	missing, err := s.MissingIndexNames(ctx)
	if err != nil {
		return out, err
	}
	out.MissingIndexes = missing
	return out, nil
}

// QuickCheck runs SQLite's own `PRAGMA quick_check` and returns its verdict
// lines. A healthy database returns exactly one line, "ok".
func (s *Store) QuickCheck(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "PRAGMA quick_check")
	if err != nil {
		return nil, fmt.Errorf("store: quick_check: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return nil, err
		}
		out = append(out, line)
	}
	return out, rows.Err()
}

// SchemaReport is the coherence check `db check` prints next to quick_check: it
// is the answer to "could a missing migration make a command fail later".
type SchemaReport struct {
	Version int
	// MissingRuns is the list of v7 columns the file does not have yet. An
	// empty list on a freshly opened database means the migration ran.
	Missing []string
	// ForeignKeyViolations counts rows whose foreign key points nowhere.
	ForeignKeyViolations int
	// MissingIndexes lists the indexes of the plan this binary expects that the
	// file does not have: the action is `goivr db update`.
	MissingIndexes []string
}

// CheckSchema reports whether the schema is complete for this binary.
func (s *Store) CheckSchema(ctx context.Context) (SchemaReport, error) {
	out := SchemaReport{}
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&out.Version); err != nil {
		return out, fmt.Errorf("store: check schema: read user_version: %w", err)
	}
	missing, err := s.v7MissingColumns(ctx)
	if err != nil {
		return out, err
	}
	for _, col := range missing {
		out.Missing = append(out.Missing, col.table+"."+col.name)
	}
	rows, err := s.db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return out, fmt.Errorf("store: check schema: foreign_key_check: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		out.ForeignKeyViolations++
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	missingIdx, err := s.MissingIndexNames(ctx)
	if err != nil {
		return out, err
	}
	out.MissingIndexes = missingIdx
	return out, nil
}

// BackupTo writes a consistent hot copy of the database to out using SQLite's
// `VACUUM INTO`, which works with WAL and with a live writer and needs no
// external sqlite3 binary. It refuses to overwrite an existing file: a backup
// that silently replaces yesterday's copy is not a backup.
func (s *Store) BackupTo(ctx context.Context, out string) (int64, error) {
	out = strings.TrimSpace(out)
	if out == "" {
		return 0, errors.New("store: backup needs a destination path")
	}
	abs, err := filepath.Abs(out)
	if err != nil {
		return 0, fmt.Errorf("store: backup path: %w", err)
	}
	if _, err := os.Stat(abs); err == nil {
		return 0, fmt.Errorf("store: backup destination %s already exists (refusing to overwrite)", abs)
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("store: backup destination %s: %w", abs, err)
	}
	if dir := filepath.Dir(abs); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return 0, fmt.Errorf("store: backup directory %s: %w", dir, err)
		}
	}
	// The destination is a literal in the statement, so quote it the SQL way
	// (a single quote is doubled) instead of binding it as a parameter: SQLite
	// accepts only an expression there, not a placeholder in every build.
	quoted := "'" + stringReplaceAll(abs, "'", "''") + "'"
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO "+quoted); err != nil {
		return 0, fmt.Errorf("store: backup to %s: %w", abs, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return 0, fmt.Errorf("store: backup written but cannot be measured: %w", err)
	}
	return info.Size(), nil
}

// stringReplaceAll avoids importing strings only for one call site that needs
// the SQL quoting rule documented above.
func stringReplaceAll(s, old, new string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); {
		if len(old) > 0 && i+len(old) <= len(s) && s[i:i+len(old)] == old {
			out = append(out, new...)
			i += len(old)
			continue
		}
		out = append(out, s[i])
		i++
	}
	return string(out)
}

// PruneOptions selects what `db prune` deletes from the historical tables. Every
// bound is opt-in: a zero time deletes nothing from that table.
type PruneOptions struct {
	// CallsBefore deletes call_logs rows finished before this instant.
	CallsBefore time.Time
	// WebhookStates limits the webhook purge to SENT and/or DEAD (default:
	// both) and WebhooksBefore bounds it by created_at.
	WebhookStates  []string
	WebhooksBefore time.Time
	CampaignID     int64
	// RunsBefore deletes closed executions finished before this instant. Open
	// rows are never deleted: they are the only thing that can still be closed
	// with the reason a run really ended for.
	RunsBefore time.Time
	DryRun     bool
}

// PruneResult is how many rows the prune found (or deleted) per table.
type PruneResult struct {
	Calls    int
	Webhooks int
	Runs     int
	Applied  bool
}

// Total is how many rows the whole prune covered.
func (r PruneResult) Total() int { return r.Calls + r.Webhooks + r.Runs }

// PruneHistory deletes old rows from the append-only tables. It is the
// documented retention command: nothing else (leads, campaigns, lists) is ever
// touched, and the selection must name at least one bound so a bare
// `goivr db prune` cannot empty the history.
func (s *Store) PruneHistory(ctx context.Context, opts PruneOptions) (PruneResult, error) {
	var res PruneResult
	if opts.CallsBefore.IsZero() && opts.WebhooksBefore.IsZero() && opts.RunsBefore.IsZero() {
		return res, errors.New("store: prune needs at least one bound (calls-before, webhooks-before or runs-before)")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }()

	countOrDelete := func(table, where string, args []any) (int, error) {
		if opts.DryRun {
			var n int
			if err := tx.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM "+table+" WHERE "+where, args...).Scan(&n); err != nil {
				return 0, fmt.Errorf("store: count prunable %s: %w", table, err)
			}
			return n, nil
		}
		r, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE "+where, args...)
		if err != nil {
			return 0, fmt.Errorf("store: prune %s: %w", table, err)
		}
		n, _ := r.RowsAffected()
		return int(n), nil
	}

	if !opts.CallsBefore.IsZero() {
		where := "finished_at < ?"
		args := []any{opts.CallsBefore.UTC().Format(timeLayout)}
		if opts.CampaignID > 0 {
			where += " AND campaign_id = ?"
			args = append(args, opts.CampaignID)
		}
		n, err := countOrDelete("call_logs", where, args)
		if err != nil {
			return res, err
		}
		res.Calls = n
	}

	if !opts.WebhooksBefore.IsZero() {
		states := opts.WebhookStates
		if len(states) == 0 {
			states = []string{WebhookSent, WebhookDead}
		}
		clean := make([]string, 0, len(states))
		for _, st := range states {
			st = upperTrim(st)
			if st == "" {
				continue
			}
			if st == WebhookPending || st == WebhookSending {
				return res, fmt.Errorf("store: %s jobs are never pruned: they are still owed to a lead "+
					"(only SENT and DEAD may be deleted)", st)
			}
			if !ValidWebhookState(st) {
				return res, fmt.Errorf("store: unknown webhook state %q (valid: PENDING, SENDING, SENT, DEAD)", st)
			}
			clean = append(clean, st)
		}
		if len(clean) == 0 {
			return res, errors.New("store: webhooks-before needs at least one state (SENT or DEAD)")
		}
		where := "created_at < ? AND state IN (" + idPlaceholders(len(clean)) + ")"
		args := make([]any, 0, len(clean)+2)
		args = append(args, opts.WebhooksBefore.UTC().Format(timeLayout))
		for _, st := range clean {
			args = append(args, st)
		}
		if opts.CampaignID > 0 {
			where += " AND campaign_id = ?"
			args = append(args, opts.CampaignID)
		}
		n, err := countOrDelete("webhook_queue", where, args)
		if err != nil {
			return res, err
		}
		res.Webhooks = n
	}

	if !opts.RunsBefore.IsZero() {
		where := "finished_at IS NOT NULL AND finished_at < ?"
		args := []any{opts.RunsBefore.UTC().Format(timeLayout)}
		if opts.CampaignID > 0 {
			where += " AND campaign_id = ?"
			args = append(args, opts.CampaignID)
		}
		n, err := countOrDelete("runs", where, args)
		if err != nil {
			return res, err
		}
		res.Runs = n
	}

	if err := tx.Commit(); err != nil {
		return res, err
	}
	res.Applied = !opts.DryRun && res.Total() > 0
	return res, nil
}

// Vacuum rewrites the database file, giving back the free pages left behind by
// every `db prune`. It is safe with a live writer (SQLite takes the lock it
// needs) but it needs as much free disk as the database occupies, so the caller
// reports the size first.
func (s *Store) Vacuum(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, "VACUUM"); err != nil {
		return fmt.Errorf("store: vacuum: %w", err)
	}
	return nil
}

// upperTrim is the two-step normalisation every state filter applies.
func upperTrim(raw string) string {
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			continue
		}
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		out = append(out, c)
	}
	return string(out)
}
