package issueops

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/steveyegge/beads/internal/types"
)

// TestSearchIssueIDsInTx_SessionNameUsesIndexedColumn reproduces ga-lb4cccm.
//
// A session_name metadata lookup used to compile to
//
//	JSON_UNQUOTE(JSON_EXTRACT(metadata, '$."session_name"')) = ?
//
// alone, which Dolt can only answer by reading every row of issues (62k rows,
// ~8 s) and of wisps (~2 s). When the database carries the generated, indexed
// column gc_session_name (ops DDL, see docs/pending-engine-window/
// ga-lb4cccm-*.README.md) the lookup has to put `gc_session_name = ?` in the
// WHERE so the planner picks IndexedTableAccess. The original JSON predicate
// stays next to it: the column is VARCHAR(255) (values are truncated), so the
// JSON predicate keeps the match exact.
func TestSearchIssueIDsInTx_SessionNameUsesIndexedColumn(t *testing.T) {
	t.Parallel()

	_, mock, tx := beginMockTx(t)
	const name = "wa-worker-adhoc-000042"

	// The search asks the database whether the column exists before using it.
	mock.ExpectQuery("SHOW COLUMNS FROM `issues` LIKE 'gc_session_name'").
		WillReturnRows(sqlmock.NewRows([]string{"Field", "Type", "Null", "Key", "Default", "Extra"}).
			AddRow("gc_session_name", "varchar(255)", "YES", "MUL", nil, ""))
	// Then the lookup goes through the column AND keeps the exact JSON match.
	mock.ExpectQuery(`(?s)SELECT\s+(?:issues\.)?id\s+FROM\s+issues.*gc_session_name\s*=\s*\?.*JSON_UNQUOTE\(JSON_EXTRACT\(metadata,\s*\?\)\)\s*=\s*\?`).
		WithArgs(name, `$."session_name"`, name).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("ga-42"))

	got, err := SearchIssueIDsInTx(context.Background(), tx, "", types.IssueFilter{
		MetadataFields: map[string]string{"session_name": name},
		SkipWisps:      true,
	})
	if err != nil {
		t.Fatalf("SearchIssueIDsInTx: %v", err)
	}
	if len(got) != 1 || got[0] != "ga-42" {
		t.Fatalf("ids = %v, want [ga-42]", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("session_name lookup did not go through the indexed column: %v", err)
	}
}
