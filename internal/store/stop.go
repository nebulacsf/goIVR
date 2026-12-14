package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// This file owns the external stop channel: `goivr stop` writes a mark and the
// `run` of that campaign polls it, cancels its context and deletes the row.
//
// It is a table and not a signal because the two processes may not share a
// session, a container namespace or even a user; the SQLite file is the only
// thing they are guaranteed to share. One row per campaign is enough: two runs
// on the same campaign are already a misconfiguration that `run` warns about.

// StopRequest is a pending stop mark for one campaign.
type StopRequest struct {
	CampaignID  int64
	RequestedAt time.Time
	// RequestedBy identifies who asked for the stop (host, user or "cli"), and
	// Reason explains why. Both are informational: `run` only compares times.
	RequestedBy string
	Reason      string
}

// RequestStop writes (or refreshes) the stop mark of a campaign. It is
// idempotent: stopping an already-stopping campaign only refreshes the row, so
// `goivr stop` can be retried without side effects.
func (s *Store) RequestStop(ctx context.Context, campaignID int64, at time.Time, requestedBy, reason string) error {
	if campaignID <= 0 {
		return fmt.Errorf("store: stop request without campaign")
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO stop_request (campaign_id, requested_at, requested_by, reason)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT (campaign_id) DO UPDATE SET
		     requested_at = excluded.requested_at,
		     requested_by = excluded.requested_by,
		     reason       = excluded.reason`,
		campaignID, at.UTC().Format(timeLayout), requestedBy, reason)
	if err != nil {
		return fmt.Errorf("store: request stop: %w", err)
	}
	return nil
}

// StopRequestedSince reports whether a campaign has a stop mark newer than
// since. The cutoff is what keeps a mark from poisoning a later run: the run
// only obeys requests issued after it started, so a row left behind by a run
// that was killed is ignored (and cleaned up) instead of aborting the next one.
func (s *Store) StopRequestedSince(ctx context.Context, campaignID int64, since time.Time) (bool, error) {
	var requestedAt string
	err := s.db.QueryRowContext(ctx,
		`SELECT requested_at FROM stop_request WHERE campaign_id = ?`, campaignID).Scan(&requestedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: read stop request: %w", err)
	}
	at, err := time.Parse(timeLayout, requestedAt)
	if err != nil {
		// An unreadable timestamp cannot be compared, so it is treated as "no
		// request": a corrupt row must never stop a campaign.
		return false, nil
	}
	return at.After(since), nil
}

// ListStopRequests returns the pending stop marks, optionally filtered by
// campaign. A zero campaignID returns every campaign.
func (s *Store) ListStopRequests(ctx context.Context, campaignID int64) ([]StopRequest, error) {
	query := `SELECT campaign_id, requested_at, requested_by, reason FROM stop_request`
	args := make([]any, 0, 1)
	if campaignID > 0 {
		query += ` WHERE campaign_id = ?`
		args = append(args, campaignID)
	}
	query += ` ORDER BY requested_at DESC, campaign_id`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list stop requests: %w", err)
	}
	defer rows.Close()

	var out []StopRequest
	for rows.Next() {
		var (
			req         StopRequest
			requestedAt string
		)
		if err := rows.Scan(&req.CampaignID, &requestedAt, &req.RequestedBy, &req.Reason); err != nil {
			return nil, err
		}
		req.RequestedAt, _ = time.Parse(timeLayout, requestedAt)
		out = append(out, req)
	}
	return out, rows.Err()
}

// ClearStopRequest deletes the mark of a campaign. `run` calls it on both sides
// of its life: at startup to drop a mark nobody consumed, and on exit so the
// row it just obeyed cannot stop the next run.
func (s *Store) ClearStopRequest(ctx context.Context, campaignID int64) error {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM stop_request WHERE campaign_id = ?`, campaignID); err != nil {
		return fmt.Errorf("store: clear stop request: %w", err)
	}
	return nil
}
