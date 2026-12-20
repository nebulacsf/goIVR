package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// A database created by v8 is born with the auto-reset policy on and without a
// limit: that is what `setupDefaults` mirrors, so a raw INSERT and `setup`
// agree on what "not configured yet" means.
func TestNewDatabaseHasAutoResetOnWithoutLimit(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	if !camp.AutoReset {
		t.Error("auto_reset = off on a brand-new campaign, want on")
	}
	if camp.AutoResetLimit != 0 {
		t.Errorf("auto_reset_limit = %d, want 0 (no limit)", camp.AutoResetLimit)
	}
}

// The v8 step is additive: a file created before it gains the three columns
// with the requested defaults (auto-reset on, no limit, zero recycle passes)
// and keeps every row it had.
func TestMigrateV7ToV8DefaultsToAutoResetOnNoLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	// createV5Database ships a pre-v7 schema; opening it chains v6, v7 and v8,
	// which is the upgrade path an installed database goes through.
	createV5Database(t, path)

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open pre-v8 database: %v", err)
	}
	defer st.Close()
	ctx := context.Background()

	var version int
	if err := st.DB().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("user_version: %v", err)
	}
	if version != schemaVersion || schemaVersion < 8 {
		t.Fatalf("user_version = %d, schemaVersion = %d, want 8", version, schemaVersion)
	}

	camp, err := st.CampaignByName(ctx, "promo")
	if err != nil {
		t.Fatalf("CampaignByName after v8: %v", err)
	}
	if !camp.AutoReset {
		t.Error("auto_reset = off after the v8 upgrade, want on")
	}
	if camp.AutoResetLimit != 0 {
		t.Errorf("auto_reset_limit = %d after the upgrade, want 0 (no limit)", camp.AutoResetLimit)
	}

	// `runs` gained the counter, defaulting to 0 on the rows it already had.
	if _, err := st.DB().Exec(`INSERT INTO runs (campaign_id, started_at, heartbeat_at) VALUES (?, ?, ?)`,
		camp.ID, nowStr(), nowStr()); err != nil {
		t.Fatalf("insert run: %v", err)
	}
	var autoResets int
	if err := st.DB().QueryRow(`SELECT auto_resets FROM runs ORDER BY id DESC LIMIT 1`).Scan(&autoResets); err != nil {
		t.Fatalf("read runs.auto_resets: %v", err)
	}
	if autoResets != 0 {
		t.Errorf("runs.auto_resets = %d, want 0", autoResets)
	}

	// Re-opening must be a no-op: the step probes the columns before any ALTER.
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	st2, err := Open(path)
	if err != nil {
		t.Fatalf("second Open after v8: %v", err)
	}
	defer st2.Close()
	missing, err := st2.v8MissingColumns(ctx)
	if err != nil {
		t.Fatalf("v8MissingColumns: %v", err)
	}
	if len(missing) != 0 {
		t.Errorf("v8 columns still missing after the upgrade: %v", missing)
	}
	report, err := st2.CheckSchema(ctx)
	if err != nil {
		t.Fatalf("CheckSchema: %v", err)
	}
	if len(report.Missing) != 0 || report.ForeignKeyViolations != 0 {
		t.Errorf("schema report after v8 = %+v, want no missing columns and no violations", report)
	}
}

// AutoResetCampaign recycles the leads of the ACTIVE lists and nothing else:
// INTERESTED_1, ANSWERED_NO_DTMF and PENDING stay untouched, the leads of a
// PAUSED list are not dialed again, and a lead that already spent its attempt
// budget is left alone when the retry policy set one.
func TestAutoResetCampaignRecyclesOnlyDialableLeads(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	active, err := st.EnsureList(ctx, camp.ID, "2026-06-01", "hoy.csv")
	if err != nil {
		t.Fatal(err)
	}
	paused, err := st.EnsureList(ctx, camp.ID, "2026-05-31", "ayer.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ImportLeads(ctx, camp.ID, active.ID, []LeadInput{
		{Phone: "600111001", Name: "no answer"},
		{Phone: "600111002", Name: "busy"},
		{Phone: "600111003", Name: "interested"},
		{Phone: "600111004", Name: "answered"},
		{Phone: "600111005", Name: "pending"},
		{Phone: "600111006", Name: "spent"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ImportLeads(ctx, camp.ID, paused.ID, []LeadInput{
		{Phone: "600111007", Name: "paused list"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetListStatus(ctx, paused.ID, ListPaused); err != nil {
		t.Fatal(err)
	}

	old := time.Now().UTC().Add(-time.Hour).Format(timeLayout)
	setState := func(phone string, state LeadState, attempts int) {
		t.Helper()
		if _, err := st.DB().ExecContext(ctx,
			`UPDATE leads SET state = ?, attempts = ?, updated_at = ? WHERE phone = ?`,
			string(state), attempts, old, phone); err != nil {
			t.Fatalf("setup %s: %v", phone, err)
		}
	}
	setState("600111001", StateNoAnswer, 1)
	setState("600111002", StateBusy, 1)
	setState("600111003", StateInterested, 1)
	setState("600111004", StateAnswered, 1)
	setState("600111005", StatePending, 0)
	setState("600111006", StateBusy, 3)
	setState("600111007", StateNoAnswer, 1)

	// The leads a run just dialed are the ones it recycles, so there is no
	// recency guard: updated_at being "now" must not exclude them.
	fresh := time.Now().UTC().Format(timeLayout)
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE leads SET state = ?, updated_at = ? WHERE phone = ?`,
		string(StateNoAnswer), fresh, "600111001"); err != nil {
		t.Fatal(err)
	}

	// maxAttempts 3 leaves the lead that spent its budget (attempts 3) alone.
	n, err := st.AutoResetCampaign(ctx, camp.ID, 3)
	if err != nil {
		t.Fatalf("AutoResetCampaign: %v", err)
	}
	if n != 2 {
		t.Fatalf("AutoResetCampaign moved %d leads, want 2 (NO_ANSWER and BUSY of the ACTIVE list)", n)
	}
	stateOf := func(phone string) LeadState {
		t.Helper()
		var state string
		if err := st.DB().QueryRowContext(ctx, `SELECT state FROM leads WHERE phone = ?`, phone).Scan(&state); err != nil {
			t.Fatalf("read %s: %v", phone, err)
		}
		return LeadState(state)
	}
	for phone, want := range map[string]LeadState{
		"600111001": StatePending,
		"600111002": StatePending,
		"600111003": StateInterested,
		"600111004": StateAnswered,
		"600111005": StatePending,
		"600111006": StateBusy,
		"600111007": StateNoAnswer,
	} {
		if got := stateOf(phone); got != want {
			t.Errorf("lead %s = %s, want %s", phone, got, want)
		}
	}

	// attempts is history: the recycle must not touch it.
	var attempts int
	if err := st.DB().QueryRowContext(ctx, `SELECT attempts FROM leads WHERE phone = ?`, "600111001").Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 {
		t.Errorf("attempts after auto reset = %d, want 1", attempts)
	}

	// With no retry budget (0) the spent lead is recycled too: only the
	// terminal verdicts and the PAUSED list stay out.
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE leads SET state = ?, updated_at = ? WHERE phone = ?`,
		string(StateBusy), old, "600111006"); err != nil {
		t.Fatal(err)
	}
	n, err = st.AutoResetCampaign(ctx, camp.ID, 0)
	if err != nil {
		t.Fatalf("AutoResetCampaign(0): %v", err)
	}
	if n != 1 {
		t.Fatalf("AutoResetCampaign with no retry budget moved %d leads, want 1", n)
	}
	if got := stateOf("600111006"); got != StatePending {
		t.Errorf("spent lead = %s, want PENDING when the campaign does not retry", got)
	}
	if got := stateOf("600111003"); got != StateInterested {
		t.Errorf("INTERESTED_1 lead = %s, want it untouched", got)
	}
	if got := stateOf("600111004"); got != StateAnswered {
		t.Errorf("ANSWERED_NO_DTMF lead = %s, want it untouched", got)
	}
	if got := stateOf("600111007"); got != StateNoAnswer {
		t.Errorf("PAUSED list lead = %s, want it untouched", got)
	}

	// A lead in a transient state means a dialer holds it in memory: the call
	// refuses and moves nothing rather than dialing it twice.
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE leads SET state = ?, updated_at = ? WHERE phone = ?`,
		string(StateNoAnswer), old, "600111001"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE leads SET state = ?, updated_at = ? WHERE phone = ?`,
		string(StateInCall), time.Now().UTC().Format(timeLayout), "600111005"); err != nil {
		t.Fatal(err)
	}
	if n, err := st.AutoResetCampaign(ctx, camp.ID, 0); err != nil || n != 0 {
		t.Errorf("AutoResetCampaign with a transient lead = %d, %v; want 0, nil", n, err)
	}
	if got := stateOf("600111001"); got != StateNoAnswer {
		t.Errorf("lead recycled while a call was in flight = %s, want NO_ANSWER", got)
	}
}
