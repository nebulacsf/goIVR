package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// This file owns `runs`, the durable record of every execution. run_state is
// the 5-second heartbeat a live `goivr run` rewrites and deletes on exit; it is
// gone the moment the process ends, so it cannot answer "what did yesterday's
// run do, and who stopped it". One row per execution is written here at
// startup and closed with the real reason it ended.
//
// The reader never trusts a stored status for a run that is still open: a row
// with finished_at IS NULL and a heartbeat older than the caller's TTL belongs
// to a process that died, and is reported as CRASHED without anything writing
// that value. That keeps the "one write path, one truth" property.

// RunStatus is how an execution ended. RUNNING is the only non-final value; the
// CRASHED one is derived by the reader and never stored.
type RunStatus string

const (
	RunRunning   RunStatus = "RUNNING"
	RunCompleted RunStatus = "COMPLETED"
	RunStopped   RunStatus = "STOPPED"
	RunFailed    RunStatus = "FAILED"
	RunCrashed   RunStatus = "CRASHED"
)

// Valid reports whether s is a known run status.
func (s RunStatus) Valid() bool {
	switch s {
	case RunRunning, RunCompleted, RunStopped, RunFailed, RunCrashed:
		return true
	}
	return false
}

// Run is one execution of `goivr run`.
type Run struct {
	ID           int64
	CampaignID   int64
	CampaignName string
	PID          int
	StartedAt    time.Time
	// HeartbeatAt is the last tick this run reported; FinishedAt is nil while
	// the row is open.
	HeartbeatAt time.Time
	FinishedAt  *time.Time
	// Status is what was stored. A reader that knows the heartbeat TTL should
	// prefer EffectiveStatus, which turns a stale open row into CRASHED.
	Status      RunStatus
	StopReason  string
	StopBy      string
	Originated  int
	Interested  int
	Completed   int
	// AutoResets is how many recycle passes the auto-reset policy performed
	// during this execution.
	AutoResets  int
	CPS         float64
	MaxChannels int
}

// Duration is how long the run is known to have lasted: the real span for a
// closed run, the age of the last heartbeat for an open one.
func (r Run) Duration(now time.Time) time.Duration {
	end := now
	if r.FinishedAt != nil {
		end = *r.FinishedAt
	} else if !r.HeartbeatAt.IsZero() && r.HeartbeatAt.Before(now) {
		end = r.HeartbeatAt
	}
	if end.Before(r.StartedAt) {
		return 0
	}
	return end.Sub(r.StartedAt)
}

// EffectiveStatus is the status an operator should see: a run that never
// finished but whose heartbeat stopped is CRASHED, not RUNNING.
func (r Run) EffectiveStatus(now time.Time, ttl time.Duration) RunStatus {
	if r.FinishedAt == nil && r.Status == RunRunning && ttl > 0 && now.Sub(r.HeartbeatAt) > ttl {
		return RunCrashed
	}
	return r.Status
}

// RunFilter narrows ListRuns. A zero CampaignID means every campaign, an empty
// Status every status, a zero Limit means a sensible default and a zero Window
// the whole history.
type RunFilter struct {
	CampaignID int64
	Status     RunStatus
	Limit      int
	Window     Window
}

// defaultRunLimit caps a listing where the caller did not ask for a number, so
// a long-lived database cannot dump thousands of rows into a terminal.
const defaultRunLimit = 50

// BeginRun opens one execution row and closes the orphans of its campaign. A
// row still open with a heartbeat older than ttl means the process that owned
// it was killed: it is closed as CRASHED before the new run takes its place, so
// two rows can never claim to be the live one.
func (s *Store) BeginRun(ctx context.Context, camp *Campaign, pid int, cps float64, maxChannels int, now time.Time, ttl time.Duration) (*Run, int64, error) {
	if camp == nil || camp.ID <= 0 {
		return nil, 0, errors.New("store: begin run without campaign")
	}
	if pid <= 0 {
		return nil, 0, errors.New("store: begin run without pid")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	stamp := now.Format(timeLayout)

	orphans, err := s.closeOrphanRuns(ctx, camp.ID, now.Add(-ttl))
	if err != nil {
		return nil, 0, err
	}

	res, err := s.db.ExecContext(ctx,
		`INSERT INTO runs (campaign_id, campaign_name, pid, started_at, heartbeat_at, status, cps, max_channels)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		camp.ID, camp.Name, pid, stamp, stamp, string(RunRunning), cps, maxChannels)
	if err != nil {
		return nil, orphans, fmt.Errorf("store: begin run: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, orphans, err
	}
	run, err := s.RunByID(ctx, id)
	return run, orphans, err
}

// closeOrphanRuns closes the open rows of one campaign whose heartbeat is older
// than cutoff. The campaign_name is left as it was: it is a snapshot of who the
// run belonged to, not a live reference.
func (s *Store) closeOrphanRuns(ctx context.Context, campaignID int64, cutoff time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET status = ?, stop_reason = ?, stop_by = ?, finished_at = heartbeat_at
		 WHERE campaign_id = ? AND finished_at IS NULL AND heartbeat_at < ?`,
		string(RunCrashed), "heartbeat expired (process died)", "", campaignID, cutoff.UTC().Format(timeLayout))
	if err != nil {
		return 0, fmt.Errorf("store: close orphan runs: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// UpdateRunCounters refreshes the counters and the heartbeat of a live run. The
// `finished_at IS NULL` guard makes it a no-op for a row that is already closed,
// so a late tick can never resurrect a finished execution.
func (s *Store) UpdateRunCounters(ctx context.Context, id int64, originated, interested, completed int, at time.Time) error {
	if id <= 0 {
		return nil
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE runs SET heartbeat_at = ?, originated = ?, interested = ?, completed = ?
		 WHERE id = ? AND finished_at IS NULL`,
		at.UTC().Format(timeLayout), originated, interested, completed, id)
	if err != nil {
		return fmt.Errorf("store: update run %d counters: %w", id, err)
	}
	return nil
}

// RunOutcome is the closing state of one execution, as `run` sees it when it
// stops dialing.
type RunOutcome struct {
	Status     RunStatus
	StopReason string
	StopBy     string
	Originated int
	Interested int
	Completed  int
	AutoResets int
	FinishedAt time.Time
}

// FinishRun closes an execution. The `finished_at IS NULL` guard means the first
// close wins: a second call is a no-op, so neither a double close path nor a
// retry can rewrite the reason a run really ended for.
func (s *Store) FinishRun(ctx context.Context, id int64, out RunOutcome) error {
	if id <= 0 {
		return nil
	}
	if out.FinishedAt.IsZero() {
		out.FinishedAt = time.Now().UTC()
	}
	if out.Status == "" {
		out.Status = RunCompleted
	}
	if !out.Status.Valid() {
		return fmt.Errorf("store: invalid run status %q", out.Status)
	}
	stamp := out.FinishedAt.UTC().Format(timeLayout)
	_, err := s.db.ExecContext(ctx,
		`UPDATE runs SET finished_at = ?, heartbeat_at = ?, status = ?, stop_reason = ?, stop_by = ?,
		        originated = ?, interested = ?, completed = ?, auto_resets = ?
		 WHERE id = ? AND finished_at IS NULL`,
		stamp, stamp, string(out.Status), truncate(out.StopReason, 500), truncate(out.StopBy, 200),
		out.Originated, out.Interested, out.Completed, out.AutoResets, id)
	if err != nil {
		return fmt.Errorf("store: finish run %d: %w", id, err)
	}
	return nil
}

const runColumns = `id, campaign_id, campaign_name, pid, started_at, heartbeat_at, finished_at,
	status, stop_reason, stop_by, originated, interested, completed, auto_resets,
	cps, max_channels`

// RunByID loads one execution row.
func (s *Store) RunByID(ctx context.Context, id int64) (*Run, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+runColumns+` FROM runs WHERE id = ?`, id)
	run, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return run, err
}

// runByPID finds the open execution of one process, which is how a run that
// lost its id (a restart inside the same process is not a thing, but a resumed
// shell can happen) can still close its own row.
func (s *Store) runByPID(ctx context.Context, campaignID int64, pid int) (*Run, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+runColumns+` FROM runs
		 WHERE campaign_id = ? AND pid = ? AND finished_at IS NULL
		 ORDER BY started_at DESC LIMIT 1`, campaignID, pid)
	run, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return run, err
}

// ListRuns returns executions, newest first. The status filter is applied on the
// derived status the caller asked about (a stale open row matches CRASHED, not
// RUNNING), and the limit counts the rows actually returned.
func (s *Store) ListRuns(ctx context.Context, f RunFilter, now time.Time, ttl time.Duration) ([]Run, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	limit := f.Limit
	if limit <= 0 {
		limit = defaultRunLimit
	}
	query := `SELECT ` + runColumns + ` FROM runs`
	where := make([]string, 0, 3)
	args := make([]any, 0, 4)
	if f.CampaignID > 0 {
		where = append(where, "campaign_id = ?")
		args = append(args, f.CampaignID)
	}
	where, args = f.Window.clause("started_at", where, args)
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	query += ` ORDER BY started_at DESC, id DESC`
	// When a status filter is active the limit cannot be pushed into SQL: rows
	// excluded by the derived status would eat slots. The table is small (one
	// row per run) and the query is a single scan, so reading a bounded window
	// and filtering in Go keeps the derived CRASHED status honest.
	if f.Status == "" {
		query += ` LIMIT ?`
		args = append(args, limit)
	} else {
		query += ` LIMIT ?`
		args = append(args, limit*20)
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list runs: %w", err)
	}
	defer rows.Close()

	out := make([]Run, 0, limit)
	for rows.Next() {
		run, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		if f.Status != "" && run.EffectiveStatus(now, ttl) != f.Status {
			continue
		}
		out = append(out, *run)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// LastRun returns the most recent execution of one campaign, or ErrNotFound when
// it never ran. It is what `status` and the TUI dashboards print under the live
// counters, so the two never disagree.
func (s *Store) LastRun(ctx context.Context, campaignID int64) (*Run, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+runColumns+` FROM runs WHERE campaign_id = ? ORDER BY started_at DESC, id DESC LIMIT 1`,
		campaignID)
	run, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return run, err
}

// scanRun reads one run row from either a *sql.Row or a *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanRun(src rowScanner) (*Run, error) {
	var (
		r          Run
		started    string
		heartbeat  string
		finishedAt sql.NullString
		status     string
	)
	if err := src.Scan(&r.ID, &r.CampaignID, &r.CampaignName, &r.PID, &started, &heartbeat,
		&finishedAt, &status, &r.StopReason, &r.StopBy,
		&r.Originated, &r.Interested, &r.Completed, &r.AutoResets, &r.CPS, &r.MaxChannels); err != nil {
		return nil, err
	}
	r.StartedAt, _ = time.Parse(timeLayout, started)
	r.HeartbeatAt, _ = time.Parse(timeLayout, heartbeat)
	if finishedAt.Valid && finishedAt.String != "" {
		if ts, err := time.Parse(timeLayout, finishedAt.String); err == nil {
			r.FinishedAt = &ts
		}
	}
	r.Status = RunStatus(status)
	if r.Status == "" || !r.Status.Valid() {
		r.Status = RunRunning
	}
	return &r, nil
}

// RunsSummary counts executions by derived status, which is what `runs` prints
// as a header and `db status` as a health line.
func (s *Store) RunsSummary(ctx context.Context, now time.Time, ttl time.Duration) (map[RunStatus]int, error) {
	runs, err := s.ListRuns(ctx, RunFilter{Limit: 500}, now, ttl)
	if err != nil {
		return nil, err
	}
	out := make(map[RunStatus]int, 5)
	for _, r := range runs {
		out[r.EffectiveStatus(now, ttl)]++
	}
	return out, nil
}

// pruneRunsBefore deletes the closed executions finished before cutoff. An open
// row is never deleted: it is the only thing that can still be closed with a
// real reason.
func (s *Store) pruneRunsBefore(ctx context.Context, cutoff time.Time, dryRun bool) (int64, error) {
	stamp := cutoff.UTC().Format(timeLayout)
	if dryRun {
		var n int64
		err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM runs WHERE finished_at IS NOT NULL AND finished_at < ?`, stamp).Scan(&n)
		if err != nil {
			return 0, fmt.Errorf("store: count prunable runs: %w", err)
		}
		return n, nil
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM runs WHERE finished_at IS NOT NULL AND finished_at < ?`, stamp)
	if err != nil {
		return 0, fmt.Errorf("store: prune runs: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// runIDPlaceholders is the small helper used by the admin queries that take a
// list of ids, keeping the placeholder construction in one place.
func idPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
