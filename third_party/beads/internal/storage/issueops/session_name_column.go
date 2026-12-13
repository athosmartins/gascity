package issueops

import (
	"context"

	"github.com/steveyegge/beads/internal/storage/sqlbuild"
	"github.com/steveyegge/beads/internal/types"
)

// withSessionNameColumn returns tables with SessionNameColumn set when — and
// only when — the filter looks up the session_name metadata key AND the
// database in tx has the indexed column on tables.Main (ga-lb4cccm).
//
// The lookup is decided per call, never cached: SHOW COLUMNS costs ~2 ms
// (INFORMATION_SCHEMA ~45 ms, measured on Dolt 2.3.1), it only runs for
// session_name lookups that would otherwise scan every row for seconds, and a
// cache would have to be invalidated by the very ops DDL that adds or drops the
// column. The probe runs in the same transaction as the search, so both see the
// same schema.
func withSessionNameColumn(ctx context.Context, tx DBTX, filter types.IssueFilter, tables FilterTables) FilterTables {
	if _, ok := filter.MetadataFields[sqlbuild.SessionNameMetadataKey]; !ok {
		return tables
	}
	tables.SessionNameColumn = sessionNameColumnPresent(ctx, tx, tables.Main)
	return tables
}

// sessionNameColumnPresent reports whether table has the gc_session_name column.
//
// vazio → no such column, false (JSON lookup, same rows, just slow);
// falhou/ilegível → any error (SHOW COLUMNS unsupported on the backend, table
// missing, connection trouble) is also false: "could not tell" must land in
// the inert state, because the JSON lookup is always correct and a column
// predicate against a column that is not there is a hard SQL error.
func sessionNameColumnPresent(ctx context.Context, tx DBTX, table string) bool {
	if table != "issues" && table != "wisps" {
		return false
	}
	//nolint:gosec // G202: table is checked against the two literals above
	rows, err := tx.QueryContext(ctx, "SHOW COLUMNS FROM `"+table+"` LIKE '"+sqlbuild.SessionNameColumnName+"'")
	if err != nil {
		return false
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		return false
	}
	return rows.Err() == nil
}
