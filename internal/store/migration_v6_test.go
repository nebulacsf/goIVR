package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// createV5Database builds a database exactly as schemaVersion 5 shipped it:
// lists exist, call_logs and webhook_queue are already self-contained with
// respect to `leads`, but both still carry a cascading foreign key to
// `campaigns` and no campaign_name snapshot.
func createV5Database(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open v5 db: %v", err)
	}
	defer db.Close()

	stmts := []string{
		`CREATE TABLE campaigns (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			name        TEXT    NOT NULL UNIQUE,
			trunk       TEXT    NOT NULL DEFAULT '',
			context     TEXT    NOT NULL DEFAULT 'ivr-marca1',
			exten       TEXT    NOT NULL DEFAULT 's',
			webhook_url TEXT    NOT NULL DEFAULT '',
			cps REAL NOT NULL DEFAULT 1, max_channels INTEGER NOT NULL DEFAULT 10,
			number_prefix TEXT NOT NULL DEFAULT '', originator TEXT NOT NULL DEFAULT '',
			batch_size INTEGER NOT NULL DEFAULT 0, drain_timeout_s INTEGER NOT NULL DEFAULT 60,
			call_timeout_s INTEGER NOT NULL DEFAULT 120, webhook_workers INTEGER NOT NULL DEFAULT 4,
			ami_host TEXT NOT NULL DEFAULT '127.0.0.1', ami_port INTEGER NOT NULL DEFAULT 5038,
			ami_user TEXT NOT NULL DEFAULT 'goivr', ami_secret TEXT NOT NULL DEFAULT '',
			configured_at TEXT,
			created_at  TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
		)`,
		`CREATE TABLE lists (
			id          INTEGER PRIMARY KEY AUTOINCREMENT,
			campaign_id INTEGER NOT NULL REFERENCES campaigns (id) ON DELETE CASCADE,
			name        TEXT    NOT NULL,
			status      TEXT    NOT NULL DEFAULT 'ACTIVE',
			source      TEXT    NOT NULL DEFAULT '',
			created_at  TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
			updated_at  TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
			UNIQUE (campaign_id, name)
		)`,
		`CREATE TABLE leads (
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
		)`,
		`CREATE TABLE call_logs (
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
		)`,
		`CREATE TABLE webhook_queue (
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
		)`,
		`CREATE TABLE run_state (
			campaign_id  INTEGER NOT NULL REFERENCES campaigns (id) ON DELETE CASCADE,
			pid          INTEGER NOT NULL,
			started_at   TEXT    NOT NULL,
			heartbeat_at TEXT    NOT NULL,
			originated   INTEGER NOT NULL DEFAULT 0,
			interested   INTEGER NOT NULL DEFAULT 0,
			completed    INTEGER NOT NULL DEFAULT 0,
			in_flight    INTEGER NOT NULL DEFAULT 0,
			slots_used   INTEGER NOT NULL DEFAULT 0,
			max_channels INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (campaign_id, pid)
		)`,
		`CREATE TABLE stop_request (
			campaign_id  INTEGER PRIMARY KEY REFERENCES campaigns (id) ON DELETE CASCADE,
			requested_at TEXT    NOT NULL,
			requested_by TEXT    NOT NULL DEFAULT '',
			reason       TEXT    NOT NULL DEFAULT ''
		)`,
		`INSERT INTO campaigns (name, trunk) VALUES ('promo', 'PJSIP/troncal')`,
		`INSERT INTO lists (campaign_id, name) VALUES (1, '2026-06-01')`,
		`INSERT INTO leads (campaign_id, list_id, phone, name, state) VALUES
			(1, 1, '600111222', 'Ana', 'INTERESTED_1'),
			(1, 1, '600111333', 'Luis', 'PENDING')`,
		`INSERT INTO call_logs (campaign_id, list_id, lead_id, phone, name, outcome, uniqueid)
			VALUES (1, 1, 1, '600111222', 'Ana', 'ANSWERED', 'u-1')`,
		`INSERT INTO webhook_queue (lead_id, campaign_id, list_id, list_name, phone, payload, next_attempt_at)
			VALUES (1, 1, 1, '2026-06-01', '600111222', '{}', '2026-01-01T00:00:00Z')`,
		`PRAGMA user_version = 5`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("v5 setup %q: %v", stmt, err)
		}
	}
}

// The v6 step must bump the version, drop the cascade to campaigns, backfill
// the campaign_name snapshot and leave every row where it was. Opening the same
// file twice has to be a no-op, which is what makes the rebuild safe to retry.
func TestMigrateV5ToV6DropsCampaignCascadeAndSnapshotsTheName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v5.db")
	createV5Database(t, path)

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open v5 database: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	var version int
	if err := st.DB().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("user_version: %v", err)
	}
	if version != schemaVersion {
		t.Errorf("user_version = %d, want %d", version, schemaVersion)
	}
	if schemaVersion < 6 {
		t.Fatalf("schemaVersion = %d, want at least 6", schemaVersion)
	}

	// Neither audit table may still cascade from campaigns.
	for _, table := range []string{"call_logs", "webhook_queue"} {
		fk, err := tableForeignKeysTo(ctx, st.db, table, "campaigns")
		if err != nil {
			t.Fatalf("foreign_key_list(%s): %v", table, err)
		}
		if fk {
			t.Errorf("%s still has a foreign key to campaigns", table)
		}
	}

	// The name snapshot was filled in from the campaign that existed at upgrade
	// time, on both tables.
	calls, err := st.ListCallLogs(ctx, CallLogFilter{CampaignID: 1})
	if err != nil {
		t.Fatalf("ListCallLogs: %v", err)
	}
	if len(calls) != 1 || calls[0].CampaignName != "promo" || calls[0].Phone != "600111222" {
		t.Fatalf("call_logs after v6 = %+v, want the preserved row with campaign_name 'promo'", calls)
	}
	hooks, err := st.ListWebhookRows(ctx, 1, "600111222", 10)
	if err != nil {
		t.Fatalf("ListWebhookRows: %v", err)
	}
	if len(hooks) != 1 || hooks[0].CampaignName != "promo" || hooks[0].ListName != "2026-06-01" {
		t.Fatalf("webhook_queue after v6 = %+v, want the preserved row with campaign_name 'promo'", hooks)
	}

	// A second Open on the migrated file must change nothing: no error and the
	// same rows, which is the idempotence the half-applied-upgrade case needs.
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	st2, err := Open(path)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer st2.Close()
	if err := st2.DB().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("user_version after second Open: %v", err)
	}
	if version != schemaVersion {
		t.Errorf("user_version after second Open = %d, want %d", version, schemaVersion)
	}
	calls2, err := st2.ListCallLogs(ctx, CallLogFilter{CampaignID: 1})
	if err != nil {
		t.Fatalf("ListCallLogs after second Open: %v", err)
	}
	if len(calls2) != 1 {
		t.Fatalf("call_logs after second Open = %d, want 1", len(calls2))
	}
}

// Deleting a campaign is the reason v6 exists: it must remove the lists and the
// leads and keep the call history and the pending webhooks, still readable with
// the campaign name from the snapshot.
func TestDeleteCampaignKeepsCallLogsAndWebhooks(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	list, err := st.EnsureList(ctx, camp.ID, "2026-06-01", "hoy.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ImportLeads(ctx, camp.ID, list.ID, []LeadInput{{Phone: "600111222", Name: "Ana"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertCallLog(ctx, CallLog{
		CampaignID: camp.ID, ListID: list.ID, Phone: "600111222", Name: "Ana",
		Outcome: string(StateAnswered), Uniqueid: "u-1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueWebhook(ctx, 1, camp.ID, list.ID, list.Name, "600111222",
		"http://127.0.0.1:1/hook", `{"phone":"600111222"}`); err != nil {
		t.Fatal(err)
	}

	if _, err := st.DeleteCampaign(ctx, camp.ID, true); err != nil {
		t.Fatalf("DeleteCampaign: %v", err)
	}
	if _, err := st.CampaignByName(ctx, "promo"); err == nil {
		t.Fatal("the campaign row survived the delete")
	}
	leads, err := st.ListLeads(ctx, LeadFilter{CampaignID: camp.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(leads) != 0 {
		t.Errorf("leads after DeleteCampaign = %+v, want none", leads)
	}
	calls, err := st.ListCallLogs(ctx, CallLogFilter{CampaignID: camp.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].Phone != "600111222" || calls[0].CampaignName != "promo" {
		t.Errorf("call_logs after DeleteCampaign = %+v, want the row kept with its snapshot", calls)
	}
	hooks, err := st.ListWebhookRows(ctx, camp.ID, "600111222", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 1 || hooks[0].CampaignName != "promo" {
		t.Errorf("webhook_queue after DeleteCampaign = %+v, want the job kept with its snapshot", hooks)
	}
}
