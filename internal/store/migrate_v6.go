package store

import (
	"context"
	"database/sql"
	"fmt"
)

// v6 table shapes. Keep them in sync with schema.sql: the migration builds the
// same constraints under a temporary name, which is then renamed into place.
//
// The v6 step removes the cascading foreign key to `campaigns` from `call_logs`
// and `webhook_queue` and adds campaign_name as a snapshot column. Without it,
// `campaigns delete` would take the whole call history and the pending webhook
// outbox with the campaign.
const (
	callLogsV6DDL = `CREATE TABLE call_logs__v6 (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    campaign_id   INTEGER NOT NULL DEFAULT 0,
    campaign_name TEXT    NOT NULL DEFAULT '',
    list_id       INTEGER NOT NULL DEFAULT 0,
    lead_id       INTEGER NOT NULL DEFAULT 0,
    phone         TEXT    NOT NULL DEFAULT '',
    name          TEXT    NOT NULL DEFAULT '',
    action_id     TEXT    NOT NULL DEFAULT '',
    uniqueid      TEXT    NOT NULL DEFAULT '',
    outcome       TEXT    NOT NULL DEFAULT '',
    hangup_cause  TEXT    NOT NULL DEFAULT '',
    started_at    TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
    finished_at   TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
)`

	webhookQueueV6DDL = `CREATE TABLE webhook_queue__v6 (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    lead_id         INTEGER NOT NULL DEFAULT 0,
    campaign_id     INTEGER NOT NULL DEFAULT 0,
    campaign_name   TEXT    NOT NULL DEFAULT '',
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

// v6Needs records which tables a v5 file still has to rebuild. A freshly created
// database needs none of them, which is what makes the step idempotent.
type v6Needs struct {
	callLogs bool
	webhooks bool
}

func (n v6Needs) any() bool { return n.callLogs || n.webhooks }

// migrateCampaignSnapshot runs the v6 step: `call_logs` and `webhook_queue` lose
// the foreign key to `campaigns` and gain campaign_name, so deleting a campaign
// no longer erases the audit trail or the durable webhook outbox.
func (s *Store) migrateCampaignSnapshot(ctx context.Context) error {
	needs, err := s.v6Needs(ctx)
	if err != nil {
		return err
	}
	if !needs.any() {
		return nil
	}

	// The rebuild DROPs and renames tables, so foreign_keys has to be OFF for
	// the whole step. PRAGMA foreign_keys is silently ignored inside a
	// transaction, hence the dedicated connection and the pragma around it.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: v6: reserve connection: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		return fmt.Errorf("store: v6: disable foreign_keys: %w", err)
	}
	defer func() {
		// The connection goes back to the pool, so the pragma must come back on.
		_, _ = conn.ExecContext(context.Background(), "PRAGMA foreign_keys = ON")
	}()
	if _, err := conn.ExecContext(ctx, "PRAGMA legacy_alter_table = ON"); err != nil {
		return fmt.Errorf("store: v6: set legacy_alter_table: %w", err)
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), "PRAGMA legacy_alter_table = OFF")
	}()

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: v6: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := rebuildCallLogsV6(ctx, tx, needs.callLogs); err != nil {
		return err
	}
	if err := rebuildWebhookQueueV6(ctx, tx, needs.webhooks); err != nil {
		return err
	}
	// A violation here means the rebuild produced rows no foreign key accepts;
	// committing that would leave a database every later Open refuses to use.
	if err := foreignKeyCheck(ctx, tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: v6: commit: %w", err)
	}
	return nil
}

// rebuildCallLogsV6 drops the foreign key of call_logs.campaign_id and fills the
// campaign_name snapshot from the campaign that is still there.
func rebuildCallLogsV6(ctx context.Context, tx *sql.Tx, rebuild bool) error {
	cols, err := tableColumns(ctx, tx, "call_logs")
	if err != nil {
		return err
	}
	if !cols["campaign_name"] {
		if _, err := tx.ExecContext(ctx,
			"ALTER TABLE call_logs ADD COLUMN campaign_name TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("store: v6: add call_logs.campaign_name: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE call_logs SET
		    campaign_name = COALESCE((SELECT c.name FROM campaigns c WHERE c.id = call_logs.campaign_id), '')
		 WHERE campaign_name = ''`); err != nil {
		return fmt.Errorf("store: v6: backfill call_logs.campaign_name: %w", err)
	}
	if !rebuild {
		return nil
	}
	return rebuildTableV6(ctx, tx, "call_logs", callLogsV6DDL,
		`INSERT INTO call_logs__v6 (id, campaign_id, campaign_name, list_id, lead_id, phone, name,
		                            action_id, uniqueid, outcome, hangup_cause, started_at, finished_at)
		 SELECT id, campaign_id, campaign_name, list_id, lead_id, phone, name,
		        action_id, uniqueid, outcome, hangup_cause, started_at, finished_at FROM call_logs`)
}

// rebuildWebhookQueueV6 does the same for the durable outbox: a job queued for a
// campaign that is deleted afterwards is still delivered and still reports which
// campaign it belonged to.
func rebuildWebhookQueueV6(ctx context.Context, tx *sql.Tx, rebuild bool) error {
	cols, err := tableColumns(ctx, tx, "webhook_queue")
	if err != nil {
		return err
	}
	if !cols["campaign_name"] {
		if _, err := tx.ExecContext(ctx,
			"ALTER TABLE webhook_queue ADD COLUMN campaign_name TEXT NOT NULL DEFAULT ''"); err != nil {
			return fmt.Errorf("store: v6: add webhook_queue.campaign_name: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE webhook_queue SET
		    campaign_name = COALESCE((SELECT c.name FROM campaigns c WHERE c.id = webhook_queue.campaign_id), '')
		 WHERE campaign_name = ''`); err != nil {
		return fmt.Errorf("store: v6: backfill webhook_queue.campaign_name: %w", err)
	}
	if !rebuild {
		return nil
	}
	return rebuildTableV6(ctx, tx, "webhook_queue", webhookQueueV6DDL,
		`INSERT INTO webhook_queue__v6 (id, lead_id, campaign_id, campaign_name, list_id, list_name,
		                                phone, url, payload, attempts, state, next_attempt_at,
		                                sent_at, last_error, created_at)
		 SELECT id, lead_id, campaign_id, campaign_name, list_id, list_name,
		        phone, url, payload, attempts, state, next_attempt_at,
		        sent_at, last_error, created_at FROM webhook_queue`)
}

// rebuildTableV6 is the v6 twin of rebuildTable: same drop/copy/rename dance,
// with the __v6 temporary name and its own error prefix.
func rebuildTableV6(ctx context.Context, tx *sql.Tx, table, ddl, copySQL string) error {
	tmp := table + "__v6"
	stmts := []string{
		fmt.Sprintf("DROP TABLE IF EXISTS %s", tmp),
		ddl,
		copySQL,
		fmt.Sprintf("DROP TABLE %s", table),
		fmt.Sprintf("ALTER TABLE %s RENAME TO %s", tmp, table),
	}
	for _, stmt := range stmts {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: v6: rebuild %s: %w\nstatement: %s", table, err, stmt)
		}
	}
	return nil
}

// v6Needs inspects the live file to decide what still has to be rebuilt. The
// foreign key to campaigns is the real tell: a v6 table cannot have it.
func (s *Store) v6Needs(ctx context.Context) (v6Needs, error) {
	var n v6Needs

	callCols, err := tableColumns(ctx, s.db, "call_logs")
	if err != nil {
		return n, err
	}
	callFK, err := tableForeignKeysTo(ctx, s.db, "call_logs", "campaigns")
	if err != nil {
		return n, err
	}
	n.callLogs = !callCols["campaign_name"] || callFK

	hookCols, err := tableColumns(ctx, s.db, "webhook_queue")
	if err != nil {
		return n, err
	}
	hookFK, err := tableForeignKeysTo(ctx, s.db, "webhook_queue", "campaigns")
	if err != nil {
		return n, err
	}
	n.webhooks = !hookCols["campaign_name"] || hookFK

	return n, nil
}
