package store

import (
	"context"
	"path/filepath"
	"testing"
)

// newTestStore opens a throwaway database inside the test's temp dir.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestOpenAppliesSchemaAndIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	var version int
	if err := st.DB().QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("user_version: %v", err)
	}
	if version != schemaVersion {
		t.Errorf("user_version = %d, want %d", version, schemaVersion)
	}
	for _, table := range []string{"campaigns", "leads", "call_logs", "webhook_queue"} {
		var name string
		err := st.DB().QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name = ?`, table).Scan(&name)
		if err != nil {
			t.Errorf("table %s missing: %v", table, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Re-opening must not fail on the already existing objects.
	again, err := Open(path)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer again.Close()
}

func TestEnsureAndResolveCampaign(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	c, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	if c.ID == 0 || c.Name != "promo" {
		t.Fatalf("unexpected campaign: %+v", c)
	}
	// Idempotent.
	again, err := st.EnsureCampaign(ctx, "promo")
	if err != nil || again.ID != c.ID {
		t.Fatalf("EnsureCampaign not idempotent: %+v err=%v", again, err)
	}

	byName, err := st.ResolveCampaign(ctx, "promo")
	if err != nil || byName.ID != c.ID {
		t.Fatalf("ResolveCampaign(name) = %+v, err=%v", byName, err)
	}
	byID, err := st.ResolveCampaign(ctx, "1")
	if err != nil || byID.ID != c.ID {
		t.Fatalf("ResolveCampaign(id) = %+v, err=%v", byID, err)
	}
	if _, err := st.ResolveCampaign(ctx, "missing"); err == nil {
		t.Fatal("ResolveCampaign(missing) should fail")
	}
}

func TestImportLeadsDeduplicates(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}

	inserted, dups, err := st.ImportLeads(ctx, c.ID, []LeadInput{
		{Phone: "5551000001", Name: "Alice"},
		{Phone: "5551000002", Name: "Bob"},
		{Phone: "5551000001", Name: "Alice again"}, // duplicate inside the batch
	})
	if err != nil {
		t.Fatalf("ImportLeads: %v", err)
	}
	if inserted != 2 || dups != 1 {
		t.Fatalf("inserted=%d dups=%d, want 2 and 1", inserted, dups)
	}

	// Importing the same numbers again inserts nothing.
	inserted, dups, err = st.ImportLeads(ctx, c.ID, []LeadInput{{Phone: "5551000001"}})
	if err != nil {
		t.Fatalf("second ImportLeads: %v", err)
	}
	if inserted != 0 || dups != 1 {
		t.Fatalf("second import inserted=%d dups=%d, want 0 and 1", inserted, dups)
	}

	stats, err := st.CampaignStats(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Total != 2 || stats.Pending != 2 {
		t.Fatalf("stats = %+v, want 2 pending of 2", stats)
	}
}

func TestClaimCompleteAndRevert(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ImportLeads(ctx, c.ID, []LeadInput{{Phone: "5551000001"}, {Phone: "5551000002"}}); err != nil {
		t.Fatal(err)
	}

	claimed, err := st.ClaimPendingLeads(ctx, c.ID, 1)
	if err != nil {
		t.Fatalf("ClaimPendingLeads: %v", err)
	}
	if len(claimed) != 1 || claimed[0].State != StateDialing {
		t.Fatalf("claimed = %+v, want one lead in DIALING", claimed)
	}
	// A second claim must not hand out the same lead.
	second, err := st.ClaimPendingLeads(ctx, c.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 1 || second[0].ID == claimed[0].ID {
		t.Fatalf("second claim = %+v, expected the other lead", second)
	}

	if err := st.MarkLeadInterested(ctx, claimed[0].ID, "uid-1"); err != nil {
		t.Fatalf("MarkLeadInterested: %v", err)
	}
	if err := st.CompleteLead(ctx, claimed[0].ID, StateInterested, "uid-1", true); err != nil {
		t.Fatalf("CompleteLead: %v", err)
	}
	rows, err := st.ExportRows(ctx, c.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Attempts != 1 || rows[0].InterestedAt == nil {
		t.Fatalf("export rows = %+v", rows)
	}

	// The remaining lead is left transient, as if the process had crashed.
	if reverted, err := st.RevertTransientStates(ctx, c.ID); err != nil || reverted != 1 {
		t.Fatalf("RevertTransientStates = %d, err=%v, want 1", reverted, err)
	}
	stats, err := st.CampaignStats(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Interested != 1 || stats.Pending != 1 || stats.InProgress != 0 {
		t.Fatalf("stats after revert = %+v", stats)
	}
}

func TestWebhookOutboxLifecycle(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ImportLeads(ctx, c.ID, []LeadInput{{Phone: "5551000001"}}); err != nil {
		t.Fatal(err)
	}
	leads, err := st.ClaimPendingLeads(ctx, c.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	lead := leads[0]
	if err := st.CompleteLead(ctx, lead.ID, StateInterested, "uid-1", true); err != nil {
		t.Fatal(err)
	}

	id, err := st.EnqueueWebhook(ctx, lead.ID, c.ID, lead.Phone, "http://127.0.0.1:1/hook", `{"phone":"5551000001"}`)
	if err != nil {
		t.Fatalf("EnqueueWebhook: %v", err)
	}
	if pending, dead, err := st.WebhookQueueDepth(ctx); err != nil || pending != 1 || dead != 0 {
		t.Fatalf("depth = %d/%d err=%v, want 1 pending", pending, dead, err)
	}

	claimed, err := st.ClaimDueWebhooks(ctx, 10)
	if err != nil {
		t.Fatalf("ClaimDueWebhooks: %v", err)
	}
	if len(claimed) != 1 || claimed[0].ID != id || claimed[0].State != WebhookSending {
		t.Fatalf("claimed = %+v", claimed)
	}
	// A claimed row is not handed out again until it is rescheduled.
	if again, err := st.ClaimDueWebhooks(ctx, 10); err != nil || len(again) != 0 {
		t.Fatalf("double claim = %+v, err=%v", again, err)
	}
	// A crashed worker leaves SENDING behind; the next start recovers it.
	if _, err := st.ResetStaleWebhooks(ctx); err != nil {
		t.Fatal(err)
	}
	if recovered, err := st.ClaimDueWebhooks(ctx, 10); err != nil || len(recovered) != 1 {
		t.Fatalf("recovered = %+v, err=%v", recovered, err)
	}
	if err := st.MarkWebhookSent(ctx, id); err != nil {
		t.Fatal(err)
	}
	if pending, _, err := st.WebhookQueueDepth(ctx); err != nil || pending != 0 {
		t.Fatalf("pending after send = %d, err=%v", pending, err)
	}
}

func TestCallLogIsPersisted(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ImportLeads(ctx, c.ID, []LeadInput{{Phone: "5551000001"}}); err != nil {
		t.Fatal(err)
	}
	leads, err := st.ClaimPendingLeads(ctx, c.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertCallLog(ctx, CallLog{
		CampaignID: c.ID, LeadID: leads[0].ID, ActionID: "a1", Uniqueid: "u1",
		Outcome: string(StateBusy), HangupCause: "User busy",
	}); err != nil {
		t.Fatalf("InsertCallLog: %v", err)
	}
	var count int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM call_logs WHERE lead_id = ?`, leads[0].ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("call_logs rows = %d, want 1", count)
	}
}

func TestLeadStateValidation(t *testing.T) {
	for _, s := range []LeadState{StatePending, StateDialing, StateRinging, StateInCall,
		StateInterested, StateAnswered, StateNoAnswer, StateBusy, StateFailed} {
		if !s.Valid() {
			t.Errorf("%s should be valid", s)
		}
	}
	if LeadState("NOPE").Valid() {
		t.Error("unknown state reported as valid")
	}
}
