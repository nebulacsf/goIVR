package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// This file holds the read/write surface behind the operator commands:
// `campaigns`, `leads`, `calls`, `lookup` (reporting) and `reset`/`set-state`
// (state changes). Nothing here deletes rows: call_logs and webhook_queue are
// the audit trail and stay intact across every reset.

// CampaignSummary is one row of `goivr campaigns`: the campaign row plus the
// lead counters, the number of dial attempts and the webhook queue depth.
type CampaignSummary struct {
	Campaign
	Stats
	Calls        int
	HooksPending int
	HooksDead    int
	// Configured is true once `goivr setup` has written a trunk, i.e. the
	// campaign is runnable. A campaign created by `import --create` is false.
	Configured bool
	// LastRunAt and LastRunStatus are the most recent row of `runs` for this
	// campaign: nil/empty when it never ran, which is what the LAST RUN column
	// of `goivr campaigns` prints.
	LastRunAt     *time.Time
	LastRunStatus string
	// Window is the outcome breakdown of the attempts started inside the window
	// the read was asked for. It is a field of its own instead of replacing the
	// Stats above because Stats is the state of `leads` (a live snapshot with no
	// timestamp to window on), while Window is the call_logs history: the CLI
	// keeps printing Stats and the TUI chooses the field per column.
	Window CallWindowStats
}

// LeadRow is a lead joined with the name of its campaign and of its list, so a
// report can show both without a second query.
type LeadRow struct {
	Lead
	CampaignName string
	ListName     string
}

// CallLogRow is one row of call_logs joined with the campaign name and the list
// name. Phone and LeadName come from the snapshot stored in the log row itself,
// not from a join with `leads`: the log has to stay readable after its list,
// and therefore its lead, was deleted. ExportCallLogs fills LeadName too so a
// dump needs no second query.
type CallLogRow struct {
	CallLog
	ID           int64
	CampaignName string
	ListName     string
	Phone        string
	LeadName     string
}

// WebhookRow is a webhook_queue row joined with the campaign name. The payload
// is deliberately not selected: it can be large and the audit rarely needs it.
// ListName comes from the snapshot in the row, so it survives the deletion of
// the list.
type WebhookRow struct {
	ID            int64
	LeadID        int64
	CampaignID    int64
	ListID        int64
	ListName      string
	CampaignName  string
	Phone         string
	URL           string
	Attempts      int
	State         string
	CreatedAt     time.Time
	NextAttemptAt time.Time
	SentAt        *time.Time
	LastError     string
	// Payload is only filled by ListWebhookQueue with IncludePayload: the
	// plain listing leaves it empty because it can be large.
	Payload string
}

// LeadFilter narrows ListLeads. A zero CampaignID means "any campaign" and a
// zero ListID means "every list of that campaign".
type LeadFilter struct {
	CampaignID int64
	ListID     int64
	States     []LeadState
	Phone      string // partial match against the stored number
	Limit      int
}

// CallLogFilter narrows ListCallLogs and ExportCallLogs. A zero CampaignID
// means "any campaign" and a zero ListID means "every list".
type CallLogFilter struct {
	CampaignID int64
	ListID     int64
	Phone      string // partial match against the stored number
	Outcome    string
	Since      string // inclusive lower bound, date or full timestamp
	Until      string // exclusive upper bound, date or full timestamp
	Limit      int    // ignored by ExportCallLogs: a dump is never truncated
}

// ResetOptions configures ResetLeads.
type ResetOptions struct {
	CampaignID        int64
	ListID            int64       // zero: every list of the campaign
	States            []LeadState // empty: every state but INTERESTED_1
	IncludeInterested bool        // also revert INTERESTED_1
	Force             bool        // proceed even with transient leads
	DryRun            bool        // count only, write nothing
}

// ResetResult is what `goivr reset` prints: the per-state breakdown of the
// rows that were (or would be) moved back to PENDING, plus the audit counters
// that the reset preserves.
type ResetResult struct {
	ByState         map[LeadState]int
	Total           int
	Kept            int // leads left untouched by this reset
	Transient       int // of Total, how many were DIALING/RINGING/IN_CALL
	CallLogs        int
	WebhooksPending int
	WebhooksDead    int
	Applied         bool
}

// ---------------------------------------------------------------------------
// Reporting
// ---------------------------------------------------------------------------

// CampaignNames maps campaign id to name. It reads only the `campaigns` table:
// commands that need to translate an id into a name (`goivr stop`) must not pay
// the whole-database aggregate of ListCampaigns to do it.
func (s *Store) CampaignNames(ctx context.Context) (map[int64]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name FROM campaigns`)
	if err != nil {
		return nil, fmt.Errorf("store: campaign names: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]string)
	for rows.Next() {
		var (
			id   int64
			name string
		)
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

// ListCampaigns returns every campaign with its lead counters. The lead
// aggregate is a single LEFT JOIN + GROUP BY; the call and webhook counters are
// scalar subqueries so the joins cannot multiply each other's rows.
//
// It aggregates every lead, call_log and webhook row of the whole database, so
// its cost grows with the largest campaign, not with the number of campaigns.
// It is meant for one-shot reads (`goivr campaigns`); a view that refreshes on
// a timer must cache the result (the TUI does, with campaignsCacheTTL) or read
// only CampaignNames when the counters are not the product.
func (s *Store) ListCampaigns(ctx context.Context) ([]CampaignSummary, error) {
	return s.ListCampaignsWindow(ctx, Window{})
}

// ListCampaignsWindow is ListCampaigns with the call counter restricted to the
// window: the CALLS column then answers "how many attempts ran in this range"
// while the lead counters keep being the current state of the queue, because
// `leads` stores no per-state timestamp to window on.
func (s *Store) ListCampaignsWindow(ctx context.Context, w Window) ([]CampaignSummary, error) {
	callsWhere, callsArgs := w.clause("cl.started_at", []string{"cl.campaign_id = c.id"}, nil)
	args := []any{
		string(StatePending),
		string(StateDialing), string(StateRinging), string(StateInCall),
		string(StateDialing), string(StateRinging), string(StateInCall),
		string(StateInterested), string(StateAnswered), string(StateNoAnswer),
		string(StateBusy), string(StateFailed),
	}
	args = append(args, callsArgs...)
	args = append(args, WebhookPending, WebhookSending, WebhookDead)
	rows, err := s.db.QueryContext(ctx,
		`SELECT c.id, c.name, c.trunk, c.context, c.exten, c.webhook_url, c.created_at,
		        c.trunk <> '',
		        COUNT(l.id),
		        COALESCE(SUM(l.state = ?), 0),
		        COALESCE(SUM(l.state = ?), 0),
		        COALESCE(SUM(l.state = ?), 0),
		        COALESCE(SUM(l.state = ?), 0),
		        COALESCE(SUM(l.state IN (?, ?, ?)), 0),
		        COALESCE(SUM(l.state = ?), 0),
		        COALESCE(SUM(l.state = ?), 0),
		        COALESCE(SUM(l.state = ?), 0),
		        COALESCE(SUM(l.state = ?), 0),
		        COALESCE(SUM(l.state = ?), 0),
		        (SELECT COUNT(*) FROM call_logs cl WHERE `+strings.Join(callsWhere, " AND ")+`),
		        (SELECT COUNT(*) FROM webhook_queue w WHERE w.campaign_id = c.id AND w.state IN (?, ?)),
		        (SELECT COUNT(*) FROM webhook_queue w WHERE w.campaign_id = c.id AND w.state = ?),
		        c.status,
		        (SELECT r.started_at FROM runs r WHERE r.campaign_id = c.id ORDER BY r.started_at DESC, r.id DESC LIMIT 1),
		        (SELECT r.status FROM runs r WHERE r.campaign_id = c.id ORDER BY r.started_at DESC, r.id DESC LIMIT 1)
		 FROM campaigns c
		 LEFT JOIN leads l ON l.campaign_id = c.id
		 GROUP BY c.id
		 ORDER BY c.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list campaigns: %w", err)
	}
	defer rows.Close()

	var out []CampaignSummary
	for rows.Next() {
		var (
			c         CampaignSummary
			ts        string
			status    string
			lastAt    sql.NullString
			lastState sql.NullString
		)
		if err := rows.Scan(&c.ID, &c.Name, &c.Trunk, &c.Context, &c.Exten, &c.WebhookURL, &ts,
			&c.Configured,
			&c.Total, &c.Pending, &c.Dialing, &c.Ringing, &c.InCall, &c.InProgress,
			&c.Interested, &c.AnsweredNoDtm, &c.NoAnswer, &c.Busy, &c.Failed,
			&c.Calls, &c.HooksPending, &c.HooksDead,
			&status, &lastAt, &lastState); err != nil {
			return nil, err
		}
		c.CreatedAt, _ = time.Parse(timeLayout, ts)
		c.Status = CampaignStatus(status)
		if c.Status == "" || !c.Status.Valid() {
			c.Status = CampaignStatusActive
		}
		if lastAt.Valid && lastAt.String != "" {
			if t, err := time.Parse(timeLayout, lastAt.String); err == nil {
				c.LastRunAt = &t
			}
		}
		c.LastRunStatus = lastState.String
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The windowed outcome breakdown is a second, single grouped query instead
	// of six scalar subqueries per campaign: the lead counters above are the
	// live queue, this is the call_logs history of the range. An open window
	// still fills the field, with the whole log as its range.
	st, err := s.OutcomeTotalsByCampaign(ctx, w)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Window = st[out[i].ID]
	}
	return out, nil
}

// CampaignShell is the identity of a campaign plus its last run: everything the
// root screen needs to draw its rows except the counters. It is what the first
// paint of the TUI is made of, so it deliberately runs no aggregate over `leads`,
// `call_logs` or `webhook_queue`: one row per campaign, two indexed scalar reads
// per row, and the numbers arrive later from ListCampaignsWindow.
type CampaignShell struct {
	Campaign
	Configured    bool
	LastRunAt     *time.Time
	LastRunStatus string
}

// CampaignShells reads every campaign without aggregating anything. The two
// subqueries on `runs` are index lookups (idx_runs_campaign_started), so the
// cost is proportional to the number of campaigns and not to the number of
// leads or calls.
func (s *Store) CampaignShells(ctx context.Context) ([]CampaignShell, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT c.id, c.name, c.trunk, c.context, c.exten, c.webhook_url, c.created_at,
		        c.trunk <> '', c.status,
		        (SELECT r.started_at FROM runs r WHERE r.campaign_id = c.id ORDER BY r.started_at DESC, r.id DESC LIMIT 1),
		        (SELECT r.status FROM runs r WHERE r.campaign_id = c.id ORDER BY r.started_at DESC, r.id DESC LIMIT 1)
		 FROM campaigns c
		 ORDER BY c.id`)
	if err != nil {
		return nil, fmt.Errorf("store: campaign shells: %w", err)
	}
	defer rows.Close()

	var out []CampaignShell
	for rows.Next() {
		var (
			c         CampaignShell
			ts        string
			status    string
			lastAt    sql.NullString
			lastState sql.NullString
		)
		if err := rows.Scan(&c.ID, &c.Name, &c.Trunk, &c.Context, &c.Exten, &c.WebhookURL, &ts,
			&c.Configured, &status, &lastAt, &lastState); err != nil {
			return nil, err
		}
		c.CreatedAt, _ = time.Parse(timeLayout, ts)
		c.Status = CampaignStatus(status)
		if c.Status == "" || !c.Status.Valid() {
			c.Status = CampaignStatusActive
		}
		if lastAt.Valid && lastAt.String != "" {
			if t, err := time.Parse(timeLayout, lastAt.String); err == nil {
				c.LastRunAt = &t
			}
		}
		c.LastRunStatus = lastState.String
		out = append(out, c)
	}
	return out, rows.Err()
}

// CallLogWatermark returns the highest call_logs id of the database. It is the
// freshness token the dashboards put in their cache keys, next to the window
// and the campaign: `SELECT MAX(id)` on an INTEGER PRIMARY KEY is a single
// b-tree lookup, so asking "did anything get logged since the last read" costs
// O(1) instead of the O(n) of recomputing the aggregate it guards.
//
// It is deliberately global instead of per campaign: one query answers for
// every screen, and a log written to another campaign only means one extra
// recomputation of a cached aggregate, never a wrong number. A zero answer
// means call_logs is empty.
func (s *Store) CallLogWatermark(ctx context.Context) (int64, error) {
	var id sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(id) FROM call_logs`).Scan(&id); err != nil {
		return 0, fmt.Errorf("store: call log watermark: %w", err)
	}
	return id.Int64, nil
}

func (s *Store) ListLeads(ctx context.Context, f LeadFilter) ([]LeadRow, error) {
	where := make([]string, 0, 3)
	args := make([]any, 0, 4)
	if f.CampaignID > 0 {
		where = append(where, "l.campaign_id = ?")
		args = append(args, f.CampaignID)
	}
	if phone := strings.TrimSpace(f.Phone); phone != "" {
		where = append(where, "l.phone LIKE ?")
		args = append(args, "%"+phone+"%")
	}
	if f.ListID > 0 {
		where = append(where, "l.list_id = ?")
		args = append(args, f.ListID)
	}
	if len(f.States) > 0 {
		ph := make([]string, len(f.States))
		for i, st := range f.States {
			ph[i] = "?"
			args = append(args, string(st))
		}
		where = append(where, fmt.Sprintf("l.state IN (%s)", strings.Join(ph, ",")))
	}
	q := `SELECT l.id, l.campaign_id, l.list_id, l.phone, l.name, l.state, l.attempts, l.last_uniqueid,
	             l.interested_at, l.updated_at, c.name, li.name
	      FROM leads l
	      JOIN campaigns c ON c.id = l.campaign_id
	      JOIN lists li ON li.id = l.list_id`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY l.id LIMIT ?"
	args = append(args, limitOrDefault(f.Limit, 50))

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list leads: %w", err)
	}
	defer rows.Close()

	var out []LeadRow
	for rows.Next() {
		r, err := scanLeadRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// LeadByID loads a single lead.
func (s *Store) LeadByID(ctx context.Context, id int64) (*Lead, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT l.id, l.campaign_id, l.list_id, li.name, l.phone, l.name, l.state, l.attempts,
		        l.last_uniqueid, l.interested_at, l.updated_at
		 FROM leads l JOIN lists li ON li.id = l.list_id WHERE l.id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("store: lead %d: %w", id, err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, ErrNotFound
	}
	return scanLead(rows)
}

// LeadsByPhone returns the leads whose stored number matches exactly. A zero
// campaignID searches every campaign.
func (s *Store) LeadsByPhone(ctx context.Context, campaignID int64, phone string) ([]Lead, error) {
	q := `SELECT l.id, l.campaign_id, l.list_id, li.name, l.phone, l.name, l.state, l.attempts,
	             l.last_uniqueid, l.interested_at, l.updated_at
	      FROM leads l JOIN lists li ON li.id = l.list_id
	      WHERE l.phone = ?`
	args := []any{strings.TrimSpace(phone)}
	if campaignID > 0 {
		q += " AND campaign_id = ?"
		args = append(args, campaignID)
	}
	q += " ORDER BY id"
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: leads by phone: %w", err)
	}
	defer rows.Close()
	var out []Lead
	for rows.Next() {
		l, err := scanLead(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *l)
	}
	return out, rows.Err()
}

// ListCallLogs returns dial attempts, most recent first.
func (s *Store) ListCallLogs(ctx context.Context, f CallLogFilter) ([]CallLogRow, error) {
	where := make([]string, 0, 4)
	args := make([]any, 0, 5)
	if f.CampaignID > 0 {
		where = append(where, "cl.campaign_id = ?")
		args = append(args, f.CampaignID)
	}
	if phone := strings.TrimSpace(f.Phone); phone != "" {
		where = append(where, "cl.phone LIKE ?")
		args = append(args, "%"+phone+"%")
	}
	if f.ListID > 0 {
		where = append(where, "cl.list_id = ?")
		args = append(args, f.ListID)
	}
	if outcome := strings.TrimSpace(f.Outcome); outcome != "" {
		where = append(where, "cl.outcome = ?")
		args = append(args, strings.ToUpper(outcome))
	}
	if since := normalizeSince(f.Since); since != "" {
		where = append(where, "cl.started_at >= ?")
		args = append(args, since)
	}
	if until := normalizeUntil(f.Until); until != "" {
		where = append(where, "cl.started_at < ?")
		args = append(args, until)
	}
	// Phone and name come from the snapshot stored in the log row, not from a
	// join with `leads`: the log must stay readable after its list, and
	// therefore its lead, was deleted.
	q := `SELECT cl.id, cl.campaign_id, cl.list_id, cl.lead_id, cl.phone, cl.name, cl.action_id,
	             cl.uniqueid, cl.outcome, cl.hangup_cause, cl.started_at, cl.finished_at,
	             COALESCE(NULLIF(c.name, ''), cl.campaign_name, ''), COALESCE(li.name, '')
	      FROM call_logs cl
	      LEFT JOIN campaigns c ON c.id = cl.campaign_id
	      LEFT JOIN lists li ON li.id = cl.list_id`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY cl.started_at DESC, cl.id DESC LIMIT ?"
	args = append(args, limitOrDefault(f.Limit, 100))

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list call logs: %w", err)
	}
	defer rows.Close()

	var out []CallLogRow
	for rows.Next() {
		var (
			r        CallLogRow
			started  string
			finished string
		)
		if err := rows.Scan(&r.ID, &r.CampaignID, &r.ListID, &r.LeadID, &r.Phone, &r.LeadName, &r.ActionID,
			&r.Uniqueid, &r.Outcome, &r.HangupCause, &started, &finished,
			&r.CampaignName, &r.ListName); err != nil {
			return nil, err
		}
		r.StartedAt, _ = time.Parse(timeLayout, started)
		r.FinishedAt, _ = time.Parse(timeLayout, finished)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ExportCallLogs returns every dial attempt matching the filter, oldest first
// and with no row cap: it backs `goivr export --since/--until`, the bulk dump
// an external pipeline consumes. Unlike ListCallLogs it never truncates
// (CallLogFilter.Limit is ignored) and orders by insertion id, so the file is
// chronological and stable. Only CampaignID, Since and Until narrow the dump;
// a zero CampaignID crosses every campaign.
func (s *Store) ExportCallLogs(ctx context.Context, f CallLogFilter) ([]CallLogRow, error) {
	where := make([]string, 0, 3)
	args := make([]any, 0, 4)
	if f.CampaignID > 0 {
		where = append(where, "cl.campaign_id = ?")
		args = append(args, f.CampaignID)
	}
	if f.ListID > 0 {
		where = append(where, "cl.list_id = ?")
		args = append(args, f.ListID)
	}
	if since := normalizeSince(f.Since); since != "" {
		where = append(where, "cl.started_at >= ?")
		args = append(args, since)
	}
	if until := normalizeUntil(f.Until); until != "" {
		where = append(where, "cl.started_at < ?")
		args = append(args, until)
	}
	q := `SELECT cl.id, cl.campaign_id, cl.list_id, cl.lead_id, cl.phone, cl.name, cl.action_id,
	             cl.uniqueid, cl.outcome, cl.hangup_cause, cl.started_at, cl.finished_at,
	             COALESCE(NULLIF(c.name, ''), cl.campaign_name, ''), COALESCE(li.name, '')
	      FROM call_logs cl
	      LEFT JOIN campaigns c ON c.id = cl.campaign_id
	      LEFT JOIN lists li ON li.id = cl.list_id`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY cl.id"

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: export call logs: %w", err)
	}
	defer rows.Close()

	var out []CallLogRow
	for rows.Next() {
		var (
			r        CallLogRow
			started  string
			finished string
		)
		if err := rows.Scan(&r.ID, &r.CampaignID, &r.ListID, &r.LeadID, &r.Phone, &r.LeadName, &r.ActionID,
			&r.Uniqueid, &r.Outcome, &r.HangupCause, &started, &finished,
			&r.CampaignName, &r.ListName); err != nil {
			return nil, err
		}
		r.StartedAt, _ = time.Parse(timeLayout, started)
		r.FinishedAt, _ = time.Parse(timeLayout, finished)
		out = append(out, r)
	}
	return out, rows.Err()
}

// HangupCauseStat is one row of the "why did calls fail" ranking: the Asterisk
// hangup cause and how many attempts ended with it.
type HangupCauseStat struct {
	Value string
	Count int
}

// CallWindowStats is the outcome breakdown of the attempts started inside a
// window, counted from call_logs rather than from `leads`: the log is a
// self-contained snapshot, so these numbers survive `lists delete` and a lead
// reset, which is exactly what a windowed report has to do.
//
// Answered is kept as Pressed1 + AnsweredNoDtm so the ASR and the conversion
// ratio have one number to divide by, and the two halves stay explicit so the
// view never has to recompute one of them by subtraction.
//
// Failed is the remainder over Total: a row whose outcome is empty or
// ORIGINATE_REJECTED never reached a callee, so it is a failure and not a
// bucket of its own.
type CallWindowStats struct {
	Total         int
	Pressed1      int // INTERESTED_1
	AnsweredNoDtm int // ANSWERED_NO_DTMF
	Answered      int // Pressed1 + AnsweredNoDtm
	NoAnswer      int
	Busy          int
	Failed        int
}

// windowStatsFromOutcomes turns one (outcome -> count) grouping into the
// breakdown the dashboards print. Every windowed read funnels through it, so the
// campaign, list and overview numbers cannot disagree on what counts as what.
func windowStatsFromOutcomes(total int, byOutcome map[string]int) CallWindowStats {
	st := CallWindowStats{Total: total}
	st.Pressed1 = byOutcome[string(StateInterested)]
	st.AnsweredNoDtm = byOutcome[string(StateAnswered)]
	st.Answered = st.Pressed1 + st.AnsweredNoDtm
	st.NoAnswer = byOutcome[string(StateNoAnswer)]
	st.Busy = byOutcome[string(StateBusy)]
	st.Failed = st.Total - st.Answered - st.NoAnswer - st.Busy
	if st.Failed < 0 {
		st.Failed = 0
	}
	return st
}

// OutcomeTotalsByCampaign aggregates call_logs inside the window, grouped by
// campaign and outcome. One grouped query serves every campaign of the table
// instead of six scalar subqueries per row, which is exactly the shape that
// multiplies the cost: idx_call_logs_campaign_started answers it as a single
// index scan.
func (s *Store) OutcomeTotalsByCampaign(ctx context.Context, w Window) (map[int64]CallWindowStats, error) {
	return s.outcomeTotals(ctx, "campaign_id", 0, w)
}

// OutcomeTotalsByList is the per-list counterpart of OutcomeTotalsByCampaign. A
// zero campaignID covers every campaign.
func (s *Store) OutcomeTotalsByList(ctx context.Context, campaignID int64, w Window) (map[int64]CallWindowStats, error) {
	return s.outcomeTotals(ctx, "list_id", campaignID, w)
}

// outcomeTotals groups call_logs by (keyColumn, outcome) and folds each group
// into a CallWindowStats. Totals are accumulated per key so Failed can be
// computed as the remainder once every outcome of that key is known.
func (s *Store) outcomeTotals(ctx context.Context, keyColumn string, campaignID int64, w Window) (map[int64]CallWindowStats, error) {
	where := make([]string, 0, 3)
	args := make([]any, 0, 3)
	where, args = w.clause("started_at", where, args)
	if campaignID > 0 {
		where = append(where, `campaign_id = ?`)
		args = append(args, campaignID)
	}
	q := `SELECT ` + keyColumn + `, outcome, COUNT(*) FROM call_logs`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` GROUP BY ` + keyColumn + `, outcome`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: outcome totals: %w", err)
	}
	defer rows.Close()

	totals := make(map[int64]int)
	byOutcome := make(map[int64]map[string]int)
	for rows.Next() {
		var (
			key     int64
			outcome string
			n       int
		)
		if err := rows.Scan(&key, &outcome, &n); err != nil {
			return nil, err
		}
		totals[key] += n
		group := byOutcome[key]
		if group == nil {
			group = make(map[string]int)
			byOutcome[key] = group
		}
		group[outcome] += n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make(map[int64]CallWindowStats, len(totals))
	for key, total := range totals {
		out[key] = windowStatsFromOutcomes(total, byOutcome[key])
	}
	return out, nil
}

// CallWindowStatsFor aggregates call_logs by outcome inside the window. The
// outcomes are the lead states stored in call_logs.outcome, plus the
// ORIGINATE_REJECTED rows of a rejected dial; a rejected attempt counts as a
// failure, because the lead never reached a callee.
func (s *Store) CallWindowStatsFor(ctx context.Context, campaignID int64, w Window) (CallWindowStats, error) {
	rate, err := s.CallRateWindow(ctx, campaignID, w)
	if err != nil {
		return CallWindowStats{}, err
	}
	return windowStatsFromOutcomes(rate.Total, rate.ByOutcome), nil
}

// TopHangupCauses ranks the hangup causes of a campaign, most frequent first.
// It is what tells a dirty lead list (a dominant CAUSE 1 / unallocated number)
// apart from a saturated trunk (a burst of CAUSE 34 / congestion), which is the
// difference between fixing the data and fixing the carrier.
//
// The empty cause is labelled "(none)" instead of being dropped: a run that
// gains final states without a Hangup (a rejected Originate, the shutdown
// watchdog) would otherwise hide half of the story.
//
// The aggregate covers every call_log row of the campaign, and
// idx_call_logs_campaign_cause (campaign_id, hangup_cause) makes it an
// index-only scan. It is still a whole-table aggregate, so a caller that
// refreshes on a timer (the dashboards) must cache the result instead of
// issuing it on every tick: with a run dialing, the table grows while it reads.
func (s *Store) TopHangupCauses(ctx context.Context, campaignID int64, limit int) ([]HangupCauseStat, error) {
	return s.TopHangupCausesWindow(ctx, campaignID, limit, Window{})
}

// TopHangupCausesWindow is TopHangupCauses restricted to the call_logs started
// inside the window, so the ranking describes the same attempts as the other
// windowed counters instead of the whole history.
func (s *Store) TopHangupCausesWindow(ctx context.Context, campaignID int64, limit int, w Window) ([]HangupCauseStat, error) {
	if limit <= 0 {
		limit = 3
	}
	where := make([]string, 0, 3)
	args := make([]any, 0, 4)
	if campaignID > 0 {
		where = append(where, `campaign_id = ?`)
		args = append(args, campaignID)
	}
	where, args = w.clause("started_at", where, args)
	q := `SELECT hangup_cause, COUNT(*) AS n FROM call_logs`
	if len(where) > 0 {
		q += ` WHERE ` + strings.Join(where, " AND ")
	}
	q += ` GROUP BY hangup_cause ORDER BY n DESC, hangup_cause LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: top hangup causes: %w", err)
	}
	defer rows.Close()

	var out []HangupCauseStat
	for rows.Next() {
		var (
			value string
			n     int
		)
		if err := rows.Scan(&value, &n); err != nil {
			return nil, err
		}
		if strings.TrimSpace(value) == "" {
			value = "(none)"
		}
		out = append(out, HangupCauseStat{Value: value, Count: n})
	}
	return out, rows.Err()
}

// ListWebhookRows returns webhook_queue rows, most recent first. A zero
// campaignID searches every campaign.
func (s *Store) ListWebhookRows(ctx context.Context, campaignID int64, phone string, limit int) ([]WebhookRow, error) {
	where := make([]string, 0, 2)
	args := make([]any, 0, 3)
	if campaignID > 0 {
		where = append(where, "w.campaign_id = ?")
		args = append(args, campaignID)
	}
	if p := strings.TrimSpace(phone); p != "" {
		where = append(where, "w.phone LIKE ?")
		args = append(args, "%"+p+"%")
	}
	q := `SELECT w.id, w.lead_id, w.campaign_id, w.list_id, w.list_name,
	             COALESCE(NULLIF(c.name, ''), w.campaign_name, ''), w.phone, w.url,
	             w.attempts, w.state, w.created_at, w.next_attempt_at, w.sent_at, w.last_error
	      FROM webhook_queue w LEFT JOIN campaigns c ON c.id = w.campaign_id`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY w.id DESC LIMIT ?"
	args = append(args, limitOrDefault(limit, 50))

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
			&r.Phone, &r.URL, &r.Attempts, &r.State, &created, &next, &sent, &r.LastError); err != nil {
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

// ---------------------------------------------------------------------------
// State changes
// ---------------------------------------------------------------------------

// ResetLeads moves leads of a campaign back to PENDING so the next `run`
// dials them again. By default INTERESTED_1 is preserved: a callee who already
// pressed 1 must not be called (and sent a second webhook) by accident.
//
// Only leads.state and leads.updated_at change. attempts, last_uniqueid and
// interested_at are history, and call_logs / webhook_queue are never touched.
func (s *Store) ResetLeads(ctx context.Context, opts ResetOptions) (ResetResult, error) {
	var res ResetResult
	if opts.CampaignID <= 0 {
		return res, errors.New("store: reset needs a campaign id")
	}
	states, err := opts.resetStates()
	if err != nil {
		return res, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }()

	placeholders := make([]string, len(states))
	inArgs := make([]any, 0, len(states)+2)
	inArgs = append(inArgs, opts.CampaignID)
	for i, st := range states {
		placeholders[i] = "?"
		inArgs = append(inArgs, string(st))
	}
	where := fmt.Sprintf("campaign_id = ? AND state IN (%s)", strings.Join(placeholders, ","))
	if opts.ListID > 0 {
		where += " AND list_id = ?"
		inArgs = append(inArgs, opts.ListID)
	}

	res.ByState = make(map[LeadState]int, len(states))
	rows, err := tx.QueryContext(ctx,
		`SELECT state, COUNT(*) FROM leads WHERE `+where+` GROUP BY state`, inArgs...)
	if err != nil {
		return res, fmt.Errorf("store: reset breakdown: %w", err)
	}
	for rows.Next() {
		var (
			st string
			n  int
		)
		if err := rows.Scan(&st, &n); err != nil {
			rows.Close()
			return res, err
		}
		res.ByState[LeadState(st)] = n
		res.Total += n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	for _, t := range TransientStates {
		res.Transient += res.ByState[t]
	}

	keptPlaceholders := make([]string, len(states))
	keptArgs := make([]any, 0, len(states)+2)
	keptArgs = append(keptArgs, opts.CampaignID)
	for i, st := range states {
		keptPlaceholders[i] = "?"
		keptArgs = append(keptArgs, string(st))
	}
	keptWhere := `campaign_id = ? AND state NOT IN (` + strings.Join(keptPlaceholders, ",") + `)`
	if opts.ListID > 0 {
		keptWhere += ` AND list_id = ?`
		keptArgs = append(keptArgs, opts.ListID)
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM leads WHERE `+keptWhere, keptArgs...).Scan(&res.Kept); err != nil {
		return res, fmt.Errorf("store: reset kept count: %w", err)
	}
	// The audit counters are campaign-wide on purpose: they tell the operator
	// what a reset preserved, and call_logs/webhook_queue outlive both leads and
	// lists, so they are never narrowed by a list-scoped reset.
	if err := tx.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM call_logs WHERE campaign_id = ?),
		        (SELECT COUNT(*) FROM webhook_queue WHERE campaign_id = ? AND state IN (?, ?)),
		        (SELECT COUNT(*) FROM webhook_queue WHERE campaign_id = ? AND state = ?)`,
		opts.CampaignID, opts.CampaignID, WebhookPending, WebhookSending,
		opts.CampaignID, WebhookDead).
		Scan(&res.CallLogs, &res.WebhooksPending, &res.WebhooksDead); err != nil {
		return res, fmt.Errorf("store: reset audit counts: %w", err)
	}

	if res.Total == 0 {
		return res, nil
	}
	// A lead in DIALING/RINGING/IN_CALL is claimed by a running dialer: the
	// process holds it in memory, so flipping it to PENDING would dial it (and
	// enqueue its webhook) twice. Refuse unless the operator is certain.
	if res.Transient > 0 && !opts.Force {
		return res, fmt.Errorf(
			"store: %d lead(s) of campaign %d are DIALING/RINGING/IN_CALL (a `goivr run` may be active); "+
				"stop it first or pass --force", res.Transient, opts.CampaignID)
	}
	if opts.DryRun {
		return res, nil
	}

	updateArgs := make([]any, 0, len(inArgs)+2)
	updateArgs = append(updateArgs, string(StatePending), nowStr())
	updateArgs = append(updateArgs, inArgs...)
	if _, err := tx.ExecContext(ctx,
		`UPDATE leads SET state = ?, updated_at = ? WHERE `+where, updateArgs...); err != nil {
		return res, fmt.Errorf("store: reset leads: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return res, err
	}
	res.Applied = true
	return res, nil
}

// resetStates resolves the states ResetLeads may revert, dropping INTERESTED_1
// unless the caller asked for it.
func (o ResetOptions) resetStates() ([]LeadState, error) {
	candidates := o.States
	explicit := len(candidates) > 0
	if !explicit {
		candidates = AllLeadStates()
	}
	out := make([]LeadState, 0, len(candidates))
	for _, st := range candidates {
		if !st.Valid() {
			return nil, fmt.Errorf("store: unknown lead state %q (valid: %s)", st, stateList())
		}
		// PENDING is the target of the reset: counting it as "moved" would
		// inflate the report and rewrite updated_at for no reason.
		if st == StatePending {
			continue
		}
		if st == StateInterested && !o.IncludeInterested {
			continue
		}
		out = append(out, st)
	}
	if len(out) == 0 {
		if explicit {
			return nil, fmt.Errorf("store: nothing to reset: the selected states are already PENDING " +
				"(or INTERESTED_1 without --include-interested)")
		}
		return nil, fmt.Errorf("store: nothing to reset: pass --include-interested to reset " +
			"INTERESTED_1 leads as well")
	}
	return out, nil
}

// SetLeadState forces a lead into a state chosen by the operator. Transient
// states are rejected: they belong to the AMI correlator, which is the only
// writer that knows whether a channel is still up.
func (s *Store) SetLeadState(ctx context.Context, leadID int64, state LeadState) error {
	if !state.Valid() {
		return fmt.Errorf("store: unknown lead state %q (valid: %s)", state, stateList())
	}
	for _, t := range TransientStates {
		if state == t {
			return fmt.Errorf("store: %s cannot be set manually: it is owned by the AMI correlator "+
				"(pick PENDING, INTERESTED_1, ANSWERED_NO_DTMF, NO_ANSWER, BUSY or FAILED)", state)
		}
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE leads SET state = ?, updated_at = ? WHERE id = ?`, string(state), nowStr(), leadID)
	if err != nil {
		return fmt.Errorf("store: set lead %d state: %w", leadID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// AllLeadStates lists every known lead state in lifecycle order. It is the
// enumeration used by the CLI to parse --state and to print breakdowns.
func AllLeadStates() []LeadState {
	return []LeadState{
		StatePending, StateDialing, StateRinging, StateInCall, StateInterested,
		StateAnswered, StateNoAnswer, StateBusy, StateFailed,
	}
}

func stateList() string {
	all := AllLeadStates()
	names := make([]string, len(all))
	for i, st := range all {
		names[i] = string(st)
	}
	return strings.Join(names, ", ")
}

// normalizeSince turns a date or a full timestamp into the storage layout so
// the comparison stays a plain string comparison in SQLite.
func normalizeSince(raw string) string {
	raw = strings.TrimSpace(raw)
	switch len(raw) {
	case 0:
		return ""
	case 10: // YYYY-MM-DD
		return raw + "T00:00:00Z"
	default:
		return raw
	}
}

// normalizeUntil turns a date or a full timestamp into the exclusive upper
// bound of the storage layout. A bare YYYY-MM-DD means the whole day, so it
// becomes the next day's midnight; a full timestamp is used exactly as given.
func normalizeUntil(raw string) string {
	raw = strings.TrimSpace(raw)
	switch len(raw) {
	case 0:
		return ""
	case 10: // YYYY-MM-DD: the day after, exclusive
		day, err := time.Parse("2006-01-02", raw)
		if err != nil {
			return raw
		}
		return day.AddDate(0, 0, 1).Format("2006-01-02") + "T00:00:00Z"
	default:
		return raw
	}
}

func limitOrDefault(limit, def int) int {
	if limit <= 0 {
		return def
	}
	return limit
}

func scanLeadRow(rows *sql.Rows) (*LeadRow, error) {
	var (
		r   LeadRow
		st  string
		iat sql.NullString
		upd string
	)
	if err := rows.Scan(&r.ID, &r.CampaignID, &r.ListID, &r.Phone, &r.Name, &st, &r.Attempts,
		&r.LastUniqueid, &iat, &upd, &r.CampaignName, &r.ListName); err != nil {
		return nil, err
	}
	r.State = LeadState(st)
	r.UpdatedAt, _ = time.Parse(timeLayout, upd)
	if iat.Valid && iat.String != "" {
		if t, err := time.Parse(timeLayout, iat.String); err == nil {
			r.InterestedAt = &t
		}
	}
	return &r, nil
}
