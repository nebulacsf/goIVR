package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// seedResetCampaign builds a campaign with one lead per interesting state:
// PENDING, BUSY (terminal, retryable) and INTERESTED_1 (must survive a reset).
// It also records one call log and one webhook row so the tests can prove the
// audit trail is untouched by a reset.
func seedResetCampaign(t *testing.T, st *Store) (*Campaign, map[string]*LeadRow) {
	t.Helper()
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ImportLeads(ctx, c.ID, []LeadInput{
		{Phone: "5551000001", Name: "Pending"},
		{Phone: "5551000002", Name: "Busy"},
		{Phone: "5551000003", Name: "Interested"},
	}); err != nil {
		t.Fatal(err)
	}
	leads, err := st.ListLeads(ctx, LeadFilter{CampaignID: c.ID})
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]*LeadRow, len(leads))
	for i := range leads {
		byName[leads[i].Name] = &leads[i]
	}

	busy := byName["Busy"]
	if err := st.CompleteLead(ctx, busy.ID, StateBusy, "uid-busy", false); err != nil {
		t.Fatal(err)
	}
	interested := byName["Interested"]
	if err := st.MarkLeadInterested(ctx, interested.ID, "uid-hot"); err != nil {
		t.Fatal(err)
	}
	if err := st.CompleteLead(ctx, interested.ID, StateInterested, "uid-hot", true); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertCallLog(ctx, CallLog{
		CampaignID: c.ID, LeadID: busy.ID, Uniqueid: "uid-busy", Outcome: string(StateBusy),
		HangupCause: "User busy", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnqueueWebhook(ctx, interested.ID, c.ID, interested.Phone, "http://example.test/hook", `{}`); err != nil {
		t.Fatal(err)
	}
	return c, byName
}

func TestResetLeadsKeepsInterestedAndAuditTrail(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, leads := seedResetCampaign(t, st)

	res, err := st.ResetLeads(ctx, ResetOptions{CampaignID: c.ID})
	if err != nil {
		t.Fatalf("ResetLeads: %v", err)
	}
	if !res.Applied {
		t.Fatal("Applied = false, want true")
	}
	// PENDING stays PENDING, BUSY goes back; INTERESTED_1 is kept.
	if res.Total != 1 || res.ByState[StateBusy] != 1 {
		t.Fatalf("reset result = %+v, want 1 BUSY lead moved", res)
	}
	if res.Kept != 2 {
		t.Fatalf("Kept = %d, want 2 (PENDING + INTERESTED_1)", res.Kept)
	}
	if res.CallLogs != 1 || res.WebhooksPending != 1 {
		t.Fatalf("audit counters = %+v, want 1 call log and 1 pending webhook", res)
	}

	stats, err := st.CampaignStats(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Pending != 2 || stats.Interested != 1 || stats.Busy != 0 {
		t.Fatalf("stats after reset = %+v", stats)
	}

	// The call log and the webhook row survive the reset.
	logs, err := st.ListCallLogs(ctx, CallLogFilter{CampaignID: c.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(logs) != 1 || logs[0].Outcome != string(StateBusy) {
		t.Fatalf("call logs after reset = %+v", logs)
	}
	hooks, err := st.ListWebhookRows(ctx, c.ID, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hooks) != 1 || hooks[0].State != WebhookPending {
		t.Fatalf("webhooks after reset = %+v", hooks)
	}

	// attempts, last_uniqueid and interested_at are history and stay put.
	busy, err := st.LeadByID(ctx, leads["Busy"].ID)
	if err != nil {
		t.Fatal(err)
	}
	if busy.State != StatePending || busy.Attempts != 1 || busy.LastUniqueid != "uid-busy" {
		t.Fatalf("busy lead after reset = %+v, want PENDING with attempts=1 preserved", busy)
	}
	hot, err := st.LeadByID(ctx, leads["Interested"].ID)
	if err != nil {
		t.Fatal(err)
	}
	if hot.InterestedAt == nil {
		t.Fatal("interested_at was lost by the reset")
	}
}

func TestResetLeadsIncludeInterested(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, _ := seedResetCampaign(t, st)

	res, err := st.ResetLeads(ctx, ResetOptions{CampaignID: c.ID, IncludeInterested: true})
	if err != nil {
		t.Fatalf("ResetLeads: %v", err)
	}
	if res.Total != 2 || res.ByState[StateInterested] != 1 || res.ByState[StateBusy] != 1 {
		t.Fatalf("reset result = %+v, want BUSY and INTERESTED_1 moved", res)
	}
	stats, err := st.CampaignStats(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Pending != 3 || stats.Interested != 0 {
		t.Fatalf("stats after include-interested reset = %+v", stats)
	}
}

func TestResetLeadsDryRunWritesNothing(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, _ := seedResetCampaign(t, st)

	res, err := st.ResetLeads(ctx, ResetOptions{CampaignID: c.ID, DryRun: true})
	if err != nil {
		t.Fatalf("ResetLeads dry run: %v", err)
	}
	if res.Applied {
		t.Fatal("Applied = true on a dry run")
	}
	if res.Total != 1 {
		t.Fatalf("Total = %d, want 1 (the dry run must still count)", res.Total)
	}
	stats, err := st.CampaignStats(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Busy != 1 {
		t.Fatalf("stats after dry run = %+v, want the BUSY lead untouched", stats)
	}
}

func TestResetLeadsRefusesTransientWithoutForce(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, _ := seedResetCampaign(t, st)

	// A claimed lead is what a running dialer holds in memory.
	claimed, err := st.ClaimPendingLeads(ctx, c.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 {
		t.Fatalf("claimed %d leads, want 1", len(claimed))
	}

	if _, err := st.ResetLeads(ctx, ResetOptions{CampaignID: c.ID}); err == nil {
		t.Fatal("ResetLeads succeeded with a DIALING lead and no Force")
	}
	res, err := st.ResetLeads(ctx, ResetOptions{CampaignID: c.ID, Force: true})
	if err != nil {
		t.Fatalf("ResetLeads with Force: %v", err)
	}
	if res.Transient != 1 || !res.Applied {
		t.Fatalf("forced reset = %+v, want the transient lead reverted", res)
	}
}

func TestResetLeadsRejectsInterestedOnlySelection(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, _ := seedResetCampaign(t, st)

	_, err := st.ResetLeads(ctx, ResetOptions{CampaignID: c.ID, States: []LeadState{StateInterested}})
	if err == nil {
		t.Fatal("expected an error when every selected state is INTERESTED_1")
	}
}

func TestSetLeadState(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, leads := seedResetCampaign(t, st)
	busy := leads["Busy"]

	if err := st.SetLeadState(ctx, busy.ID, StatePending); err != nil {
		t.Fatalf("SetLeadState: %v", err)
	}
	got, err := st.LeadByID(ctx, busy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StatePending {
		t.Fatalf("state = %s, want PENDING", got.State)
	}

	if err := st.SetLeadState(ctx, busy.ID, LeadState("NOPE")); err == nil {
		t.Fatal("expected an error for an unknown state")
	}
	if err := st.SetLeadState(ctx, busy.ID, StateDialing); err == nil {
		t.Fatal("expected an error for a transient state")
	}
	if err := st.SetLeadState(ctx, 999999, StatePending); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	_ = c
}

func TestListCampaignsAggregates(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, leads := seedResetCampaign(t, st)
	if _, err := st.EnsureCampaign(ctx, "empty"); err != nil {
		t.Fatal(err)
	}

	rows, err := st.ListCampaigns(ctx)
	if err != nil {
		t.Fatalf("ListCampaigns: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d campaigns, want 2", len(rows))
	}
	promo := rows[0]
	if promo.Name != "promo" || promo.Total != 3 || promo.Pending != 1 || promo.Interested != 1 ||
		promo.Busy != 1 || promo.Calls != 1 || promo.HooksPending != 1 || promo.HooksDead != 0 {
		t.Fatalf("promo summary = %+v", promo)
	}
	empty := rows[1]
	if empty.Name != "empty" || empty.Total != 0 || empty.Calls != 0 {
		t.Fatalf("empty campaign summary = %+v", empty)
	}
	_ = c
	_ = leads
}

func TestListLeadsFilters(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, _ := seedResetCampaign(t, st)

	all, err := st.ListLeads(ctx, LeadFilter{CampaignID: c.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("got %d leads, want 3", len(all))
	}
	if all[0].CampaignName != "promo" {
		t.Fatalf("campaign name = %q, want promo", all[0].CampaignName)
	}

	busy, err := st.ListLeads(ctx, LeadFilter{CampaignID: c.ID, States: []LeadState{StateBusy}})
	if err != nil {
		t.Fatal(err)
	}
	if len(busy) != 1 || busy[0].State != StateBusy {
		t.Fatalf("state filter = %+v", busy)
	}

	partial, err := st.ListLeads(ctx, LeadFilter{CampaignID: c.ID, Phone: "000002"})
	if err != nil {
		t.Fatal(err)
	}
	if len(partial) != 1 || partial[0].Phone != "5551000002" {
		t.Fatalf("phone filter = %+v", partial)
	}

	limited, err := st.ListLeads(ctx, LeadFilter{CampaignID: c.ID, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(limited) != 2 {
		t.Fatalf("got %d leads with Limit 2", len(limited))
	}
}

func TestListCallLogsFilters(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, leads := seedResetCampaign(t, st)

	byPhone, err := st.ListCallLogs(ctx, CallLogFilter{Phone: "000002"})
	if err != nil {
		t.Fatal(err)
	}
	if len(byPhone) != 1 || byPhone[0].Phone != "5551000002" || byPhone[0].CampaignName != "promo" {
		t.Fatalf("phone filter = %+v", byPhone)
	}

	byOutcome, err := st.ListCallLogs(ctx, CallLogFilter{CampaignID: c.ID, Outcome: string(StateBusy)})
	if err != nil {
		t.Fatal(err)
	}
	if len(byOutcome) != 1 {
		t.Fatalf("outcome filter = %+v", byOutcome)
	}
	if empty, err := st.ListCallLogs(ctx, CallLogFilter{CampaignID: c.ID, Outcome: "NO_ANSWER"}); err != nil || len(empty) != 0 {
		t.Fatalf("unused outcome = %+v, err=%v", empty, err)
	}

	future := time.Now().UTC().Add(24 * time.Hour).Format("2006-01-02")
	none, err := st.ListCallLogs(ctx, CallLogFilter{Since: future})
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Fatalf("since filter returned %d rows, want 0", len(none))
	}

	past := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02")
	if rows, err := st.ListCallLogs(ctx, CallLogFilter{Since: past}); err != nil || len(rows) != 1 {
		t.Fatalf("since filter = %d rows, err=%v, want 1", len(rows), err)
	}
	_ = leads
}

func TestListWebhookRowsFilters(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, leads := seedResetCampaign(t, st)

	all, err := st.ListWebhookRows(ctx, 0, "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].CampaignName != "promo" || all[0].Phone != leads["Interested"].Phone {
		t.Fatalf("webhook rows = %+v", all)
	}
	if all[0].SentAt != nil {
		t.Fatalf("SentAt = %v, want nil for a pending hook", all[0].SentAt)
	}

	if err := st.MarkWebhookSent(ctx, all[0].ID); err != nil {
		t.Fatal(err)
	}
	sent, err := st.ListWebhookRows(ctx, c.ID, "000003", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || sent[0].State != WebhookSent || sent[0].SentAt == nil {
		t.Fatalf("sent webhook row = %+v", sent)
	}
	if none, err := st.ListWebhookRows(ctx, c.ID, "999999", 10); err != nil || len(none) != 0 {
		t.Fatalf("non matching phone = %+v, err=%v", none, err)
	}
}

func TestAllLeadStatesCoversEveryValidState(t *testing.T) {
	for _, st := range AllLeadStates() {
		if !st.Valid() {
			t.Fatalf("AllLeadStates returned invalid state %q", st)
		}
	}
	if len(AllLeadStates()) != 9 {
		t.Fatalf("AllLeadStates returned %d states, want 9", len(AllLeadStates()))
	}
}
