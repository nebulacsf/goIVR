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

// The status commands select with ListHeaders: it must see exactly the lists
// ListRows sees, in the same order, including the ones with no leads at all, and
// without depending on leads or call_logs to answer.
func TestListHeadersMatchesListRowsWithoutReadingLeads(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, l1 := seedList(t, st, "promo", "2026-06-01")
	empty, err := st.CreateList(ctx, c.ID, "2026-06-02", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ImportLeads(ctx, c.ID, empty.ID, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.SetListStatus(ctx, l1.ID, ListPaused); err != nil {
		t.Fatal(err)
	}

	rows, err := st.ListRows(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	headers, err := st.ListHeaders(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(headers) != len(rows) {
		t.Fatalf("ListHeaders returned %d lists, ListRows %d", len(headers), len(rows))
	}
	for i := range headers {
		if headers[i].ID != rows[i].ID || headers[i].Name != rows[i].Name || headers[i].Status != rows[i].Status {
			t.Errorf("row %d: ListHeaders = %+v, ListRows = %+v", i, headers[i], rows[i])
		}
	}
	if headers[0].ID >= headers[1].ID {
		t.Errorf("ListHeaders is not in ORDER BY l.id: %d then %d", headers[0].ID, headers[1].ID)
	}

	// campaignID 0 is "every campaign", the same convention ListRows follows.
	other, otherList := seedList(t, st, "otra", "2026-06-01")
	if _, err := st.ListRows(ctx, other.ID); err != nil {
		t.Fatal(err)
	}
	all, err := st.ListHeaders(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("ListHeaders(0) returned %d lists, want 3", len(all))
	}
	found := false
	for _, l := range all {
		if l.ID == otherList.ID && l.CampaignName == "otra" {
			found = true
		}
	}
	if !found {
		t.Errorf("ListHeaders(0) did not include list %d of campaign %q", otherList.ID, other.Name)
	}
}

// A batch flip is one transaction over the lists table only: every id changes
// and the ids that already carry the target status are reported as unchanged.
func TestSetListsStatusFlipsTheBatchAndReportsWhatChanged(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, _ := seedList(t, st, "promo", "2026-06-01")
	l2, err := st.CreateList(ctx, c.ID, "2026-06-02", "")
	if err != nil {
		t.Fatal(err)
	}
	l3, err := st.CreateList(ctx, c.ID, "2026-06-03", "")
	if err != nil {
		t.Fatal(err)
	}
	headers, err := st.ListHeaders(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, 0, len(headers))
	for _, l := range headers {
		ids = append(ids, l.ID)
	}

	changed, err := st.SetListsStatus(ctx, ids, ListPaused)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 3 {
		t.Fatalf("changed = %v, want all three ids", changed)
	}
	for _, id := range []int64{l2.ID, l3.ID} {
		got, err := st.ListByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != ListPaused {
			t.Errorf("list %d status = %q, want PAUSED", id, got.Status)
		}
	}

	// Running it again changes nothing and reports nothing.
	again, err := st.SetListsStatus(ctx, ids, ListPaused)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Errorf("second pass reported %v as changed", again)
	}

	if _, err := st.SetListsStatus(ctx, nil, ListPaused); err != nil {
		t.Errorf("empty batch: %v", err)
	}
}

// The batch is all-or-nothing: a list whose delete is halfway through refuses the
// whole call, and the lists that would have come before it stay untouched instead
// of being left changed by a loop that died on the third one.
func TestSetListsStatusAbortsTheWholeBatchOnDeleting(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, first := seedList(t, st, "promo", "2026-06-01")
	mid, err := st.CreateList(ctx, c.ID, "2026-06-02", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().ExecContext(ctx, `UPDATE lists SET status = 'DELETING' WHERE id = ?`, mid.ID); err != nil {
		t.Fatal(err)
	}
	last, err := st.CreateList(ctx, c.ID, "2026-06-03", "")
	if err != nil {
		t.Fatal(err)
	}

	_, err = st.SetListsStatus(ctx, []int64{first.ID, mid.ID, last.ID}, ListPaused)
	if err == nil {
		t.Fatal("SetListsStatus moved a batch across a DELETING list")
	}
	if !strings.Contains(err.Error(), "DELETING") {
		t.Errorf("refusal %q does not explain the DELETING state", err)
	}
	for _, id := range []int64{first.ID, last.ID} {
		got, err := st.ListByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != ListActive {
			t.Errorf("list %d ended %q, want ACTIVE: the batch was not rolled back", id, got.Status)
		}
	}

	// The destination guard is the same as the single-row one.
	if _, err := st.SetListsStatus(ctx, []int64{first.ID}, ListDeleting); err == nil {
		t.Fatal("SetListsStatus accepted DELETING as a destination")
	}
	if _, err := st.SetListsStatus(ctx, []int64{first.ID}, ListStatus("NOPE")); err == nil {
		t.Fatal("SetListsStatus accepted an unknown status")
	}
	if _, err := st.SetListsStatus(ctx, []int64{99999}, ListPaused); err == nil {
		t.Fatal("SetListsStatus accepted an id that does not exist")
	}
}
