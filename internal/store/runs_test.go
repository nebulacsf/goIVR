package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

// BeginRun opens the durable row of an execution and closes the orphaned ones
// of the same campaign: a row left open by a killed process must become CRASHED
// before the new run claims to be the live one.
func TestBeginRunClosesOrphansAndFinishRunKeepsTheFirstReason(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	ttl := 15 * time.Second

	first, orphans, err := st.BeginRun(ctx, camp, 1001, 5, 20, now.Add(-time.Hour), ttl)
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if orphans != 0 {
		t.Errorf("orphans on the first run = %d, want 0", orphans)
	}
	if first.Status != RunRunning || first.FinishedAt != nil {
		t.Fatalf("new run = %+v, want RUNNING and open", first)
	}

	// The first process "dies": its heartbeat is older than the TTL when the
	// second run starts, so BeginRun has to close it as CRASHED.
	second, orphans, err := st.BeginRun(ctx, camp, 1002, 5, 20, now, ttl)
	if err != nil {
		t.Fatalf("second BeginRun: %v", err)
	}
	if orphans != 1 {
		t.Errorf("orphans closed = %d, want 1", orphans)
	}
	closed, err := st.RunByID(ctx, first.ID)
	if err != nil {
		t.Fatalf("RunByID(first): %v", err)
	}
	if closed.Status != RunCrashed || closed.FinishedAt == nil {
		t.Errorf("orphaned run = %+v, want CRASHED and closed", closed)
	}

	// Counters move while the row is open; a closed row ignores a late tick.
	if err := st.UpdateRunCounters(ctx, second.ID, 7, 2, 5, now); err != nil {
		t.Fatalf("UpdateRunCounters: %v", err)
	}
	live, err := st.RunByID(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if live.Originated != 7 || live.Interested != 2 || live.Completed != 5 {
		t.Errorf("counters after update = %+v, want 7/2/5", live)
	}

	out := RunOutcome{Status: RunStopped, StopReason: "stop requested by cli", StopBy: "cli",
		Originated: 7, Interested: 2, Completed: 5, FinishedAt: now.Add(time.Minute)}
	if err := st.FinishRun(ctx, second.ID, out); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	// A second close must not rewrite the reason the run really ended for.
	if err := st.FinishRun(ctx, second.ID, RunOutcome{Status: RunCompleted, StopReason: "late"}); err != nil {
		t.Fatalf("second FinishRun: %v", err)
	}
	if err := st.UpdateRunCounters(ctx, second.ID, 99, 99, 99, now); err != nil {
		t.Fatalf("late UpdateRunCounters: %v", err)
	}
	done, err := st.RunByID(ctx, second.ID)
	if err != nil {
		t.Fatal(err)
	}
	if done.Status != RunStopped || done.StopReason != "stop requested by cli" || done.StopBy != "cli" {
		t.Errorf("closed run = %+v, want the first close to win", done)
	}
	if done.Originated != 7 || done.Interested != 2 {
		t.Errorf("counters after close = %d/%d, want 7/2 (a late tick must not write)", done.Originated, done.Interested)
	}
}

// A run that never finished and whose heartbeat expired is reported as CRASHED
// by the reader, without anything writing that value.
func TestEffectiveStatusDerivesCrashed(t *testing.T) {
	now := time.Now().UTC()
	open := Run{Status: RunRunning, StartedAt: now.Add(-time.Hour), HeartbeatAt: now.Add(-time.Minute)}
	if got := open.EffectiveStatus(now, 15*time.Second); got != RunCrashed {
		t.Errorf("EffectiveStatus(stale open) = %q, want CRASHED", got)
	}
	fresh := Run{Status: RunRunning, StartedAt: now.Add(-time.Minute), HeartbeatAt: now.Add(-time.Second)}
	if got := fresh.EffectiveStatus(now, 15*time.Second); got != RunRunning {
		t.Errorf("EffectiveStatus(fresh open) = %q, want RUNNING", got)
	}
	finishedAt := now.Add(-time.Second)
	closed := Run{Status: RunCompleted, StartedAt: now.Add(-time.Minute), HeartbeatAt: finishedAt, FinishedAt: &finishedAt}
	if got := closed.EffectiveStatus(now, 15*time.Second); got != RunCompleted {
		t.Errorf("EffectiveStatus(closed) = %q, want COMPLETED", got)
	}
}

func TestListRunsFiltersByStatusAndCampaign(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	promo, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.EnsureCampaign(ctx, "other")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	ttl := 15 * time.Second

	done, _, err := st.BeginRun(ctx, promo, 2001, 5, 10, now.Add(-2*time.Hour), ttl)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FinishRun(ctx, done.ID, RunOutcome{Status: RunCompleted, FinishedAt: now.Add(-90 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.BeginRun(ctx, promo, 2002, 5, 10, now, ttl); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.BeginRun(ctx, other, 2003, 5, 10, now.Add(-3*time.Hour), ttl); err != nil {
		t.Fatal(err)
	}

	all, err := st.ListRuns(ctx, RunFilter{}, now, ttl)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("ListRuns = %d rows, want 3", len(all))
	}
	// Newest first.
	if all[0].StartedAt.Before(all[1].StartedAt) {
		t.Errorf("ListRuns is not newest first: %v", all)
	}

	onlyPromo, err := st.ListRuns(ctx, RunFilter{CampaignID: promo.ID}, now, ttl)
	if err != nil {
		t.Fatal(err)
	}
	if len(onlyPromo) != 2 {
		t.Errorf("ListRuns(promo) = %d rows, want 2", len(onlyPromo))
	}

	// Only the run opened at `now` is alive: the one of `other` was opened three
	// hours ago, so its heartbeat is already past the TTL and it derives CRASHED.
	running, err := st.ListRuns(ctx, RunFilter{Status: RunRunning}, now, ttl)
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 1 {
		t.Fatalf("ListRuns(RUNNING) = %d rows, want 1", len(running))
	}
	for _, r := range running {
		if r.EffectiveStatus(now, ttl) != RunRunning {
			t.Errorf("run %d filtered as RUNNING but its effective status is %q", r.ID, r.EffectiveStatus(now, ttl))
		}
	}

	crashed, err := st.ListRuns(ctx, RunFilter{Status: RunCrashed}, now, ttl)
	if err != nil {
		t.Fatal(err)
	}
	if len(crashed) != 1 || crashed[0].CampaignName != "other" {
		t.Errorf("ListRuns(CRASHED) = %+v, want the stale run of 'other'", crashed)
	}

	completed, err := st.ListRuns(ctx, RunFilter{Status: RunCompleted}, now, ttl)
	if err != nil {
		t.Fatal(err)
	}
	if len(completed) != 1 || completed[0].ID != done.ID {
		t.Errorf("ListRuns(COMPLETED) = %+v, want run %d", completed, done.ID)
	}

	last, err := st.LastRun(ctx, promo.ID)
	if err != nil {
		t.Fatalf("LastRun: %v", err)
	}
	if last.PID != 2002 {
		t.Errorf("LastRun(promo).PID = %d, want 2002 (the newest)", last.PID)
	}
	if _, err := st.LastRun(ctx, 9999); !errors.Is(err, ErrNotFound) {
		t.Errorf("LastRun(unknown campaign) err = %v, want ErrNotFound", err)
	}
}

// RevertRetryable is the retry policy applied at run start: only the configured
// states, only while the attempt budget is not spent, and never a lead that is
// newer than the cutoff.
func TestRevertRetryable(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	list, err := st.EnsureList(ctx, camp.ID, "2026-06-01", "hoy.csv")
	if err != nil {
		t.Fatal(err)
	}
	leads := []LeadInput{
		{Phone: "600111000", Name: "spent"},     // BUSY but attempts >= max
		{Phone: "600111001", Name: "retryable"}, // BUSY, attempts 0
		{Phone: "600111002", Name: "interested"},
		{Phone: "600111003", Name: "recent"}, // BUSY, but touched just now
	}
	if _, _, err := st.ImportLeads(ctx, camp.ID, list.ID, leads); err != nil {
		t.Fatal(err)
	}
	rows, err := st.ListLeads(ctx, LeadFilter{CampaignID: camp.ID})
	if err != nil {
		t.Fatal(err)
	}
	byPhone := map[string]LeadRow{}
	for _, l := range rows {
		byPhone[l.Phone] = l
	}
	old := time.Now().UTC().Add(-time.Hour).Format(timeLayout)
	setState := func(phone string, state LeadState, attempts int, updatedAt string) {
		t.Helper()
		if _, err := st.DB().ExecContext(ctx,
			`UPDATE leads SET state = ?, attempts = ?, updated_at = ? WHERE phone = ?`,
			string(state), attempts, updatedAt, phone); err != nil {
			t.Fatalf("setup %s: %v", phone, err)
		}
	}
	setState("600111000", StateBusy, 2, old)
	setState("600111001", StateBusy, 0, old)
	setState("600111002", StateInterested, 1, old)
	setState("600111003", StateBusy, 0, time.Now().UTC().Format(timeLayout))

	cutoff := time.Now().UTC().Add(-runTestTTL)

	// maxAttempts 0 disables the policy entirely.
	n, err := st.RevertRetryable(ctx, camp.ID, []LeadState{StateBusy, StateNoAnswer}, 0, cutoff)
	if err != nil {
		t.Fatalf("RevertRetryable(0): %v", err)
	}
	if n != 0 {
		t.Errorf("RevertRetryable with max_attempts 0 moved %d leads, want 0", n)
	}

	n, err = st.RevertRetryable(ctx, camp.ID, []LeadState{StateBusy, StateNoAnswer}, 2, cutoff)
	if err != nil {
		t.Fatalf("RevertRetryable: %v", err)
	}
	if n != 1 {
		t.Fatalf("RevertRetryable moved %d leads, want 1 (only the retryable one)", n)
	}
	stateOf := func(phone string) (LeadState, int) {
		t.Helper()
		var state string
		var attempts int
		if err := st.DB().QueryRowContext(ctx,
			`SELECT state, attempts FROM leads WHERE phone = ?`, phone).Scan(&state, &attempts); err != nil {
			t.Fatalf("read %s: %v", phone, err)
		}
		return LeadState(state), attempts
	}
	if got, attempts := stateOf("600111001"); got != StatePending || attempts != 0 {
		t.Errorf("retryable lead = %s/attempts %d, want PENDING/0 (attempts is history, not bumped by the revert)", got, attempts)
	}
	if got, _ := stateOf("600111000"); got != StateBusy {
		t.Errorf("spent-budget lead = %s, want BUSY (attempts >= max_attempts)", got)
	}
	if got, _ := stateOf("600111002"); got != StateInterested {
		t.Errorf("INTERESTED_1 lead = %s, want it untouched even if it were listed", got)
	}
	if got, _ := stateOf("600111003"); got != StateBusy {
		t.Errorf("recent lead = %s, want BUSY (updated_at newer than the cutoff)", got)
	}
	// INTERESTED_1 is dropped even when the caller asks for it explicitly.
	if n, err := st.RevertRetryable(ctx, camp.ID, []LeadState{StateInterested}, 3, cutoff); err != nil || n != 0 {
		t.Errorf("RevertRetryable(INTERESTED_1) = %d, %v; want 0, nil", n, err)
	}
}

// runTestTTL mirrors the CLI heartbeat window so the retry test uses the same
// cutoff a run would.
const runTestTTL = 15 * time.Second
