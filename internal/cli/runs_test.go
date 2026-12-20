package cli

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"goivr/internal/store"
)

// seedRun opens one execution row in the given state so the listing has
// something to show. It goes through BeginRun/FinishRun, the same path a real
// `run` takes.
func seedRun(t *testing.T, st *store.Store, camp *store.Campaign, pid int, started time.Time, finish store.RunStatus, originated, interested int) int64 {
	t.Helper()
	ctx := context.Background()
	run, _, err := st.BeginRun(ctx, camp, pid, 5, 10, started, runHeartbeatTTL)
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
		StopReason: "test closure",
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

// `runs` lists the executions newest first with their derived status, and the
// filters narrow it by campaign and status.
func TestRunsListShowsTheHistory(t *testing.T) {
	a, st := newReportTestApp(t)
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
	done := seedRun(t, st, promo, 4242, now.Add(-2*time.Hour), store.RunCompleted, 12, 3)
	// The open run has a heartbeat of just now, which is what makes it RUNNING;
	// an open row whose heartbeat expired derives CRASHED instead.
	seedRun(t, st, promo, 4243, now, "", 5, 1)
	seedRun(t, st, other, 4244, now.Add(-3*time.Hour), store.RunStopped, 7, 0)

	out, err := runStandaloneCmd(t, newRunsCmd(a))
	if err != nil {
		t.Fatalf("runs: %v", err)
	}
	if !strings.Contains(out, "promo") || !strings.Contains(out, "other") {
		t.Errorf("runs listing does not name both campaigns:\n%s", out)
	}
	if !strings.Contains(out, "COMPLETED") || !strings.Contains(out, "RUNNING") || !strings.Contains(out, "STOPPED") {
		t.Errorf("runs listing is missing a status:\n%s", out)
	}
	if !strings.Contains(out, "3 execution(s)") {
		t.Errorf("runs footer = %q, want the count of rows", out)
	}

	onlyPromo, err := runStandaloneCmd(t, newRunsCmd(a), "--campaign", "promo")
	if err != nil {
		t.Fatalf("runs --campaign: %v", err)
	}
	if strings.Contains(onlyPromo, " other") {
		t.Errorf("runs --campaign promo leaked a row of another campaign:\n%s", onlyPromo)
	}
	if !strings.Contains(onlyPromo, "2 execution(s)") {
		t.Errorf("runs --campaign promo count wrong:\n%s", onlyPromo)
	}

	stopped, err := runStandaloneCmd(t, newRunsCmd(a), "--status", "STOPPED")
	if err != nil {
		t.Fatalf("runs --status: %v", err)
	}
	// The header names every column, so the assertion looks for a campaign of a
	// row that did not match instead of a status word.
	if !strings.Contains(stopped, "1 execution(s)") || strings.Contains(stopped, "promo") {
		t.Errorf("runs --status STOPPED = %q, want only the stopped run", stopped)
	}

	if _, err := runStandaloneCmd(t, newRunsCmd(a), "--status", "NOPE"); err == nil {
		t.Error("runs accepted an unknown --status")
	}

	// `runs show` prints the detail and the window of call_logs it produced.
	show, err := runStandaloneCmd(t, newRunsCmd(a), "show", "--id", itoaTest(done))
	if err != nil {
		t.Fatalf("runs show: %v", err)
	}
	if !strings.Contains(show, "run "+itoaTest(done)) || !strings.Contains(show, "COMPLETED") {
		t.Errorf("runs show output is missing the header or the status:\n%s", show)
	}
	if !strings.Contains(show, "calls in this window") {
		t.Errorf("runs show did not report the call_logs window:\n%s", show)
	}
	if _, err := runStandaloneCmd(t, newRunsCmd(a)); err != nil {
		t.Fatalf("runs after show: %v", err)
	}
	if _, err := runStandaloneCmd(t, newRunsCmd(a), "show"); err == nil {
		t.Error("runs show without --id succeeded")
	}
}

// The campaigns listing shows the lifecycle status and the last execution, so a
// retired campaign and the one that never ran are both readable at a glance.
func TestCampaignsListShowsStatusAndLastRun(t *testing.T) {
	a, st := newReportTestApp(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	seedRun(t, st, camp, 5150, time.Now().UTC().Add(-time.Hour), store.RunCompleted, 4, 1)
	if err := st.SetCampaignStatus(ctx, camp.ID, store.CampaignStatusArchived); err != nil {
		t.Fatal(err)
	}

	out, err := runCampaignsCmd(t, a)
	if err != nil {
		t.Fatalf("campaigns: %v", err)
	}
	if !strings.Contains(out, "STATUS") || !strings.Contains(out, "LAST_RUN") {
		t.Errorf("campaigns header is missing the new columns:\n%s", out)
	}
	if !strings.Contains(out, "ARCHIVED") {
		t.Errorf("campaigns listing does not show the archived status:\n%s", out)
	}
	if !strings.Contains(out, "COMPLETED") {
		t.Errorf("campaigns listing does not show the last execution:\n%s", out)
	}
}

func itoaTest(n int64) string {
	return strconv.FormatInt(n, 10)
}
