package store

import (
	"context"
	"testing"
	"time"
)

// The stop mark is the only external way to stop a run, so the lifecycle has to
// be exact: write it, see it, consume it, and never let a leftover row poison a
// later run.
func TestStopRequestLifecycle(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	c, err := st.EnsureCampaign(ctx, "stopme")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}

	if ok, err := st.StopRequestedSince(ctx, c.ID, time.Now().UTC().Add(-time.Minute)); err != nil || ok {
		t.Fatalf("StopRequestedSince before any request = %v, %v; want false, nil", ok, err)
	}

	at := time.Now().UTC()
	if err := st.RequestStop(ctx, c.ID, at, "tester", "operator asked"); err != nil {
		t.Fatalf("RequestStop: %v", err)
	}

	rows, err := st.ListStopRequests(ctx, c.ID)
	if err != nil {
		t.Fatalf("ListStopRequests: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("stop_request rows = %d, want 1", len(rows))
	}
	if rows[0].RequestedBy != "tester" || rows[0].Reason != "operator asked" {
		t.Fatalf("row = %+v, want the stored metadata", rows[0])
	}

	// A run that started before the request must obey it.
	if ok, err := st.StopRequestedSince(ctx, c.ID, at.Add(-time.Second)); err != nil || !ok {
		t.Fatalf("StopRequestedSince(after start) = %v, %v; want true, nil", ok, err)
	}
	// A run that started later must ignore it: this is what keeps a stale mark
	// from stopping the next campaign run.
	if ok, err := st.StopRequestedSince(ctx, c.ID, at.Add(time.Second)); err != nil || ok {
		t.Fatalf("StopRequestedSince(before start) = %v, %v; want false, nil", ok, err)
	}

	// Writing again is idempotent: one row per campaign, no error.
	if err := st.RequestStop(ctx, c.ID, at.Add(2*time.Second), "tester", "again"); err != nil {
		t.Fatalf("second RequestStop: %v", err)
	}
	rows, _ = st.ListStopRequests(ctx, c.ID)
	if len(rows) != 1 || rows[0].Reason != "again" {
		t.Fatalf("rows after refresh = %+v, want a single updated row", rows)
	}

	if err := st.ClearStopRequest(ctx, c.ID); err != nil {
		t.Fatalf("ClearStopRequest: %v", err)
	}
	if ok, err := st.StopRequestedSince(ctx, c.ID, at.Add(-time.Hour)); err != nil || ok {
		t.Fatalf("StopRequestedSince after clear = %v, %v; want false, nil", ok, err)
	}
}

// A zero campaignID lists every campaign's marks, which is how `goivr stop`
// without --campaign finds its targets.
func TestListStopRequestsAcrossCampaigns(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	first, err := st.EnsureCampaign(ctx, "one")
	if err != nil {
		t.Fatalf("EnsureCampaign one: %v", err)
	}
	second, err := st.EnsureCampaign(ctx, "two")
	if err != nil {
		t.Fatalf("EnsureCampaign two: %v", err)
	}

	now := time.Now().UTC()
	if err := st.RequestStop(ctx, first.ID, now, "tester", ""); err != nil {
		t.Fatalf("RequestStop first: %v", err)
	}
	if err := st.RequestStop(ctx, second.ID, now, "tester", ""); err != nil {
		t.Fatalf("RequestStop second: %v", err)
	}

	all, err := st.ListStopRequests(ctx, 0)
	if err != nil {
		t.Fatalf("ListStopRequests(0): %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("stop_request rows = %d, want 2", len(all))
	}
}

// A request must name a real campaign; an empty id is a caller bug, not a
// silent no-op.
func TestRequestStopRejectsMissingCampaign(t *testing.T) {
	st := newTestStore(t)
	if err := st.RequestStop(context.Background(), 0, time.Now().UTC(), "tester", ""); err == nil {
		t.Fatal("RequestStop(0) = nil error, want a validation error")
	}
}
