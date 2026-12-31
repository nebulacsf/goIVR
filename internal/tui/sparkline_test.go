package tui

import (
	"strings"
	"testing"
	"time"
)

// The sparkline is a shape, not a scale: the tallest sample always reaches the
// top rune and a zero sample always stays at the floor, whatever the units.
func TestSparklineNormalisesToTheSeriesMaximum(t *testing.T) {
	got := sparkline([]float64{0, 5, 10, 2.5}, 10)
	want := "▁▅█▃"
	if got != want {
		t.Errorf("sparkline = %q, want %q", got, want)
	}
	if got := sparkline([]float64{1, 1, 1}, 10); got != "███" {
		t.Errorf("a flat series = %q, want the top rune repeated", got)
	}
	if got := sparkline([]float64{0, 0, 0}, 10); got != "▁▁▁" {
		t.Errorf("an all-zero series = %q, want the floor rune repeated", got)
	}
}

// Too little input has no shape: the helper returns "" and the caller prints a
// note instead of drawing a line that would read as real data.
func TestSparklineNeedsTwoSamplesAndAWidth(t *testing.T) {
	if got := sparkline([]float64{5}, 10); got != "" {
		t.Errorf("one sample produced %q, want no sparkline", got)
	}
	if got := sparkline(nil, 10); got != "" {
		t.Errorf("no samples produced %q, want no sparkline", got)
	}
	if got := sparkline([]float64{1, 2}, 0); got != "" {
		t.Errorf("zero width produced %q, want no sparkline", got)
	}
}

// The runes never exceed the room they were given, and the newest samples are
// the ones that survive: an old peak is less useful than the current trend.
func TestSparklineKeepsTheNewestRunesWithinTheWidth(t *testing.T) {
	series := make([]float64, 20)
	for i := range series {
		series[i] = float64(i + 1)
	}
	got := sparkline(series, 6)
	if n := len([]rune(got)); n != 6 {
		t.Fatalf("sparkline is %d runes wide, want 6: %q", n, got)
	}
	if last := string([]rune(got)[len([]rune(got))-1:]); last != "█" {
		t.Errorf("the last rune is %q, want the newest (maximum) sample", last)
	}
}

// sampleRates is what feeds the sparklines: one rate per refresh interval, and
// zero for the intervals a restart or two coalesced ticks make unmeasurable —
// the same silence applySample reports as unset.
func TestSampleRatesDerivesPerSecondDeltas(t *testing.T) {
	t0 := time.Now().UTC()
	samples := []overviewSample{
		{at: t0, originated: 100, finalized: 50},
		{at: t0.Add(2 * time.Second), originated: 120, finalized: 70},
		{at: t0.Add(4 * time.Second), originated: 130, finalized: 90},
		{at: t0.Add(4 * time.Second), originated: 200, finalized: 300}, // same instant: noise
		{at: t0.Add(6 * time.Second), originated: 10, finalized: 20},   // restart: negative delta
	}
	cps, fin := sampleRates(samples)
	if len(cps) != 4 || len(fin) != 4 {
		t.Fatalf("sampleRates returned %d cps and %d finalized, want 4 each", len(cps), len(fin))
	}
	for i, want := range []float64{10, 5, 0, 0} {
		if cps[i] != want {
			t.Errorf("cps[%d] = %v, want %v", i, cps[i], want)
		}
	}
	for i, want := range []float64{10, 10, 0, 0} {
		if fin[i] != want {
			t.Errorf("finalized[%d] = %v, want %v", i, fin[i], want)
		}
	}
}

// A trend row is still a dashboard row: it can never be wider than the body,
// with or without a value suffix, and it degrades to a note before two samples
// exist instead of drawing an empty sparkline.
func TestTrendRowFitsTheWidthAndDegradesGracefully(t *testing.T) {
	th := newTheme()
	for _, width := range []int{24, 40, 60, 80, 120} {
		for _, series := range [][]float64{nil, {1}, {1, 3, 2, 8}} {
			line := trendRow(th, "Finalized/s", "12.5/s", series, width)
			if n := visibleWidth(line); n > width {
				t.Errorf("width %d: trend row is %d cells wide: %q", width, n, line)
			}
			if len(series) < 2 && strings.ContainsAny(line, "▁▂▃▄▅▆▇█") {
				t.Errorf("width %d: a %d-sample series drew runes: %q", width, len(series), line)
			}
		}
	}
}

// twoColRow is the outcome/health block: the columns must stay aligned and the
// styles are applied only once the row is known to fit, so an ANSI-coloured
// terminal gets the same layout the plain one does.
func TestTwoColRowKeepsTheColumnsAndTheWidth(t *testing.T) {
	th := newTheme()
	const (
		leftWidth  = 30
		rightWidth = 30
		width      = 70
	)
	line := twoColRow("  [★] Pressed 1:        15 (11.1% ans / 0.8% tot)",
		"Observed CPS:        10 / 10", leftWidth, rightWidth, width, th.value, th.subtitle)
	if n := visibleWidth(line); n > width {
		t.Errorf("twoColRow is %d cells wide, want at most %d: %q", n, width, line)
	}
	if !strings.Contains(stripANSI(line), "Pressed 1:") || !strings.Contains(stripANSI(line), "Observed CPS:") {
		t.Errorf("twoColRow dropped a column: %q", stripANSI(line))
	}
	// The right column starts exactly where the left one ends plus the gap.
	// The index is counted in runes: the row carries multi-byte runes (★, …),
	// so a byte offset would report a column that is not on screen.
	plain := []rune(stripANSI(line))
	at := -1
	for i := range plain {
		if strings.HasPrefix(string(plain[i:]), "Observed CPS") {
			at = i
			break
		}
	}
	if at != leftWidth+2 {
		t.Errorf("the right column starts at rune %d, want %d: %q", at, leftWidth+2, string(plain))
	}
}

// The ring is fed by the real message path: each overview refresh appends one
// sample, the ring is capped, and the dashboard then draws runes instead of the
// placeholder. Nothing is persisted, so this is the only place the history can
// be asserted.
func TestHandleOverviewDataFeedsTheSparklineRing(t *testing.T) {
	now := time.Now().UTC()
	m, p := overviewPanel(t, overviewData{})

	feeds := overviewSamplesKept + 5
	for i := 0; i < feeds; i++ {
		at := now.Add(time.Duration(i) * 2 * time.Second)
		d := overviewFixture(at)
		p.handleData(m, dataMsg{
			key: "campaign-overview-core",
			data: overviewResult{
				data:   d,
				sample: overviewSample{at: at, originated: 100 * i, finalized: 50 * i},
			},
		})
	}
	if got := len(p.samples); got != overviewSamplesKept {
		t.Fatalf("the ring holds %d samples after %d refreshes, want %d", got, feeds, overviewSamplesKept)
	}
	// The newest sample must be the last one written, not a stale head.
	if last := p.samples[len(p.samples)-1]; !last.at.Equal(now.Add(time.Duration(feeds-1) * 2 * time.Second)) {
		t.Errorf("the ring's last sample is at %v, want the newest refresh", last.at)
	}

	view := strings.Join(p.overviewLines(m), "\n")
	if !strings.ContainsAny(view, "▁▂▃▄▅▆▇█") {
		t.Errorf("the Overview draws no sparkline after %d refreshes:\n%s", feeds, view)
	}
	if strings.Contains(view, "(collecting samples)") {
		t.Errorf("the Overview still shows the placeholder with a full ring:\n%s", view)
	}
	// And the rows the operator reads are still the same labels.
	for _, want := range []string{"TRENDS", "CPS", "Finalized/s"} {
		if !strings.Contains(view, want) {
			t.Errorf("the TRENDS block does not contain %q:\n%s", want, view)
		}
	}
}
