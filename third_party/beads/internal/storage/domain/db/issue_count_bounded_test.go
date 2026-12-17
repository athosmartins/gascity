package db

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/steveyegge/beads/internal/storage/domain"
)

// The unit-of-work create path sizes its ids through CountForPrefix, which must
// stay a bounded primary-key range read (ga-l23lwma).
func TestCountForPrefixIsBounded(t *testing.T) {
	for table, opts := range map[string]domain.IssueTableOpts{
		"issues": {}, "wisps": {UseWispsTable: true},
	} {
		t.Run(table, func(t *testing.T) {
			conn, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock.New() error = %v", err)
			}
			defer conn.Close()
			mock.ExpectQuery(regexp.QuoteMeta("FROM (SELECT id FROM "+table+" WHERE id >= ? AND id < ? LIMIT ")+`\d+\)`).
				WithArgs("ga", "ga-", "ga.").
				WillReturnRows(sqlmock.NewRows([]string{"n", "top"}).AddRow(12, 9))

			got, err := NewIssueSQLRepository(conn).CountForPrefix(context.Background(), "ga", opts)
			if err != nil || got != 9 {
				t.Fatalf("CountForPrefix() = %d, %v, want 9, nil", got, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
