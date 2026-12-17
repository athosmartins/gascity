package issueops

import (
	"context"
	"database/sql"
	"strings"
)

// recordingTx records the text of every statement sent through it, with
// whitespace collapsed.
type recordingTx struct {
	DBTX
	issued *[]string
}

func (r *recordingTx) note(q string) {
	*r.issued = append(*r.issued, strings.Join(strings.Fields(q), " "))
}

func (r *recordingTx) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	r.note(q)
	return r.DBTX.QueryRowContext(ctx, q, args...)
}

func (r *recordingTx) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	r.note(q)
	return r.DBTX.QueryContext(ctx, q, args...)
}
