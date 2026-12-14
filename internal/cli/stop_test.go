package cli

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goivr/internal/store"
)

// newStopTestApp opens a throwaway database wired into an app, the state
// PersistentPreRunE would produce in a real invocation.
func newStopTestApp(t *testing.T) (*app, *store.Store, store.Campaign) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stop.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	camp, err := st.EnsureCampaign(context.Background(), "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	a := &app{st: st, log: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))}
	return a, st, *camp
}

// runStopCmd executes the stop command with usage and error printing silenced,
// returning everything it wrote to stdout.
func runStopCmd(t *testing.T, a *app, args ...string) (string, error) {
	t.Helper()
	cmd := newStopCmd(a)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return buf.String(), err
}

// With no live heartbeat there is nothing to stop, and --dry-run must not write
// a mark that a later run would have to clean up.
func TestStopDryRunWithoutLiveRunWritesNothing(t *testing.T) {
	a, st, camp := newStopTestApp(t)

	out, err := runStopCmd(t, a, "--campaign", camp.Name, "--dry-run")
	if err != nil {
		t.Fatalf("stop --dry-run: %v", err)
	}
	if !strings.Contains(out, "no live run") {
		t.Fatalf("output = %q, want it to report that there is no live run", out)
	}
	marks, err := st.ListStopRequests(context.Background(), camp.ID)
	if err != nil {
		t.Fatalf("ListStopRequests: %v", err)
	}
	if len(marks) != 0 {
		t.Fatalf("stop_request rows = %d, want 0 (dry run must not write)", len(marks))
	}
}

// A fresh heartbeat is the signal that a run is alive: the command must name it
// and, without --dry-run, leave exactly one stop mark for it.
func TestStopWritesOneMarkForLiveRun(t *testing.T) {
	a, st, camp := newStopTestApp(t)
	ctx := context.Background()
	if err := st.UpsertRunState(ctx, store.RunState{
		CampaignID: camp.ID, PID: 4242, SlotsUsed: 2, MaxChannels: 10,
	}); err != nil {
		t.Fatalf("UpsertRunState: %v", err)
	}

	dryOut, err := runStopCmd(t, a, "--campaign", camp.Name, "--dry-run")
	if err != nil {
		t.Fatalf("stop --dry-run: %v", err)
	}
	if !strings.Contains(dryOut, "4242") || !strings.Contains(dryOut, camp.Name) {
		t.Fatalf("dry-run output = %q, want the target pid and campaign", dryOut)
	}
	marks, err := st.ListStopRequests(ctx, camp.ID)
	if err != nil {
		t.Fatalf("ListStopRequests: %v", err)
	}
	if len(marks) != 0 {
		t.Fatalf("stop_request rows after --dry-run = %d, want 0", len(marks))
	}

	// A short timeout keeps the test fast: nobody is draining, so the real run's
	// heartbeat never disappears and the command reports it as still running.
	out, err := runStopCmd(t, a, "--campaign", camp.Name, "--timeout", "0s")
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !strings.Contains(out, "stop requested") {
		t.Fatalf("output = %q, want the stop request to be reported", out)
	}
	marks, err = st.ListStopRequests(ctx, camp.ID)
	if err != nil {
		t.Fatalf("ListStopRequests: %v", err)
	}
	if len(marks) != 1 {
		t.Fatalf("stop_request rows = %d, want exactly 1", len(marks))
	}
	if marks[0].CampaignID != camp.ID {
		t.Fatalf("mark campaign = %d, want %d", marks[0].CampaignID, camp.ID)
	}
	if marks[0].RequestedBy == "" {
		t.Fatal("mark has no requested_by: the operator wants to know who asked")
	}
}

// Without --campaign the command targets every campaign with a live run, which
// is the batch case: several campaigns dialing at once.
func TestStopWithoutCampaignTargetsEveryLiveRun(t *testing.T) {
	a, st, camp := newStopTestApp(t)
	ctx := context.Background()
	second, err := st.EnsureCampaign(ctx, "other")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	for _, target := range []struct {
		id  int64
		pid int
	}{{camp.ID, 1001}, {second.ID, 2002}} {
		if err := st.UpsertRunState(ctx, store.RunState{CampaignID: target.id, PID: target.pid, MaxChannels: 5}); err != nil {
			t.Fatalf("UpsertRunState: %v", err)
		}
	}

	out, err := runStopCmd(t, a, "--timeout", "0s")
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	for _, want := range []string{"promo", "other", "1001", "2002"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output = %q, want it to mention %q", out, want)
		}
	}
	all, err := st.ListStopRequests(ctx, 0)
	if err != nil {
		t.Fatalf("ListStopRequests: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("stop_request rows = %d, want 2", len(all))
	}
}

// A stale heartbeat belongs to a dead process: it must not be reported as a
// live run nor produce a stop mark.
func TestStopIgnoresStaleHeartbeat(t *testing.T) {
	a, st, camp := newStopTestApp(t)
	ctx := context.Background()
	if err := st.UpsertRunState(ctx, store.RunState{CampaignID: camp.ID, PID: 777, MaxChannels: 5}); err != nil {
		t.Fatalf("UpsertRunState: %v", err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`UPDATE run_state SET heartbeat_at = ? WHERE pid = 777`,
		time.Now().UTC().Add(-2*runHeartbeatTTL).Format("2006-01-02T15:04:05Z")); err != nil {
		t.Fatalf("age heartbeat: %v", err)
	}

	out, err := runStopCmd(t, a, "--campaign", camp.Name)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !strings.Contains(out, "no live run") {
		t.Fatalf("output = %q, want it to skip the stale run", out)
	}
	marks, err := st.ListStopRequests(ctx, camp.ID)
	if err != nil {
		t.Fatalf("ListStopRequests: %v", err)
	}
	if len(marks) != 0 {
		t.Fatalf("stop_request rows = %d, want 0", len(marks))
	}
}

// The run side of the contract: a mark written after the run started cancels
// it, and one written before is ignored so a leftover row cannot stop the next
// campaign.
func TestWatchStopRequestCancelsOnlyOnFreshMark(t *testing.T) {
	a, st, camp := newStopTestApp(t)
	ctx := context.Background()

	// A mark from before this run started must be ignored.
	old := time.Now().UTC().Add(-time.Hour)
	if err := st.RequestStop(ctx, camp.ID, old, "tester", "stale"); err != nil {
		t.Fatalf("RequestStop: %v", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	startedAt := time.Now().UTC().Add(-time.Minute)
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchStopRequest(runCtx, st, camp.ID, startedAt, cancel, a)
	}()
	select {
	case <-runCtx.Done():
		t.Fatal("a stale stop mark cancelled the run")
	case <-time.After(2*stopPollInterval + 200*time.Millisecond):
	}

	// A fresh mark must cancel it.
	if err := st.RequestStop(ctx, camp.ID, time.Now().UTC(), "tester", "operator"); err != nil {
		t.Fatalf("RequestStop: %v", err)
	}
	select {
	case <-runCtx.Done():
	case <-time.After(3 * stopPollInterval):
		t.Fatal("a fresh stop mark did not cancel the run")
	}
	<-done
}
