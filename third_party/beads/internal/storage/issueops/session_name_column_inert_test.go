package issueops

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/steveyegge/beads/internal/types"
)

// The column is optional ops DDL (ga-lb4cccm). Every way of not knowing about
// it must fall back to the plain JSON lookup, which returns the same rows.
func TestSearchIssueIDsInTx_SessionNameFallsBackToJSONLookup(t *testing.T) {
	t.Parallel()

	const name = "wa-worker-adhoc-000042"
	const probe = "SHOW COLUMNS FROM `issues` LIKE 'gc_session_name'"
	// Only the JSON predicate: the search SQL must not mention the column.
	const jsonOnly = `^SELECT issues\.id FROM issues WHERE JSON_UNQUOTE\(JSON_EXTRACT\(metadata, \?\)\) = \? ORDER BY`

	cases := []struct {
		name  string
		setup func(m sqlmock.Sqlmock)
	}{
		{"column absent", func(m sqlmock.Sqlmock) {
			m.ExpectQuery(probe).WillReturnRows(sqlmock.NewRows([]string{"Field", "Type", "Null", "Key", "Default", "Extra"}))
		}},
		{"probe fails", func(m sqlmock.Sqlmock) {
			m.ExpectQuery(probe).WillReturnError(errors.New("unsupported"))
		}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, mock, tx := beginMockTx(t)
			tc.setup(mock)
			mock.ExpectQuery(jsonOnly).
				WithArgs(`$."session_name"`, name).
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
				t.Fatalf("unmet expectations: %v", err)
			}
		})
	}
}

// Lookups that do not involve session_name must not pay for the schema probe:
// an unexpected SHOW COLUMNS would fail the mock.
func TestSearchIssueIDsInTx_OtherMetadataKeysSkipTheSchemaProbe(t *testing.T) {
	t.Parallel()

	_, mock, tx := beginMockTx(t)
	mock.ExpectQuery(`^SELECT issues\.id FROM issues WHERE JSON_UNQUOTE\(JSON_EXTRACT\(metadata, \?\)\) = \? ORDER BY`).
		WithArgs(`$."gc.routed_to"`, "gastown.dog").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("ga-1"))

	if _, err := SearchIssueIDsInTx(context.Background(), tx, "", types.IssueFilter{
		MetadataFields: map[string]string{"gc.routed_to": "gastown.dog"},
		SkipWisps:      true,
	}); err != nil {
		t.Fatalf("SearchIssueIDsInTx: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func TestSessionNameColumnPresent_OnlyIssuesAndWisps(t *testing.T) {
	t.Parallel()
	_, _, tx := beginMockTx(t)
	// No expectation registered: a table outside the two literals must not even
	// reach the database.
	if sessionNameColumnPresent(context.Background(), tx, "issues; DROP TABLE x") {
		t.Fatal("unexpected table name must be inert")
	}
}
