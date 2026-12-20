package store

import (
	"context"
	"fmt"
)

// v7 is the only purely additive step so far: it adds the campaign lifecycle
// columns (status, max_attempts, retry_outcomes) and the run_id that links the
// run_state heartbeat to its durable row in `runs`. The `runs` table itself is
// created by the CREATE TABLE IF NOT EXISTS in schema.sql, which runs before
// this step on every Open, so no table is rebuilt and no row is rewritten.
//
// The step is idempotent: it probes PRAGMA table_info and only issues the
// ALTERs for the columns that are actually missing, which is what lets it
// finish a half-applied upgrade and stay a no-op on a freshly created database.
type v7Column struct {
	table string
	name  string
	ddl   string
}

// v7Columns are the columns schemaVersion 7 adds. Keep them in sync with the
// DDL in schema.sql.
var v7Columns = []v7Column{
	{"campaigns", "status", "TEXT NOT NULL DEFAULT 'ACTIVE'"},
	{"campaigns", "max_attempts", "INTEGER NOT NULL DEFAULT 0"},
	{"campaigns", "retry_outcomes", "TEXT NOT NULL DEFAULT 'BUSY,NO_ANSWER'"},
	{"run_state", "run_id", "INTEGER NOT NULL DEFAULT 0"},
}

// migrateRunHistory runs the v7 step. It is additive by construction: every
// column it adds has a DEFAULT that reproduces the current behaviour (a campaign
// is ACTIVE and does not retry), so an upgraded database behaves exactly like a
// freshly created one before the operator writes anything.
func (s *Store) migrateRunHistory(ctx context.Context) error {
	missing, err := s.v7MissingColumns(ctx)
	if err != nil {
		return err
	}
	for _, col := range missing {
		stmt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", col.table, col.name, col.ddl)
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: v7: add %s.%s: %w", col.table, col.name, err)
		}
	}
	return nil
}

// v7MissingColumns reports which of the v7 columns the file still lacks.
func (s *Store) v7MissingColumns(ctx context.Context) ([]v7Column, error) {
	have := make(map[string]map[string]bool, 2)
	var missing []v7Column
	for _, col := range v7Columns {
		cols, ok := have[col.table]
		if !ok {
			existing, err := tableColumns(ctx, s.db, col.table)
			if err != nil {
				return nil, fmt.Errorf("store: v7: inspect %s: %w", col.table, err)
			}
			have[col.table] = existing
			cols = existing
		}
		if !cols[col.name] {
			missing = append(missing, col)
		}
	}
	return missing, nil
}
