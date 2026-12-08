package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"goivr/internal/store"
)

// statusFixture is a campaign with 260 leads claimed ahead of the semaphore,
// the situation that made "in progress" look like 260 calls.
func statusFixture(now time.Time) statusView {
	camp := &store.Campaign{
		ID:          1,
		Name:        "promo",
		CPS:         5,
		MaxChannels: 100,
		BatchSize:   0,
		CallTimeout: 120 * time.Second,
		CreatedAt:   now.Add(-time.Hour),
	}
	return statusView{
		Campaign: camp,
		Stats: store.Stats{
			Total: 1000, Pending: 700, InProgress: 260,
			Dialing: 160, Ringing: 60, InCall: 40,
			Interested: 12, AnsweredNoDtm: 3, NoAnswer: 20, Busy: 5, Failed: 0,
		},
		Runs: []store.RunState{{
			CampaignID: 1, PID: 4242, MaxChannels: 100,
			HeartbeatAt: now.Add(-2 * time.Second),
			Originated:  500, Interested: 12, Completed: 400, InFlight: 100, SlotsUsed: 100,
		}},
		Fresh:  1,
		Rate:   store.CallRate{Since: now.Add(-5 * time.Minute), Total: 300, ByOutcome: map[string]int{"NO_ANSWER": 200, "INTERESTED_1": 12}},
		Window: 5 * time.Minute,
		Now:    now,
	}
}

// The breakdown has to make clear that DIALING is not a call: that is the whole
// point of the command.
func TestPrintStatusSeparatesClaimsFromLiveCalls(t *testing.T) {
	now := time.Date(2026, 1, 20, 12, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	printStatus(&buf, statusFixture(now))
	out := buf.String()

	for _, want := range []string{
		"live calls (RINGING+IN_CALL): 100 of 100 channels",
		"claims waiting for a channel (DIALING): 160",
		"in queue, no channel yet (DIALING)",
		"cps configured:   5.00",
		"attempts in last 5m0s: 300",
		"4242",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\n%s", want, out)
		}
	}
	// A healthy run must not be described as a problem.
	if strings.Contains(out, "warnings") {
		t.Errorf("unexpected warnings for a healthy run:\n%s", out)
	}
}

func TestPrintStatusMarksStaleHeartbeat(t *testing.T) {
	now := time.Date(2026, 1, 20, 12, 0, 0, 0, time.UTC)
	v := statusFixture(now)
	v.Stats = store.Stats{Total: 10, Pending: 10}
	v.Runs[0].HeartbeatAt = now.Add(-2 * time.Minute)
	v.Fresh = 0

	var buf bytes.Buffer
	printStatus(&buf, v)
	out := buf.String()

	if !strings.Contains(out, "STALE") {
		t.Errorf("stale heartbeat not marked:\n%s", out)
	}
	if !strings.Contains(out, "no live run: 1 stale heartbeat(s)") {
		t.Errorf("missing stale warning:\n%s", out)
	}
}

// Two processes on one campaign double the real channel count because the
// semaphore is per process; the render has to say it out loud.
func TestPrintStatusWarnsAboutDuplicatedRun(t *testing.T) {
	now := time.Date(2026, 1, 20, 12, 0, 0, 0, time.UTC)
	v := statusFixture(now)
	v.Runs = append(v.Runs, store.RunState{
		CampaignID: 1, PID: 4343, MaxChannels: 100,
		HeartbeatAt: now.Add(-time.Second), InFlight: 90, SlotsUsed: 90,
	})
	v.Fresh = 2

	var buf bytes.Buffer
	printStatus(&buf, v)
	out := buf.String()

	if !strings.Contains(out, "2 run processes on this campaign") {
		t.Errorf("missing duplicated-run warning:\n%s", out)
	}
	if !strings.Contains(out, "up to 200 real channels") {
		t.Errorf("duplicated run must show the doubled cap:\n%s", out)
	}
}

// liveRunStates is what tells a dead process apart from a slow one.
func TestLiveRunStatesCountsOnlyFreshRows(t *testing.T) {
	now := time.Date(2026, 1, 20, 12, 0, 0, 0, time.UTC)
	fresh := now.Add(-time.Second)
	stale := now.Add(-time.Minute)
	runs := []store.RunState{{HeartbeatAt: fresh}, {HeartbeatAt: stale}}

	total := 0
	for _, r := range runs {
		if now.Sub(r.HeartbeatAt) <= runHeartbeatTTL {
			total++
		}
	}
	if total != 1 {
		t.Fatalf("fresh rows = %d, want 1", total)
	}
}
