package tui

import (
	"strings"
	"testing"
	"time"

	"goivr/internal/store"
)

// startCmdMsg is the first beat a bridged command produces: the operator sees
// the command start before its output exists.
func TestBridgeCommandAnnouncesItsStartAndElapsedTime(t *testing.T) {
	b := &fakeBridge{}
	m := testModel(t, b)

	cmd := m.bridge("lists delete 2026-06-01",
		[]string{"lists", "delete", "--campaign", "promo", "--list", "2026-06-01"})
	if cmd == nil {
		t.Fatal("bridge returned no command")
	}
	msgs := cmdMessages(t, cmd)
	if len(msgs) != 2 {
		t.Fatalf("the command produced %d message(s), want a start and an outcome: %v", len(msgs), msgs)
	}
	start, ok := msgs[0].(cmdStartMsg)
	if !ok {
		t.Fatalf("first message = %T, want cmdStartMsg", msgs[0])
	}
	done, ok := msgs[1].(cmdDoneMsg)
	if !ok {
		t.Fatalf("second message = %T, want cmdDoneMsg", msgs[1])
	}
	if done.elapsed <= 0 {
		t.Errorf("cmdDoneMsg.elapsed = %v, want the measured duration", done.elapsed)
	}

	// Delivering the start is what arms the in-flight state and the banner.
	m.Update(start)
	if m.inFlight == nil {
		t.Fatal("cmdStartMsg left inFlight nil")
	}
	if !strings.Contains(m.bannerText, "running: goivr lists delete") {
		t.Errorf("banner = %q, want it to say the command started", m.bannerText)
	}

	m.Update(done)
	if m.inFlight != nil {
		t.Fatal("cmdDoneMsg did not clear the in-flight command")
	}
	if !strings.Contains(m.bannerText, "lists delete 2026-06-01") {
		t.Errorf("banner after the outcome = %q, want the label", m.bannerText)
	}
}

// A delete of a million leads takes longer than bannerTTL: the banner that says
// it is working must not be swept away by the tick while the command runs.
func TestInflightBannerDoesNotExpireWhileTheCommandRuns(t *testing.T) {
	m := testModel(t, nil)
	m.Update(cmdStartMsg{label: "lists delete 2026-06-01", args: []string{"lists", "delete"}})
	m.Update(tickMsg{at: time.Now().Add(bannerTTL + 5*time.Second)})
	if m.bannerText == "" {
		t.Fatal("the tick expired the banner of a command that is still running")
	}
	// An in-flight tick advances the spinner instead of freezing it.
	before := m.inFlight.frame
	m.Update(inflightTickMsg{at: time.Now()})
	if m.inFlight.frame != before+1 {
		t.Errorf("frame = %d, want %d", m.inFlight.frame, before+1)
	}
	// Once the command is over the spinner stops rescheduling itself.
	m.Update(cmdDoneMsg{label: "lists delete 2026-06-01"})
	if _, cmd := m.Update(inflightTickMsg{at: time.Now()}); cmd != nil {
		t.Error("an in-flight tick rescheduled the spinner after the command finished")
	}
}

// A second command while one is running is refused with a banner that names the
// one in flight, instead of being sent to hit the write lock the first holds.
func TestSecondCommandWhileOneIsRunningIsRefused(t *testing.T) {
	b := &fakeBridge{}
	m := testModel(t, b)
	m.Update(cmdStartMsg{label: "lists delete 2026-06-01", args: []string{"lists", "delete"}})

	cmd := m.bridge("lists delete 2026-07-01", []string{"lists", "delete", "--list", "2026-07-01"})
	if cmd == nil {
		t.Fatal("the refused command returned nothing")
	}
	msgs := cmdMessages(t, cmd)
	if len(msgs) != 1 {
		t.Fatalf("the refusal produced %d messages, want one: %v", len(msgs), msgs)
	}
	done, ok := msgs[0].(cmdDoneMsg)
	if !ok {
		t.Fatalf("the refusal produced %T, want cmdDoneMsg", msgs[0])
	}
	if done.res.Err == nil || !strings.Contains(done.res.Err.Error(), "another command is still running") {
		t.Errorf("refusal error = %v, want it to name the running command", done.res.Err)
	}
	if !strings.Contains(done.res.Err.Error(), "lists delete 2026-06-01") {
		t.Errorf("refusal error = %v, want it to name the command in flight", done.res.Err)
	}
	if len(b.ran) != 0 {
		t.Errorf("the refused command still reached the bridge: %v", b.ran)
	}
}

// The status bar is where the operator looks to know the process is alive: it
// carries the spinner, the command and the elapsed time while one runs.
func TestStatusBarShowsTheInFlightCommand(t *testing.T) {
	m := testModel(t, nil)
	m.Update(cmdStartMsg{label: "lists delete 2026-06-01", args: []string{"lists", "delete"}})
	m.inFlight.startedAt = time.Now().Add(-42 * time.Second)
	bar := m.statusBar()
	if !strings.Contains(bar, "lists delete 2026-06-01") {
		t.Errorf("status bar %q does not name the running command", bar)
	}
	if !strings.Contains(bar, "42s") {
		t.Errorf("status bar %q does not show the elapsed time", bar)
	}
	if f := m.inFlight.spinnerFrame(); f == "" || !strings.Contains(bar, f) {
		t.Errorf("status bar %q does not carry the spinner frame %q", bar, f)
	}
	// A narrow terminal must not lose the segment to the truncation.
	m.w = 60
	if bar := m.statusBar(); !strings.Contains(bar, "lists delete 2026-06-01") {
		t.Errorf("narrow status bar %q dropped the in-flight segment", bar)
	}
}

// A `lists delete` that starts invalidates the cached aggregates at once, so the
// DELETING status the command writes is painted while the cascade still runs
// instead of after its TTL expires.
func TestCommandStartInvalidatesTheCachedCounters(t *testing.T) {
	m, st := campaignsModel(t)
	root := m.top().(*campaignsPanel)
	if _, err := st.EnsureCampaign(t.Context(), "promo"); err != nil {
		t.Fatal(err)
	}
	root.rowsInit, root.rowsAt = true, time.Now().UTC()
	root.rowsWindow = "w"

	m.Update(cmdStartMsg{label: "lists delete 2026-06-01", args: []string{"lists", "delete"}})
	if root.rowsInit {
		t.Error("cmdStartMsg did not invalidate the cached counters")
	}
}

// The hard refresh drops every cached aggregate and the in-flight guards of every
// screen on the stack: it is the escape hatch when a counter looks impossible.
func TestHardRefreshDropsEveryCachedAggregate(t *testing.T) {
	m, st := campaignsModel(t)
	root := m.top().(*campaignsPanel)
	if _, err := st.EnsureCampaign(t.Context(), "promo"); err != nil {
		t.Fatal(err)
	}
	root.rowsInit, root.rowsAt = true, time.Now().UTC()
	root.rowsWindow = "w"
	root.rowsInFlight = true
	camp := newCampaignPanel("promo")
	camp.listsInit, camp.causesInit = true, true
	camp.tabListsInit = true
	camp.flight = map[string]bool{"campaign-lists-rows": true}
	m.push(camp)

	cmd := press(m, "ctrl+r")
	if cmd == nil {
		t.Fatal("ctrl+r on the campaign screen returned no command")
	}
	if root.rowsInit {
		t.Error("hard refresh kept the cached counters of the root screen")
	}
	if root.rowsInFlight {
		t.Error("hard refresh kept the in-flight guard of the root screen")
	}
	if camp.listsInit || camp.causesInit || camp.tabListsInit {
		t.Error("hard refresh kept the cached aggregates of the campaign screen")
	}
	if camp.flight["campaign-lists-rows"] {
		t.Errorf("hard refresh kept the stale flight guard %v", camp.flight)
	}
	if !strings.Contains(m.bannerText, "hard refresh") {
		t.Errorf("banner = %q, want it to announce the hard refresh", m.bannerText)
	}
}

// An answer must reach the panel that asked for it even after a result screen
// landed on top: a dropped answer left the single-flight guard armed for good,
// which is a screen that had quietly stopped refreshing.
func TestDataAnswersReachThePanelThatAskedEvenUnderAResultScreen(t *testing.T) {
	m, st := campaignsModel(t)
	root := m.top().(*campaignsPanel)
	if _, err := st.EnsureCampaign(t.Context(), "promo"); err != nil {
		t.Fatal(err)
	}
	root.rowsInFlight = true
	// The result panel of the delete sits on top of the root screen.
	m.push(newResultPanel("lists delete", Result{Args: []string{"lists", "delete"}}))

	m.Update(dataMsg{key: "campaigns-rows", data: []store.CampaignSummary{}})
	if root.rowsInFlight {
		t.Error("the answer never reached the root panel: its guard is still armed")
	}
}
