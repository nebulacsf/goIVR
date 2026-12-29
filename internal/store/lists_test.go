package store

import (
	"context"
	"strings"
	"testing"
)

// seedList creates a campaign with one list holding a couple of leads, which is
// the smallest thing DeleteList can operate on.
func seedList(t *testing.T, st *Store, campaign, list string) (*Campaign, *List) {
	t.Helper()
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, campaign)
	if err != nil {
		t.Fatal(err)
	}
	l, err := st.EnsureList(ctx, c.ID, list, "test.csv")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ImportLeads(ctx, c.ID, l.ID, []LeadInput{
		{Phone: "5552000001", Name: "One"},
		{Phone: "5552000002", Name: "Two"},
	}); err != nil {
		t.Fatal(err)
	}
	return c, l
}

// DELETING is written by the delete itself and by nothing else: an operator must
// not be able to park a list in it with `lists pause` or a stray update.
func TestSetListStatusRefusesDeletingInBothDirections(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	_, l := seedList(t, st, "promo", "2026-06-01")

	err := st.SetListStatus(ctx, l.ID, ListDeleting)
	if err == nil {
		t.Fatal("SetListStatus accepted DELETING")
	}
	if !strings.Contains(err.Error(), "lists delete") {
		t.Errorf("refusal %q does not name the command that writes the mark", err)
	}

	// A list left in DELETING (an interrupted delete) must not be resurrected by
	// `lists activate` either: its cascade may be half applied.
	if _, err := st.DB().ExecContext(ctx, `UPDATE lists SET status = 'DELETING' WHERE id = ?`, l.ID); err != nil {
		t.Fatal(err)
	}
	err = st.SetListStatus(ctx, l.ID, ListActive)
	if err == nil {
		t.Fatal("SetListStatus moved a DELETING list back to ACTIVE")
	}
	if !strings.Contains(err.Error(), "DELETING") {
		t.Errorf("refusal %q does not explain the DELETING state", err)
	}
}

// The mark is written before the cascade, so a delete interrupted half way leaves
// the list in DELETING with its leads intact, and running it again finishes the
// job: the lookup is by name and does not filter the state out.
func TestDeleteListIsRetryableOnAListLeftDeleting(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, l := seedList(t, st, "promo", "2026-06-01")

	// Simulate a delete that died right after marking the list.
	if _, err := st.DB().ExecContext(ctx, `UPDATE lists SET status = 'DELETING' WHERE id = ?`, l.ID); err != nil {
		t.Fatal(err)
	}
	again, err := st.ResolveList(ctx, c.ID, "2026-06-01")
	if err != nil {
		t.Fatalf("ResolveList on a DELETING list: %v", err)
	}
	if again.Status != ListDeleting {
		t.Fatalf("status = %q, want DELETING", again.Status)
	}

	imp, err := st.DeleteList(ctx, again.ID, false)
	if err != nil {
		t.Fatalf("retry of an interrupted delete: %v", err)
	}
	if imp.Leads == 0 {
		t.Errorf("impact reported %d leads, want the two that were still there", imp.Leads)
	}
	if _, err := st.ResolveList(ctx, c.ID, "2026-06-01"); err == nil {
		t.Fatal("the list is still resolvable after the retry")
	}
}

// A refused delete must not mark the list: the guard runs before the mark, so a
// list that cannot be deleted keeps its real status and the dialer keeps it.
func TestRefusedDeleteLeavesTheListActive(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, l := seedList(t, st, "promo", "2026-06-01")

	leads, err := st.ListLeads(ctx, LeadFilter{CampaignID: c.ID, ListID: l.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkLeadInterested(ctx, leads[0].ID, "uid-hot"); err != nil {
		t.Fatal(err)
	}

	if _, err := st.DeleteList(ctx, l.ID, false); err == nil {
		t.Fatal("DeleteList removed a list with INTERESTED_1 leads without --force")
	}
	after, err := st.ResolveList(ctx, c.ID, "2026-06-01")
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != ListActive {
		t.Errorf("status after the refusal = %q, want ACTIVE", after.Status)
	}
}

// DELETING has to be in the lifecycle list, or Valid() would reject it and the
// status a delete writes would be reported as unknown by every reader.
func TestDeletingIsAKnownListStatus(t *testing.T) {
	if !ListDeleting.Valid() {
		t.Fatal("ListDeleting.Valid() is false")
	}
	if got := listStatusList(); !strings.Contains(got, "DELETING") {
		t.Errorf("listStatusList() = %q, want it to name DELETING", got)
	}
}
