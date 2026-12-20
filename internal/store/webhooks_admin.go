package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// This file is the administration side of the durable webhook outbox: what
// `goivr webhooks` lists, what `webhooks retry` re-queues and what
// `webhooks purge` deletes. The delivery path itself lives in store.go next to
// ClaimDueWebhooks; nothing here touches a row that a live dispatcher could
// claim right now (PENDING and SENDING are never rewritten behind its back).

// AllWebhookStates lists every state a webhook_queue row can be in, in the
// order of the lifecycle.
func AllWebhookStates() []string {
	return []string{WebhookPending, WebhookSending, WebhookSent, WebhookDead}
}

// ValidWebhookState reports whether s is a known webhook state.
func ValidWebhookState(s string) bool {
	for _, st := range AllWebhookStates() {
		if s == st {
			return true
		}
	}
	return false
}

// WebhookFilter narrows ListWebhookQueue. A zero CampaignID searches every
// campaign, an empty States slice every state, and a zero Limit falls back to
// the default page size. IncludePayload selects the payload column, which is
// deliberately left out of the normal listing because it can be large.
type WebhookFilter struct {
	CampaignID     int64
	States         []string
	Phone          string
	Limit          int
	IncludePayload bool
}

// ListWebhookQueue returns webhook_queue rows, most recent first, filtered by
// campaign, states and phone. It is the read behind `goivr webhooks`, the TUI
// panel and `lookup` (which delegates here through ListWebhookRows).
func (s *Store) ListWebhookQueue(ctx context.Context, f WebhookFilter) ([]WebhookRow, error) {
	where := make([]string, 0, 3)
	args := make([]any, 0, 6)
	if f.CampaignID > 0 {
		where = append(where, "w.campaign_id = ?")
		args = append(args, f.CampaignID)
	}
	if p := strings.TrimSpace(f.Phone); p != "" {
		where = append(where, "w.phone LIKE ?")
		args = append(args, "%"+p+"%")
	}
	if len(f.States) > 0 {
		marks := make([]string, 0, len(f.States))
		for _, st := range f.States {
			st = strings.ToUpper(strings.TrimSpace(st))
			if !ValidWebhookState(st) {
				return nil, fmt.Errorf("store: unknown webhook state %q (valid: %s)",
					st, strings.Join(AllWebhookStates(), ", "))
			}
			marks = append(marks, "?")
			args = append(args, st)
		}
		where = append(where, "w.state IN ("+strings.Join(marks, ",")+")")
	}
	payloadCol := "''"
	if f.IncludePayload {
		payloadCol = "w.payload"
	}
	q := `SELECT w.id, w.lead_id, w.campaign_id, w.list_id, w.list_name,
	             COALESCE(NULLIF(c.name, ''), w.campaign_name, ''), w.phone, w.url,
	             w.attempts, w.state, w.created_at, w.next_attempt_at, w.sent_at,
	             w.last_error, ` + payloadCol + `
	      FROM webhook_queue w LEFT JOIN campaigns c ON c.id = w.campaign_id`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY w.id DESC LIMIT ?"
	args = append(args, limitOrDefault(f.Limit, 50))

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list webhooks: %w", err)
	}
	defer rows.Close()

	var out []WebhookRow
	for rows.Next() {
		var (
			r       WebhookRow
			created string
			next    string
			sent    sql.NullString
		)
		if err := rows.Scan(&r.ID, &r.LeadID, &r.CampaignID, &r.ListID, &r.ListName, &r.CampaignName,
			&r.Phone, &r.URL, &r.Attempts, &r.State, &created, &next, &sent, &r.LastError, &r.Payload); err != nil {
			return nil, err
		}
		r.CreatedAt, _ = time.Parse(timeLayout, created)
		r.NextAttemptAt, _ = time.Parse(timeLayout, next)
		if sent.Valid && sent.String != "" {
			if t, err := time.Parse(timeLayout, sent.String); err == nil {
				r.SentAt = &t
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// WebhookRetryOptions selects the jobs RetryWebhooks puts back in the queue.
// The selection is always explicit: a campaign, a list of ids, or both. There
// is no "retry everything" default because the whole queue of a production
// database is not something a typo should be able to re-send.
type WebhookRetryOptions struct {
	CampaignID int64
	IDs        []int64
	DryRun     bool
}

// WebhookRetryResult is what `goivr webhooks retry` reports.
type WebhookRetryResult struct {
	// Selected counts every row the selection matched, whatever its state.
	Selected int
	// Retried counts the DEAD rows moved back to PENDING.
	Retried int64
	// Skipped counts selected rows that were not DEAD and were left alone
	// (SENT must not be delivered twice, PENDING is already queued).
	Skipped int
	Applied bool
}

// RetryWebhooks re-queues DEAD jobs: state back to PENDING, attempts reset to
// zero and next_attempt_at to now, so the next dispatcher pass picks them up.
// last_error is kept as the audit of why they died. Rows in any other state are
// counted and left untouched.
func (s *Store) RetryWebhooks(ctx context.Context, opts WebhookRetryOptions) (WebhookRetryResult, error) {
	var res WebhookRetryResult
	if opts.CampaignID <= 0 && len(opts.IDs) == 0 {
		return res, errors.New("store: refusing to retry the whole queue: select a campaign or a list of ids")
	}
	where := make([]string, 0, 2)
	args := make([]any, 0, len(opts.IDs)+2)
	if len(opts.IDs) > 0 {
		where = append(where, "id IN ("+idPlaceholders(len(opts.IDs))+")")
		for _, id := range opts.IDs {
			args = append(args, id)
		}
	}
	if opts.CampaignID > 0 {
		where = append(where, "campaign_id = ?")
		args = append(args, opts.CampaignID)
	}
	clause := " WHERE " + strings.Join(where, " AND ")

	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM webhook_queue`+clause, args...).Scan(&res.Selected); err != nil {
		return res, fmt.Errorf("store: count selected webhooks: %w", err)
	}
	deadArgs := append(append([]any{}, args...), WebhookDead)
	var dead int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM webhook_queue`+clause+` AND state = ?`, deadArgs...).Scan(&dead); err != nil {
		return res, fmt.Errorf("store: count dead webhooks: %w", err)
	}
	res.Skipped = res.Selected - dead
	if opts.DryRun {
		res.Retried = int64(dead)
		return res, nil
	}
	if dead == 0 {
		return res, nil
	}
	updateArgs := make([]any, 0, len(args)+2)
	updateArgs = append(updateArgs, WebhookPending, nowStr())
	updateArgs = append(updateArgs, args...)
	updateArgs = append(updateArgs, WebhookDead)
	r, err := s.db.ExecContext(ctx,
		`UPDATE webhook_queue SET state = ?, attempts = 0, next_attempt_at = ?`+clause+` AND state = ?`,
		updateArgs...)
	if err != nil {
		return res, fmt.Errorf("store: retry webhooks: %w", err)
	}
	n, _ := r.RowsAffected()
	res.Retried = n
	res.Applied = n > 0
	return res, nil
}

// WebhookPurgeOptions is the selection of `webhooks purge`. Only SENT and DEAD
// jobs may be purged: PENDING and SENDING belong to the live queue and deleting
// them would lose a lead's webhook.
type WebhookPurgeOptions struct {
	CampaignID int64
	States     []string
	OlderThan  time.Time
	DryRun     bool
}

// WebhookPurgeResult reports how many rows the purge found (or deleted) per
// state, which is what makes --dry-run honest.
type WebhookPurgeResult struct {
	ByState map[string]int
	Total   int
	Applied bool
}

// PurgeWebhooks deletes delivered or dead jobs created before OlderThan. The
// state filter is mandatory and cannot name PENDING or SENDING, and a zero
// OlderThan is refused: a purge is always bounded by both.
func (s *Store) PurgeWebhooks(ctx context.Context, opts WebhookPurgeOptions) (WebhookPurgeResult, error) {
	res := WebhookPurgeResult{ByState: map[string]int{}}
	if opts.OlderThan.IsZero() {
		return res, errors.New("store: purge needs an age cutoff (--older-than)")
	}
	states := opts.States
	if len(states) == 0 {
		states = []string{WebhookSent, WebhookDead}
	}
	clean := make([]string, 0, len(states))
	for _, st := range states {
		st = strings.ToUpper(strings.TrimSpace(st))
		switch st {
		case "":
			continue
		case WebhookPending, WebhookSending:
			return res, fmt.Errorf("store: %s jobs are never purged: they are still owed to a lead "+
				"(only SENT and DEAD may be deleted)", st)
		}
		if !ValidWebhookState(st) {
			return res, fmt.Errorf("store: unknown webhook state %q (valid: %s)",
				st, strings.Join(AllWebhookStates(), ", "))
		}
		clean = append(clean, st)
	}
	if len(clean) == 0 {
		return res, errors.New("store: purge needs at least one state (SENT or DEAD)")
	}

	cutoff := opts.OlderThan.UTC().Format(timeLayout)
	for _, st := range clean {
		args := []any{st, cutoff}
		where := ` WHERE state = ? AND created_at < ?`
		if opts.CampaignID > 0 {
			where += ` AND campaign_id = ?`
			args = append(args, opts.CampaignID)
		}
		if opts.DryRun {
			var n int
			if err := s.db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM webhook_queue`+where, args...).Scan(&n); err != nil {
				return res, fmt.Errorf("store: count purged webhooks: %w", err)
			}
			res.ByState[st] = n
			res.Total += n
			continue
		}
		r, err := s.db.ExecContext(ctx, `DELETE FROM webhook_queue`+where, args...)
		if err != nil {
			return res, fmt.Errorf("store: purge webhooks: %w", err)
		}
		n64, _ := r.RowsAffected()
		res.ByState[st] = int(n64)
		res.Total += int(n64)
	}
	res.Applied = !opts.DryRun && res.Total > 0
	return res, nil
}
