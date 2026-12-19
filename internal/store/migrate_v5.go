package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// This file holds the v4 -> v5 migration, which is the campaign/list split.
//
// It cannot be expressed with ALTER TABLE: SQLite has no DROP CONSTRAINT, so
// moving the dedup key of `leads` from (campaign_id, phone) to (list_id, phone)
// and dropping the cascading foreign keys of `call_logs` / `webhook_queue`
// both require rebuilding the table. The rebuild is the documented 12-step
// procedure (create the new shape, copy, drop, rename) run inside one
// transaction with `foreign_keys` OFF on a dedicated connection, because
// PRAGMA foreign_keys is a no-op inside a transaction.

// dbTX is the subset of *sql.DB and *sql.Tx the migration needs, so the same
// statements run inside the rebuild transaction and outside it.
type dbTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// v5 table shapes. Keep them in sync with schema.sql: the migration builds the
// same constraints under a temporary name, which is then renamed into place.
const (
	leadsV5DDL = `CREATE TABLE leads__v5 (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    campaign_id   INTEGER NOT NULL REFERENCES campaigns (id) ON DELETE CASCADE,
    list_id       INTEGER NOT NULL REFERENCES lists (id) ON DELETE CASCADE,
    phone         TEXT    NOT NULL,
    name          TEXT    NOT NULL DEFAULT '',
    state         TEXT    NOT NULL DEFAULT 'PENDING',
    attempts      INTEGER NOT NULL DEFAULT 0,
    last_uniqueid TEXT    NOT NULL DEFAULT '',
    interested_at TEXT,
    updated_at    TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    UNIQUE (list_id, phone)
)`

	callLogsV5DDL = `CREATE TABLE call_logs__v5 (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    campaign_id  INTEGER NOT NULL REFERENCES campaigns (id) ON DELETE CASCADE,
    list_id      INTEGER NOT NULL DEFAULT 0,
    lead_id      INTEGER NOT NULL DEFAULT 0,
    phone        TEXT    NOT NULL DEFAULT '',
    name         TEXT    NOT NULL DEFAULT '',
    action_id    TEXT    NOT NULL DEFAULT '',
    uniqueid     TEXT    NOT NULL DEFAULT '',
    outcome      TEXT    NOT NULL DEFAULT '',
    hangup_cause TEXT    NOT NULL DEFAULT '',
    started_at   TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    finished_at  TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
)`

	webhookQueueV5DDL = `CREATE TABLE webhook_queue__v5 (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    lead_id         INTEGER NOT NULL DEFAULT 0,
    campaign_id     INTEGER NOT NULL REFERENCES campaigns (id) ON DELETE CASCADE,
    list_id         INTEGER NOT NULL DEFAULT 0,
    list_name       TEXT    NOT NULL DEFAULT '',
    phone           TEXT    NOT NULL,
    url             TEXT    NOT NULL DEFAULT '',
    payload         TEXT    NOT NULL,
    attempts        INTEGER NOT NULL DEFAULT 0,
    state           TEXT    NOT NULL DEFAULT 'PENDING',
    next_attempt_at TEXT    NOT NULL,
    sent_at         TEXT,
    last_error      TEXT    NOT NULL DEFAULT '',
    created_at      TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
)`
)

// v5Needs records which tables a v4 file still has to rebuild. A freshly created
// database needs none of them, which is what makes the step idempotent.
type v5Needs struct {
	leads    bool
	callLogs bool
	webhooks bool
}

func (n v5Needs) any() bool { return n.leads || n.callLogs || n.webhooks }

// migrateToListLevel runs the v5 step. It always ends by adopting orphan leads,
// so a database touched by a pre-v5 binary during the upgrade window does not
// keep rows that no dialer can claim.
func (s *Store) migrateToListLevel(ctx context.Context) error {
	needs, err := s.v5Needs(ctx)
	if err != nil {
		return err
	}
	if !needs.any() {
		return ensureCampaignLists(ctx, s.db)
	}

	// The rebuild DROPs tables other tables point at, so foreign_keys has to be
	// OFF for the whole step. PRAGMA foreign_keys is silently ignored inside a
	// transaction, hence the dedicated connection and the pragma around it.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: v5: reserve connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return fmt.Errorf("store: v5: disable foreign_keys: %w", err)
	}
	defer func() {
		// The connection goes back to the pool, so the pragma must come back on.
		_, _ = conn.ExecContext(context.Background(), "PRAGMA foreign_keys = ON")
	}()
	if _, err := conn.ExecContext(ctx, "PRAGMA legacy_alter_table = ON"); err != nil {
		return fmt.Errorf("store: v5: set legacy_alter_table: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), "PRAGMA legacy_alter_table = OFF")
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: v5: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := rebuildLeadsV5(ctx, tx, needs.leads); err != nil {
		return err
	}
	if err := rebuildCallLogsV5(ctx, tx, needs.callLogs); err != nil {
		return err
	}
	if err := rebuildWebhookQueueV5(ctx, tx, needs.webhooks); err != nil {
		return err
	}
	// A violation here means the rebuild produced rows no foreign key accepts;
	// committing that would leave a database every later Open refuses to use.
	if err := foreignKeyCheck(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: v5: commit: %w", err)
	}
	return nil
}

// rebuildLeadsV5 gives `leads` its v5 shape: list_id with a real foreign key and
// UNIQUE (list_id, phone). The list column is added first so the shared
// backfill can fill it, because ALTER TABLE cannot add a NOT NULL column with a
// foreign key and the rebuild has to copy a populated value.
func rebuildLeadsV5(ctx context.Context, tx *sql.Tx, rebuild bool) error {
	cols, err := tableColumns(ctx, tx, "leads")
	if err != nil {
		return err
	}
	if !cols["list_id"] {
		if _, err := tx.ExecContext(ctx,
			"ALTER TABLE leads ADD COLUMN list_id INTEGER NOT NULL DEFAULT 0"); err != nil {
			return fmt.Errorf("store: v5: add leads.list_id: %w", err)
		}
	}
	if err := ensureCampaignLists(ctx, tx); err != nil {
		return err
	}
	if !rebuild {
		return nil
	}
	return rebuildTable(ctx, tx, "leads", leadsV5DDL,
		`INSERT INTO leads__v5 (id, campaign_id, list_id, phone, name, state, attempts,
		                        last_uniqueid, interested_at, updated_at)
		 SELECT id, campaign_id, list_id, phone, name, state, attempts,
		        last_uniqueid, interested_at, updated_at FROM leads`)
}

// rebuildCallLogsV5 turns `call_logs` into a self-contained audit row: the phone,
// the name and the list id become columns of the log itself and the foreign key
// to `leads` disappears, so `lists delete` can never erase the call history.
func rebuildCallLogsV5(ctx context.Context, tx *sql.Tx, rebuild bool) error {
	cols, err := tableColumns(ctx, tx, "call_logs")
	if err != nil {
		return err
	}
	for _, col := range []struct{ name, ddl string }{
		{"phone", "TEXT NOT NULL DEFAULT ''"},
		{"name", "TEXT NOT NULL DEFAULT ''"},
		{"list_id", "INTEGER NOT NULL DEFAULT 0"},
	} {
		if cols[col.name] {
			continue
		}
		stmt := fmt.Sprintf("ALTER TABLE call_logs ADD COLUMN %s %s", col.name, col.ddl)
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: v5: add call_logs.%s: %w", col.name, err)
		}
	}
	// The snapshot is taken from the lead that is still there. A log whose lead
	// is already gone (deleted before v5, or the campaign's lead wiped) keeps
	// what it has: campaign_id, outcome and the Asterisk uniqueid.
	if _, err := tx.ExecContext(ctx, `
		UPDATE call_logs SET
		    phone   = (SELECT l.phone   FROM leads l WHERE l.id = call_logs.lead_id),
		    name    = (SELECT l.name    FROM leads l WHERE l.id = call_logs.lead_id),
		    list_id = (SELECT l.list_id FROM leads l WHERE l.id = call_logs.lead_id)
		 WHERE phone = ''
		   AND EXISTS (SELECT 1 FROM leads l WHERE l.id = call_logs.lead_id)`); err != nil {
		return fmt.Errorf("store: v5: backfill call_logs snapshot: %w", err)
	}
	if !rebuild {
		return nil
	}
	return rebuildTable(ctx, tx, "call_logs", callLogsV5DDL,
		`INSERT INTO call_logs__v5 (id, campaign_id, list_id, lead_id, phone, name, action_id,
		                            uniqueid, outcome, hangup_cause, started_at, finished_at)
		 SELECT id, campaign_id, list_id, lead_id, phone, name, action_id,
		        uniqueid, outcome, hangup_cause, started_at, finished_at FROM call_logs`)
}

// rebuildWebhookQueueV5 makes the outbox self-sufficient too: it loses the
// cascading foreign key to `leads` and keeps list_id / list_name as a snapshot,
// so a job queued for a list that is deleted afterwards is still delivered.
func rebuildWebhookQueueV5(ctx context.Context, tx *sql.Tx, rebuild bool) error {
	cols, err := tableColumns(ctx, tx, "webhook_queue")
	if err != nil {
		return err
	}
	for _, col := range []struct{ name, ddl string }{
		{"list_id", "INTEGER NOT NULL DEFAULT 0"},
		{"list_name", "TEXT NOT NULL DEFAULT ''"},
	} {
		if cols[col.name] {
			continue
		}
		stmt := fmt.Sprintf("ALTER TABLE webhook_queue ADD COLUMN %s %s", col.name, col.ddl)
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: v5: add webhook_queue.%s: %w", col.name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE webhook_queue SET
		    list_id   = COALESCE((SELECT l.list_id FROM leads l WHERE l.id = webhook_queue.lead_id), 0),
		    list_name = COALESCE((SELECT li.name FROM lists li
		                           WHERE li.id = (SELECT l.list_id FROM leads l
		                                           WHERE l.id = webhook_queue.lead_id)), '')
		 WHERE list_id = 0 AND lead_id > 0`); err != nil {
		return fmt.Errorf("store: v5: backfill webhook_queue snapshot: %w", err)
	}
	if !rebuild {
		return nil
	}
	return rebuildTable(ctx, tx, "webhook_queue", webhookQueueV5DDL,
		`INSERT INTO webhook_queue__v5 (id, lead_id, campaign_id, list_id, list_name, phone, url,
		                                payload, attempts, state, next_attempt_at, sent_at,
		                                last_error, created_at)
		 SELECT id, lead_id, campaign_id, list_id, list_name, phone, url,
		        payload, attempts, state, next_attempt_at, sent_at,
		        last_error, created_at FROM webhook_queue`)
}

// ensureCampaignLists gives every campaign that has no list at all one ACTIVE
// list named after it, and adopts any lead that has no usable list into the
// list of its own campaign.
//
// It runs on every Open, not just during the upgrade: a pre-v5 binary that
// writes a lead with no list_id would otherwise leave a row no dialer can ever
// claim, and the CLI's default list is the campaign-named one, so the target
// already exists in the normal case.
func ensureCampaignLists(ctx context.Context, exec dbTX) error {
	if _, err := exec.ExecContext(ctx, `
		INSERT INTO lists (campaign_id, name, status)
		SELECT c.id, c.name, 'ACTIVE' FROM campaigns c
		 WHERE NOT EXISTS (SELECT 1 FROM lists l WHERE l.campaign_id = c.id)`); err != nil {
		return fmt.Errorf("store: create default lists: %w", err)
	}
	// Orphan leads are the ones written before v5 or by a v5-ignorant writer:
	// list_id 0, NULL, or pointing at a list that no longer exists.
	const orphan = `(l.list_id IS NULL OR l.list_id = 0
	                  OR NOT EXISTS (SELECT 1 FROM lists x WHERE x.id = l.list_id))`
	if _, err := exec.ExecContext(ctx, `
		INSERT INTO lists (campaign_id, name, status)
		SELECT DISTINCT l.campaign_id, c.name, 'ACTIVE'
		  FROM leads l JOIN campaigns c ON c.id = l.campaign_id
		 WHERE `+orphan+`
		   AND NOT EXISTS (SELECT 1 FROM lists y
		                    WHERE y.campaign_id = l.campaign_id AND y.name = c.name)`); err != nil {
		return fmt.Errorf("store: create lists for orphan leads: %w", err)
	}
	if _, err := exec.ExecContext(ctx, `
		UPDATE leads SET list_id = (
		    SELECT y.id FROM lists y
		     WHERE y.campaign_id = leads.campaign_id
		       AND y.name = (SELECT c.name FROM campaigns c WHERE c.id = leads.campaign_id))
		 WHERE list_id IS NULL OR list_id = 0
		    OR NOT EXISTS (SELECT 1 FROM lists x WHERE x.id = leads.list_id)`); err != nil {
		return fmt.Errorf("store: adopt orphan leads: %w", err)
	}
	return nil
}

// rebuildTable creates the new shape under a temporary name, copies the rows,
// drops the old table and renames the copy into place. The caller owns the
// transaction and the disabled foreign keys.
func rebuildTable(ctx context.Context, tx *sql.Tx, table, ddl, copySQL string) error {
	tmp := table + "__v5"
	stmts := []string{
		fmt.Sprintf("DROP TABLE IF EXISTS %s", tmp),
		ddl,
		copySQL,
		fmt.Sprintf("DROP TABLE %s", table),
		fmt.Sprintf("ALTER TABLE %s RENAME TO %s", tmp, table),
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: v5: rebuild %s: %w\nstatement: %s", table, err, stmt)
		}
	}
	return nil
}

// foreignKeyCheck fails when PRAGMA foreign_key_check reports any violation, so
// a broken rebuild rolls back instead of being committed.
func foreignKeyCheck(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("store: v5: foreign_key_check: %w", err)
	}
	defer rows.Close()
	if rows.Next() {
		var (
			table  string
			rowid  sql.NullString
			parent string
			fkid   sql.NullInt64
		)
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return fmt.Errorf("store: v5: foreign_key_check: %w", err)
		}
		return fmt.Errorf("store: v5: foreign_key_check found a violation: table %s row %s references %s",
			table, rowid.String, parent)
	}
	return rows.Err()
}

// v5Needs inspects the live file to decide what still has to be rebuilt.
func (s *Store) v5Needs(ctx context.Context) (v5Needs, error) {
	var n v5Needs

	leadCols, err := tableColumns(ctx, s.db, "leads")
	if err != nil {
		return n, err
	}
	leadFK, err := tableForeignKeysTo(ctx, s.db, "leads", "lists")
	if err != nil {
		return n, err
	}
	oldKey, err := uniqueIndexOn(ctx, s.db, "leads", "campaign_id", "phone")
	if err != nil {
		return n, err
	}
	// The old (campaign_id, phone) key is the real tell: a v5 table cannot have
	// it, and a v4 one always does.
	n.leads = !leadCols["list_id"] || !leadFK || oldKey

	callCols, err := tableColumns(ctx, s.db, "call_logs")
	if err != nil {
		return n, err
	}
	callFK, err := tableForeignKeysTo(ctx, s.db, "call_logs", "leads")
	if err != nil {
		return n, err
	}
	n.callLogs = !callCols["phone"] || !callCols["list_id"] || callFK

	hookCols, err := tableColumns(ctx, s.db, "webhook_queue")
	if err != nil {
		return n, err
	}
	hookFK, err := tableForeignKeysTo(ctx, s.db, "webhook_queue", "leads")
	if err != nil {
		return n, err
	}
	n.webhooks = !hookCols["list_id"] || !hookCols["list_name"] || hookFK

	return n, nil
}

// tableColumns returns the set of column names of a table. A missing table
// yields an empty set rather than an error.
func tableColumns(ctx context.Context, q dbTX, table string) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return nil, fmt.Errorf("store: table_info(%s): %w", table, err)
	}
	defer rows.Close()
	out := make(map[string]bool, 16)
	for rows.Next() {
		var (
			cid     int
			name    string
			typ     string
			notNull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("store: table_info(%s): %w", table, err)
		}
		out[name] = true
	}
	return out, rows.Err()
}

// tableForeignKeysTo reports whether a table has a foreign key pointing at parent.
func tableForeignKeysTo(ctx context.Context, q dbTX, table, parent string) (bool, error) {
	rows, err := q.QueryContext(ctx, fmt.Sprintf("PRAGMA foreign_key_list(%s)", table))
	if err != nil {
		return false, fmt.Errorf("store: foreign_key_list(%s): %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			id       int
			seq      int
			refTable string
			from     string
			to       sql.NullString
			onUpdate string
			onDelete string
			match    string
		)
		if err := rows.Scan(&id, &seq, &refTable, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			return false, fmt.Errorf("store: foreign_key_list(%s): %w", table, err)
		}
		if strings.EqualFold(refTable, parent) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// uniqueIndexOn reports whether a table carries a unique constraint or index
// whose columns are exactly cols, in that order.
func uniqueIndexOn(ctx context.Context, q dbTX, table string, cols ...string) (bool, error) {
	rows, err := q.QueryContext(ctx, fmt.Sprintf("PRAGMA index_list(%s)", table))
	if err != nil {
		return false, fmt.Errorf("store: index_list(%s): %w", table, err)
	}
	var unique []string
	for rows.Next() {
		var (
			seq     int
			name    string
			uniq    int
			origin  string
			partial int
		)
		if err := rows.Scan(&seq, &name, &uniq, &origin, &partial); err != nil {
			rows.Close()
			return false, fmt.Errorf("store: index_list(%s): %w", table, err)
		}
		if uniq == 1 && partial == 0 {
			unique = append(unique, name)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}

	for _, idx := range unique {
		names, err := indexColumns(ctx, q, idx)
		if err != nil {
			return false, err
		}
		if len(names) != len(cols) {
			continue
		}
		match := true
		for i, want := range cols {
			if !strings.EqualFold(names[i], want) {
				match = false
				break
			}
		}
		if match {
			return true, nil
		}
	}
	return false, nil
}

func indexColumns(ctx context.Context, q dbTX, index string) ([]string, error) {
	rows, err := q.QueryContext(ctx, fmt.Sprintf("PRAGMA index_info(%q)", index))
	if err != nil {
		return nil, fmt.Errorf("store: index_info(%s): %w", index, err)
	}
	defer rows.Close()
	var (
		out   []string
		byPos = make(map[int]string, 4)
		max   = -1
	)
	for rows.Next() {
		var (
			seqno int
			cid   int
			name  sql.NullString
		)
		if err := rows.Scan(&seqno, &cid, &name); err != nil {
			return nil, fmt.Errorf("store: index_info(%s): %w", index, err)
		}
		byPos[seqno] = name.String
		if seqno > max {
			max = seqno
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := 0; i <= max; i++ {
		out = append(out, byPos[i])
	}
	return out, nil
}
