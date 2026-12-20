package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// DBStats must describe the file it just opened: schema v7, one row count per
// table, the queued/dead webhook depths and the executions left open.
func TestDBStatsReportsTablesAndWhatNeedsAttention(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()

	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnsureList(ctx, camp.ID, "2026-06-01", "hoy.csv"); err != nil {
		t.Fatal(err)
	}
	seedWebhook(t, st, camp.ID, 0, "600111001", WebhookPending, 0, now)
	seedWebhook(t, st, camp.ID, 0, "600111002", WebhookDead, 5, now)
	// One live execution and one whose heartbeat already expired.
	if _, _, err := st.BeginRun(ctx, camp, 3001, 5, 10, now, 15*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.BeginRun(ctx, camp, 3002, 5, 10, now.Add(-2*time.Hour), 15*time.Second); err != nil {
		t.Fatal(err)
	}

	stats, err := st.DBStats(ctx, 15*time.Second, now)
	if err != nil {
		t.Fatalf("DBStats: %v", err)
	}
	if stats.SchemaVersion != schemaVersion {
		t.Errorf("schema version = %d, want %d", stats.SchemaVersion, schemaVersion)
	}
	if stats.PageSize <= 0 || stats.PageCount <= 0 {
		t.Errorf("page size/count = %d/%d, want positive numbers", stats.PageSize, stats.PageCount)
	}
	if stats.SizeBytes <= 0 {
		t.Errorf("size = %d, want the size of the file on disk", stats.SizeBytes)
	}
	if strings.ToUpper(stats.JournalMode) != "WAL" {
		t.Errorf("journal mode = %q, want WAL: Open sets it", stats.JournalMode)
	}
	counts := map[string]int{}
	for _, tc := range stats.Tables {
		counts[tc.Name] = tc.Count
	}
	for _, table := range []string{"campaigns", "lists", "leads", "call_logs", "webhook_queue", "runs", "run_state"} {
		if _, ok := counts[table]; !ok {
			t.Errorf("DBStats did not count table %s", table)
		}
	}
	if counts["campaigns"] != 1 || counts["lists"] != 1 || counts["runs"] != 2 {
		t.Errorf("table counts = %v, want campaigns=1 lists=1 runs=2", counts)
	}
	if stats.HooksPending != 1 || stats.HooksDead != 1 {
		t.Errorf("webhook depths = pending %d dead %d, want 1/1", stats.HooksPending, stats.HooksDead)
	}
	if stats.RunsOpen != 2 {
		t.Errorf("open runs = %d, want 2", stats.RunsOpen)
	}
	if stats.OrphanRuns != 1 {
		t.Errorf("orphan runs = %d, want 1 (the heartbeat older than the TTL)", stats.OrphanRuns)
	}
}

// A healthy file must pass quick_check, and a database the current binary
// opened must report no missing column and no foreign key violation.
func TestQuickCheckAndSchemaReportOnAHealthyDatabase(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	lines, err := st.QuickCheck(ctx)
	if err != nil {
		t.Fatalf("QuickCheck: %v", err)
	}
	if len(lines) != 1 || !strings.EqualFold(strings.TrimSpace(lines[0]), "ok") {
		t.Errorf("quick_check = %v, want exactly [ok]", lines)
	}
	report, err := st.CheckSchema(ctx)
	if err != nil {
		t.Fatalf("CheckSchema: %v", err)
	}
	if report.Version != schemaVersion {
		t.Errorf("schema version = %d, want %d", report.Version, schemaVersion)
	}
	if len(report.Missing) != 0 {
		t.Errorf("missing columns = %v, want none", report.Missing)
	}
	if report.ForeignKeyViolations != 0 {
		t.Errorf("foreign key violations = %d, want 0", report.ForeignKeyViolations)
	}
}

// BackupTo must write a readable copy with the same rows and refuse to
// overwrite an existing file: a backup that silently replaces yesterday's copy
// is not a backup.
func TestBackupToWritesACopyAndNeverOverwrites(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnsureList(ctx, camp.ID, "2026-06-01", "hoy.csv"); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(t.TempDir(), "nested", "backup.db")
	size, err := st.BackupTo(ctx, out)
	if err != nil {
		t.Fatalf("BackupTo: %v", err)
	}
	if size <= 0 {
		t.Errorf("backup size = %d, want the bytes written", size)
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatalf("stat backup: %v", err)
	}
	if info.Size() != size {
		t.Errorf("reported size %d != size on disk %d", size, info.Size())
	}

	// The copy is a real database: opening it must succeed and find the rows.
	copyStore, err := Open(out)
	if err != nil {
		t.Fatalf("Open backup: %v", err)
	}
	defer copyStore.Close()
	copied, err := copyStore.CampaignByName(ctx, "promo")
	if err != nil {
		t.Fatalf("CampaignByName on backup: %v", err)
	}
	if copied.ID != camp.ID {
		t.Errorf("backup campaign id = %d, want %d", copied.ID, camp.ID)
	}

	// Writing to the same destination again must fail instead of replacing it.
	if _, err := st.BackupTo(ctx, out); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("BackupTo over an existing file = %v, want a refusal", err)
	}
	if _, err := st.BackupTo(ctx, "  "); err == nil {
		t.Error("BackupTo with an empty path succeeded")
	}
}

// PruneHistory is the retention command: it needs an explicit bound, never
// touches PENDING/SENDING webhooks or an open run, and a dry run must report
// exactly what the real pass then deletes.
func TestPruneHistoryRespectsBoundsAndDryRun(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	old := now.Add(-90 * 24 * time.Hour)

	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	list, err := st.EnsureList(ctx, camp.ID, "2026-06-01", "hoy.csv")
	if err != nil {
		t.Fatal(err)
	}
	// Two call_logs rows: one old enough to go, one recent.
	for i, finished := range []time.Time{old, now.Add(-time.Hour)} {
		if err := st.InsertCallLog(ctx, CallLog{
			CampaignID: camp.ID, ListID: list.ID, LeadID: int64(i + 1),
			Phone: "60011100" + string(rune('1'+i)), Outcome: "NO_ANSWER",
			StartedAt: finished.Add(-10 * time.Second), FinishedAt: finished,
		}); err != nil {
			t.Fatalf("InsertCallLog: %v", err)
		}
	}
	seedWebhook(t, st, camp.ID, list.ID, "600111001", WebhookSent, 1, old)
	seedWebhook(t, st, camp.ID, list.ID, "600111002", WebhookDead, 5, old)
	seedWebhook(t, st, camp.ID, list.ID, "600111003", WebhookPending, 0, old)
	// Two runs: one closed long ago and one still open (never pruned).
	closedRun, _, err := st.BeginRun(ctx, camp, 4001, 5, 10, old, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FinishRun(ctx, closedRun.ID, RunOutcome{Status: RunCompleted, FinishedAt: old}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.BeginRun(ctx, camp, 4002, 5, 10, now, 15*time.Second); err != nil {
		t.Fatal(err)
	}

	// Without a bound there is nothing to do: a bare `db prune` must not empty
	// the history.
	if _, err := st.PruneHistory(ctx, PruneOptions{}); err == nil {
		t.Error("PruneHistory without any bound succeeded")
	}
	// A live webhook state is refused explicitly.
	for _, live := range []string{WebhookPending, WebhookSending} {
		if _, err := st.PruneHistory(ctx, PruneOptions{
			WebhooksBefore: old, WebhookStates: []string{live},
		}); err == nil || !strings.Contains(err.Error(), "never pruned") {
			t.Errorf("PruneHistory(%s) error = %v, want a refusal", live, err)
		}
	}

	cutoff := now.Add(-30 * 24 * time.Hour)
	opts := PruneOptions{CallsBefore: cutoff, WebhooksBefore: cutoff, RunsBefore: cutoff, DryRun: true}
	preview, err := st.PruneHistory(ctx, opts)
	if err != nil {
		t.Fatalf("PruneHistory dry-run: %v", err)
	}
	if preview.Calls != 1 || preview.Webhooks != 2 || preview.Runs != 1 {
		t.Errorf("dry run = %+v, want calls=1 webhooks=2 runs=1", preview)
	}
	if preview.Applied {
		t.Error("a dry run reported Applied = true")
	}

	opts.DryRun = false
	res, err := st.PruneHistory(ctx, opts)
	if err != nil {
		t.Fatalf("PruneHistory: %v", err)
	}
	if res.Calls != preview.Calls || res.Webhooks != preview.Webhooks || res.Runs != preview.Runs {
		t.Errorf("real pass = %+v, want the same counts as the dry run %+v", res, preview)
	}
	if !res.Applied {
		t.Error("the real pass reported Applied = false")
	}

	// The recent call, the pending webhook and the open run survived.
	calls, err := st.ListCallLogs(ctx, CallLogFilter{CampaignID: camp.ID, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Errorf("call_logs left = %d, want 1 (the recent row)", len(calls))
	}
	pending, dead, err := st.WebhookQueueDepth(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if pending != 1 || dead != 0 {
		t.Errorf("webhook depth = pending %d dead %d, want 1/0: PENDING is never pruned", pending, dead)
	}
	runs, err := st.ListRuns(ctx, RunFilter{CampaignID: camp.ID, Limit: 10}, now, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].FinishedAt != nil {
		t.Errorf("runs left = %+v, want the single open execution", runs)
	}

	// A campaign-scoped prune leaves the other campaign alone.
	other, err := st.EnsureCampaign(ctx, "otra")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertCallLog(ctx, CallLog{
		CampaignID: other.ID, Phone: "600999000", Outcome: "BUSY",
		StartedAt: old.Add(-time.Second), FinishedAt: old,
	}); err != nil {
		t.Fatal(err)
	}
	scoped, err := st.PruneHistory(ctx, PruneOptions{
		CallsBefore: cutoff, CampaignID: camp.ID, DryRun: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if scoped.Calls != 0 {
		t.Errorf("prune scoped to promo found %d calls, want 0: the old row belongs to `otra`", scoped.Calls)
	}
}

// Vacuum must succeed on a live database and leave it readable.
func TestVacuumKeepsTheDatabaseUsable(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Vacuum(ctx); err != nil {
		t.Fatalf("Vacuum: %v", err)
	}
	again, err := st.CampaignByName(ctx, "promo")
	if err != nil {
		t.Fatalf("CampaignByName after Vacuum: %v", err)
	}
	if again.ID != camp.ID {
		t.Errorf("campaign id after Vacuum = %d, want %d", again.ID, camp.ID)
	}
}
