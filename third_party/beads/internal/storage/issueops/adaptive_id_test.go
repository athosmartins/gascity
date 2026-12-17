package issueops

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/steveyegge/beads/internal/types"
)

// mintWithMock mints one hash id against a mocked table and returns it with
// every statement issued. rows is what the bounded read finds within its LIMIT
// and topLevel how many of those are not child ids.
func mintWithMock(t *testing.T, table string, rows, topLevel int, config map[string]string) (string, []string) {
	t.Helper()
	var issued []string
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(
		func(expected, actual string) error {
			if !strings.Contains(actual, expected) {
				return fmt.Errorf("%q does not contain %q", actual, expected)
			}
			return nil
		})))
	if err != nil {
		t.Fatalf("sqlmock.New() error = %v", err)
	}
	defer db.Close()
	mock.MatchExpectationsInOrder(false)

	configRow := func(key string) {
		r := sqlmock.NewRows([]string{"value"})
		if v, ok := config[key]; ok {
			r.AddRow(v)
		}
		mock.ExpectQuery("FROM config").WithArgs(key).WillReturnRows(r)
	}
	for _, key := range []string{"issue_id_mode", "max_collision_prob", "min_hash_length", "max_hash_length"} {
		configRow(key)
	}
	mock.ExpectQuery(") AS bounded").
		WillReturnRows(sqlmock.NewRows([]string{"n", "top"}).AddRow(rows, topLevel))
	mock.ExpectQuery("WHERE id = ?").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(0))

	rec := &recordingTx{DBTX: db, issued: &issued}
	id, err := GenerateIssueIDInTable(context.Background(), rec, table, "ga",
		&types.Issue{Title: "t", CreatedAt: time.Unix(1, 0)}, "tester")
	if err != nil {
		t.Fatalf("GenerateIssueIDInTable() error = %v\nissued: %q", err, issued)
	}
	return id, issued
}

// Creating an issue must never count a whole table: on a 66k-row database that
// scan outlived the read timeout and failed the create (ga-l23lwma).
func TestGenerateIssueIDIssuesNoUnboundedCount(t *testing.T) {
	for _, table := range []string{"issues", "wisps"} {
		t.Run(table, func(t *testing.T) {
			_, issued := mintWithMock(t, table, adaptiveCountLimit, adaptiveCountLimit, nil)
			counts := 0
			for _, q := range issued {
				if !strings.Contains(strings.ToUpper(q), "COUNT(") {
					continue
				}
				counts++
				byKey := strings.Contains(q, "WHERE id = ?")
				bounded := strings.Contains(q, fmt.Sprintf("WHERE id >= ? AND id < ? LIMIT %d) AS bounded", adaptiveCountLimit))
				if !byKey && !bounded {
					t.Errorf("unbounded count issued: %s", q)
				}
			}
			if counts == 0 {
				t.Fatal("no count seen: the check above proved nothing")
			}
		})
	}
}

func TestGenerateIssueIDLength(t *testing.T) {
	for _, tt := range []struct {
		name           string
		rows, topLevel int
		config         map[string]string
		want           int
		wantNoCount    bool
	}{
		{name: "empty", want: 3},
		{name: "small keeps short ids", rows: 160, topLevel: 160, want: 3},
		{name: "children are not counted", rows: 900, topLevel: 100, want: 3},
		{name: "just under the limit is exact", rows: adaptiveCountLimit - 1, topLevel: adaptiveCountLimit - 1, want: 5},
		{name: "at the limit is treated as large", rows: adaptiveCountLimit, topLevel: 10, want: 7},
		{name: "large honours max_hash_length", rows: adaptiveCountLimit, topLevel: adaptiveCountLimit,
			config: map[string]string{"max_hash_length": "5"}, want: 5},
		{name: "fixed length needs no read", config: map[string]string{"min_hash_length": "6", "max_hash_length": "6"},
			want: 6, wantNoCount: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			id, issued := mintWithMock(t, "issues", tt.rows, tt.topLevel, tt.config)
			if got := len(strings.TrimPrefix(id, "ga-")); got != tt.want {
				t.Errorf("id %q has length %d, want %d", id, got, tt.want)
			}
			if tt.wantNoCount && strings.Contains(strings.Join(issued, "\n"), "AS bounded") {
				t.Errorf("a fixed length still read the table: %q", issued)
			}
		})
	}
}
