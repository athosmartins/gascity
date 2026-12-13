package sqlbuild

import (
	"reflect"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

func TestAppendMetadataClausesFor_SessionNameColumn(t *testing.T) {
	t.Parallel()

	const json = "JSON_UNQUOTE(JSON_EXTRACT(metadata, ?)) = ?"
	long := strings.Repeat("é", 300) // 600 bytes, 300 characters
	cases := []struct {
		name     string
		hasKey   string
		fields   map[string]string
		column   bool
		wantSQL  []string
		wantArgs []any
	}{
		{
			name:     "column absent keeps the JSON lookup only",
			fields:   map[string]string{"session_name": "s1"},
			wantSQL:  []string{json},
			wantArgs: []any{`$."session_name"`, "s1"},
		},
		{
			name:     "column present narrows with the column and keeps the JSON predicate",
			fields:   map[string]string{"session_name": "s1"},
			column:   true,
			wantSQL:  []string{"gc_session_name = ?", json},
			wantArgs: []any{"s1", `$."session_name"`, "s1"},
		},
		{
			name:     "other keys never use the column",
			fields:   map[string]string{"gc.routed_to": "gastown.dog"},
			column:   true,
			wantSQL:  []string{json},
			wantArgs: []any{`$."gc.routed_to"`, "gastown.dog"},
		},
		{
			name:     "keys are sorted and only session_name gets the column",
			fields:   map[string]string{"session_name": "s1", "gc.routed_to": "x"},
			column:   true,
			wantSQL:  []string{json, "gc_session_name = ?", json},
			wantArgs: []any{`$."gc.routed_to"`, "x", "s1", `$."session_name"`, "s1"},
		},
		{
			name:     "the column bound is cut to 255 characters, the JSON bound is not",
			fields:   map[string]string{"session_name": long},
			column:   true,
			wantSQL:  []string{"gc_session_name = ?", json},
			wantArgs: []any{strings.Repeat("é", 255), `$."session_name"`, long},
		},
		{
			name:     "has-key predicate is untouched",
			hasKey:   "session_name",
			column:   true,
			wantSQL:  []string{"JSON_EXTRACT(metadata, ?) IS NOT NULL"},
			wantArgs: []any{`$."session_name"`},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotSQL, gotArgs, err := AppendMetadataClausesFor(nil, nil, tc.hasKey, tc.fields, tc.column)
			if err != nil {
				t.Fatalf("AppendMetadataClausesFor: %v", err)
			}
			if !reflect.DeepEqual(gotSQL, tc.wantSQL) {
				t.Errorf("clauses = %q, want %q", gotSQL, tc.wantSQL)
			}
			if !reflect.DeepEqual(gotArgs, tc.wantArgs) {
				t.Errorf("args = %q, want %q", gotArgs, tc.wantArgs)
			}
		})
	}
}

// The original entry point must keep producing exactly the pre-ga-lb4cccm SQL.
func TestAppendMetadataClauses_NeverUsesTheColumn(t *testing.T) {
	t.Parallel()
	gotSQL, _, err := AppendMetadataClauses(nil, nil, "", map[string]string{"session_name": "s1"})
	if err != nil {
		t.Fatalf("AppendMetadataClauses: %v", err)
	}
	if len(gotSQL) != 1 || strings.Contains(gotSQL[0], SessionNameColumnName) {
		t.Fatalf("clauses = %q, want the single JSON predicate", gotSQL)
	}
}

// BuildIssueFilterClauses only uses the column when the executor said it exists.
func TestBuildIssueFilterClauses_SessionNameColumnFollowsTables(t *testing.T) {
	t.Parallel()
	filter := types.IssueFilter{MetadataFields: map[string]string{"session_name": "s1"}}

	off, _, err := BuildIssueFilterClauses("", filter, IssuesFilterTables)
	if err != nil {
		t.Fatalf("off: %v", err)
	}
	if strings.Contains(strings.Join(off, " "), SessionNameColumnName) {
		t.Fatalf("package-level tables must stay inert, got %q", off)
	}

	tables := IssuesFilterTables
	tables.SessionNameColumn = true
	on, _, err := BuildIssueFilterClauses("", filter, tables)
	if err != nil {
		t.Fatalf("on: %v", err)
	}
	if !strings.Contains(strings.Join(on, " "), SessionNameColumnName+" = ?") {
		t.Fatalf("tables.SessionNameColumn=true must use the column, got %q", on)
	}
}
