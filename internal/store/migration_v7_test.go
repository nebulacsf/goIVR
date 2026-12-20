package store

import (
	"context"
	"path/filepath"
	"testing"
)

// The v7 step is purely additive: a file created before it must gain the four
// columns with the defaults that reproduce the previous behaviour (a campaign is
// ACTIVE and never retries, a heartbeat belongs to no run row), keep every row
// it had, and gain the `runs` table.
func TestMigrateV6ToV7AddsColumnsWithSafeDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v6.db")
	// createV5Database ships a pre-v7 schema; opening it chains v6 then v7,
	// which is exactly the upgrade path an installed database goes through.
	createV5Database(t, path)

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open pre-v7 database: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	var version int
	if err := st.DB().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("user_version: %v", err)
	}
	if version != schemaVersion || schemaVersion < 7 {
		t.Fatalf("user_version = %d, schemaVersion = %d, want at least 7", version, schemaVersion)
	}

	// The campaign kept its row and got the defaults of the new columns.
	camp, err := st.CampaignByName(ctx, "promo")
	if err != nil {
		t.Fatalf("CampaignByName after v7: %v", err)
	}
	if camp.Status != CampaignStatusActive {
		t.Errorf("status = %q, want %q", camp.Status, CampaignStatusActive)
	}
	if camp.MaxAttempts != 0 {
		t.Errorf("max_attempts = %d, want 0 (retrying off)", camp.MaxAttempts)
	}
	if len(camp.RetryOutcomes) != 2 || camp.RetryOutcomes[0] != StateBusy || camp.RetryOutcomes[1] != StateNoAnswer {
		t.Errorf("retry_outcomes = %v, want [BUSY NO_ANSWER]", camp.RetryOutcomes)
	}

	// The leads and the audit trail survived the upgrade.
	leads, err := st.ListLeads(ctx, LeadFilter{CampaignID: camp.ID})
	if err != nil {
		t.Fatalf("ListLeads: %v", err)
	}
	if len(leads) != 2 {
		t.Errorf("leads after v7 = %d, want 2", len(leads))
	}

	// `runs` exists and is empty; run_state gained run_id, which defaults to 0.
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM runs`).Scan(&n); err != nil {
		t.Fatalf("runs table missing after v7: %v", err)
	}
	if n != 0 {
		t.Errorf("runs rows = %d, want 0", n)
	}
	cols, err := tableColumns(ctx, st.db, "run_state")
	if err != nil {
		t.Fatalf("table_info(run_state): %v", err)
	}
	if !cols["run_id"] {
		t.Error("run_state.run_id was not added")
	}

	// Re-opening the migrated file must be a no-op: the step probes the columns
	// before issuing any ALTER, so a second run cannot fail with "duplicate
	// column name".
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	st2, err := Open(path)
	if err != nil {
		t.Fatalf("second Open after v7: %v", err)
	}
	defer st2.Close()
	missing, err := st2.v7MissingColumns(ctx)
	if err != nil {
		t.Fatalf("v7MissingColumns: %v", err)
	}
	if len(missing) != 0 {
		t.Errorf("v7 columns still missing after the upgrade: %v", missing)
	}
	report, err := st2.CheckSchema(ctx)
	if err != nil {
		t.Fatalf("CheckSchema: %v", err)
	}
	if len(report.Missing) != 0 || report.ForeignKeyViolations != 0 {
		t.Errorf("schema report after v7 = %+v, want no missing columns and no violations", report)
	}
}

// The retry policy is stored as a comma separated column and read back as
// states; an unreadable value must degrade to "retry nothing" rather than to a
// state the dialer does not know.
func TestParseRetryOutcomesRoundTrip(t *testing.T) {
	cases := []struct {
		raw  string
		want []LeadState
	}{
		{"BUSY,NO_ANSWER", []LeadState{StateBusy, StateNoAnswer}},
		{" busy , no_answer ", []LeadState{StateBusy, StateNoAnswer}},
		{"BUSY,BUSY", []LeadState{StateBusy}},
		{"", nil},
		// A stored column with an unknown entry keeps the states that are still
		// valid: dropping the whole policy would silently stop retrying BUSY.
		{"NOPE,BUSY", []LeadState{StateBusy}},
		{"NOPE", nil},
	}
	for _, tc := range cases {
		got := parseRetryOutcomes(tc.raw)
		if len(got) != len(tc.want) {
			t.Fatalf("parseRetryOutcomes(%q) = %v, want %v", tc.raw, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("parseRetryOutcomes(%q)[%d] = %q, want %q", tc.raw, i, got[i], tc.want[i])
			}
		}
	}
	if _, err := ParseRetryOutcomes("BUSY,NOPE"); err == nil {
		t.Error("ParseRetryOutcomes accepted an unknown state: the CLI must reject a typo")
	}
}
