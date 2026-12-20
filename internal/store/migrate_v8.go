package store

import (
	"context"
	"fmt"
)

// v8 adds the auto-reset policy columns to `campaigns` (auto_reset and
// auto_reset_limit) and the auto_resets counter to `runs`, which records how
// many recycle passes one execution performed. Like v7 it is purely additive:
// no table is rebuilt and no row is rewritten.
//
// The defaults reproduce the requested behaviour, not the pre-v8 one: a
// campaign created before this step comes out with auto_reset = 1 and no limit
// (auto_reset_limit = 0), so it recycles its ACTIVE lists once the queue is
// exhausted instead of exiting the run.
//
// The step is idempotent: it probes PRAGMA table_info and only issues the
// ALTERs for the columns that are actually missing, which is what lets it
// finish a half-applied upgrade and stay a no-op on a freshly created database.
type v8Column struct {
	table string
	name  string
	ddl   string
}

// v8Columns are the columns schemaVersion 8 adds. Keep them in sync with the
// DDL in schema.sql.
var v8Columns = []v8Column{
	{"campaigns", "auto_reset", "INTEGER NOT NULL DEFAULT 1"},
	{"campaigns", "auto_reset_limit", "INTEGER NOT NULL DEFAULT 0"},
	{"runs", "auto_resets", "INTEGER NOT NULL DEFAULT 0"},
}

// migrateAutoReset runs the v8 step.
func (s *Store) migrateAutoReset(ctx context.Context) error {
	missing, err := s.v8MissingColumns(ctx)
	if err != nil {
		return err
	}
	for _, col := range missing {
		stmt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", col.table, col.name, col.ddl)
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("store: v8: add %s.%s: %w", col.table, col.name, err)
		}
	}
	return nil
}

// v8MissingColumns reports which of the v8 columns the file still lacks.
func (s *Store) v8MissingColumns(ctx context.Context) ([]v8Column, error) {
	have := make(map[string]map[string]bool, 2)
	var missing []v8Column
	for _, col := range v8Columns {
		cols, ok := have[col.table]
		if !ok {
			existing, err := tableColumns(ctx, s.db, col.table)
			if err != nil {
				return nil, fmt.Errorf("store: v8: inspect %s: %w", col.table, err)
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
