package tui

import (
	"context"
	"testing"
	"time"

	"goivr/internal/store"
)

// The window is arithmetic on whole UTC days: the store persists fixed-width
// UTC timestamps, so a UTC day is the only range that compares literally.
func TestDateWindowResolvesUTCDays(t *testing.T) {
	now := time.Date(2026, 6, 15, 13, 45, 30, 0, time.UTC)
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

	cases := []struct {
		name string
		w    dateWindow
		since,
		until time.Time
	}{
		{"today", dateWindow{mode: windowToday}, day(2026, 6, 15), day(2026, 6, 16)},
		{"yesterday", dateWindow{mode: windowYesterday}, day(2026, 6, 14), day(2026, 6, 15)},
		{"last7", dateWindow{mode: windowLast7}, day(2026, 6, 9), day(2026, 6, 16)},
		{"last30", dateWindow{mode: windowLast30}, day(2026, 5, 17), day(2026, 6, 16)},
		{"all", dateWindow{mode: windowAll}, time.Time{}, time.Time{}},
		{"custom both", dateWindow{mode: windowCustom, since: "2026-06-01", until: "2026-06-10"},
			day(2026, 6, 1), day(2026, 6, 11)},
		{"custom open start", dateWindow{mode: windowCustom, until: "2026-06-10"}, time.Time{}, day(2026, 6, 11)},
		{"custom open end", dateWindow{mode: windowCustom, since: "2026-06-01"}, day(2026, 6, 1), time.Time{}},
	}
	for _, tc := range cases {
		got := tc.w.resolve(now)
		if !got.Since.Equal(tc.since) || !got.Until.Equal(tc.until) {
			t.Errorf("%s: resolve = [%v, %v), want [%v, %v)", tc.name, got.Since, got.Until, tc.since, tc.until)
		}
	}
}

// A day widow is not 24 h across a DST change of the host timezone, but the
// window works on UTC days so the bounds stay exact and stable.
func TestDateWindowIsStableAcrossHostDST(t *testing.T) {
	loc := time.FixedZone("host", -5*3600)
	now := time.Date(2026, 3, 8, 12, 0, 0, 0, loc)
	win := defaultWindow().resolve(now)
	if got := win.Since.UTC().Format("2006-01-02T15:04:05Z"); got != "2026-03-08T00:00:00Z" {
		t.Errorf("since stamp = %q, want the UTC midnight of that day", got)
	}
	if got := win.Until.UTC().Format("2006-01-02T15:04:05Z"); got != "2026-03-09T00:00:00Z" {
		t.Errorf("until stamp = %q, want the next UTC midnight", got)
	}
}

// The store compares the window as plain strings, so the resolved bounds have to
// reach it in the storage layout and never as a bare day.
func TestDateWindowStampsAreStorageLayout(t *testing.T) {
	now := time.Date(2026, 6, 15, 23, 59, 59, 0, time.UTC)
	win := defaultWindow().resolve(now)
	if got, want := win.SinceStamp(), "2026-06-15T00:00:00Z"; got != want {
		t.Errorf("SinceStamp = %q, want %q", got, want)
	}
	if got, want := win.UntilStamp(), "2026-06-16T00:00:00Z"; got != want {
		t.Errorf("UntilStamp = %q, want %q", got, want)
	}
	if !(dateWindow{mode: windowAll}).resolve(now).IsZero() {
		t.Error("all history must resolve to the open window")
	}
}

// The label is what the dashboards print, so it has to name the range that was
// really applied.
func TestDateWindowLabels(t *testing.T) {
	now := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	cases := map[string]dateWindow{
		"today 2026-06-15":         {mode: windowToday},
		"yesterday 2026-06-14":     {mode: windowYesterday},
		"last 7 days":              {mode: windowLast7},
		"last 30 days":             {mode: windowLast30},
		"all history":              {mode: windowAll},
		"2026-06-01 .. 2026-06-10": {mode: windowCustom, since: "2026-06-01", until: "2026-06-10"},
	}
	for want, w := range cases {
		if got := w.label(now); got != want {
			t.Errorf("label(%+v) = %q, want %q", w, got, want)
		}
	}
}

// A malformed or reversed custom range is refused instead of silently becoming
// a window nobody asked for.
func TestCustomWindowValidation(t *testing.T) {
	if _, ok := customWindow("2026-13-45", ""); ok {
		t.Error("a malformed date must be refused")
	}
	if _, ok := customWindow("2026-06-10", "2026-06-01"); ok {
		t.Error("a range whose start is after its end must be refused")
	}
	if _, ok := customWindow("2026-06-10", "2026-06-10"); ok {
		t.Error("a reversed single-day range must be refused")
	}
	if w, ok := customWindow("", ""); !ok || w.mode != windowAll {
		t.Errorf("two empty sides = %+v, want the open window", w)
	}
	if w, ok := customWindow("2026-06-01", "2026-06-10"); !ok || w.mode != windowCustom {
		t.Errorf("valid range = %+v, want a custom window", w)
	}
}

// Every session starts on today: the default is not persisted and cannot drift.
func TestDefaultWindowIsToday(t *testing.T) {
	w := defaultWindow()
	if w.mode != windowToday {
		t.Fatalf("default window mode = %q, want today", w.mode)
	}
	now := time.Now().UTC()
	if got := w.resolve(now); got.Since.IsZero() || got.Until.IsZero() {
		t.Fatalf("today resolved to an open bound: %+v", got)
	}
}

// Changing the window must invalidate the cached aggregates of every panel on
// the stack, or the previous range's numbers would be painted under the new
// label until their TTL expired.
func TestSetWindowInvalidatesCachedAggregates(t *testing.T) {
	m, st := campaignsModel(t)
	p := newCampaignPanel("promo")
	m.push(p)
	p.listsInit, p.causesInit = true, true
	p.tabListsInit = true
	p.listsAt, p.causesAt = time.Now().UTC(), time.Now().UTC()
	p.listsWindow, p.causesWindow = "old", "old"
	root, ok := m.stack[0].(*campaignsPanel)
	if !ok {
		t.Fatalf("root panel = %T, want *campaignsPanel", m.stack[0])
	}
	root.rowsInit, root.rowsAt, root.rowsWindow = true, time.Now().UTC(), "old"

	m.setWindow(dateWindow{mode: windowYesterday})

	if p.listsInit || p.causesInit || p.tabListsInit {
		t.Error("the campaign panel kept its cached aggregates after the window changed")
	}
	if root.rowsInit || root.rowsWindow != "" {
		t.Error("the root screen kept its cached counters after the window changed")
	}
	if m.window.mode != windowYesterday {
		t.Errorf("model window = %+v, want yesterday", m.window)
	}
	_ = st
}

// The windowed aggregates have to answer over call_logs, which is the only table
// with a timestamp per attempt, and the outcome breakdown has to agree with the
// ranking restricted to the same range.
func TestWindowedAggregatesFilterCallLogs(t *testing.T) {
	m, st := campaignsModel(t)
	_ = m
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatalf("EnsureCampaign: %v", err)
	}
	now := time.Now().UTC()
	old := now.Add(-72 * time.Hour)
	for _, at := range []time.Time{now, old} {
		if err := st.InsertCallLog(ctx, store.CallLog{
			CampaignID: camp.ID, Outcome: string(store.StateInterested),
			StartedAt: at, FinishedAt: at,
		}); err != nil {
			t.Fatalf("InsertCallLog: %v", err)
		}
		if err := st.InsertCallLog(ctx, store.CallLog{
			CampaignID: camp.ID, Outcome: string(store.StateFailed), HangupCause: "Call rejected",
			StartedAt: at, FinishedAt: at,
		}); err != nil {
			t.Fatalf("InsertCallLog: %v", err)
		}
	}

	today := defaultWindow().resolve(now)
	stats, err := st.CallWindowStatsFor(ctx, camp.ID, today)
	if err != nil {
		t.Fatalf("CallWindowStatsFor: %v", err)
	}
	if stats.Total != 2 || stats.Pressed1 != 1 || stats.Failed != 1 {
		t.Errorf("today window = %+v, want 2 attempts (1 pressed 1, 1 failed)", stats)
	}
	all, err := st.CallWindowStatsFor(ctx, camp.ID, store.Window{})
	if err != nil {
		t.Fatalf("CallWindowStatsFor (open): %v", err)
	}
	if all.Total != 4 || all.Pressed1 != 2 {
		t.Errorf("open window = %+v, want the whole log", all)
	}
	causes, err := st.TopHangupCausesWindow(ctx, camp.ID, 3, today)
	if err != nil {
		t.Fatalf("TopHangupCausesWindow: %v", err)
	}
	// The useless cause of the answered attempt is reported as "(none)" and the
	// rejected one once: the ranking covers today's two attempts only, not the
	// 72 h-old pair that sits outside the window.
	if len(causes) != 2 || causes[0].Count != 1 || causes[1].Value != "Call rejected" {
		t.Errorf("ranking in the today window = %+v, want the two attempts of today", causes)
	}
	total := 0
	for _, c := range causes {
		total += c.Count
	}
	if total != 2 {
		t.Errorf("ranking counts %d attempts, want today's 2 (the old pair must be excluded)", total)
	}
}
