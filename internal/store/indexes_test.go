package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Every index of the plan must exist on a database the current binary created:
// Open applies them at startup while the file is small, which is the case of
// every fresh database and of every test.
func TestOpenCreatesTheWholeIndexPlan(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	missing, err := st.MissingIndexes(ctx)
	if err != nil {
		t.Fatalf("MissingIndexes: %v", err)
	}
	if len(missing) != 0 {
		var names []string
		for _, spec := range missing {
			names = append(names, spec.Name)
		}
		t.Errorf("a freshly opened database is missing %d index(es): %s", len(missing), strings.Join(names, ", "))
	}

	have, err := st.existingIndexes(ctx)
	if err != nil {
		t.Fatalf("existingIndexes: %v", err)
	}
	for _, spec := range IndexPlan {
		if _, ok := have[spec.Name]; !ok {
			t.Errorf("index %s is not in sqlite_master after Open", spec.Name)
		}
	}
}

// Applying the plan twice is a no-op: the second call creates nothing, and a
// database that lost an index gets exactly that one back.
func TestApplyIndexesIsIdempotentAndRebuildsOnlyWhatIsMissing(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	// Nothing to do on a complete database.
	created, err := st.ApplyIndexes(ctx, nil)
	if err != nil {
		t.Fatalf("ApplyIndexes on a complete database: %v", err)
	}
	if len(created) != 0 {
		t.Errorf("ApplyIndexes created %d index(es) on a complete database, want 0", len(created))
	}

	// Drop one and the plan must report exactly that one as missing.
	const victim = "idx_call_logs_campaign_window"
	if _, err := st.DB().ExecContext(ctx, "DROP INDEX "+victim); err != nil {
		t.Fatalf("drop %s: %v", victim, err)
	}
	missing, err := st.MissingIndexes(ctx)
	if err != nil {
		t.Fatalf("MissingIndexes: %v", err)
	}
	if len(missing) != 1 || missing[0].Name != victim {
		t.Fatalf("missing after the drop = %+v, want just %s", missing, victim)
	}

	var reported []string
	created, err = st.ApplyIndexes(ctx, func(spec IndexSpec, _ time.Duration) {
		reported = append(reported, spec.Name)
	})
	if err != nil {
		t.Fatalf("ApplyIndexes: %v", err)
	}
	if len(created) != 1 || created[0].Name != victim {
		t.Fatalf("created = %+v, want just %s", created, victim)
	}
	if len(reported) != 1 || reported[0] != victim {
		t.Errorf("progress reported %v, want just %s", reported, victim)
	}
	if again, err := st.MissingIndexes(ctx); err != nil || len(again) != 0 {
		t.Errorf("a second check still reports %d missing (err %v)", len(again), err)
	}
}

// The DDL of an entry is derived from its key list, so the plan cannot carry a
// statement that disagrees with the columns it documents.
func TestIndexPlanDDLMatchesItsKeyList(t *testing.T) {
	for _, spec := range IndexPlan {
		ddl := spec.DDL()
		if !strings.HasPrefix(ddl, "CREATE INDEX IF NOT EXISTS "+spec.Name+" ON "+spec.Table+" (") {
			t.Errorf("DDL of %s = %q, want the idempotent form on its table", spec.Name, ddl)
		}
		for _, col := range spec.columns() {
			if !strings.Contains(ddl, col) {
				t.Errorf("DDL of %s = %q, does not mention its column %s", spec.Name, ddl, col)
			}
		}
	}
	// Two entries with the same name would make the second a silent no-op.
	seen := map[string]bool{}
	for _, spec := range IndexPlan {
		if seen[spec.Name] {
			t.Errorf("index %s appears twice in the plan", spec.Name)
		}
		seen[spec.Name] = true
	}
}

// The covering indexes the dashboards depend on must be in the plan: without
// them the aggregates of the Overview go back to a table lookup per row.
func TestIndexPlanCoversTheDashboardAggregates(t *testing.T) {
	want := map[string][]string{
		"idx_call_logs_campaign_window": {"campaign_id", "started_at", "outcome", "hangup_cause", "list_id"},
		"idx_call_logs_list_window":     {"list_id", "started_at", "outcome"},
	}
	for name, cols := range want {
		var found *IndexSpec
		for i := range IndexPlan {
			if IndexPlan[i].Name == name {
				found = &IndexPlan[i]
				break
			}
		}
		if found == nil {
			t.Errorf("the plan does not declare %s", name)
			continue
		}
		got := found.columns()
		if len(got) != len(cols) {
			t.Errorf("%s keys = %v, want %v", name, got, cols)
			continue
		}
		for i := range cols {
			if got[i] != cols[i] {
				t.Errorf("%s keys = %v, want %v", name, got, cols)
				break
			}
		}
	}
}

// Open builds a missing index by itself only while the table is small. The
// threshold is what keeps a big production file from taking the write lock on
// every startup: above it the plan is left to `goivr db update`, and db status
// says so.
func TestStartupSkipsIndexesOfBigTables(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	// Drop the covering index and make the table look bigger than the threshold
	// by giving it a high rowid: the check estimates the size from MAX(rowid)
	// precisely so it does not have to count the rows.
	const victim = "idx_call_logs_campaign_window"
	if _, err := st.DB().ExecContext(ctx, "DROP INDEX "+victim); err != nil {
		t.Fatalf("drop %s: %v", victim, err)
	}
	if _, err := st.DB().ExecContext(ctx,
		`INSERT INTO call_logs (id, campaign_id, outcome, started_at) VALUES (?, 1, 'BUSY', '2026-01-01T00:00:00Z')`,
		autoIndexMaxRows+10); err != nil {
		t.Fatalf("seed a high rowid: %v", err)
	}

	if err := st.applyIndexesAtStartup(ctx); err != nil {
		t.Fatalf("applyIndexesAtStartup: %v", err)
	}
	have, err := st.existingIndexes(ctx)
	if err != nil {
		t.Fatalf("existingIndexes: %v", err)
	}
	if _, ok := have[victim]; ok {
		t.Errorf("%s was rebuilt at startup on a table above the threshold", victim)
	}

	// The explicit command builds it regardless of the size.
	created, err := st.ApplyIndexes(ctx, nil)
	if err != nil {
		t.Fatalf("ApplyIndexes: %v", err)
	}
	if len(created) != 1 || created[0].Name != victim {
		t.Fatalf("explicit ApplyIndexes created %+v, want %s", created, victim)
	}
}

// A missing index has to be visible in the reports: that is what turns "the
// dashboard is slow after the upgrade" into "run db update".
func TestDBStatsAndCheckSchemaReportMissingIndexes(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	stats, err := st.DBStats(ctx, 15*time.Second, time.Now().UTC())
	if err != nil {
		t.Fatalf("DBStats: %v", err)
	}
	if len(stats.MissingIndexes) != 0 {
		t.Errorf("a complete database reports missing indexes %v", stats.MissingIndexes)
	}

	if _, err := st.DB().ExecContext(ctx, "DROP INDEX idx_call_logs_campaign_window"); err != nil {
		t.Fatalf("drop: %v", err)
	}
	stats, err = st.DBStats(ctx, 15*time.Second, time.Now().UTC())
	if err != nil {
		t.Fatalf("DBStats: %v", err)
	}
	if len(stats.MissingIndexes) != 1 || stats.MissingIndexes[0] != "idx_call_logs_campaign_window" {
		t.Errorf("missing indexes = %v, want the dropped one", stats.MissingIndexes)
	}
	report, err := st.CheckSchema(ctx)
	if err != nil {
		t.Fatalf("CheckSchema: %v", err)
	}
	if len(report.MissingIndexes) != 1 || report.MissingIndexes[0] != "idx_call_logs_campaign_window" {
		t.Errorf("CheckSchema missing indexes = %v, want the dropped one", report.MissingIndexes)
	}
}

// The estimate prints a size per missing index without building it, and an
// empty plan estimates nothing.
func TestEstimateMissingIndexBytesIsZeroWhenNothingIsMissing(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()

	est, err := st.EstimateMissingIndexBytes(ctx)
	if err != nil {
		t.Fatalf("EstimateMissingIndexBytes: %v", err)
	}
	if len(est) != 0 {
		t.Errorf("a complete database estimated %d index(es), want 0", len(est))
	}

	if _, err := st.DB().ExecContext(ctx, "DROP INDEX idx_call_logs_campaign_window"); err != nil {
		t.Fatalf("drop: %v", err)
	}
	est, err = st.EstimateMissingIndexBytes(ctx)
	if err != nil {
		t.Fatalf("EstimateMissingIndexBytes: %v", err)
	}
	if len(est) != 1 || est[0].Spec.Name != "idx_call_logs_campaign_window" {
		if len(est) != 1 {
			t.Fatalf("estimate = %+v, want the one missing index", est)
		}
	}
	if est[0].Bytes < 0 {
		t.Errorf("estimate = %d bytes, want a non-negative number", est[0].Bytes)
	}
}
