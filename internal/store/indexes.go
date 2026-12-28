package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"time"
)

// This file is the single source of truth for every index goivr needs. The DDL
// used to live in schema.sql and was applied by migrate, which meant a new
// release could not add an index to an existing file without editing the schema
// twice (schema.sql and the deferred block of migrate). Now the list is here,
// `migrate` and `goivr db update` apply the same plan, and `db status`/`db check`
// report what is missing.
//
// Building an index on a table with hundreds of thousands of rows takes seconds
// and holds a write lock for the whole time, so it cannot be done silently at
// every startup. Open() therefore only builds the missing indexes of tables that
// are still small (autoIndexMaxRows); anything bigger is left to the explicit
// `goivr db update`, which is the command an operator runs once per upgrade.

// IndexSpec is one index of the plan: its name, the table it belongs to, the
// key expressions in order and the DDL that creates it.
type IndexSpec struct {
	Name string
	// Table is the table the index is built on, used for ANALYZE and for the
	// row-count check that decides whether Open may build it.
	Table string
	// Key lists the indexed expressions in order, exactly as they appear in the
	// DDL. Most are plain column names; "started_at DESC" is a plain column with
	// an ordering suffix, which the size estimator strips.
	Key []string
}

// DDL renders the statement that creates the index. IF NOT EXISTS makes it
// idempotent: applying the plan twice is a no-op.
func (i IndexSpec) DDL() string {
	return fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s (%s)",
		i.Name, i.Table, strings.Join(i.Key, ", "))
}

// columns returns the plain column names of the index, without the ordering
// suffixes, which is what the size estimator measures.
func (i IndexSpec) columns() []string {
	out := make([]string, 0, len(i.Key))
	for _, k := range i.Key {
		fields := strings.Fields(k)
		if len(fields) == 0 {
			continue
		}
		out = append(out, fields[0])
	}
	return out
}

// autoIndexMaxRows is the row-count ceiling under which Open() builds a missing
// index by itself. Above it the plan is only applied by `goivr db update`: the
// CREATE INDEX takes the write lock of the file for as long as it runs, and a
// startup must not do that behind the operator's back.
const autoIndexMaxRows = 200000

// IndexPlan is every index the current binary expects, in creation order.
//
// The two window indexes are the covering ones that make the dashboards cheap.
// The Overview and the campaigns screen aggregate call_logs by outcome, by
// hangup cause and by list inside a time window; with only the narrow indexes
// below, SQLite resolved the range on the index and then fetched every row of
// the range from the table, which is where the seconds went. With the payload
// columns inside the index the same aggregate becomes an index-only scan.
var IndexPlan = []IndexSpec{
	{Name: "idx_leads_campaign_state", Table: "leads", Key: []string{"campaign_id", "state"}},
	{Name: "idx_leads_list_state", Table: "leads", Key: []string{"list_id", "state"}},
	{Name: "idx_lists_campaign_status", Table: "lists", Key: []string{"campaign_id", "status"}},
	{Name: "idx_call_logs_lead", Table: "call_logs", Key: []string{"lead_id"}},
	{Name: "idx_call_logs_uniqueid", Table: "call_logs", Key: []string{"uniqueid"}},
	{Name: "idx_call_logs_campaign_started", Table: "call_logs", Key: []string{"campaign_id", "started_at"}},
	{Name: "idx_call_logs_campaign_phone", Table: "call_logs", Key: []string{"campaign_id", "phone"}},
	{Name: "idx_call_logs_list", Table: "call_logs", Key: []string{"list_id"}},
	{Name: "idx_call_logs_campaign_cause", Table: "call_logs", Key: []string{"campaign_id", "hangup_cause"}},
	// Covers in one index the three windowed aggregates the dashboards issue:
	// the outcome breakdown of a campaign (OutcomeTotalsByCampaign), its
	// hangup-cause ranking (TopHangupCausesWindow) and the per-list call counter
	// (ListRowsWindow), because outcome, hangup_cause and list_id all travel
	// inside the index entry.
	{Name: "idx_call_logs_campaign_window", Table: "call_logs",
		Key: []string{"campaign_id", "started_at", "outcome", "hangup_cause", "list_id"}},
	// Same idea for the per-list breakdown (OutcomeTotalsByList) and for the
	// per-list call counter of Store.ListRows.
	{Name: "idx_call_logs_list_window", Table: "call_logs",
		Key: []string{"list_id", "started_at", "outcome"}},
	{Name: "idx_webhook_queue_due", Table: "webhook_queue", Key: []string{"state", "next_attempt_at"}},
	{Name: "idx_webhook_queue_campaign_state", Table: "webhook_queue", Key: []string{"campaign_id", "state"}},
	{Name: "idx_webhook_queue_lead", Table: "webhook_queue", Key: []string{"lead_id"}},
	{Name: "idx_run_state_heartbeat", Table: "run_state", Key: []string{"heartbeat_at"}},
	{Name: "idx_runs_campaign_started", Table: "runs", Key: []string{"campaign_id", "started_at DESC"}},
	{Name: "idx_stop_request_at", Table: "stop_request", Key: []string{"requested_at"}},
}

// existingIndexes returns the set of index names the file already carries. It
// reads sqlite_master instead of PRAGMA index_list so one query answers for
// every table at once; the autoindexes SQLite creates for UNIQUE constraints
// have a NULL sql, which is filtered out because the plan never expects them.
func (s *Store) existingIndexes(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'index' AND sql IS NOT NULL`)
	if err != nil {
		return nil, fmt.Errorf("store: list indexes: %w", err)
	}
	defer rows.Close()
	out := make(map[string]bool, len(IndexPlan))
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = false
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// MissingIndexes returns the entries of the plan the database does not have
// yet, in plan order. An empty result means the file is up to date and
// `goivr db update` has nothing to do.
func (s *Store) MissingIndexes(ctx context.Context) ([]IndexSpec, error) {
	have, err := s.existingIndexes(ctx)
	if err != nil {
		return nil, err
	}
	var missing []IndexSpec
	for _, spec := range IndexPlan {
		if _, ok := have[spec.Name]; !ok {
			missing = append(missing, spec)
		}
	}
	return missing, nil
}

// MissingIndexNames is MissingIndexes reduced to the names, which is what the
// `db status` and `db check` reports print.
func (s *Store) MissingIndexNames(ctx context.Context) ([]string, error) {
	missing, err := s.MissingIndexes(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(missing))
	for _, spec := range missing {
		out = append(out, spec.Name)
	}
	return out, nil
}

// rowUpperBound is a cheap upper bound of the number of rows in a table.
// COUNT(*) walks the whole table, and the very thing this check protects
// against is a huge table, so the size is estimated from the highest rowid
// instead. It only has to answer "small enough to build an index at startup or
// not", so an overestimate on a table with deleted rows is fine.
func (s *Store) rowUpperBound(ctx context.Context, table string) (int64, error) {
	var n sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		fmt.Sprintf("SELECT MAX(rowid) FROM %s", quoteIdent(table))).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: row bound of %s: %w", table, err)
	}
	return n.Int64, nil
}

// quoteIdent quotes an identifier for interpolation. The names come from
// IndexPlan, never from user input, but the plan is data and a table name that
// is a reserved word would otherwise break the statement.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// ApplyIndexes builds every missing index of the plan and refreshes the
// statistics of the tables it touched with ANALYZE, so the planner actually
// picks the new indexes. report, when not nil, is called as each index finishes
// so a long build can be shown while it runs; it receives the elapsed time of
// that one index.
//
// It returns the indexes it created, in plan order. Applying the plan twice
// returns nothing the second time.
func (s *Store) ApplyIndexes(ctx context.Context, report func(spec IndexSpec, took time.Duration)) ([]IndexSpec, error) {
	missing, err := s.MissingIndexes(ctx)
	if err != nil {
		return nil, err
	}
	if len(missing) == 0 {
		return nil, nil
	}
	touched := make([]string, 0, len(missing))
	seenTable := make(map[string]bool, len(missing))
	for _, spec := range missing {
		start := time.Now()
		if _, err := s.db.ExecContext(ctx, spec.DDL()); err != nil {
			return nil, fmt.Errorf("store: create index %s: %w", spec.Name, err)
		}
		if report != nil {
			report(spec, time.Since(start))
		}
		if !seenTable[spec.Table] {
			seenTable[spec.Table] = true
			touched = append(touched, spec.Table)
		}
	}
	// ANALYZE without a table would walk the whole database; limiting it to the
	// tables that just gained an index keeps the cost proportional to what
	// changed.
	for _, table := range touched {
		if _, err := s.db.ExecContext(ctx, "ANALYZE "+quoteIdent(table)); err != nil {
			return nil, fmt.Errorf("store: analyze %s: %w", table, err)
		}
	}
	return missing, nil
}

// applyIndexesAtStartup is the step migrate runs on every open: it builds only
// the missing indexes whose table is still small enough to afford it, and
// silently leaves the rest to `goivr db update`. Skipping is not an error: the
// queries stay correct, they only keep doing the table lookups the index would
// have avoided, and `db status` says which ones are missing.
func (s *Store) applyIndexesAtStartup(ctx context.Context) error {
	missing, err := s.MissingIndexes(ctx)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}
	bounds := make(map[string]int64, 4)
	touched := make([]string, 0, len(missing))
	for _, spec := range missing {
		rows, ok := bounds[spec.Table]
		if !ok {
			n, err := s.rowUpperBound(ctx, spec.Table)
			if err != nil {
				return err
			}
			bounds[spec.Table] = n
			rows = n
		}
		if rows > autoIndexMaxRows {
			continue
		}
		if _, err := s.db.ExecContext(ctx, spec.DDL()); err != nil {
			return fmt.Errorf("store: create index %s: %w", spec.Name, err)
		}
		touched = append(touched, spec.Table)
	}
	seen := map[string]bool{}
	for _, table := range touched {
		if seen[table] {
			continue
		}
		seen[table] = true
		if _, err := s.db.ExecContext(ctx, "ANALYZE "+quoteIdent(table)); err != nil {
			return fmt.Errorf("store: analyze %s: %w", table, err)
		}
	}
	return nil
}

// IndexEstimate is what `db update --dry-run` prints per missing index: how
// much space it is expected to take and how long the build should last, both
// derived from the current size of the table.
type IndexEstimate struct {
	Spec  IndexSpec
	Bytes int64
}

// EstimateMissingIndexBytes estimates the size of each missing index without
// building it. A SQLite index entry is the rowid plus the indexed columns, and
// the average width of those columns is one aggregate over the table, so the
// estimate costs a single scan of the table per plan entry instead of a build.
//
// The estimate is deliberately rough and is printed as such: it is there to
// decide whether there is disk to spare, not to predict the byte.
func (s *Store) EstimateMissingIndexBytes(ctx context.Context) ([]IndexEstimate, error) {
	missing, err := s.MissingIndexes(ctx)
	if err != nil {
		return nil, err
	}
	if len(missing) == 0 {
		return nil, nil
	}
	widths := make(map[string]map[string]float64, 4)
	for _, spec := range missing {
		cols := widths[spec.Table]
		if cols == nil {
			cols = make(map[string]float64, len(spec.Key))
			widths[spec.Table] = cols
		}
		for _, col := range spec.columns() {
			if _, ok := cols[col]; !ok {
				cols[col] = -1
			}
		}
	}
	for table, cols := range widths {
		if err := s.measureColumnWidths(ctx, table, cols); err != nil {
			return nil, err
		}
	}

	rowsCache := make(map[string]int64, 4)
	out := make([]IndexEstimate, 0, len(missing))
	for _, spec := range missing {
		rows, ok := rowsCache[spec.Table]
		if !ok {
			n, err := s.rowUpperBound(ctx, spec.Table)
			if err != nil {
				return nil, err
			}
			rowsCache[spec.Table] = n
			rows = n
		}
		// 4 bytes for the rowid, 8 for the record header, and a 1.15 factor for
		// the b-tree pages that are never completely full.
		per := 12.0
		for _, col := range spec.columns() {
			if w := widths[spec.Table][col]; w > 0 {
				per += w
			}
		}
		out = append(out, IndexEstimate{Spec: spec, Bytes: int64(float64(rows) * per * 1.15)})
	}
	return out, nil
}

// measureColumnWidths fills cols with the average stored width of each column in
// table, measured in bytes with LENGTH over a CAST to BLOB so a TEXT value
// counts the bytes it occupies and not the characters it prints.
func (s *Store) measureColumnWidths(ctx context.Context, table string, cols map[string]float64) error {
	if len(cols) == 0 {
		return nil
	}
	names := make([]string, 0, len(cols))
	exprs := make([]string, 0, len(cols))
	for col := range cols {
		names = append(names, col)
		exprs = append(exprs, fmt.Sprintf("COALESCE(AVG(LENGTH(CAST(%s AS BLOB))), 0)", quoteIdent(col)))
	}
	q := fmt.Sprintf("SELECT %s FROM %s", strings.Join(exprs, ", "), quoteIdent(table))
	dest := make([]float64, len(names))
	ptrs := make([]any, len(names))
	for i := range dest {
		ptrs[i] = &dest[i]
	}
	if err := s.db.QueryRowContext(ctx, q).Scan(ptrs...); err != nil {
		return fmt.Errorf("store: measure widths of %s: %w", table, err)
	}
	for i, name := range names {
		cols[name] = dest[i]
	}
	return nil
}

// FileBytes returns the size of the database file and of its WAL sidecar. It is
// the cheap alternative to DBStats when a command only needs to print "size
// before / size after": DBStats also counts the rows of every table, which is a
// full scan of a database the operator is about to make bigger.
func (s *Store) FileBytes() (mainBytes, walBytes int64) {
	if info, err := os.Stat(s.path); err == nil {
		mainBytes = info.Size()
	}
	if info, err := os.Stat(s.path + "-wal"); err == nil {
		walBytes = info.Size()
	}
	return mainBytes, walBytes
}
