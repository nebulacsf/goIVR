package store

import (
	"context"
	"testing"
	"time"
)

// The heartbeat is the only source for "how many channels are taken right now",
// so the upsert/list/clear cycle has to survive being rewritten every few
// seconds by the same process.
func TestRunStateLifecycle(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, "live")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}

	if err := st.UpsertRunState(ctx, RunState{
		CampaignID: c.ID, PID: 111, Originated: 10, Interested: 1, Completed: 4,
		InFlight: 6, SlotsUsed: 6, MaxChannels: 20,
	}); err != nil {
		t.Fatalf("UpsertRunState: %v", err)
	}
	rows, err := st.ListRunStates(ctx, c.ID)
	if err != nil {
		t.Fatalf("ListRunStates: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("run_state rows = %d, want 1", len(rows))
	}
	if rows[0].SlotsUsed != 6 || rows[0].InFlight != 6 || rows[0].MaxChannels != 20 {
		t.Fatalf("row = %+v, want the published counters", rows[0])
	}
	if rows[0].StartedAt.IsZero() || rows[0].HeartbeatAt.IsZero() {
		t.Fatalf("row = %+v, want both timestamps", rows[0])
	}

	// A second beat of the same pid must update, never duplicate.
	if err := st.UpsertRunState(ctx, RunState{
		CampaignID: c.ID, PID: 111, Originated: 18, Completed: 11, InFlight: 3,
		SlotsUsed: 3, MaxChannels: 20,
	}); err != nil {
		t.Fatalf("second UpsertRunState: %v", err)
	}
	rows, _ = st.ListRunStates(ctx, c.ID)
	if len(rows) != 1 || rows[0].SlotsUsed != 3 || rows[0].Originated != 18 {
		t.Fatalf("rows after refresh = %+v, want a single updated row", rows)
	}
	// StartedAt is the original one, not the refresh time.
	if time.Since(rows[0].StartedAt) > time.Minute {
		t.Fatalf("StartedAt = %v, want the first beat", rows[0].StartedAt)
	}

	// Two processes on the same campaign are two rows: that is how `status`
	// notices a duplicated run.
	if err := st.UpsertRunState(ctx, RunState{CampaignID: c.ID, PID: 222, SlotsUsed: 1, MaxChannels: 20}); err != nil {
		t.Fatalf("UpsertRunState pid 222: %v", err)
	}
	if rows, _ = st.ListRunStates(ctx, c.ID); len(rows) != 2 {
		t.Fatalf("run_state rows = %d, want 2", len(rows))
	}

	// A clean exit removes only its own row.
	if err := st.ClearRunState(ctx, c.ID, 111); err != nil {
		t.Fatalf("ClearRunState: %v", err)
	}
	rows, _ = st.ListRunStates(ctx, c.ID)
	if len(rows) != 1 || rows[0].PID != 222 {
		t.Fatalf("rows after clear = %+v, want only pid 222", rows)
	}
}

// A killed process leaves its row behind; the next `run` prunes it by age.
func TestPruneRunStatesDropsOnlyOldRows(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, "live")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	if err := st.UpsertRunState(ctx, RunState{CampaignID: c.ID, PID: 111}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertRunState(ctx, RunState{CampaignID: c.ID, PID: 222}); err != nil {
		t.Fatal(err)
	}
	// Age one row by hand: the table stores the heartbeat, so a dead process is
	// indistinguishable from an old timestamp.
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE run_state SET heartbeat_at = ? WHERE pid = 222`,
		time.Now().UTC().Add(-time.Hour).Format(timeLayout)); err != nil {
		t.Fatalf("age row: %v", err)
	}

	n, err := st.PruneRunStates(ctx, c.ID, time.Now().UTC().Add(-15*time.Second))
	if err != nil {
		t.Fatalf("PruneRunStates: %v", err)
	}
	if n != 1 {
		t.Fatalf("pruned %d rows, want 1", n)
	}
	rows, _ := st.ListRunStates(ctx, c.ID)
	if len(rows) != 1 || rows[0].PID != 111 {
		t.Fatalf("rows after prune = %+v, want the fresh one", rows)
	}
}

// call_logs only receives a row when a call ends, so the windowed count is
// "attempts that finished since", split by outcome.
func TestCallRateSince(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, "rates")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	other, err := st.EnsureCampaign(ctx, "other")
	if err != nil {
		t.Fatalf("EnsureCampaign other: %v", err)
	}
	if _, _, err := st.ImportLeads(ctx, c.ID, 0, []LeadInput{{Phone: "5551000001"}}); err != nil {
		t.Fatalf("ImportLeads: %v", err)
	}
	claimed, err := st.ClaimPendingLeads(ctx, c.ID, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("ClaimPendingLeads = %+v, err=%v", claimed, err)
	}
	if _, _, err := st.ImportLeads(ctx, other.ID, 0, []LeadInput{{Phone: "5551000002"}}); err != nil {
		t.Fatalf("ImportLeads other: %v", err)
	}
	otherClaimed, err := st.ClaimPendingLeads(ctx, other.ID, 1)
	if err != nil || len(otherClaimed) != 1 {
		t.Fatalf("ClaimPendingLeads other = %+v, err=%v", otherClaimed, err)
	}

	now := time.Now().UTC()
	entries := []CallLog{
		{CampaignID: c.ID, LeadID: claimed[0].ID, Outcome: string(StateInterested), StartedAt: now},
		{CampaignID: c.ID, LeadID: claimed[0].ID, Outcome: string(StateInterested), StartedAt: now},
		{CampaignID: c.ID, LeadID: claimed[0].ID, Outcome: string(StateBusy), StartedAt: now},
		// Outside the window.
		{CampaignID: c.ID, LeadID: claimed[0].ID, Outcome: string(StateNoAnswer), StartedAt: now.Add(-time.Hour)},
		// Another campaign must not be counted.
		{CampaignID: other.ID, LeadID: otherClaimed[0].ID, Outcome: string(StateBusy), StartedAt: now},
	}
	for _, e := range entries {
		if err := st.InsertCallLog(ctx, e); err != nil {
			t.Fatalf("InsertCallLog: %v", err)
		}
	}

	rate, err := st.CallRateSince(ctx, c.ID, now.Add(-5*time.Minute))
	if err != nil {
		t.Fatalf("CallRateSince: %v", err)
	}
	if rate.Total != 3 {
		t.Fatalf("total = %d, want 3", rate.Total)
	}
	if rate.ByOutcome[string(StateInterested)] != 2 || rate.ByOutcome[string(StateBusy)] != 1 {
		t.Fatalf("by outcome = %+v", rate.ByOutcome)
	}
}

// The transient breakdown is what tells a claimed lead apart from a live
// channel, so InProgress must stay the sum of the three.
func TestCampaignStatsSplitsTransientStates(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, "split")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	inputs := []LeadInput{
		{Phone: "5551000001"}, {Phone: "5551000002"}, {Phone: "5551000003"}, {Phone: "5551000004"},
	}
	if _, _, err := st.ImportLeads(ctx, c.ID, 0, inputs); err != nil {
		t.Fatalf("ImportLeads: %v", err)
	}
	claimed, err := st.ClaimPendingLeads(ctx, c.ID, 4)
	if err != nil || len(claimed) != 4 {
		t.Fatalf("ClaimPendingLeads = %+v, err=%v", claimed, err)
	}
	// One stays DIALING (claimed, no channel), one rings, one is answered.
	if err := st.MarkLeadProgress(ctx, claimed[1].ID, StateRinging, "uid-2"); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkLeadProgress(ctx, claimed[2].ID, StateInCall, "uid-3"); err != nil {
		t.Fatal(err)
	}

	stats, err := st.CampaignStats(ctx, c.ID)
	if err != nil {
		t.Fatalf("CampaignStats: %v", err)
	}
	if stats.Dialing != 2 || stats.Ringing != 1 || stats.InCall != 1 {
		t.Fatalf("breakdown = %+v, want 2/1/1", stats)
	}
	if stats.InProgress != stats.Dialing+stats.Ringing+stats.InCall {
		t.Fatalf("InProgress = %d, want the sum of the breakdown", stats.InProgress)
	}
}

// The cause ranking is what tells a dirty lead list apart from a saturated
// trunk, so it has to survive empty causes and stay inside one campaign.
func TestTopHangupCauses(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, "causes")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	other, err := st.EnsureCampaign(ctx, "other")
	if err != nil {
		t.Fatalf("EnsureCampaign other: %v", err)
	}
	if _, _, err := st.ImportLeads(ctx, c.ID, 0, []LeadInput{{Phone: "5551000001"}}); err != nil {
		t.Fatalf("ImportLeads: %v", err)
	}
	claimed, err := st.ClaimPendingLeads(ctx, c.ID, 1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("ClaimPendingLeads = %+v, err=%v", claimed, err)
	}
	leadID := claimed[0].ID
	now := time.Now().UTC()
	entries := []CallLog{
		{CampaignID: c.ID, LeadID: leadID, Outcome: string(StateFailed), HangupCause: "Call rejected", StartedAt: now},
		{CampaignID: c.ID, LeadID: leadID, Outcome: string(StateFailed), HangupCause: "Call rejected", StartedAt: now},
		{CampaignID: c.ID, LeadID: leadID, Outcome: string(StateFailed), HangupCause: "Normal Congestion", StartedAt: now},
		// A final state without a Hangup (rejected Originate, watchdog) must be
		// counted instead of silently dropped.
		{CampaignID: c.ID, LeadID: leadID, Outcome: string(StateBusy), HangupCause: "", StartedAt: now},
		// Another campaign must not leak into the ranking.
		{CampaignID: other.ID, LeadID: leadID, Outcome: string(StateFailed), HangupCause: "Call rejected", StartedAt: now},
	}
	for _, e := range entries {
		if err := st.InsertCallLog(ctx, e); err != nil {
			t.Fatalf("InsertCallLog: %v", err)
		}
	}

	causes, err := st.TopHangupCauses(ctx, c.ID, 3)
	if err != nil {
		t.Fatalf("TopHangupCauses: %v", err)
	}
	if len(causes) != 3 {
		t.Fatalf("causes = %+v, want 3 rows", causes)
	}
	if causes[0].Value != "Call rejected" || causes[0].Count != 2 {
		t.Fatalf("first cause = %+v, want the most frequent one", causes[0])
	}
	// (none) and Normal Congestion tie at 1; the label must be readable.
	var sawNone bool
	for _, c := range causes {
		if c.Value == "(none)" {
			sawNone = true
		}
	}
	if !sawNone {
		t.Fatalf("causes = %+v, want an empty cause labelled (none)", causes)
	}

	// A limit of one keeps the ranking cheap for the dashboard.
	top, err := st.TopHangupCauses(ctx, c.ID, 1)
	if err != nil || len(top) != 1 || top[0].Value != "Call rejected" {
		t.Fatalf("TopHangupCauses(limit 1) = %+v, err=%v", top, err)
	}
}
