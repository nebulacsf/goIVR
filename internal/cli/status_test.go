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
		CPS:         10,
		MaxChannels: 100,
		BatchSize:   0,
		CallTimeout: 120 * time.Second,
		CreatedAt:   now.Add(-time.Hour),
	}
	return statusView{
		Campaign: camp,
		Stats: store.Stats{
			Total: 2000, Pending: 700, InProgress: 260,
			Dialing: 160, Ringing: 60, InCall: 40,
			Interested: 15, AnsweredNoDtm: 120, NoAnswer: 20, Busy: 5, Failed: 900,
		},
		Runs: []store.RunState{{
			CampaignID: 1, PID: 4242, MaxChannels: 100,
			HeartbeatAt: now.Add(-2 * time.Second),
			StartedAt:   now.Add(-10 * time.Minute),
			Originated:  500, Interested: 12, Completed: 400, InFlight: 100, SlotsUsed: 100,
		}},
		Fresh:     1,
		Finalized: 1040,
		Answered:  135,
		Rate:      store.CallRate{Since: now.Add(-5 * time.Minute), Total: 300, ByOutcome: map[string]int{"NO_ANSWER": 200, "INTERESTED_1": 12}},
		Window:    5 * time.Minute,
		Causes: []store.HangupCauseStat{
			{Value: "Call rejected", Count: 600},
			{Value: "No route to destination", Count: 200},
			{Value: "Normal Clearing", Count: 100},
		},
		CausesAt:     now,
		Now:          now,
		Observed:     4,
		ObservedSet:  true,
		Eta:          15*time.Minute + 52*time.Second,
		EtaSet:       true,
		HooksPending: 0,
		HooksDead:    2,
	}
}

// The layout has to state, in the same frame, what is running now and what
// already ended: mixing both was the reason 260 "in progress" looked like 260
// calls.
func TestPrintStatusLayout(t *testing.T) {
	now := time.Date(2026, 1, 20, 12, 9, 55, 0, time.UTC)
	var buf bytes.Buffer
	printStatus(&buf, statusFixture(now), 100)
	out := buf.String()

	for _, want := range []string{
		"GOIVR MONITOR │ promo (id: 1) │ Created: 11:09:55Z │ Sampled: 12:09:55Z",
		"Config: CPS=10.0 (obs: 4.0) │ MaxCh=100 │ Batch=200 │ Timeout=2m0s │ PID=4242",
		"PROGRESS  [",
		"1,040 / 2,000 finalized",
		"ETA ~15m 52s",
		"LIVE PIPELINE (260 active claims)",
		"Queue waiting channel: 160",
		"In IVR (Answered): 40",
		"OUTCOMES (Finalized: 1,040)",
		"HEALTH & RATES (Last 5m: 300)",
		"ASR (Answer Rate):   13.0%",
		"Conversion (of ans): 11.1%",
		"Webhooks Dead:       2",
		"Top Causes: Call rejected(66.7%)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q\n%s", want, out)
		}
	}
	// A healthy run must not be described as a problem.
	if strings.Contains(out, "⚠") {
		t.Errorf("unexpected warnings for a healthy run:\n%s", out)
	}
}

// Two columns: the frame must never be wider than the terminal.
func TestPrintStatusRespectsWidth(t *testing.T) {
	now := time.Date(2026, 1, 20, 12, 9, 55, 0, time.UTC)
	v := statusFixture(now)
	v.Campaign.Name = strings.Repeat("very-long-campaign-name-", 4)

	var buf bytes.Buffer
	printStatus(&buf, v, 80)
	for _, line := range strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n") {
		if n := runeLen(line); n > 80 {
			t.Errorf("line of %d runes exceeds the 80-column frame: %q", n, line)
		}
	}
}

// The compact form is what a redirected --watch writes: one grep-able line per
// sample, no repeated frame.
func TestCompactStatusLine(t *testing.T) {
	now := time.Date(2026, 1, 20, 12, 9, 55, 0, time.UTC)
	line := compactStatusLine(statusFixture(now))

	for _, want := range []string{
		"2026-01-20T12:09:55Z",
		"campaign=promo",
		"finalized=1,040/2,000",
		"live=100/100",
		"cps=4.00",
		"asr=13.0%",
		"eta=15m 52s",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("compact line missing %q: %s", want, line)
		}
	}
	if strings.Contains(line, "\n") {
		t.Errorf("compact line must be a single line: %q", line)
	}
}

// A finished campaign says "done" instead of extrapolating a rate.
func TestCompactStatusLineWithoutPending(t *testing.T) {
	now := time.Date(2026, 1, 20, 12, 9, 55, 0, time.UTC)
	v := statusFixture(now)
	v.Stats.Pending = 0
	v.Eta, v.EtaSet = 0, true

	if line := compactStatusLine(v); !strings.Contains(line, "eta=done") {
		t.Errorf("finished campaign must report eta=done: %s", line)
	}
}

// A stale heartbeat must never be presented as a live process.
func TestPrintStatusMarksStaleHeartbeat(t *testing.T) {
	now := time.Date(2026, 1, 20, 12, 0, 0, 0, time.UTC)
	v := statusFixture(now)
	v.Runs[0].HeartbeatAt = now.Add(-2 * time.Minute)
	v.Fresh = 0

	var buf bytes.Buffer
	printStatus(&buf, v, 100)
	out := buf.String()

	if !strings.Contains(out, "stale heartbeat") {
		t.Errorf("stale heartbeat not reported:\n%s", out)
	}
	if strings.Contains(out, "PID=4242") {
		t.Errorf("a dead process must not be shown as the live PID:\n%s", out)
	}
}

// Two processes on one campaign double the real channel count because the
// semaphore is per process; the frame has to say it out loud.
func TestPrintStatusWarnsAboutDuplicatedRun(t *testing.T) {
	now := time.Date(2026, 1, 20, 12, 0, 0, 0, time.UTC)
	v := statusFixture(now)
	v.Runs = append(v.Runs, store.RunState{
		CampaignID: 1, PID: 4343, MaxChannels: 100,
		StartedAt:   now.Add(-time.Minute),
		HeartbeatAt: now.Add(-time.Second), InFlight: 90, SlotsUsed: 90,
	})
	v.Fresh = 2

	var buf bytes.Buffer
	printStatus(&buf, v, 100)
	out := buf.String()

	if !strings.Contains(out, "+1 more (!)") {
		t.Errorf("extra run not flagged in the header:\n%s", out)
	}
	if !strings.Contains(out, "2 run processes on this campaign") {
		t.Errorf("missing duplicated-run warning:\n%s", out)
	}
	if !strings.Contains(out, "up to 200 real channels") {
		t.Errorf("duplicated run must show the doubled cap:\n%s", out)
	}
}

// A pipe, a log file or a test buffer is never redrawn in place: there is no
// cursor to move, so the compact mode takes over.
func TestIsInteractiveRejectsNonTTY(t *testing.T) {
	if isInteractive(&bytes.Buffer{}) {
		t.Fatal("a bytes.Buffer must not be treated as a terminal")
	}
}

// The frame replaces itself instead of appending: a block that shrinks must not
// leave the tail of the previous frame behind.
func TestFrameRedrawsInPlace(t *testing.T) {
	var buf bytes.Buffer
	f := newFrame(&buf, 80)
	f.draw([]string{"one", "two", "three"})

	if got := strings.Count(buf.String(), seqHome); got != 1 {
		t.Fatalf("first frame emitted %d cursor-home sequences, want 1", got)
	}
	buf.Reset()
	f.draw([]string{"one"})

	got := buf.String()
	if !strings.HasPrefix(got, seqHome) {
		t.Errorf("redraw must start at the frame origin: %q", got)
	}
	// The two leftover rows of the previous frame are erased.
	if n := strings.Count(got, seqClearEOL); n != 3 {
		t.Errorf("erased %d lines, want 3 (1 new + 2 leftovers): %q", n, got)
	}
	// The cursor goes back up so the next frame starts at the same row.
	if !strings.Contains(got, "\x1b[2A") {
		t.Errorf("cursor was not moved back up over the shrunk block: %q", got)
	}
	if f.drawn != 1 {
		t.Errorf("frame remembered %d lines, want 1", f.drawn)
	}
}

// A growing frame needs no backtracking and no leftover erasing.
func TestFrameGrowsWithoutBacktrack(t *testing.T) {
	var buf bytes.Buffer
	f := newFrame(&buf, 80)
	f.draw([]string{"one"})
	buf.Reset()
	f.draw([]string{"one", "two"})

	if strings.Contains(buf.String(), "\x1b[1A") {
		t.Errorf("growing frame moved the cursor up: %q", buf.String())
	}
	if n := strings.Count(buf.String(), seqClearEOL); n != 2 {
		t.Errorf("erased %d lines, want 2: %q", n, buf.String())
	}
}

func TestHelpers(t *testing.T) {
	if got := bar(0.5, 10); got != "█████░░░░░" {
		t.Errorf("bar(0.5, 10) = %q", got)
	}
	// Out-of-range fractions are clamped instead of printing an oversized bar.
	if got := runeLen(bar(2, 10)); got != 10 {
		t.Errorf("bar(2, 10) has %d runes, want 10", got)
	}
	if got := humanCount(20000); got != "20,000" {
		t.Errorf("humanCount(20000) = %q", got)
	}
	if got := formatETA(15*time.Minute + 52*time.Second); got != "15m 52s" {
		t.Errorf("formatETA = %q", got)
	}
	if got := pad("512", 5); got != "512  " {
		t.Errorf("pad = %q", got)
	}
	if got := truncate("abcdef", 4); got != "abc…" {
		t.Errorf("truncate = %q", got)
	}
}
