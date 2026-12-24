package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// This file owns the two pieces of runtime information that `goivr status`
// cannot derive from `leads` alone:
//
//   - run_state, the heartbeat every `goivr run` persists while it dials. It is
//     the only way to see the channel semaphore occupancy and the originate
//     counter from another process, because both live in memory.
//   - CallRateSince, the dial attempts recorded in call_logs over a window. The
//     append-only audit trail already has the timestamps, so no extra counter is
//     needed for a historical rate.
//
// Both are read-only for `status`, so they keep the "status never touches AMI"
// property and stay safe while a dialer writes to the same database (WAL).

// RunState is the live heartbeat of one `goivr run` process. The row is
// rewritten every few seconds and deleted on a clean exit, so a heartbeat older
// than a few intervals means the process died without cleaning up.
type RunState struct {
	CampaignID int64
	PID        int
	// RunID is the row in `runs` this heartbeat belongs to. It is 0 for a
	// heartbeat written by a process that is not recording history (tests, or
	// a `run` from an older binary), which is why nothing reads it as a
	// requirement.
	RunID int
	// StartedAt is when this process opened the run; HeartbeatAt is the last
	// time it refreshed the row.
	StartedAt   time.Time
	HeartbeatAt time.Time
	// Originated counts the Originate actions Asterisk accepted in this run.
	Originated int
	Interested int
	Completed  int
	// InFlight is the correlator size: calls still waiting for their final AMI
	// event. It equals the number of AMI channels this process believes alive.
	InFlight int
	// SlotsUsed is how many of the MaxChannels semaphore slots are taken.
	SlotsUsed int
	// MaxChannels is the semaphore size this process actually runs with. It can
	// differ from the campaign row when `setup` changed after `run` started, so
	// `status` compares the live calls against this value, not the stored one.
	MaxChannels int
}

// CallRate is the dial attempts of one campaign since a point in time, split by
// the outcome stored in call_logs. It is the historical counterpart of the
// in-memory originate counter.
type CallRate struct {
	Since     time.Time
	Total     int
	ByOutcome map[string]int
}

// UpsertRunState writes (or refreshes) the heartbeat of one process. The
// single-statement upsert keeps the write path short: it runs on a timer next
// to the dialing loop and must never queue behind a long transaction.
func (s *Store) UpsertRunState(ctx context.Context, st RunState) error {
	if st.CampaignID <= 0 {
		return fmt.Errorf("store: run state without campaign")
	}
	if st.PID <= 0 {
		return fmt.Errorf("store: run state without pid")
	}
	started := st.StartedAt
	if started.IsZero() {
		started = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO run_state (campaign_id, pid, started_at, heartbeat_at, originated, interested, completed, in_flight, slots_used, max_channels, run_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (campaign_id, pid) DO UPDATE SET
		     heartbeat_at = excluded.heartbeat_at,
		     originated   = excluded.originated,
		     interested   = excluded.interested,
		     completed    = excluded.completed,
		     in_flight    = excluded.in_flight,
		     slots_used   = excluded.slots_used,
		     max_channels = excluded.max_channels,
		     run_id       = excluded.run_id`,
		st.CampaignID, st.PID, started.UTC().Format(timeLayout), nowStr(),
		st.Originated, st.Interested, st.Completed, st.InFlight, st.SlotsUsed, st.MaxChannels, st.RunID)
	if err != nil {
		return fmt.Errorf("store: upsert run state: %w", err)
	}
	return nil
}

// ListRunStates returns the heartbeats of one campaign, freshest first. A zero
// campaignID returns every campaign, which is what `status` uses when it is
// asked to check for a duplicated run.
func (s *Store) ListRunStates(ctx context.Context, campaignID int64) ([]RunState, error) {
	query := `SELECT campaign_id, pid, started_at, heartbeat_at, originated, interested, completed, in_flight, slots_used, max_channels, run_id
	          FROM run_state`
	args := make([]any, 0, 1)
	if campaignID > 0 {
		query += ` WHERE campaign_id = ?`
		args = append(args, campaignID)
	}
	query += ` ORDER BY heartbeat_at DESC, pid`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list run states: %w", err)
	}
	defer rows.Close()

	var out []RunState
	for rows.Next() {
		var (
			st        RunState
			started   string
			heartbeat string
		)
		if err := rows.Scan(&st.CampaignID, &st.PID, &started, &heartbeat,
			&st.Originated, &st.Interested, &st.Completed, &st.InFlight, &st.SlotsUsed, &st.MaxChannels, &st.RunID); err != nil {
			return nil, err
		}
		st.StartedAt, _ = time.Parse(timeLayout, started)
		st.HeartbeatAt, _ = time.Parse(timeLayout, heartbeat)
		out = append(out, st)
	}
	return out, rows.Err()
}

// ClearRunState deletes the heartbeat of one process. `run` calls it with defer
// so a Ctrl-C never leaves a run that `status` would show as alive.
func (s *Store) ClearRunState(ctx context.Context, campaignID int64, pid int) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM run_state WHERE campaign_id = ? AND pid = ?`, campaignID, pid)
	if err != nil {
		return fmt.Errorf("store: clear run state: %w", err)
	}
	return nil
}

// PruneRunStates drops the heartbeats of dead processes of one campaign: any row
// older than olderThan belongs to a run that was killed and will never write
// again. It runs at startup, before the new heartbeat exists, so it can never
// delete a live row of its own.
func (s *Store) PruneRunStates(ctx context.Context, campaignID int64, olderThan time.Time) (int64, error) {
	query := `DELETE FROM run_state WHERE heartbeat_at < ?`
	args := []any{olderThan.UTC().Format(timeLayout)}
	if campaignID > 0 {
		query += ` AND campaign_id = ?`
		args = append(args, campaignID)
	}
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("store: prune run states: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// CallRateSince counts the dial attempts of one campaign started at or after
// since, split by outcome. It is the historical fallback for the rate when no
// `run` is active: call_logs only receives a row when the call reaches its final
// state, so this is "attempts finished in the window", not "attempts in flight".
func (s *Store) CallRateSince(ctx context.Context, campaignID int64, since time.Time) (CallRate, error) {
	return s.CallRateWindow(ctx, campaignID, Window{Since: since})
}

// CallRateWindow is CallRateSince with both bounds of the window applied, so it
// answers "which outcomes did the attempts of this range end with". It backs the
// WINDOW block of the Overview and the historical fallback of the call rate.
func (s *Store) CallRateWindow(ctx context.Context, campaignID int64, w Window) (CallRate, error) {
	out := CallRate{Since: w.Since, ByOutcome: make(map[string]int)}
	where := make([]string, 0, 3)
	args := make([]any, 0, 3)
	where, args = w.clause("started_at", where, args)
	if campaignID > 0 {
		where = append(where, `campaign_id = ?`)
		args = append(args, campaignID)
	}
	query := `SELECT outcome, COUNT(*) FROM call_logs`
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	query += ` GROUP BY outcome`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return out, fmt.Errorf("store: call rate: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			outcome string
			n       int
		)
		if err := rows.Scan(&outcome, &n); err != nil {
			return out, err
		}
		out.ByOutcome[outcome] += n
		out.Total += n
	}
	return out, rows.Err()
}
