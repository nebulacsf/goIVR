package tui

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"goivr/internal/store"
)

// overviewFixture builds the data one refresh of the Overview dashboard holds.
// It is constructed directly (no store, no terminal) because the view is meant
// to be a pure function of this value.
func overviewFixture(now time.Time) overviewData {
	camp := &store.Campaign{
		ID: 1, Name: "promo", CPS: 10, MaxChannels: 100,
		CallTimeout: 120 * time.Second, CreatedAt: now.Add(-time.Hour),
	}
	stats := store.Stats{
		Total: 2000, Pending: 700, InProgress: 260,
		Dialing: 160, Ringing: 60, InCall: 40,
		Interested: 15, AnsweredNoDtm: 120, NoAnswer: 20, Busy: 5, Failed: 900,
	}
	// The window counters are deliberately different from the stats above: the
	// view reads them per block, so a fixture that shared the numbers could not
	// tell which source a block is really painting.
	winStats := store.CallWindowStats{
		Total: 400, Pressed1: 7, AnsweredNoDtm: 33, Answered: 40,
		NoAnswer: 210, Busy: 90, Failed: 60,
	}
	runs := []store.RunState{{
		CampaignID: 1, PID: 4242, MaxChannels: 100,
		HeartbeatAt: now.Add(-2 * time.Second),
		StartedAt:   now.Add(-10 * time.Minute),
		Originated:  500, Interested: 12, InFlight: 100, SlotsUsed: 100,
	}}
	return overviewData{
		campaign: camp,
		stats:    stats,
		winStats: winStats,
		runs:     runs,
		fresh:    1,
		rate:     store.CallRate{Since: now.Add(-5 * time.Minute), Total: 300},
		causes:   []store.HangupCauseStat{{Value: "NO_ANSWER", Count: 600}, {Value: "USER_BUSY", Count: 100}},
		hooksP:   3,
		hooksD:   1,
		lists: []store.ListSummary{{
			Name: "2026-06-01", Status: store.ListActive, Total: 2000, Pending: 700, Interested: 15, Calls: 1200,
			Window: store.CallWindowStats{Total: 1200, Pressed1: 7, AnsweredNoDtm: 33, Failed: 12},
		}},
		taken:     now,
		finalized: 1040,
		answered:  winStats.Answered,
		cap:       100,
	}
}

// overviewPanel builds a campaign panel showing the Overview tab with the given
// data already loaded, so the tests exercise the real rendering path.
func overviewPanel(t *testing.T, data overviewData) (*Model, *campaignPanel) {
	t.Helper()
	m := testModel(t, nil)
	p := newCampaignPanel("promo")
	p.tab = tabOverview
	p.overview = data
	// The fixture stands for a screen whose reads have all answered: the view
	// only paints "…" in the blocks of a phase that has not arrived yet, and a
	// fixture that left the flags false would exercise that placeholder instead
	// of the numbers these tests assert.
	p.coreLoaded = true
	p.listsPainted, p.causesPainted = true, true
	m.push(p)
	return m, p
}

// The first refresh has no previous sample, so there is nothing to diff: the
// observed CPS must stay unset instead of reporting a made-up rate.
func TestFirstSampleReportsNoObservedCPS(t *testing.T) {
	now := time.Now().UTC()
	d := overviewFixture(now)
	d.applySample(nil, overviewSample{at: now, originated: 500, finalized: 1040})

	if d.observedSet {
		t.Fatalf("first refresh set an observed CPS of %v, want it unset", d.observed)
	}
	if got := observedText(d); got != "measuring" {
		t.Errorf("observedText on a live run with no delta = %q, want \"measuring\"", got)
	}
	// The ETA still falls back to the call_logs window, like one-shot `status`.
	if !d.etaSet {
		t.Error("the first refresh left the ETA unset despite a 300-calls/5min window")
	}
}

// The second refresh derives the observed CPS and the finalization rate from
// the delta of the two counters.
func TestSecondSampleDerivesObservedCPSAndETA(t *testing.T) {
	t0 := time.Now().UTC()
	d := overviewFixture(t0)
	// 5 s later: 20 more originated, 50 more finalized, 100 leads still pending.
	d.stats.Pending = 100
	d.finalized = 1040
	prev := overviewSample{at: t0, originated: 500, finalized: 990}
	next := overviewSample{at: t0.Add(5 * time.Second), originated: 520, finalized: 1040}
	d.finalized = next.finalized
	d.applySample(&prev, next)

	if !d.observedSet {
		t.Fatal("second refresh left the observed CPS unset")
	}
	if got, want := d.observed, 4.0; got != want {
		t.Errorf("observed CPS = %v, want %v (20 originated / 5 s)", got, want)
	}
	if !d.finalizedRateSet || d.finalizedPerSec != 10 {
		t.Fatalf("finalizedPerSec = %v (set %v), want 10", d.finalizedPerSec, d.finalizedRateSet)
	}
	// 100 pending at 10/s is 10 s of ETA.
	if !d.etaSet || d.eta != 10*time.Second {
		t.Errorf("eta = %v (set %v), want 10s", d.eta, d.etaSet)
	}
	if got := observedText(d); got != "4" {
		t.Errorf("observedText = %q, want \"4\"", got)
	}
}

// A negative delta means the run restarted or a stale heartbeat was just
// dropped: dividing it would report a negative rate on screen.
func TestNegativeDeltaIsDiscarded(t *testing.T) {
	t0 := time.Now().UTC()
	d := overviewFixture(t0)
	prev := overviewSample{at: t0, originated: 900, finalized: 1040}
	next := overviewSample{at: t0.Add(5 * time.Second), originated: 10, finalized: 900}
	d.applySample(&prev, next)

	if d.observedSet {
		t.Errorf("a negative originated delta produced an observed CPS of %v", d.observed)
	}
	if d.finalizedRateSet {
		t.Errorf("a negative finalized delta produced a rate of %v", d.finalizedPerSec)
	}
}

// Two refreshes landing together must not be divided: dt below half a second is
// noise, not a measurement.
func TestTinyDeltaIsNotAMeasurement(t *testing.T) {
	t0 := time.Now().UTC()
	d := overviewFixture(t0)
	prev := overviewSample{at: t0, originated: 500, finalized: 1040}
	next := overviewSample{at: t0.Add(100 * time.Millisecond), originated: 900, finalized: 2040}
	d.applySample(&prev, next)

	if d.observedSet {
		t.Errorf("a 100 ms delta produced an observed CPS of %v", d.observed)
	}
}

// Once every lead is done the ETA reads "done" instead of extrapolating.
func TestNoPendingMeansDoneETA(t *testing.T) {
	t0 := time.Now().UTC()
	d := overviewFixture(t0)
	d.stats.Pending = 0
	d.applySample(nil, overviewSample{at: t0, originated: 500, finalized: 1040})
	if !d.etaSet || d.eta != 0 {
		t.Fatalf("eta = %v (set %v), want 0/done", d.eta, d.etaSet)
	}
}

// barLine must always fit the width it is given, whatever the prefix, suffix or
// fraction: that is what keeps the dashboard inside the terminal.
func TestBarLineFitsTheWidth(t *testing.T) {
	for _, width := range []int{40, 60, 80, 100, 120, 160} {
		for _, fraction := range []float64{-0.5, 0, 0.25, 0.5, 1, 1.5} {
			line := barLine("PROGRESS  [", "] 100.0%  (1,040 / 2,000 finalized │ 700 to go │ ETA ~1m 10s)", fraction, width)
			if n := len([]rune(line)); n > width {
				t.Errorf("width %d fraction %v: barLine is %d runes wide: %q", width, fraction, n, line)
			}
			if !strings.Contains(line, "█") && !strings.Contains(line, "░") {
				t.Errorf("width %d fraction %v: barLine has no bar: %q", width, fraction, line)
			}
		}
	}
}

// The bar itself must fill the requested number of cells and clamp a fraction
// outside [0,1] instead of overflowing the row.
func TestBarClampsAndFills(t *testing.T) {
	if got := bar(0.5, 10); got != "█████░░░░░" {
		t.Errorf("bar(0.5, 10) = %q", got)
	}
	if got := bar(-1, 8); got != strings.Repeat("░", 8) {
		t.Errorf("bar(-1, 8) = %q, want a full row of empty cells", got)
	}
	if got := bar(2, 8); got != strings.Repeat("█", 8) {
		t.Errorf("bar(2, 8) = %q, want a full row of filled cells", got)
	}
	if got := bar(0.5, 2); len([]rune(got)) != 4 {
		t.Errorf("bar(0.5, 2) = %q, want the minimum of 4 cells", got)
	}
}

// The dashboard must show the four blocks the operator asked for: a progress
// bar, the live pipeline, the outcomes, and the observed CPS against the
// configured one.
func TestOverviewViewShowsBarsPipelineOutcomesAndCPS(t *testing.T) {
	now := time.Now().UTC()
	d := overviewFixture(now)
	d.applySample(
		&overviewSample{at: now, originated: 480, finalized: 1000},
		overviewSample{at: now.Add(5 * time.Second), originated: 530, finalized: 1040},
	)
	m, p := overviewPanel(t, d)
	view := strings.Join(p.overviewLines(m), "\n")

	for _, want := range []string{
		"PROGRESS",
		"█",
		"1,040 / 2,000 finalized",
		"to go",
		"ETA ~",
		"Channels:",
		"100/100",
		"Ringing: 60",
		"In call (IVR): 40",
		"Pressed 1:        7",
		"Answered (no 1):  33",
		"No Answer:        210",
		"Busy:             90",
		"Failed:           60",
		"OUTCOMES (today",
		"attempts)",
		"ASR (Answer Rate)",
		"Conversion (of ans)",
		"Observed CPS:        10",
		"run pid 4242",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("the Overview dashboard does not contain %q:\n%s", want, view)
		}
	}
	// The observed CPS is shown against the configured one (10), not alone.
	if !strings.Contains(view, "Observed CPS:        10 / 10") {
		t.Errorf("the observed CPS is not paired with the configured one:\n%s", view)
	}
}

// The dashboard must not emit a line wider than the body: everything is sized
// from bodyWidth, so a long campaign name or a big count shrinks the bar.
func TestOverviewViewRespectsBodyWidth(t *testing.T) {
	now := time.Now().UTC()
	for _, w := range []int{60, 80, 100, 140} {
		d := overviewFixture(now)
		d.campaign.Name = strings.Repeat("x", 60)
		d.causes = []store.HangupCauseStat{{Value: strings.Repeat("Y", 60), Count: 5}}
		d.warnings = []string{strings.Repeat("w", 200)}
		m, p := overviewPanel(t, d)
		m.w = w
		for _, line := range p.overviewLines(m) {
			// Measured in visible cells: on a colour terminal the line carries
			// escape sequences that occupy no column.
			if n := visibleWidth(line); n > m.bodyWidth() {
				t.Errorf("width %d: line is %d cells wide: %q", w, n, line)
			}
		}
	}
}

// The warnings are the actionable part of `status`: a dead heartbeat, several
// runs on the campaign, live calls over the cap, a stored max-channels the live
// process does not use.
func TestOverviewWarningsCoverTheMisleadingCases(t *testing.T) {
	now := time.Now().UTC()

	t.Run("stale heartbeat", func(t *testing.T) {
		d := overviewFixture(now)
		d.fresh = 0
		d.runs[0].HeartbeatAt = now.Add(-time.Minute)
		got := overviewWarnings(d, 15*time.Second)
		if len(got) != 1 || !strings.Contains(got[0], "stale heartbeat") {
			t.Errorf("warnings = %v, want one about the stale heartbeat", got)
		}
	})

	t.Run("several runs", func(t *testing.T) {
		d := overviewFixture(now)
		second := d.runs[0]
		second.PID = 9999
		d.runs = append(d.runs, second)
		d.fresh = 2
		got := overviewWarnings(d, 15*time.Second)
		joined := strings.Join(got, "\n")
		if !strings.Contains(joined, "2 run processes") || !strings.Contains(joined, "200 real channels") {
			t.Errorf("warnings = %v, want one about two runs doubling the channels", got)
		}
	})

	t.Run("live over cap", func(t *testing.T) {
		d := overviewFixture(now)
		d.cap = 10
		got := overviewWarnings(d, 15*time.Second)
		if !strings.Contains(strings.Join(got, "\n"), "exceed max-channels") {
			t.Errorf("warnings = %v, want one about live calls over the cap", got)
		}
	})

	t.Run("stored cap differs from the live one", func(t *testing.T) {
		d := overviewFixture(now)
		d.runs[0].MaxChannels = 50
		d.campaign.MaxChannels = 100
		got := overviewWarnings(d, 15*time.Second)
		if !strings.Contains(strings.Join(got, "\n"), "differs from the live run") {
			t.Errorf("warnings = %v, want one about the max-channels gap", got)
		}
	})

	t.Run("healthy campaign has none", func(t *testing.T) {
		d := overviewFixture(now)
		if got := overviewWarnings(d, 15*time.Second); len(got) != 0 {
			t.Errorf("warnings = %v, want none on a healthy campaign", got)
		}
	})
}

// Scrolling has to stay inside the content: the offset is clamped at both ends
// and never leaves the last page blank. The terminal is 24 rows, where the
// dashboard no longer fits and scrolling is what keeps the frame intact.
func TestOverviewScrollStaysInRange(t *testing.T) {
	now := time.Now().UTC()
	m, p := overviewPanel(t, overviewFixture(now))
	m.h = 24
	total := len(p.overviewLines(m))
	if total <= p.overviewWindow(m) {
		t.Fatalf("fixture renders %d lines, not taller than the %d-line window: the test proves nothing",
			total, p.overviewWindow(m))
	}

	p.scrollOverview(-5, m)
	if p.overviewTop != 0 {
		t.Errorf("scrolling up past the start left the offset at %d", p.overviewTop)
	}
	p.scrollOverview(10000, m)
	maxTop := total - p.overviewWindow(m)
	if p.overviewTop != maxTop {
		t.Errorf("scrolling past the end left the offset at %d, want %d", p.overviewTop, maxTop)
	}
	// The rendered window must still report its position and never panic.
	view := p.overviewView(m)
	if !strings.Contains(view, "rows ") {
		t.Errorf("a scrollable dashboard does not show its position:\n%s", view)
	}
}

// The scroll keys reach the dashboard through the real key path, and a key that
// is not a scroll key must not move it.
func TestOverviewScrollKeysMoveTheWindow(t *testing.T) {
	now := time.Now().UTC()
	m, p := overviewPanel(t, overviewFixture(now))
	m.h = 24
	if p.overviewTop != 0 {
		t.Fatalf("setup: offset starts at %d", p.overviewTop)
	}

	press(m, "down")
	if p.overviewTop != 1 {
		t.Errorf("down left the offset at %d, want 1", p.overviewTop)
	}
	press(m, "up")
	if p.overviewTop != 0 {
		t.Errorf("up left the offset at %d, want 0", p.overviewTop)
	}
	press(m, "G")
	if p.overviewTop == 0 {
		t.Error("G did not jump to the end of the dashboard")
	}
	press(m, "g")
	if p.overviewTop != 0 {
		t.Errorf("g left the offset at %d, want 0", p.overviewTop)
	}
}

// A dashboard taller than the terminal must not push the status bar off screen:
// the body is windowed, so the frame keeps its header, help line and footer.
func TestOverviewHeightFitsTheBody(t *testing.T) {
	now := time.Now().UTC()
	m, p := overviewPanel(t, overviewFixture(now))
	m.h = 24
	lines := strings.Split(p.overviewView(m), "\n")
	body := m.bodyHeight() - 3 // the tab strip and its blank line
	if len(lines) > body {
		t.Errorf("the dashboard renders %d lines for a %d-line body on a 24-row terminal", len(lines), body)
	}
}

// handleData is where the sample delta is applied: two refreshes through the
// real message path must produce an observed CPS.
func TestHandleOverviewDataAppliesTheSampleDelta(t *testing.T) {
	now := time.Now().UTC()
	m, p := overviewPanel(t, overviewData{})

	first := overviewFixture(now)
	first.observedSet = false
	p.handleData(m, dataMsg{
		key:  "campaign-overview-core",
		data: overviewResult{data: first, sample: overviewSample{at: now, originated: 500, finalized: 1040}},
	})
	if p.overview.observedSet {
		t.Fatal("the first refresh produced an observed CPS")
	}
	if p.overviewPrev == nil || p.overviewPrev.originated != 500 {
		t.Fatalf("the first refresh did not keep its sample: %+v", p.overviewPrev)
	}

	second := overviewFixture(now.Add(5 * time.Second))
	p.handleData(m, dataMsg{
		key: "campaign-overview-core",
		data: overviewResult{
			data:   second,
			sample: overviewSample{at: now.Add(5 * time.Second), originated: 520, finalized: 1040},
		},
	})
	if !p.overview.observedSet || p.overview.observed != 4 {
		t.Fatalf("the second refresh produced observed CPS %v (set %v), want 4",
			p.overview.observed, p.overview.observedSet)
	}
	if p.overviewPrev.originated != 520 {
		t.Errorf("the sample was not rotated: %+v", p.overviewPrev)
	}
}

// A message that is neither a key nor a dataMsg must not reach a table that does
// not exist: closing the setup form leaves a cursor blink in flight, and it lands
// on Overview or Config, the two tabs with no table at all.
func TestCampaignPanelSurvivesNonKeyMessagesWithoutATable(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name string
		tab  int
	}{
		{"overview", tabOverview},
		{"config", tabConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, p := overviewPanel(t, overviewFixture(now))
			p.tab = tc.tab
			if p.activeTable() != nil {
				t.Fatalf("tab %s has a table: the test proves nothing", tc.name)
			}
			// Any non-key message does it; blinkMsg stands for the one a closed
			// form leaves behind.
			for _, msg := range []tea.Msg{blinkMsg{}, struct{ stray bool }{true}} {
				m.Update(msg)
			}
			if _, still := m.top().(*campaignPanel); !still {
				t.Fatalf("a non-key message left the campaign screen: %T", m.top())
			}
		})
	}
}

// blinkMsg mimics the cursor tick bubbles emits; the panel only has to ignore it.
type blinkMsg struct{}

// The Lists tab empty state is the first thing an operator sees on a fresh
// campaign: it has to distinguish importing a CSV (i) from creating an empty
// list (n), or the two hints drift apart again.
func TestListsEmptyStateDistinguishesImportFromCreate(t *testing.T) {
	p := newCampaignPanel("promo")
	for _, want := range []string{" i ", " n "} {
		if !strings.Contains(p.lists.empty, want) {
			t.Errorf("lists empty state %q does not mention %q", p.lists.empty, want)
		}
	}
	if !strings.Contains(p.lists.empty, "import") || !strings.Contains(p.lists.empty, "create") {
		t.Errorf("lists empty state %q must name both actions", p.lists.empty)
	}
}

// The Lists tab keeps the same three transient columns as the campaigns table,
// so the two tables cannot drift apart: LIVE/NA/BUSY out, DIAL/RINGING/INCALL
// in.
func TestListsTableShowsTransientBreakdownInsteadOfNAAndBusy(t *testing.T) {
	p := newCampaignPanel("promo")
	p.applyLists([]store.ListSummary{{
		List: store.List{ID: 7, CampaignID: 1, Name: "2026-06-01", Status: store.ListActive},
		Stats: store.Stats{
			Total: 10, Pending: 4, InProgress: 6,
			Dialing: 3, Ringing: 2, InCall: 1,
			NoAnswer: 7, Busy: 8,
			Interested: 4, AnsweredNoDtm: 9, Failed: 11,
		},
		Calls:  12,
		Window: store.CallWindowStats{Total: 12, Pressed1: 2, AnsweredNoDtm: 3, Failed: 5},
	}})

	titles := make([]string, 0, len(p.listCols))
	for _, c := range p.listCols {
		titles = append(titles, c.Title)
	}
	joined := strings.Join(titles, " ")
	for _, want := range []string{"DIAL", "RINGING", "INCALL"} {
		if !strings.Contains(joined, want) {
			t.Errorf("header %q is missing %q", joined, want)
		}
	}
	for _, gone := range []string{"NA", "BUSY", "LIVE"} {
		for _, title := range titles {
			if title == gone {
				t.Errorf("header %q still has the dropped column %q", joined, gone)
			}
		}
	}

	cells := p.lists.tbl.Rows()[0]
	// ID, LIST, STATUS, LEADS, PEND, DIAL, RINGING, INCALL, 1, ANSWER, FAIL, ...
	for i, want := range map[int]string{5: "3", 6: "2", 7: "1"} {
		if cells[i] != want {
			t.Errorf("cell %d (%s) = %q, want %q", i, titles[i], cells[i], want)
		}
	}
	// 1/ANSWER/FAIL are the window of the list (2/3/5), not its lifetime stats.
	for i, want := range map[int]string{8: "2", 9: "3", 10: "5"} {
		if cells[i] != want {
			t.Errorf("cell %d (%s) = %q, want the window value %q", i, titles[i], cells[i], want)
		}
	}
}

// press on the campaign screen must not be swallowed by the global keymap: the
// dashboard's own scroll keys are tab actions.
func TestOverviewKeysAreNotGlobal(t *testing.T) {
	now := time.Now().UTC()
	m, p := overviewPanel(t, overviewFixture(now))
	m.h = 24 // the terminal where the dashboard scrolls at all
	press(m, "down")
	if _, still := m.top().(*campaignPanel); !still {
		t.Fatalf("down left the campaign screen: %T", m.top())
	}
	if p.overviewTop == 0 {
		t.Error("down was swallowed before reaching the dashboard")
	}
	_ = tea.KeyMsg{}
}

// The hangup-cause ranking is an aggregate over the whole call_logs table, so
// the Overview must not ask it again on every two-second tick: while neither the
// failure counter nor the TTL moved, the previous ranking is reused.
func TestOverviewCachesTheCauseRanking(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	log := func(cause string) {
		t.Helper()
		if err := st.InsertCallLog(ctx, store.CallLog{
			CampaignID: camp.ID, Outcome: string(store.StateFailed),
			HangupCause: cause, StartedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("InsertCallLog: %v", err)
		}
	}
	log("Call rejected")

	p := newCampaignPanel("promo")
	p.tab = tabOverview
	now := time.Now().UTC()
	first := p.loadCauses(ctx, m, camp.ID, 5, store.Window{}, now, false, 0)
	if len(first) != 1 || first[0].Value != "Call rejected" {
		t.Fatalf("first ranking = %+v, want the only logged cause", first)
	}

	// A call that ends while the cache is still valid must not be visible yet:
	// that is the query the dashboard was reissuing every tick.
	log("User busy")
	cached := p.loadCauses(ctx, m, camp.ID, 5, store.Window{}, now.Add(2*time.Second), false, 0)
	if len(cached) != 1 {
		t.Fatalf("ranking inside the TTL = %+v, want the cached one", cached)
	}

	// The failure counter moving is the signal a call ended, so it invalidates.
	afterFailure := p.loadCauses(ctx, m, camp.ID, 6, store.Window{}, now.Add(3*time.Second), false, 2)
	if len(afterFailure) != 2 {
		t.Fatalf("ranking after the failure counter moved = %+v, want both causes", afterFailure)
	}

	// And so does the TTL, even with the counters untouched.
	log("Normal Congestion")
	stale := p.loadCauses(ctx, m, camp.ID, 6, store.Window{}, now.Add(4*time.Second), false, 2)
	if len(stale) != 2 {
		t.Fatalf("ranking right after the refresh = %+v, want the two known causes", stale)
	}
	expired := p.loadCauses(ctx, m, camp.ID, 6, store.Window{}, now.Add(causesCacheTTL+5*time.Second), false, 3)
	if len(expired) != 3 {
		t.Fatalf("ranking after the TTL = %+v, want the third cause", expired)
	}
}

// A failed aggregate must not fail the refresh: the Overview keeps the ranking
// the operator was already reading, so the counters around it stay on screen
// instead of being replaced by an error banner.
func TestOverviewKeepsTheRankingWhenTheAggregateFails(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	if err := st.InsertCallLog(ctx, store.CallLog{
		CampaignID: camp.ID, Outcome: string(store.StateFailed),
		HangupCause: "Call rejected", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertCallLog: %v", err)
	}

	p := newCampaignPanel("promo")
	p.tab = tabOverview
	now := time.Now().UTC()
	p.loadCauses(ctx, m, camp.ID, 1, store.Window{}, now, false, 1)
	if len(p.causes) != 1 {
		t.Fatalf("setup: ranking = %+v, want one cause", p.causes)
	}

	// With the database gone every read fails; the ranking read is the one that
	// must degrade instead of propagating.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	kept := p.loadCauses(ctx, m, camp.ID, 2, store.Window{}, now.Add(time.Minute), false, 1)
	if len(kept) != 1 || kept[0].Value != "Call rejected" {
		t.Fatalf("ranking after a failed aggregate = %+v, want the previous one", kept)
	}
	// causesAt must not move on failure: the next tick has to retry instead of
	// treating the stale ranking as freshly computed.
	if !p.causesAt.Equal(now) {
		t.Errorf("a failed aggregate marked the cached ranking as fresh: causesAt = %v, want %v", p.causesAt, now)
	}
}

// The tick fires every two seconds and a heavy read takes longer, so a second
// sequence of queries must never start while the first is still in flight: that
// pile-up on the four connections of the pool is what made the Overview expire
// while a run was dialing.
func TestCampaignPanelReadsAreSingleFlight(t *testing.T) {
	m, st := campaignsModel(t)
	if _, err := st.EnsureCampaign(context.Background(), "promo"); err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	p := newCampaignPanel("promo")
	p.tab = tabOverview

	if cmd := p.refresh(m); cmd == nil {
		t.Fatal("the first refresh emitted nothing, want the Overview read")
	}
	if !p.reading() {
		t.Fatal("the read was emitted without arming the single-flight guard")
	}
	for i := 0; i < 3; i++ {
		if cmd := p.refresh(m); cmd != nil {
			t.Fatalf("refresh %d started a second read while one was in flight", i)
		}
	}
	// Even the forced refresh respects the guard: two sequences must never overlap.
	if cmd := p.refreshForce(m, true); cmd != nil {
		t.Error("a forced refresh overlapped the in-flight read")
	}

	// Switching tabs reads the new tab immediately: the flight is per tab.
	p.tab = tabConfig
	if cmd := p.refresh(m); cmd == nil {
		t.Error("switching tabs was blocked by the in-flight read of the previous tab")
	}

	// An answer frees the guard whatever it carries; a timeout is an answer too.
	p.update(m, dataMsg{key: "campaign-config", err: context.DeadlineExceeded})
	if p.flight["campaign-config"] {
		t.Error("a failed read left the single-flight guard armed")
	}
	p.tab = tabOverview
	// The Overview arms its first read under the identity key: that is the one
	// whose answer frees the guard.
	p.update(m, dataMsg{key: "campaign-identity", err: context.DeadlineExceeded})
	if p.reading() {
		t.Error("the answer did not clear the single-flight guard")
	}
	if cmd := p.refresh(m); cmd == nil {
		t.Error("after the answer the refresh emitted nothing")
	}
}

// A read that runs out of time is a busy database, not a broken screen: the
// counters already painted must survive and the banner must be a soft note
// instead of the red error that used to replace the whole dashboard.
func TestOverviewKeepsTheDataWhenTheReadTimesOut(t *testing.T) {
	now := time.Now().UTC()
	m, p := overviewPanel(t, overviewFixture(now))
	before := p.overview

	p.handleData(m, dataMsg{key: "campaign-overview-core", err: context.DeadlineExceeded})

	if m.bannerKind != bannerInfo {
		t.Errorf("banner kind = %v, want bannerInfo for a timeout", m.bannerKind)
	}
	if m.bannerText == "" {
		t.Error("a timeout published no note at all")
	}
	if p.overview.campaign != before.campaign || p.overview.stats.Failed != before.stats.Failed {
		t.Errorf("a timeout replaced the painted counters: %+v", p.overview.stats)
	}
	if len(p.samples) != 0 {
		t.Errorf("a timeout fed %d samples into the sparkline ring", len(p.samples))
	}

	// Any other error is real and still deserves the red banner.
	p.handleData(m, dataMsg{key: "campaign-overview-core", err: store.ErrNotFound})
	if m.bannerKind != bannerErr {
		t.Errorf("banner kind = %v, want bannerErr for a real error", m.bannerKind)
	}
}

// The cause counts come from a cached aggregate over the whole call_logs history
// while stats.Failed is the failure counter of this refresh: mixing them as
// numerator and denominator reported shares over 100 %.
func TestTopCauseSharesNeverExceedOneHundredPercent(t *testing.T) {
	now := time.Now().UTC()
	d := overviewFixture(now)
	d.causes = []store.HangupCauseStat{
		{Value: "Call Rejected", Count: 190200},
		{Value: "5", Count: 166200},
		{Value: "Normal Clearing", Count: 115700},
	}
	d.stats.Failed = 1000 // the cached ranking is far ahead of this refresh
	m, p := overviewPanel(t, d)

	view := strings.Join(p.overviewLines(m), "\n")
	if !strings.Contains(view, "Top Causes:") {
		t.Fatalf("the dashboard has no cause line:\n%s", view)
	}
	for _, line := range p.overviewLines(m) {
		if !strings.Contains(line, "Top Causes:") {
			continue
		}
		for _, token := range strings.Split(line, "(") {
			if i := strings.Index(token, "%"); i > 0 {
				var v float64
				if _, err := fmt.Sscanf(token[:i], "%g", &v); err == nil && v > 100 {
					t.Errorf("cause share %v%% is over 100%%: %q", v, line)
				}
			}
		}
	}
	// The shares are of the ranking itself: 190200 of 472100 is ~40.3 %.
	if !strings.Contains(view, "Call Rejected(40.3%)") {
		t.Errorf("the share was not computed against the ranking total:\n%s", view)
	}
}

// The Overview paints in two phases: the campaign row and the heartbeats first,
// which needs no aggregate, and the counters afterwards. While phase 1 runs the
// screen must already show the campaign instead of "loading…".
func TestOverviewRefreshesInTwoPhases(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	if err := st.UpsertRunState(ctx, store.RunState{
		CampaignID: camp.ID, PID: 4242, MaxChannels: 100,
	}); err != nil {
		t.Fatal(err)
	}

	p := newCampaignPanel("promo")
	p.tab = tabOverview
	// push runs the panel's init, which is what emits the first refresh.
	cmd := m.push(p)
	if cmd == nil {
		t.Fatal("the first refresh emitted nothing")
	}
	if !p.reading() {
		t.Error("the status bar does not report phase 1 as in flight")
	}
	first := cmdMessages(t, cmd)
	keys := dataKeys(first)
	if len(keys) != 1 || keys[0] != "campaign-identity" {
		t.Fatalf("the first Overview refresh emitted %v, want the identity read", keys)
	}
	if view := strings.Join(p.overviewLines(m), "\n"); !strings.Contains(view, "loading…") {
		t.Errorf("before phase 1 the Overview shows:\n%s", view)
	}

	// Phase 1 paints the campaign and asks for the counters right behind it.
	var phase2 tea.Cmd
	for _, msg := range first {
		if _, c := m.Update(msg); c != nil {
			phase2 = c
		}
	}
	if !strings.Contains(p.overview.campaign.Name, "promo") {
		t.Errorf("phase 1 did not paint the campaign: %+v", p.overview.campaign)
	}
	if phase2 == nil {
		t.Fatal("phase 1 did not trigger the counters read")
	}
	if keys := dataKeys(cmdMessages(t, phase2)); !hasKey(keys, "campaign-overview-core") {
		t.Errorf("phase 1 emitted %v, want the counters read", keys)
	}
}

// Phase 2 must never replace the counters already on screen with a zero it did
// not read: a failed or partial refresh keeps what the operator is reading.
func TestOverviewPhaseOneKeepsTheCounters(t *testing.T) {
	now := time.Now().UTC()
	d := overviewFixture(now)
	m, p := overviewPanel(t, d)

	// Phase 1 of a later refresh only carries the identity.
	camp := *d.campaign
	p.handleData(m, dataMsg{key: "campaign-identity", data: overviewIdentity{
		campaign:  &camp,
		runs:      d.runs,
		fresh:     d.fresh,
		cap:       d.cap,
		watermark: 9,
	}})

	if p.overview.stats.Total != d.stats.Total || p.overview.stats.Interested != d.stats.Interested {
		t.Errorf("phase 1 replaced the lead counters: %+v, want %+v", p.overview.stats, d.stats)
	}
	if p.overview.winStats.Total != d.winStats.Total || p.overview.winStats.Pressed1 != d.winStats.Pressed1 {
		t.Errorf("phase 1 replaced the window counters: %+v, want %+v", p.overview.winStats, d.winStats)
	}
	if len(p.overview.lists) != len(d.lists) || len(p.overview.causes) != len(d.causes) {
		t.Errorf("phase 1 dropped the lists or the cause ranking: %d/%d", len(p.overview.lists), len(p.overview.causes))
	}
	if p.overview.campaign == nil || p.overview.campaign.Name != camp.Name {
		t.Errorf("phase 1 did not apply the campaign identity: %+v", p.overview.campaign)
	}
	if p.watermark != 9 {
		t.Errorf("watermark = %d, want the one phase 1 read (9)", p.watermark)
	}
}

// The Lists tab paints in two phases, like the root screen. Phase 1 is the
// identity read: one row per list with its name, status and dates, and no
// aggregate at all. The counter columns must say "…" until the aggregate of the
// same refresh answers, because a zero nobody read would tell the operator the
// campaign is empty.
func TestListsTabPaintsIdentityBeforeCounters(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	if _, err := st.CreateList(ctx, camp.ID, "2026-06-01", "csv"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateList(ctx, camp.ID, "2026-06-02", "csv"); err != nil {
		t.Fatal(err)
	}

	p := newCampaignPanel("promo")
	p.tab = tabLists
	cmd := m.push(p)
	if cmd == nil {
		t.Fatal("the first Lists refresh emitted nothing")
	}
	if !p.reading() {
		t.Error("the status bar does not report the Lists read as in flight")
	}
	keys := dataKeys(cmdMessages(t, cmd))
	if !hasKey(keys, "campaign-lists-headers") || !hasKey(keys, "campaign-lists-rows") {
		t.Fatalf("the first Lists refresh emitted %v, want both phases", keys)
	}
	// The identity answer alone must already paint the two lists.
	p.handleData(m, dataMsg{key: "campaign-lists-headers", data: []store.List{
		{ID: 1, CampaignID: camp.ID, Name: "2026-06-01", Status: store.ListActive},
		{ID: 2, CampaignID: camp.ID, Name: "2026-06-02", Status: store.ListPaused},
	}})
	if got := p.lists.rowCount(); got != 2 {
		t.Fatalf("after the identity read the table holds %d rows, want 2", got)
	}
	// ID, LIST, STATUS, then the counters: LEADS is column 4 and must be "…".
	cells := p.lists.tbl.Rows()[0]
	if cells[1] != "2026-06-01" || cells[2] != "ACTIVE" {
		t.Errorf("identity cells = %q/%q, want name and status", cells[2], cells[1])
	}
	for _, col := range []int{3, 4, 5, 6, 7, 8, 9, 10, 11} {
		if cells[col] != "…" {
			t.Errorf("counter column %d = %q before the aggregate, want a placeholder", col, cells[col])
		}
	}
	// And the aggregate then fills them in without losing the rows.
	p.handleData(m, dataMsg{key: "campaign-lists-rows", data: []store.ListSummary{{
		List:  store.List{ID: 1, CampaignID: camp.ID, Name: "2026-06-01", Status: store.ListActive},
		Stats: store.Stats{Total: 42, Pending: 40},
	}}})
	cells = p.lists.tbl.Rows()[0]
	if cells[3] != "42" || cells[4] != "40" {
		t.Errorf("after the aggregate LEADS/PEND = %q/%q, want 42/40", cells[3], cells[4])
	}
}

// A list being cascaded away says so in the identity phase as well: its counters
// are about to be wrong, so the row must not print placeholders as if the read
// had not answered yet.
func TestListsTabIdentityMarksADeletingRow(t *testing.T) {
	p := newCampaignPanel("promo")
	p.applyListHeaders([]store.List{{
		ID: 3, CampaignID: 1, Name: "2026-06-03", Status: store.ListDeleting,
	}})
	cells := p.lists.tbl.Rows()[0]
	// The LEADS column is 7 cells wide, so the note is clipped there; what
	// matters is that it says the list is going away instead of a placeholder.
	if cells[2] != "DELETING" || !strings.HasPrefix(cells[3], "delet") {
		t.Errorf("DELETING row = %q/%q, want the status and the deleting note", cells[2], cells[3])
	}
	for _, col := range []int{4, 5, 6, 7, 8, 9, 10, 11} {
		if cells[col] != "-" {
			t.Errorf("DELETING counter column %d = %q, want \"-\"", col, cells[col])
		}
	}
}

// The two heavy aggregates of the Overview travel on their own: a slow cause
// ranking must not hold back the rate or the queue, and the blocks already
// painted must survive both the core of the next tick and each other.
func TestOverviewAggregatesArriveIndependently(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	if _, err := st.CreateList(ctx, camp.ID, "2026-06-01", "csv"); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertCallLog(ctx, store.CallLog{
		CampaignID: camp.ID, Outcome: string(store.StateFailed),
		HangupCause: "Call rejected", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	p := newCampaignPanel("promo")
	p.tab = tabOverview
	cmd := m.push(p)
	if cmd == nil {
		t.Fatal("the first Overview refresh emitted nothing")
	}
	// Drain the three phases through the real message path.
	var coreCmd tea.Cmd
	for _, msg := range cmdMessages(t, cmd) {
		if _, c := m.Update(msg); c != nil {
			coreCmd = c
		}
	}
	if coreCmd == nil {
		t.Fatal("the identity answer did not trigger the core read")
	}
	var aggCmd tea.Cmd
	for _, msg := range cmdMessages(t, coreCmd) {
		if _, c := m.Update(msg); c != nil {
			aggCmd = c
		}
	}
	if aggCmd == nil {
		t.Fatal("the core answer did not trigger the two aggregates")
	}
	keys := dataKeys(cmdMessages(t, aggCmd))
	if !hasKey(keys, "campaign-overview-lists") || !hasKey(keys, "campaign-overview-causes") {
		t.Fatalf("the core emitted %v, want both aggregates", keys)
	}
	// The cause ranking answers first: its block is painted, the list block is
	// still a placeholder, and the core counters stay exactly as they were.
	p.handleData(m, dataMsg{key: "campaign-overview-causes", data: []store.HangupCauseStat{
		{Value: "Call rejected", Count: 1},
	}})
	if len(p.overview.causes) != 1 {
		t.Fatalf("the cause ranking did not land: %+v", p.overview.causes)
	}
	view := strings.Join(p.overviewLines(m), "\n")
	if strings.Contains(view, "Top Causes: …") {
		t.Errorf("the cause block is still a placeholder:\n%s", view)
	}
	if !strings.Contains(view, "LISTS (") {
		t.Errorf("the lists block disappeared while its aggregate is in flight:\n%s", view)
	}
	// The list breakdown answers later and fills its own block only.
	p.handleData(m, dataMsg{key: "campaign-overview-lists", data: []store.ListSummary{{
		List:  store.List{ID: 1, Name: "2026-06-01", Status: store.ListActive},
		Stats: store.Stats{Total: 5},
	}}})
	if len(p.overview.lists) != 1 {
		t.Fatalf("the list breakdown did not land: %+v", p.overview.lists)
	}
	if len(p.overview.causes) != 1 {
		t.Errorf("the list aggregate dropped the cause ranking: %+v", p.overview.causes)
	}
}

// Before the first aggregate answers the blocks that depend on it say "…": a
// zero there would read as "no lists" and "no failures", which is a wrong answer
// to a question that simply has not been read yet.
func TestOverviewPlaceholdersInsteadOfZerosBeforeTheReads(t *testing.T) {
	now := time.Now().UTC()
	m, p := overviewPanel(t, overviewData{campaign: overviewFixture(now).campaign})
	p.coreLoaded = false
	p.listsPainted, p.causesPainted = false, false
	p.overview.campaign = overviewFixture(now).campaign

	view := strings.Join(p.overviewLines(m), "\n")
	for _, want := range []string{"Top Causes: …", "Pressed 1:        …"} {
		if !strings.Contains(view, want) {
			t.Errorf("the dashboard does not show the placeholder %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "no ACTIVE list") {
		t.Errorf("a list block that has not been read claims there is no ACTIVE list:\n%s", view)
	}
}

// The cached aggregates of the screen are keyed on the call_logs watermark too:
// with an expired TTL and no new attempt, the ranking is reused instead of being
// recomputed over the whole table.
func TestOverviewReusesTheCacheWhenTheLogDidNotGrow(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	if err := st.InsertCallLog(ctx, store.CallLog{
		CampaignID: camp.ID, Outcome: string(store.StateFailed),
		HangupCause: "Call rejected", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	p := newCampaignPanel("promo")
	p.tab = tabOverview
	now := time.Now().UTC()
	first := p.loadCauses(ctx, m, camp.ID, 1, store.Window{}, now, false, 1)
	if len(first) != 1 {
		t.Fatalf("first ranking = %+v, want the one cause", first)
	}
	// A later call moved the log, but the ranking is asked again with the same
	// watermark: the cache answers with the ranking of that watermark.
	again := p.loadCauses(ctx, m, camp.ID, 1, store.Window{}, now.Add(causesCacheTTL+time.Second), false, 1)
	if len(again) != 1 || again[0].Value != "Call rejected" {
		t.Fatalf("ranking for the same watermark = %+v, want the cached one", again)
	}
}
