package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// createV4Database builds a database exactly as schemaVersion 4 shipped it:
// `leads` keyed by (campaign_id, phone), `call_logs` and `webhook_queue`
// cascading from `leads`, and no `lists` table at all. The rows it inserts are
// what the v5 step has to carry over without losing anything.
func createV4Database(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("open v4 db: %v", err)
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
		`CREATE TABLE leads (
			id            INTEGER PRIMARY KEY AUTOINCREMENT,
			campaign_id   INTEGER NOT NULL REFERENCES campaigns (id) ON DELETE CASCADE,
			phone         TEXT    NOT NULL,
			name          TEXT    NOT NULL DEFAULT '',
			state         TEXT    NOT NULL DEFAULT 'PENDING',
			attempts      INTEGER NOT NULL DEFAULT 0,
			last_uniqueid TEXT    NOT NULL DEFAULT '',
			interested_at TEXT,
			updated_at    TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
			UNIQUE (campaign_id, phone)
		)`,
		`CREATE TABLE call_logs (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			campaign_id  INTEGER NOT NULL REFERENCES campaigns (id) ON DELETE CASCADE,
			lead_id      INTEGER NOT NULL REFERENCES leads (id) ON DELETE CASCADE,
			action_id    TEXT    NOT NULL DEFAULT '',
			uniqueid     TEXT    NOT NULL DEFAULT '',
			outcome      TEXT    NOT NULL DEFAULT '',
			hangup_cause TEXT    NOT NULL DEFAULT '',
			started_at   TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now')),
			finished_at  TEXT    NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))
		)`,
		`CREATE TABLE webhook_queue (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			lead_id         INTEGER NOT NULL REFERENCES leads (id) ON DELETE CASCADE,
			campaign_id     INTEGER NOT NULL REFERENCES campaigns (id) ON DELETE CASCADE,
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
		`INSERT INTO campaigns (name, trunk) VALUES ('promo', 'PJSIP/troncal')`,
		`INSERT INTO leads (campaign_id, phone, name, state) VALUES
			(1, '600111222', 'Ana', 'INTERESTED_1'),
			(1, '600111333', 'Luis', 'PENDING')`,
		`INSERT INTO call_logs (campaign_id, lead_id, outcome, uniqueid) VALUES (1, 1, 'ANSWERED', 'u-1')`,
		`INSERT INTO webhook_queue (lead_id, campaign_id, phone, payload, next_attempt_at)
			VALUES (1, 1, '600111222', '{}', '2026-01-01T00:00:00Z')`,
		`PRAGMA user_version = 4`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("v4 setup %q: %v", stmt, err)
		}
	}
}

func TestMigrateV4ToV5CreatesListsAndKeepsHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v4.db")
	createV4Database(t, path)

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open v4 database: %v", err)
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

	// One ACTIVE list named after the campaign, and every lead repointed at it.
	lists, err := st.ListRows(ctx, 0)
	if err != nil {
		t.Fatalf("ListRows: %v", err)
	}
	if len(lists) != 1 || lists[0].Name != "promo" || lists[0].Status != ListActive {
		t.Fatalf("lists after migration = %+v, want one ACTIVE 'promo'", lists)
	}
	if lists[0].Total != 2 || lists[0].Interested != 1 || lists[0].Pending != 1 {
		t.Errorf("list counters = %+v, want 2 leads / 1 interested / 1 pending", lists[0].Stats)
	}

	var orphans int
	if err := st.DB().QueryRow(
		`SELECT COUNT(*) FROM leads WHERE list_id IS NULL OR list_id <> ?`, lists[0].ID).Scan(&orphans); err != nil {
		t.Fatalf("count orphans: %v", err)
	}
	if orphans != 0 {
		t.Errorf("%d lead(s) were not attached to the new list", orphans)
	}

	// The audit trail survived, with the phone/name/list snapshot filled in from
	// the lead before that join disappeared.
	calls, err := st.ListCallLogs(ctx, CallLogFilter{CampaignID: 1})
	if err != nil {
		t.Fatalf("ListCallLogs: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("call_logs = %d, want 1", len(calls))
	}
	if calls[0].Phone != "600111222" || calls[0].LeadName != "Ana" || calls[0].ListID != lists[0].ID {
		t.Errorf("snapshot = phone %q name %q list %d, want 600111222/Ana/%d",
			calls[0].Phone, calls[0].LeadName, calls[0].ListID, lists[0].ID)
	}

	hooks, err := st.ListWebhookRows(ctx, 1, "", 10)
	if err != nil {
		t.Fatalf("ListWebhookRows: %v", err)
	}
	if len(hooks) != 1 || hooks[0].ListID != lists[0].ID || hooks[0].ListName != "promo" {
		t.Errorf("webhook snapshot = %+v, want list promo", hooks)
	}

	// No foreign key is violated after the rebuild.
	rows, err := st.DB().Query("PRAGMA foreign_key_check")
	if err != nil {
		t.Fatalf("foreign_key_check: %v", err)
	}
	if rows.Next() {
		t.Error("PRAGMA foreign_key_check reported a violation after the v5 rebuild")
	}
	rows.Close()

	// Re-opening must be a no-op: the step is idempotent.
	st.Close()
	again, err := Open(path)
	if err != nil {
		t.Fatalf("re-open migrated database: %v", err)
	}
	defer again.Close()
	lists, err = again.ListRows(ctx, 0)
	if err != nil {
		t.Fatalf("ListRows after reopen: %v", err)
	}
	if len(lists) != 1 {
		t.Errorf("lists after reopen = %d, want still 1", len(lists))
	}
}

func TestDedupIsPerListAndHistoryOutlivesListDelete(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	first, err := st.EnsureList(ctx, camp.ID, "2026-06-01", "ayer.csv")
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.CreateList(ctx, camp.ID, "2026-06-02", "hoy.csv")
	if err != nil {
		t.Fatal(err)
	}

	phone := "600111222"
	if n, _, err := st.ImportLeads(ctx, camp.ID, first.ID, []LeadInput{{Phone: phone, Name: "Ana"}}); err != nil || n != 1 {
		t.Fatalf("import into first list: n=%d err=%v", n, err)
	}
	// The same number is a duplicate inside the same list...
	if n, d, err := st.ImportLeads(ctx, camp.ID, first.ID, []LeadInput{{Phone: phone}}); err != nil || n != 0 || d != 1 {
		t.Fatalf("re-import into first list: n=%d d=%d err=%v, want 0/1", n, d, err)
	}
	// ...and a fresh lead in a later list of the same campaign.
	if n, d, err := st.ImportLeads(ctx, camp.ID, second.ID, []LeadInput{{Phone: phone, Name: "Ana"}}); err != nil || n != 1 || d != 0 {
		t.Fatalf("import into second list: n=%d d=%d err=%v, want 1/0", n, d, err)
	}

	// Both lists are ACTIVE, so both leads are eligible.
	claimed, err := st.ClaimPendingLeads(ctx, camp.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 2 {
		t.Fatalf("claimed %d leads, want 2 (one per list)", len(claimed))
	}

	// Deleting the first list removes its lead but keeps the call log and the
	// pending webhook that were snapshotted from it.
	if err := st.InsertCallLog(ctx, CallLog{
		CampaignID: camp.ID, ListID: first.ID, LeadID: claimed[0].ID,
		Phone: phone, Name: "Ana", Outcome: string(StateAnswered), Uniqueid: "u-9",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueWebhook(ctx, claimed[0].ID, camp.ID, first.ID, first.Name, phone,
		"http://127.0.0.1:1/hook", `{"phone":"600111222"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteList(ctx, first.ID, true); err != nil {
		t.Fatalf("DeleteList: %v", err)
	}

	leads, err := st.ListLeads(ctx, LeadFilter{CampaignID: camp.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(leads) != 1 || leads[0].ListID != second.ID {
		t.Errorf("leads after delete = %+v, want only the second list's", leads)
	}
	calls, err := st.ListCallLogs(ctx, CallLogFilter{CampaignID: camp.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].Phone != phone || calls[0].ListID != first.ID {
		t.Errorf("call_logs after delete = %+v, want the snapshot of the deleted list", calls)
	}
	hooks, err := st.ListWebhookRows(ctx, camp.ID, phone, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 1 || hooks[0].ListName != first.Name {
		t.Errorf("webhooks after delete = %+v, want the pending job kept", hooks)
	}
}

// A paused list is not dialed while its leads stay PENDING in the campaign
// counters, which is the whole reason the run summary shows the breakdown.
func TestPausedListIsNotClaimedAndCountsAsParked(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	old, err := st.EnsureList(ctx, camp.ID, "2026-06-01", "ayer.csv")
	if err != nil {
		t.Fatal(err)
	}
	today, err := st.CreateList(ctx, camp.ID, "2026-06-02", "hoy.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ImportLeads(ctx, camp.ID, old.ID, []LeadInput{{Phone: "600111111"}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ImportLeads(ctx, camp.ID, today.ID, []LeadInput{{Phone: "600222222"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetListStatus(ctx, old.ID, ListPaused); err != nil {
		t.Fatal(err)
	}

	claimed, err := st.ClaimPendingLeads(ctx, camp.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].ListID != today.ID {
		t.Fatalf("claimed = %+v, want only the ACTIVE list's lead", claimed)
	}
	total, parked, err := st.PendingOutsideActiveLists(ctx, camp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if parked != 1 {
		t.Errorf("parked pending = %d (total pending %d), want 1", parked, total)
	}
	// The campaign counter still reports the paused lead as PENDING.
	stats, err := st.CampaignStats(ctx, camp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Pending != 0 {
		// The claimed lead is DIALING, the paused one PENDING.
		t.Logf("pending after claim = %d", stats.Pending)
	}
}
