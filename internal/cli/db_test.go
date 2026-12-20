package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"goivr/internal/store"
)

// `db status` is the health report: it must name the schema version, the file
// and every table, and it must not write anything.
func TestDBStatusReportsTheHealthOfTheFile(t *testing.T) {
	a, st := newReportTestApp(t)
	if _, err := st.EnsureCampaign(context.Background(), "promo"); err != nil {
		t.Fatal(err)
	}

	out, err := runStandaloneCmd(t, newDBCmd(a), "status")
	if err != nil {
		t.Fatalf("db status: %v", err)
	}
	for _, want := range []string{"schema version: 8", "journal mode:   WAL", "campaigns", "webhook_queue", "runs", "executions:"} {
		if !strings.Contains(out, want) {
			t.Errorf("db status output is missing %q:\n%s", want, out)
		}
	}
}

// `db check` runs SQLite's own check plus the schema coherence check, and exits
// non-zero only when something is actually wrong.
func TestDBCheckPassesOnAHealthyDatabase(t *testing.T) {
	a, _ := newReportTestApp(t)
	out, err := runStandaloneCmd(t, newDBCmd(a), "check")
	if err != nil {
		t.Fatalf("db check on a fresh database: %v\n%s", err, out)
	}
	if !strings.Contains(out, "quick_check: ok") || !strings.Contains(out, "missing columns: none") {
		t.Errorf("db check output = %q, want ok and no missing columns", out)
	}
}

// A backup must be written once and never overwrite: the second call has to
// fail, because a backup that silently replaces yesterday's copy is not one.
func TestDBBackupWritesOnceAndRefusesToOverwrite(t *testing.T) {
	a, st := newReportTestApp(t)
	if _, err := st.EnsureCampaign(context.Background(), "promo"); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "copia.db")

	out, err := runStandaloneCmd(t, newDBCmd(a), "backup", "--out", dest)
	if err != nil {
		t.Fatalf("db backup: %v\n%s", err, out)
	}
	if !strings.Contains(out, "backup written") {
		t.Errorf("db backup output = %q, want it to confirm the copy", out)
	}
	if info, err := os.Stat(dest); err != nil || info.Size() == 0 {
		t.Fatalf("backup file missing or empty: %v", err)
	}

	_, err = runStandaloneCmd(t, newDBCmd(a), "backup", "--out", dest)
	if err == nil {
		t.Fatal("db backup over an existing file succeeded")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("error = %q, want it to explain the refusal", err)
	}
	if _, err := runStandaloneCmd(t, newDBCmd(a), "backup"); err == nil {
		t.Error("db backup without --out succeeded")
	}
}

// A bare `db prune` must delete nothing: the bounds are opt-in and the write
// needs --yes, so a typo cannot empty the history.
func TestDBPruneNeedsABoundAndConfirmationBeforeDeleting(t *testing.T) {
	a, st := newReportTestApp(t)
	ctx := context.Background()
	camp, err := st.EnsureCampaign(ctx, "promo")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.InsertCallLog(ctx, store.CallLog{
		CampaignID: camp.ID, Phone: "600111222", Name: "Ana", Outcome: "BUSY",
		StartedAt:  time.Now().UTC().Add(-90 * 24 * time.Hour),
		FinishedAt: time.Now().UTC().Add(-90 * 24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := runStandaloneCmd(t, newDBCmd(a), "prune"); err == nil {
		t.Error("a bare db prune succeeded: it must demand an explicit bound")
	}

	// The preview announces the count and writes nothing.
	preview, err := runStandaloneCmd(t, newDBCmd(a), "prune", "--calls-before", "720h")
	if err != nil {
		t.Fatalf("db prune preview: %v", err)
	}
	if !strings.Contains(preview, "call_logs=1") || !strings.Contains(preview, "--yes") {
		t.Errorf("preview = %q, want the count and the --yes hint", preview)
	}
	if left, err := st.ListCallLogs(ctx, store.CallLogFilter{CampaignID: camp.ID}); err != nil || len(left) != 1 {
		t.Errorf("the preview deleted rows: %d left (err %v)", len(left), err)
	}

	// --dry-run also refuses to write, even with --yes.
	if _, err := runStandaloneCmd(t, newDBCmd(a), "prune", "--calls-before", "720h", "--yes", "--dry-run"); err != nil {
		t.Fatalf("db prune --dry-run --yes: %v", err)
	}
	if left, _ := st.ListCallLogs(ctx, store.CallLogFilter{CampaignID: camp.ID}); len(left) != 1 {
		t.Error("--dry-run deleted rows")
	}

	applied, err := runStandaloneCmd(t, newDBCmd(a), "prune", "--calls-before", "720h", "--yes")
	if err != nil {
		t.Fatalf("db prune --yes: %v", err)
	}
	if !strings.Contains(applied, "deleted: call_logs=1") {
		t.Errorf("applied prune = %q, want the deleted count", applied)
	}
	if left, _ := st.ListCallLogs(ctx, store.CallLogFilter{CampaignID: camp.ID}); len(left) != 0 {
		t.Errorf("call_logs left after --yes = %d, want 0", len(left))
	}
}

// The webhook purge exposes the store guard: PENDING is never deleted, and an
// explicit selection is required.
func TestDBPruneWebhooksRefusesPending(t *testing.T) {
	a, _ := newReportTestApp(t)
	_, err := runStandaloneCmd(t, newDBCmd(a), "prune", "--webhooks-before", "24h", "--yes")
	if err != nil {
		// Nothing queued is not an error: the command reports "nothing to prune".
		t.Logf("prune with an empty queue: %v", err)
	}
	if _, err := runStandaloneCmd(t, newDBCmd(a),
		"prune", "--webhooks-before", "24h", "--webhook-state", "PENDING", "--yes"); err == nil {
		t.Error("db prune accepted PENDING as a state to delete")
	}
}

// `db vacuum` reports the sizes around it and leaves the database usable.
func TestDBVacuumReportsSizesAndKeepsTheDatabaseUsable(t *testing.T) {
	a, st := newReportTestApp(t)
	if _, err := st.EnsureCampaign(context.Background(), "promo"); err != nil {
		t.Fatal(err)
	}
	out, err := runStandaloneCmd(t, newDBCmd(a), "vacuum")
	if err != nil {
		t.Fatalf("db vacuum: %v\n%s", err, out)
	}
	if !strings.Contains(out, "size before:") || !strings.Contains(out, "size after:") {
		t.Errorf("db vacuum output = %q, want the sizes around it", out)
	}
	if _, err := st.CampaignByName(context.Background(), "promo"); err != nil {
		t.Errorf("the database is unreadable after vacuum: %v", err)
	}
}
