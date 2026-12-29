package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"goivr/internal/store"
)

// seedTuiRun opens one execution row in the state the test needs, through
// BeginRun/FinishRun: the same path a real `run` takes.
func seedTuiRun(t *testing.T, st *store.Store, camp *store.Campaign, pid int, started time.Time, finish store.RunStatus, originated, interested int) int64 {
	t.Helper()
	ctx := context.Background()
	run, _, err := st.BeginRun(ctx, camp, pid, 5, 10, started, 15*time.Second)
	if err != nil {
		t.Fatalf("BeginRun: %v", err)
	}
	if err := st.UpdateRunCounters(ctx, run.ID, originated, interested, originated, started); err != nil {
		t.Fatalf("UpdateRunCounters: %v", err)
	}
	if finish == "" {
		return run.ID
	}
	if err := st.FinishRun(ctx, run.ID, store.RunOutcome{
		Status:     finish,
		StopReason: "operador lo paro",
		StopBy:     "operador",
		Originated: originated,
		Interested: interested,
		Completed:  originated,
		FinishedAt: started.Add(time.Minute),
	}); err != nil {
		t.Fatalf("FinishRun: %v", err)
	}
	return run.ID
}

// u on the root screen opens the execution history, and the rows it renders come
// from a real ListRuns call: no CLI, no duplicated logic.
func TestRunsKeyOpensTheHistoryPanel(t *testing.T) {
	m, st := campaignsModel(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	id := seedTuiRun(t, st, camp, 4242, time.Now().UTC().Add(-time.Hour), store.RunCompleted, 12, 3)

	press(m, "u")
	p, ok := m.top().(*runsPanel)
	if !ok {
		t.Fatalf("u opened %T, want the runs panel", m.top())
	}
	if p.title(m) == "" {
		t.Error("the runs panel has no title")
	}

	rows, err := st.ListRuns(ctx, store.RunFilter{Limit: p.limit}, time.Now().UTC(), m.deps.HeartbeatTTL)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	p.applyRows(rows, time.Now().UTC(), m.deps.HeartbeatTTL)
	if p.tbl.rowCount() != 1 {
		t.Fatalf("the panel shows %d row(s), want 1", p.tbl.rowCount())
	}
	if got := p.tbl.selectedID(); got != itoa64(id) {
		t.Errorf("selected id = %q, want %q", got, itoa64(id))
	}
	view := p.view(m)
	if !strings.Contains(view, "COMPLETED") {
		t.Errorf("the view does not show the derived status:\n%s", view)
	}
}

// enter opens the detail of the highlighted execution through the bridge, which
// is `goivr runs show --id <id>`, so the detail screen is the command's output.
func TestRunsEnterRunsShowThroughTheBridge(t *testing.T) {
	b := &fakeBridge{}
	m, st := campaignsModel(t)
	m.deps.Bridge = b
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	id := seedTuiRun(t, st, camp, 4242, time.Now().UTC().Add(-time.Hour), store.RunCompleted, 5, 1)

	p := newRunsPanel("promo")
	m.push(p)
	rows, err := st.ListRuns(ctx, store.RunFilter{CampaignID: camp.ID, Limit: p.limit}, time.Now().UTC(), m.deps.HeartbeatTTL)
	if err != nil {
		t.Fatal(err)
	}
	p.applyRows(rows, time.Now().UTC(), m.deps.HeartbeatTTL)

	cmd := press(m, "enter")
	if cmd == nil {
		t.Fatal("enter on an execution returned no command")
	}
	cmdMessages(t, cmd)
	if len(b.ran) != 1 {
		t.Fatalf("the bridge ran %d command(s), want 1", len(b.ran))
	}
	want := "runs show --id " + itoa64(id)
	if got := strings.Join(b.ran[0], " "); got != want {
		t.Errorf("bridged command = %q, want %q", got, want)
	}
}

// x sends the same `goivr stop` the campaigns screen sends: the panel never
// decides on its own whether a row belongs to a live run.
func TestRunsStopKeySendsTheStopCommandOfItsCampaign(t *testing.T) {
	b := &fakeBridge{}
	m, st := campaignsModel(t)
	m.deps.Bridge = b
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	seedTuiRun(t, st, camp, 4242, time.Now().UTC(), "", 3, 0)

	p := newRunsPanel("")
	m.push(p)
	rows, err := st.ListRuns(ctx, store.RunFilter{Limit: p.limit}, time.Now().UTC(), m.deps.HeartbeatTTL)
	if err != nil {
		t.Fatal(err)
	}
	p.applyRows(rows, time.Now().UTC(), m.deps.HeartbeatTTL)

	cmd := press(m, "x")
	if cmd == nil {
		t.Fatal("x on an execution returned no command")
	}
	cmdMessages(t, cmd)
	if len(b.ran) != 1 || strings.Join(b.ran[0], " ") != "stop --campaign promo" {
		t.Errorf("bridged stop = %v, want stop --campaign promo", b.ran)
	}
}

// The campaign screen has a Runs tab that reads the executions of that campaign
// only, and its filter narrows them by derived status.
func TestCampaignRunsTabReadsTheExecutionsOfTheCampaign(t *testing.T) {
	m, st := campaignsModel(t)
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
	mine := seedTuiRun(t, st, promo, 4242, now.Add(-2*time.Hour), store.RunCompleted, 9, 2)
	seedTuiRun(t, st, other, 4243, now.Add(-time.Hour), store.RunCompleted, 4, 0)

	p := newCampaignPanel("promo")
	p.tab = tabRuns
	m.push(p)

	p.applyRuns(mustRuns(t, st, store.RunFilter{CampaignID: promo.ID, Limit: p.runLimit}, now, m.deps.HeartbeatTTL), m.deps.HeartbeatTTL)
	if p.runs.rowCount() != 1 {
		t.Fatalf("the Runs tab shows %d row(s), want 1 (only this campaign's)", p.runs.rowCount())
	}
	if got := p.runs.selectedID(); got != itoa64(mine) {
		t.Errorf("selected id = %q, want %q", got, itoa64(mine))
	}
	if line := p.runFilterLine(m); !strings.Contains(line, "(f) status") {
		t.Errorf("the Runs tab filter line does not name the filter key: %q", line)
	}
}

// The tab strip has to offer the new tab, or the operator cannot reach it.
func TestCampaignTabStripIncludesRuns(t *testing.T) {
	found := false
	for _, name := range campaignTabNames {
		if name == "Runs" {
			found = true
		}
	}
	if !found {
		t.Fatalf("campaignTabNames = %v, want a Runs tab", campaignTabNames)
	}
	if len(campaignTabNames) != 6 {
		t.Errorf("campaignTabNames has %d entries, want 6", len(campaignTabNames))
	}
}

func mustRuns(t *testing.T, st *store.Store, f store.RunFilter, now time.Time, ttl time.Duration) []store.Run {
	t.Helper()
	rows, err := st.ListRuns(context.Background(), f, now, ttl)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	return rows
}
