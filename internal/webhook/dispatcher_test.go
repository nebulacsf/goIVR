package webhook

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"goivr/internal/store"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "hooks.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// enqueue inserts one campaign + one lead and one webhook job for it.
func enqueue(t *testing.T, st *store.Store, url string) store.WebhookItem {
	t.Helper()
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "hooks")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	if _, _, err := st.ImportLeads(ctx, camp.ID, 0, []store.LeadInput{{Phone: "5551000009"}}); err != nil {
		t.Fatalf("ImportLeads: %v", err)
	}
	leads, err := st.ClaimPendingLeads(ctx, camp.ID, 1)
	if err != nil || len(leads) != 1 {
		t.Fatalf("ClaimPendingLeads err=%v leads=%d", err, len(leads))
	}
	lead := leads[0]
	if _, err := st.EnqueueWebhook(ctx, lead.ID, camp.ID, 0, "", lead.Phone, url, `{"lead_id":1}`); err != nil {
		t.Fatalf("EnqueueWebhook: %v", err)
	}
	items, err := st.ClaimDueWebhooks(ctx, 1)
	if err != nil || len(items) != 1 {
		t.Fatalf("ClaimDueWebhooks err=%v items=%d", err, len(items))
	}
	return items[0]
}

func TestDeliverPostsJSONAndMarksSent(t *testing.T) {
	var gotBody atomic.Value
	var gotCT atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		body, _ := io.ReadAll(r.Body)
		gotBody.Store(string(body))
		gotCT.Store(r.Header.Get("Content-Type"))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	st := newTestStore(t)
	item := enqueue(t, st, srv.URL)
	d, err := New(st, Config{DefaultURL: srv.URL, Client: srv.Client()}, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	d.deliver(context.Background(), &item)

	if got := gotBody.Load(); got != `{"lead_id":1}` {
		t.Errorf("body = %v, want the queued payload", got)
	}
	if got := gotCT.Load(); got != "application/json" {
		t.Errorf("Content-Type = %v, want application/json", got)
	}
	sent, failed, dead := d.Stats()
	if sent != 1 || failed != 0 || dead != 0 {
		t.Fatalf("stats sent=%d failed=%d dead=%d, want 1/0/0", sent, failed, dead)
	}
	pending, _, err := st.WebhookQueueDepth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("queue depth = %d, want 0 after a successful delivery", pending)
	}
}

func TestDeliverReschedulesOnFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	st := newTestStore(t)
	item := enqueue(t, st, srv.URL)
	d, err := New(st, Config{DefaultURL: srv.URL, Client: srv.Client()}, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	d.deliver(context.Background(), &item)

	if _, failed, _ := d.Stats(); failed != 1 {
		t.Fatalf("failed = %d, want 1", failed)
	}
	// The job must be PENDING again but not due yet (1 minute backoff).
	if due, err := st.ClaimDueWebhooks(context.Background(), 5); err != nil || len(due) != 0 {
		t.Fatalf("a failed job was immediately due again: len=%d err=%v", len(due), err)
	}
	pending, _, err := st.WebhookQueueDepth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("queue depth = %d, want 1", pending)
	}
}

func TestDeliverMarksDeadAfterRetryBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	st := newTestStore(t)
	item := enqueue(t, st, srv.URL)
	d, err := New(st, Config{DefaultURL: srv.URL, Client: srv.Client(), MaxAttempts: 1}, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	d.deliver(context.Background(), &item)

	if _, _, dead := d.Stats(); dead != 1 {
		t.Fatalf("dead = %d, want 1", dead)
	}
	pending, dead, err := st.WebhookQueueDepth(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pending != 0 || dead != 1 {
		t.Fatalf("queue pending=%d dead=%d, want 0/1", pending, dead)
	}
}

func TestDeliverWithoutURLIsDead(t *testing.T) {
	st := newTestStore(t)
	item := enqueue(t, st, "")
	d, err := New(st, Config{}, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d.deliver(context.Background(), &item)
	if _, _, dead := d.Stats(); dead != 1 {
		t.Fatalf("dead = %d, want 1 when no URL is configured", dead)
	}
}

// A worker must pick up a due job on its own within one poll interval.
func TestWorkerDeliversQueuedJob(t *testing.T) {
	delivered := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case delivered <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	st := newTestStore(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "hooks")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	if _, _, err := st.ImportLeads(ctx, camp.ID, 0, []store.LeadInput{{Phone: "5551000010"}}); err != nil {
		t.Fatalf("ImportLeads: %v", err)
	}
	leads, _ := st.ClaimPendingLeads(ctx, camp.ID, 1)
	if _, err := st.EnqueueWebhook(ctx, leads[0].ID, camp.ID, 0, "", leads[0].Phone, srv.URL, `{}`); err != nil {
		t.Fatalf("EnqueueWebhook: %v", err)
	}

	d, err := New(st, Config{DefaultURL: srv.URL, Workers: 2, PollInterval: 20 * time.Millisecond, Client: srv.Client()}, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.Start(runCtx)

	select {
	case <-delivered:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never delivered the queued job")
	}
	cancel()
	d.Wait()
}

func TestBackoffLadder(t *testing.T) {
	want := []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	for i, w := range want {
		if got := backoffFor(i + 1); got != w {
			t.Errorf("backoffFor(%d) = %s, want %s", i+1, got, w)
		}
	}
}
