package schema

import (
	"context"
	"database/sql"
	"fmt"
)

// schemaConfirmedCurrent reports whether databaseName is positively confirmed to be
// at this binary's schema, i.e. whether the locked MigrateUp pass would do
// nothing. Adapted from upstream gastownhall/beads#6022.
//
// Without it every writable open ran the whole no-op probe (about 20 round
// trips) inside the database-scoped GET_LOCK, so all clients of one server
// queued behind each other. Measured on the HQ database (ga-l23lwma): lock
// held in 80% of samples, median 5 clients waiting, no migration running.
//
// It issues no writes and fails closed: an error, an unreadable state or
// anything short of "current" returns false and the caller runs the locked
// pass. The predicates are the ones MigrateUp evaluates itself.
//
// True is not enough to proceed on its own. The cursors reach latest before a
// migration pass ends (backfills, re-keys and the schema commit still follow),
// so the caller must also see the migration lock free after this returns.
func schemaConfirmedCurrent(ctx context.Context, db DBConn, databaseName string) (bool, error) {
	// The reads below are unqualified, so the session must be on the target
	// database. Callers that select it only under the lock (uow) decline here.
	var current sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&current); err != nil {
		return false, fmt.Errorf("reading current database: %w", err)
	}
	if databaseName == "" || !current.Valid || current.String != databaseName {
		return false, nil
	}

	needed, err := migrationWorkNeeded(ctx, db)
	if err != nil {
		return false, fmt.Errorf("checking schema migration work: %w", err)
	}
	if needed {
		return false, nil
	}

	return doltIgnoreSeeded(ctx, db)
}

// migrationLockFree reports whether nobody holds the migration lock, without
// queueing for it. A NULL answer is "unknown", not "free", and so is an error:
// the caller then waits for the lock itself.
func migrationLockFree(ctx context.Context, db DBConn, lockName string) bool {
	var free sql.NullInt64
	err := db.QueryRowContext(ctx, "SELECT IS_FREE_LOCK(?)", lockName).Scan(&free)
	return err == nil && free.Valid && free.Int64 == 1
}

// doltIgnoreSeeded is the read-only counterpart of seedDoltIgnorePatterns: it
// reports whether every pattern the seed would assert already has a row. Only
// presence counts; a row with ignored=false is an operator override the seed
// leaves untouched too.
//
// Call it only after migrationWorkNeeded reported false: that proves the main
// cursor is at latest, which is past every version gate.
func doltIgnoreSeeded(ctx context.Context, db DBConn) (bool, error) {
	rows, err := db.QueryContext(ctx, "SELECT pattern FROM dolt_ignore")
	if err != nil {
		return false, fmt.Errorf("reading dolt_ignore: %w", err)
	}
	defer func() { _ = rows.Close() }()

	present := make(map[string]struct{})
	for rows.Next() {
		var pattern string
		if err := rows.Scan(&pattern); err != nil {
			return false, fmt.Errorf("reading dolt_ignore: %w", err)
		}
		present[pattern] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("reading dolt_ignore: %w", err)
	}

	for _, pattern := range doltIgnorePatterns {
		if _, ok := present[pattern]; !ok {
			return false, nil
		}
	}
	for _, gated := range versionGatedDoltIgnorePatterns {
		if _, ok := present[gated.pattern]; !ok {
			return false, nil
		}
	}
	return true, nil
}
