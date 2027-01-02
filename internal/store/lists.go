package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ListStatus is the lifecycle of an uploaded list inside a campaign.
//
//	ACTIVE    its PENDING leads are eligible for dialing
//	PAUSED    kept, temporarily not dialed; reversible with `lists activate`
//	ARCHIVED  kept for the record; terminal, and the normal end of a list
//	DELETING  transient mark written by the delete itself: the list is being
//	          removed right now and its leads are going with it
//
// Only ACTIVE matters to the dialer: ClaimPendingLeads filters on it, so
// pausing a list mid-run stops new claims without touching the calls in flight.
// DELETING has the same effect for free, which is what makes a long delete stop
// taking new work the moment it starts.
type ListStatus string

const (
	ListActive   ListStatus = "ACTIVE"
	ListPaused   ListStatus = "PAUSED"
	ListArchived ListStatus = "ARCHIVED"
	// ListDeleting is never set by `lists pause/activate/archive`: only
	// DeleteList writes it, and only to make a cascade that takes minutes
	// visible to every other reader while it runs. A list left in DELETING (the
	// delete died with the process) is still a normal list whose leads are still
	// there, and deleting it again finishes the job.
	ListDeleting ListStatus = "DELETING"
)

// AllListStatuses lists every list status in lifecycle order.
func AllListStatuses() []ListStatus {
	return []ListStatus{ListActive, ListPaused, ListArchived, ListDeleting}
}

// Valid reports whether s is a known list status.
func (s ListStatus) Valid() bool {
	for _, t := range AllListStatuses() {
		if s == t {
			return true
		}
	}
	return false
}

func listStatusList() string {
	all := AllListStatuses()
	names := make([]string, len(all))
	for i, st := range all {
		names[i] = string(st)
	}
	return strings.Join(names, ", ")
}

// List is one uploaded batch of leads inside a campaign. The name is unique
// only inside its campaign, so two campaigns may both have a "2026-06-01".
type List struct {
	ID           int64
	CampaignID   int64
	CampaignName string
	Name         string
	Status       ListStatus
	Source       string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// ListSummary is one row of `goivr lists`: the list plus its lead counters and
// how many calls were logged against it.
//
// Window is the outcome breakdown of the attempts of that list started inside
// the window the read was asked for, counted from call_logs; the embedded Stats
// stays the state of `leads`. They are two different facts and the callers pick
// per column, which is what lets the CLI keep printing the lifetime totals.
type ListSummary struct {
	List
	Stats
	Calls  int
	Window CallWindowStats
}

// ListDeleteImpact is what `lists delete` reports and what `--dry-run` prints:
// the rows that the delete removes (leads) and the rows that survive it
// (call_logs and webhook_queue, which are self-contained snapshots).
type ListDeleteImpact struct {
	ListID          int64
	ListName        string
	Leads           int
	Pending         int
	Interested      int
	Calls           int
	WebhooksPending int
}

// CreateList inserts a list inside a campaign. It fails if the campaign
// already has a list with that name.
func (s *Store) CreateList(ctx context.Context, campaignID int64, name, source string) (*List, error) {
	name = strings.TrimSpace(name)
	if campaignID <= 0 {
		return nil, errors.New("store: create list needs a campaign id")
	}
	if name == "" {
		return nil, errors.New("store: create list needs a name")
	}
	now := nowStr()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO lists (campaign_id, name, status, source, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		campaignID, name, string(ListActive), strings.TrimSpace(source), now, now)
	if err != nil {
		return nil, fmt.Errorf("store: create list %q in campaign %d: %w", name, campaignID, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}
	return s.ListByID(ctx, id)
}

// EnsureList returns the list called name inside a campaign, creating it ACTIVE
// when missing. This is the default target of `goivr import`, which is why the
// name the CLI falls back to is the campaign's own name: that is exactly the
// list the v4 -> v5 migration creates, so an existing database and a script that
// never passes --list keep landing on the same row.
func (s *Store) EnsureList(ctx context.Context, campaignID int64, name, source string) (*List, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("store: ensure list needs a name")
	}
	l, err := s.ListByName(ctx, campaignID, name)
	if err == nil {
		return l, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	now := nowStr()
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO lists (campaign_id, name, status, source, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (campaign_id, name) DO NOTHING`,
		campaignID, name, string(ListActive), strings.TrimSpace(source), now, now); err != nil {
		return nil, fmt.Errorf("store: ensure list %q: %w", name, err)
	}
	return s.ListByName(ctx, campaignID, name)
}

const listColumns = `l.id, l.campaign_id, c.name, l.name, l.status, l.source, l.created_at, l.updated_at`

// ListByID loads a list by primary key.
func (s *Store) ListByID(ctx context.Context, id int64) (*List, error) {
	return s.queryList(ctx, `SELECT `+listColumns+` FROM lists l
		JOIN campaigns c ON c.id = l.campaign_id WHERE l.id = ?`, id)
}

// ListByName loads a list of one campaign by its name.
func (s *Store) ListByName(ctx context.Context, campaignID int64, name string) (*List, error) {
	return s.queryList(ctx, `SELECT `+listColumns+` FROM lists l
		JOIN campaigns c ON c.id = l.campaign_id
		WHERE l.campaign_id = ? AND l.name = ?`, campaignID, strings.TrimSpace(name))
}

func (s *Store) queryList(ctx context.Context, query string, args ...any) (*List, error) {
	var (
		l         List
		status    string
		createdAt string
		updatedAt string
	)
	err := s.db.QueryRowContext(ctx, query, args...).
		Scan(&l.ID, &l.CampaignID, &l.CampaignName, &l.Name, &status, &l.Source, &createdAt, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	l.Status = ListStatus(status)
	l.CreatedAt, _ = time.Parse(timeLayout, createdAt)
	l.UpdatedAt, _ = time.Parse(timeLayout, updatedAt)
	return &l, nil
}

// ResolveList accepts a numeric id or a list name inside a campaign, which is
// how `--list` is read everywhere. A bare number that is not a list id of that
// campaign is retried as a name, so a list literally called "2026" still works.
func (s *Store) ResolveList(ctx context.Context, campaignID int64, ref string) (*List, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, errors.New("store: empty list reference")
	}
	if id, err := strconv.ParseInt(ref, 10, 64); err == nil {
		l, err := s.ListByID(ctx, id)
		if err == nil {
			if l.CampaignID != campaignID {
				return nil, fmt.Errorf("store: list %d belongs to campaign %q, not to campaign %d",
					l.ID, l.CampaignName, campaignID)
			}
			return l, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
	}
	l, err := s.ListByName(ctx, campaignID, ref)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("store: campaign %d has no list %q (see `goivr lists --campaign %s`)",
			campaignID, ref, ref)
	}
	return l, err
}

// ListRows returns every list of a campaign with its counters, newest last.
// The lead aggregate is one LEFT JOIN + GROUP BY and the call counter is a
// scalar subquery, the same shape ListCampaigns uses to keep the joins from
// multiplying each other's rows. That subquery is answered by
// idx_call_logs_list (list_id): without the index it is a full scan of
// call_logs per list, which is what made the LISTS block of the Overview expire
// while a run was filling the log.
func (s *Store) ListRows(ctx context.Context, campaignID int64) ([]ListSummary, error) {
	return s.ListRowsWindow(ctx, campaignID, Window{})
}

// ListRowsWindow is ListRows with the per-list call counter restricted to the
// attempts started inside the window; the lead counters stay as they are.
func (s *Store) ListRowsWindow(ctx context.Context, campaignID int64, w Window) ([]ListSummary, error) {
	callWhere := `cl.list_id = l.id`
	callArgs := make([]any, 0, 2)
	if since := w.SinceStamp(); since != "" {
		callWhere += ` AND cl.started_at >= ?`
		callArgs = append(callArgs, since)
	}
	if until := w.UntilStamp(); until != "" {
		callWhere += ` AND cl.started_at < ?`
		callArgs = append(callArgs, until)
	}
	q := `SELECT ` + listColumns + `,
	             COUNT(ld.id),
	             COALESCE(SUM(ld.state = ?), 0),
	             COALESCE(SUM(ld.state = ?), 0),
	             COALESCE(SUM(ld.state = ?), 0),
	             COALESCE(SUM(ld.state = ?), 0),
	             COALESCE(SUM(ld.state IN (?, ?, ?)), 0),
	             COALESCE(SUM(ld.state = ?), 0),
	             COALESCE(SUM(ld.state = ?), 0),
	             COALESCE(SUM(ld.state = ?), 0),
	             COALESCE(SUM(ld.state = ?), 0),
	             COALESCE(SUM(ld.state = ?), 0),
	             (SELECT COUNT(*) FROM call_logs cl WHERE ` + callWhere + `)
	      FROM lists l
	      JOIN campaigns c ON c.id = l.campaign_id
	      LEFT JOIN leads ld ON ld.list_id = l.id`
	args := make([]any, 0, 12+len(callArgs)+1)
	args = append(args,
		string(StatePending),
		string(StateDialing), string(StateRinging), string(StateInCall),
		string(StateDialing), string(StateRinging), string(StateInCall),
		string(StateInterested), string(StateAnswered), string(StateNoAnswer),
		string(StateBusy), string(StateFailed),
	)
	args = append(args, callArgs...)

	if campaignID > 0 {
		q += ` WHERE l.campaign_id = ?`
		args = append(args, campaignID)
	}
	q += ` GROUP BY l.id ORDER BY l.id`

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list rows: %w", err)
	}
	defer rows.Close()

	var out []ListSummary
	for rows.Next() {
		var (
			r         ListSummary
			status    string
			createdAt string
			updatedAt string
		)
		if err := rows.Scan(&r.ID, &r.CampaignID, &r.CampaignName, &r.Name, &status, &r.Source,
			&createdAt, &updatedAt,
			&r.Total, &r.Pending, &r.Dialing, &r.Ringing, &r.InCall, &r.InProgress,
			&r.Interested, &r.AnsweredNoDtm, &r.NoAnswer, &r.Busy, &r.Failed, &r.Calls); err != nil {
			return nil, err
		}
		r.Status = ListStatus(status)
		r.CreatedAt, _ = time.Parse(timeLayout, createdAt)
		r.UpdatedAt, _ = time.Parse(timeLayout, updatedAt)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// The windowed outcome breakdown is one grouped query for every list, the
	// same shape ListRowsWindow uses for the call counter: the lead counters
	// above are the live queue, this is the call_logs history of the range.
	st, err := s.OutcomeTotalsByList(ctx, campaignID, w)
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Window = st[out[i].ID]
	}
	return out, nil
}

// validateListStatusTarget rejects the two statuses that are not a valid
// destination for a status change: an unknown one, and DELETING, which only
// DeleteList writes.
func validateListStatusTarget(listID int64, status ListStatus) error {
	if status == ListDeleting {
		return fmt.Errorf(
			"store: list %d: DELETING is a transient mark written by `goivr lists delete` itself, not a status you can set",
			listID)
	}
	if !status.Valid() {
		return fmt.Errorf("store: unknown list status %q (valid: %s)", status, listStatusList())
	}
	return nil
}

// setListStatus applies the guards of a status change to one list and writes
// it. SetListStatus (one row) and SetListsStatus (a whole batch inside a
// transaction) both go through here, so the two cannot drift: DELETING stays
// unreachable as a destination, and a list whose delete is halfway through
// stays frozen. It reports whether the row actually changed.
func setListStatus(ctx context.Context, q dbTX, listID int64, status ListStatus) (bool, error) {
	var current string
	if err := q.QueryRowContext(ctx, `SELECT status FROM lists WHERE id = ?`, listID).Scan(&current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, ErrNotFound
		}
		return false, fmt.Errorf("store: set list %d status: %w", listID, err)
	}
	if ListStatus(current) == ListDeleting {
		return false, fmt.Errorf(
			"store: list %d is being deleted (status DELETING): wait for `goivr lists delete` to finish, "+
				"or run it again to complete an interrupted delete", listID)
	}
	res, err := q.ExecContext(ctx,
		`UPDATE lists SET status = ?, updated_at = ? WHERE id = ?`,
		string(status), nowStr(), listID)
	if err != nil {
		return false, fmt.Errorf("store: set list %d status: %w", listID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, ErrNotFound
	}
	return ListStatus(current) != status, nil
}

// SetListStatus moves a list to a new status and reports whether the row
// actually changed.
//
// DELETING is refused in both directions. Writing it would let an operator
// mark a list as going away without deleting it, and reading it out would let
// `lists activate` resurrect a list whose cascade is halfway through. The only
// way in is DeleteList and the only way out is that same delete finishing, so
// the message names the command that resolves the state instead of just
// refusing.
func (s *Store) SetListStatus(ctx context.Context, listID int64, status ListStatus) error {
	if err := validateListStatusTarget(listID, status); err != nil {
		return err
	}
	_, err := setListStatus(ctx, s.db, listID, status)
	return err
}

// SetListsStatus moves several lists in one transaction and returns the ids
// that actually changed, in the order they were given.
//
// The batch is all-or-nothing: the single transaction takes the write lock once
// instead of once per list, which is what keeps a status flip fast while a run
// is filling call_logs, and it means a guard that refuses one list (a DELETING
// row, an id that no longer exists) leaves every other list untouched instead
// of half the batch applied.
func (s *Store) SetListsStatus(ctx context.Context, ids []int64, status ListStatus) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if err := validateListStatusTarget(ids[0], status); err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: set %d list statuses: %w", len(ids), err)
	}
	defer func() { _ = tx.Rollback() }()

	changed := make([]int64, 0, len(ids))
	for _, id := range ids {
		did, err := setListStatus(ctx, tx, id, status)
		if err != nil {
			return nil, err
		}
		if did {
			changed = append(changed, id)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: set %d list statuses: %w", len(ids), err)
	}
	return changed, nil
}

// ListDeleteImpact counts what deleting a list would remove and what it would
// leave behind. It backs both `--dry-run` and the safety refusal.
func (s *Store) ListDeleteImpact(ctx context.Context, listID int64) (ListDeleteImpact, error) {
	imp := ListDeleteImpact{ListID: listID}
	var (
		status string
		name   string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT name, status FROM lists WHERE id = ?`, listID).Scan(&name, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return imp, ErrNotFound
	}
	if err != nil {
		return imp, fmt.Errorf("store: list %d impact: %w", listID, err)
	}
	imp.ListName = name
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*),
		        COALESCE(SUM(state = 'PENDING'), 0),
		        COALESCE(SUM(state = 'INTERESTED_1'), 0)
		   FROM leads WHERE list_id = ?`, listID).
		Scan(&imp.Leads, &imp.Pending, &imp.Interested); err != nil {
		return imp, fmt.Errorf("store: list %d impact: %w", listID, err)
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM call_logs WHERE list_id = ?),
		        (SELECT COUNT(*) FROM webhook_queue WHERE list_id = ? AND state IN (?, ?))`,
		listID, listID, WebhookPending, WebhookSending).
		Scan(&imp.Calls, &imp.WebhooksPending); err != nil {
		return imp, fmt.Errorf("store: list %d impact: %w", listID, err)
	}
	return imp, nil
}

// ListClearOptions is the selection of `import --replace`: which list is
// emptied, whether stale transient states may be discarded and whether the
// caller only wants the counts.
type ListClearOptions struct {
	ListID int64
	Force  bool
	DryRun bool
}

// ListClearResult is what ClearListLeads removed and what it kept. It mirrors
// ListDeleteImpact, minus the part about the list itself going away: the list
// survives a clear.
type ListClearResult struct {
	ListID          int64
	ListName        string
	Removed         int
	KeptInterested  int
	Transient       int
	Calls           int
	WebhooksPending int
	Applied         bool
}

// ClearListLeads empties the leads of one list so a fresh CSV can be imported
// into it under the same name, which is what `goivr import --replace` does
// before its insert loop.
//
// The list ROW is deliberately kept: call_logs.list_id and webhook_queue.list_id
// are plain columns with no foreign key, and deleting the row (DeleteList) is
// what leaves them pointing at an id that no longer exists. Clearing the leads
// instead keeps the id, the name, the status and the source of the list, so the
// audit trail keeps resolving and the next import lands on the same row.
//
// INTERESTED_1 leads are never deleted: they are what `export
// --only-interested` prints, and a callee who already pressed 1 must not be
// dialed (and sent a second webhook) because the list was reloaded. The DELETE
// carries `state <> 'INTERESTED_1'` for exactly that reason, and the ON
// CONFLICT (list_id, phone) DO NOTHING of the following import then treats a
// repeated phone as a duplicate instead of reviving it as PENDING.
//
// Leads in DIALING/RINGING/IN_CALL are claimed by a running dialer that holds
// them in memory: removing them would leave the call with no row to write its
// outcome into. That is refused unless Force is set, the same criterion
// ResetLeads applies.
func (s *Store) ClearListLeads(ctx context.Context, opts ListClearOptions) (ListClearResult, error) {
	res := ListClearResult{ListID: opts.ListID}
	if opts.ListID <= 0 {
		return res, errors.New("store: clear needs a list id")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }()

	err = tx.QueryRowContext(ctx, `SELECT name FROM lists WHERE id = ?`, opts.ListID).Scan(&res.ListName)
	if errors.Is(err, sql.ErrNoRows) {
		return res, ErrNotFound
	}
	if err != nil {
		return res, fmt.Errorf("store: clear list %d: %w", opts.ListID, err)
	}

	byState := map[LeadState]int{}
	rows, err := tx.QueryContext(ctx,
		`SELECT state, COUNT(*) FROM leads WHERE list_id = ? GROUP BY state`, opts.ListID)
	if err != nil {
		return res, fmt.Errorf("store: clear list %d breakdown: %w", opts.ListID, err)
	}
	total := 0
	for rows.Next() {
		var (
			st string
			n  int
		)
		if err := rows.Scan(&st, &n); err != nil {
			rows.Close()
			return res, err
		}
		byState[LeadState(st)] = n
		total += n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	res.KeptInterested = byState[StateInterested]
	res.Removed = total - res.KeptInterested
	for _, t := range TransientStates {
		res.Transient += byState[t]
	}

	// The audit counters are reported so the operator sees what a reload leaves
	// behind: call_logs and webhook_queue are never touched by a clear.
	if err := tx.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM call_logs WHERE list_id = ?),
		        (SELECT COUNT(*) FROM webhook_queue WHERE list_id = ? AND state IN (?, ?))`,
		opts.ListID, opts.ListID, WebhookPending, WebhookSending).
		Scan(&res.Calls, &res.WebhooksPending); err != nil {
		return res, fmt.Errorf("store: list %d clear audit counts: %w", opts.ListID, err)
	}

	if res.Transient > 0 && !opts.Force {
		return res, fmt.Errorf(
			"store: list %q has %d lead(s) in DIALING/RINGING/IN_CALL (a `goivr run` may be active): "+
				"stop it first with `goivr stop` or pass --force",
			res.ListName, res.Transient)
	}
	if opts.DryRun {
		return res, nil
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM leads WHERE list_id = ? AND state <> ?`,
		opts.ListID, string(StateInterested)); err != nil {
		return res, fmt.Errorf("store: clear list %q leads: %w", res.ListName, err)
	}
	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("store: clear list %q leads: %w", res.ListName, err)
	}
	res.Applied = true
	return res, nil
}

// DeleteList removes a list and, by the ON DELETE CASCADE on leads.list_id, its
// leads. call_logs and webhook_queue carry phone, name and list_id inside the
// row and hold no foreign key to leads, so the audit trail and the pending
// webhooks of the deleted list survive untouched.
//
// A list with INTERESTED_1 leads is refused unless force is set: those rows are
// what `export --only-interested` prints, and losing them silently would be the
// one data loss this delete can still cause.
//
// The cascade of a million leads takes minutes, and a statement that long is
// invisible to everybody else: the TUI, `goivr status` and `goivr lists` would
// keep showing the list with all its leads until it vanished. So the list is
// first marked DELETING, in its own autocommit statement, *before* the DELETE.
// In WAL a reader never blocks on a writer, so the mark is what other
// connections see while the cascade runs, and the side effects come free:
// ClaimPendingLeads filters `li.status = 'ACTIVE'` and the auto-reset only
// recycles ACTIVE lists, so a live dialer stops taking work from a list that is
// on its way out without a single change in the dialer.
//
// The DELETE itself stays one statement, hence one transaction: atomic. If it
// fails the mark stays behind (a list in DELETING whose leads are still there)
// and running the command again finishes the job, because nothing filters
// DELETING out of the lookup.
func (s *Store) DeleteList(ctx context.Context, listID int64, force bool) (ListDeleteImpact, error) {
	imp, err := s.ListDeleteImpact(ctx, listID)
	if err != nil {
		return imp, err
	}
	if imp.Interested > 0 && !force {
		return imp, fmt.Errorf(
			"store: list %q has %d INTERESTED_1 lead(s): deleting it removes them from `export --only-interested` "+
				"(their call_logs and pending webhooks are kept); archive it instead, or pass --force",
			imp.ListName, imp.Interested)
	}
	// Autocommit on purpose: inside the DELETE's transaction the mark would
	// become visible at the same instant the row disappears, which is the
	// problem this exists to solve.
	if _, err := s.db.ExecContext(ctx,
		`UPDATE lists SET status = ?, updated_at = ? WHERE id = ?`,
		string(ListDeleting), nowStr(), listID); err != nil {
		if isBusyErr(err) {
			return imp, fmt.Errorf(
				"store: mark list %q as DELETING: another writer is holding the database: retry in a moment (%w)",
				imp.ListName, err)
		}
		return imp, fmt.Errorf("store: mark list %q as DELETING: %w", imp.ListName, err)
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM lists WHERE id = ?`, listID)
	if err != nil {
		if isBusyErr(err) {
			return imp, fmt.Errorf(
				"store: delete list %q: another writer is holding the database: retry in a moment (%w)",
				imp.ListName, err)
		}
		return imp, fmt.Errorf("store: delete list %q: %w", imp.ListName, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return imp, ErrNotFound
	}
	return imp, nil
}

// isBusyErr reports whether err is SQLite telling us another connection holds
// the write lock. It is matched by message because the driver wraps the code in
// an error the store cannot type-assert portably; the two strings are the ones
// modernc.org/sqlite emits for the busy and locked classes.
func isBusyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy")
}

// ListStats aggregates the counters of one list. A zero listID means the whole
// campaign, which is what CampaignStats already returns.
func (s *Store) ListStats(ctx context.Context, listID int64) (Stats, error) {
	var st Stats
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*),
		        COALESCE(SUM(state = 'PENDING'), 0),
		        COALESCE(SUM(state = 'DIALING'), 0),
		        COALESCE(SUM(state = 'RINGING'), 0),
		        COALESCE(SUM(state = 'IN_CALL'), 0),
		        COALESCE(SUM(state IN ('DIALING','RINGING','IN_CALL')), 0),
		        COALESCE(SUM(state = 'INTERESTED_1'), 0),
		        COALESCE(SUM(state = 'ANSWERED_NO_DTMF'), 0),
		        COALESCE(SUM(state = 'NO_ANSWER'), 0),
		        COALESCE(SUM(state = 'BUSY'), 0),
		        COALESCE(SUM(state = 'FAILED'), 0)
		 FROM leads WHERE list_id = ?`, listID).
		Scan(&st.Total, &st.Pending, &st.Dialing, &st.Ringing, &st.InCall, &st.InProgress,
			&st.Interested, &st.AnsweredNoDtm, &st.NoAnswer, &st.Busy, &st.Failed)
	if err != nil {
		return st, fmt.Errorf("store: list stats: %w", err)
	}
	return st, nil
}

// PendingOutsideActiveLists counts the PENDING leads of a campaign that no run
// can claim because their list is PAUSED or ARCHIVED. Without that number a
// campaign with PENDING > 0 whose active lists are exhausted looks stuck.
func (s *Store) PendingOutsideActiveLists(ctx context.Context, campaignID int64) (total, parked int, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(l.state = 'PENDING'), 0),
		        COALESCE(SUM(l.state = 'PENDING' AND li.status <> 'ACTIVE'), 0)
		   FROM leads l
		   JOIN lists li ON li.id = l.list_id
		  WHERE l.campaign_id = ?`, campaignID).Scan(&total, &parked)
	if err != nil {
		return 0, 0, fmt.Errorf("store: pending by list status: %w", err)
	}
	return total, parked, nil
}

// ListOverlap is the answer to "would today's list call numbers that another
// ACTIVE list of the same campaign is already going to call?". Only other
// ACTIVE lists count: a paused or archived list is not dialed, so repeating its
// numbers is the normal way to give a non-contacted lead another chance.
type ListOverlap struct {
	Shared int      // CSV numbers already present in another ACTIVE list
	Lists  []string // names of those lists, sorted
}

// CountOverlapWithActiveLists compares the phones about to be imported against
// the leads of every other ACTIVE list of the campaign. It reports, it never
// blocks: whether calling the same number twice in a day is wrong is a business
// decision the operator makes, not something the store should enforce.
func (s *Store) CountOverlapWithActiveLists(ctx context.Context, campaignID, listID int64, phones []string) (ListOverlap, error) {
	var out ListOverlap
	if len(phones) == 0 {
		return out, nil
	}

	// The candidate set travels in chunks so the statement stays well below
	// SQLite's bound-parameter limit on a 100k-row CSV.
	const chunk = 400
	seen := make(map[string]struct{}, len(phones))
	listIDs := make(map[int64]struct{})
	for start := 0; start < len(phones); start += chunk {
		end := start + chunk
		if end > len(phones) {
			end = len(phones)
		}
		batch := phones[start:end]
		ph := make([]string, len(batch))
		args := make([]any, 0, len(batch)+2)
		args = append(args, campaignID, listID)
		for i, p := range batch {
			ph[i] = "?"
			args = append(args, p)
		}
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(
			`SELECT l.phone, l.list_id
			   FROM leads l JOIN lists li ON li.id = l.list_id
			  WHERE l.campaign_id = ? AND li.status = 'ACTIVE' AND l.list_id <> ?
			    AND l.phone IN (%s)`, strings.Join(ph, ",")), args...)
		if err != nil {
			return out, fmt.Errorf("store: count list overlap: %w", err)
		}
		for rows.Next() {
			var (
				phone  string
				listID int64
			)
			if err := rows.Scan(&phone, &listID); err != nil {
				rows.Close()
				return out, err
			}
			seen[phone] = struct{}{}
			listIDs[listID] = struct{}{}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return out, err
		}
	}
	out.Shared = len(seen)
	if len(listIDs) == 0 {
		return out, nil
	}

	ids := make([]any, 0, len(listIDs))
	ph := make([]string, 0, len(listIDs))
	for id := range listIDs {
		ph = append(ph, "?")
		ids = append(ids, id)
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(
		`SELECT name FROM lists WHERE id IN (%s) ORDER BY name`, strings.Join(ph, ",")), ids...)
	if err != nil {
		return out, fmt.Errorf("store: overlap list names: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return out, err
		}
		out.Lists = append(out.Lists, name)
	}
	return out, rows.Err()
}

// ActiveLists returns the ACTIVE lists of a campaign in dialing order, which is
// the order ClaimPendingLeads consumes them.
func (s *Store) ActiveLists(ctx context.Context, campaignID int64) ([]List, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+listColumns+` FROM lists l JOIN campaigns c ON c.id = l.campaign_id
		  WHERE l.campaign_id = ? AND l.status = 'ACTIVE' ORDER BY l.id`, campaignID)
	if err != nil {
		return nil, fmt.Errorf("store: active lists: %w", err)
	}
	defer rows.Close()
	var out []List
	for rows.Next() {
		var (
			l         List
			status    string
			createdAt string
			updatedAt string
		)
		if err := rows.Scan(&l.ID, &l.CampaignID, &l.CampaignName, &l.Name, &status, &l.Source,
			&createdAt, &updatedAt); err != nil {
			return nil, err
		}
		l.Status = ListStatus(status)
		l.CreatedAt, _ = time.Parse(timeLayout, createdAt)
		l.UpdatedAt, _ = time.Parse(timeLayout, updatedAt)
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) listHeadersWhere(ctx context.Context, where string, args ...any) ([]List, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+listColumns+` FROM lists l JOIN campaigns c ON c.id = l.campaign_id
		  WHERE `+where+` ORDER BY l.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list headers: %w", err)
	}
	defer rows.Close()
	var out []List
	for rows.Next() {
		var (
			l         List
			status    string
			createdAt string
			updatedAt string
		)
		if err := rows.Scan(&l.ID, &l.CampaignID, &l.CampaignName, &l.Name, &status, &l.Source,
			&createdAt, &updatedAt); err != nil {
			return nil, err
		}
		l.Status = ListStatus(status)
		l.CreatedAt, _ = time.Parse(timeLayout, createdAt)
		l.UpdatedAt, _ = time.Parse(timeLayout, updatedAt)
		out = append(out, l)
	}
	return out, rows.Err()
}

// ListHeaders returns the lists of a campaign, or of every campaign when
// campaignID is 0, in the same ORDER BY l.id as ListRows but without a single
// counter.
//
// It exists because the status commands (`lists pause/activate/archive`) only
// need ID, name and status to decide what to flip: reading them through ListRows
// made a one-row UPDATE wait behind the whole dashboard aggregate, which is the
// LEFT JOIN over leads plus a correlated call_logs count per list. A list status
// is a flag on the `lists` row and reading it must cost a scan of that table.
func (s *Store) ListHeaders(ctx context.Context, campaignID int64) ([]List, error) {
	if campaignID <= 0 {
		return s.listHeadersWhere(ctx, `1 = 1`)
	}
	return s.listHeadersWhere(ctx, `l.campaign_id = ?`, campaignID)
}
