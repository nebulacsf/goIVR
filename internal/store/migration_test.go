package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// createV1Database builds a database exactly as schemaVersion 1 shipped it: a
// campaigns table with only the original five configuration columns, plus one
// lead and one call_log so the migration has data to preserve.
func createV1Database(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open v1 db: %v", err)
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
		`INSERT INTO campaigns (name, trunk, context, exten, webhook_url) VALUES ('legacy', 'SIP/old', 'ivr-marca1', 's', '')`,
		`INSERT INTO leads (campaign_id, phone, state) VALUES (1, '600111222', 'INTERESTED_1')`,
		`INSERT INTO call_logs (campaign_id, lead_id, outcome) VALUES (1, 1, 'ANSWERED')`,
		`PRAGMA user_version = 1`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("v1 setup %q: %v", stmt, err)
		}
	}
}

func TestMigrateV1AddsCampaignColumnsAndKeepsData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v1.db")
	createV1Database(t, path)

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open v1 database: %v", err)
	}
	defer st.Close()

	var version int
	if err := st.DB().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("user_version: %v", err)
	}
	if version != schemaVersion {
		t.Errorf("user_version = %d, want %d", version, schemaVersion)
	}

	// Every column added in v2 must exist with the documented default.
	rows, err := st.DB().Query("PRAGMA table_info(campaigns)")
	if err != nil {
		t.Fatalf("table_info: %v", err)
	}
	cols := make(map[string]string)
	for rows.Next() {
		var (
			cid        int
			name, typ  string
			notNull    int
			defaultVal sql.NullString
			pk         int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultVal, &pk); err != nil {
			rows.Close()
			t.Fatalf("scan table_info: %v", err)
		}
		cols[name] = defaultVal.String
	}
	rows.Close()
	for _, col := range campaignV2Columns {
		if _, ok := cols[col.name]; !ok {
			t.Errorf("column campaigns.%s missing after migration", col.name)
		}
	}

	// The v1 data survives and the legacy row is readable through the new struct.
	camp, err := st.CampaignByName(context.Background(), "legacy")
	if err != nil {
		t.Fatalf("CampaignByName legacy: %v", err)
	}
	if camp.Trunk != "SIP/old" {
		t.Errorf("trunk = %q, want SIP/old", camp.Trunk)
	}
	if camp.CPS != 1 || camp.MaxChannels != 10 || camp.HookWorkers != 4 {
		t.Errorf("unexpected defaults after migration: cps=%v max=%d workers=%d", camp.CPS, camp.MaxChannels, camp.HookWorkers)
	}
	if camp.AMI.Host != "127.0.0.1" || camp.AMI.Port != 5038 || camp.AMI.User != "goivr" {
		t.Errorf("unexpected AMI defaults: %+v", camp.AMI)
	}
	if camp.DrainTimeout != 60*time.Second || camp.CallTimeout != 120*time.Second {
		t.Errorf("unexpected timeouts: %v/%v", camp.DrainTimeout, camp.CallTimeout)
	}
	if camp.ConfiguredAt != nil {
		t.Errorf("configured_at should stay NULL for a row never written by setup, got %v", camp.ConfiguredAt)
	}

	var leads int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM leads WHERE state = 'INTERESTED_1'`).Scan(&leads); err != nil {
		t.Fatalf("count leads: %v", err)
	}
	if leads != 1 {
		t.Errorf("interested leads = %d, want 1", leads)
	}
	var calls int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM call_logs`).Scan(&calls); err != nil {
		t.Fatalf("count call_logs: %v", err)
	}
	if calls != 1 {
		t.Errorf("call_logs = %d, want 1", calls)
	}

	// Re-opening a migrated database must not try the ALTERs again.
	st.Close()
	again, err := Open(path)
	if err != nil {
		t.Fatalf("re-open migrated database: %v", err)
	}
	again.Close()
}

func TestSaveCampaignConfigRoundTrip(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	cfg := &Campaign{
		Name:         "promo",
		Trunk:        "PJSIP/troncal_salida",
		Context:      "ivr-marca1",
		Exten:        "s",
		WebhookURL:   "https://example.invalid/hook",
		CPS:          4.5,
		MaxChannels:  25,
		NumberPrefix: "69",
		Originator:   "5551234567",
		BatchSize:    50,
		DrainTimeout: 45 * time.Second,
		CallTimeout:  90 * time.Second,
		HookWorkers:  7,
		AMI: AMIConfig{
			Host:   "10.0.0.10",
			Port:   5039,
			User:   "goivr",
			Secret: "s3cr3t",
		},
	}
	saved, err := st.UpsertCampaignConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("UpsertCampaignConfig: %v", err)
	}
	if saved.ConfiguredAt == nil {
		t.Fatal("configured_at was not stamped")
	}

	reloaded, err := st.CampaignByName(ctx, "promo")
	if err != nil {
		t.Fatalf("CampaignByName: %v", err)
	}
	if reloaded.Trunk != cfg.Trunk || reloaded.Context != cfg.Context || reloaded.Exten != cfg.Exten ||
		reloaded.WebhookURL != cfg.WebhookURL {
		t.Errorf("dialing fields not persisted: %+v", reloaded)
	}
	if reloaded.CPS != cfg.CPS || reloaded.MaxChannels != cfg.MaxChannels ||
		reloaded.NumberPrefix != cfg.NumberPrefix || reloaded.Originator != cfg.Originator ||
		reloaded.BatchSize != cfg.BatchSize || reloaded.HookWorkers != cfg.HookWorkers {
		t.Errorf("execution fields not persisted: cps=%v max=%d prefix=%q originator=%q batch=%d workers=%d",
			reloaded.CPS, reloaded.MaxChannels, reloaded.NumberPrefix, reloaded.Originator,
			reloaded.BatchSize, reloaded.HookWorkers)
	}
	if reloaded.DrainTimeout != cfg.DrainTimeout || reloaded.CallTimeout != cfg.CallTimeout {
		t.Errorf("timeouts not persisted: %v/%v", reloaded.DrainTimeout, reloaded.CallTimeout)
	}
	if reloaded.AMI != cfg.AMI {
		t.Errorf("AMI config not persisted: %+v", reloaded.AMI)
	}

	// A second upsert updates in place instead of creating a duplicate row.
	cfg.CPS = 9
	cfg.Trunk = "SIP/other"
	if _, err := st.UpsertCampaignConfig(ctx, cfg); err != nil {
		t.Fatalf("second UpsertCampaignConfig: %v", err)
	}
	var count int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM campaigns`).Scan(&count); err != nil {
		t.Fatalf("count campaigns: %v", err)
	}
	if count != 1 {
		t.Errorf("campaigns = %d, want 1", count)
	}
	updated, err := st.CampaignByName(ctx, "promo")
	if err != nil {
		t.Fatalf("CampaignByName after update: %v", err)
	}
	if updated.CPS != 9 || updated.Trunk != "SIP/other" {
		t.Errorf("update did not apply: cps=%v trunk=%q", updated.CPS, updated.Trunk)
	}
}
