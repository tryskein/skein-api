package imports

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// transitionsGapsRow is a row of the imports table whose read fails with err.
type transitionsGapsRow struct{ err error }

func (r transitionsGapsRow) Scan(...any) error { return r.err }

// transitionsGapsQuerier answers every query with a row that fails with err.
type transitionsGapsQuerier struct{ err error }

func (q transitionsGapsQuerier) QueryRow(context.Context, string, ...any) pgx.Row {
	return transitionsGapsRow(q)
}

// TestLoadRecord_ReadErrorKeepsItsCause — a failed read of the import
// record is returned with its cause inspectable, so a caller tells the end
// of its window (context.DeadlineExceeded) from a failure of the database;
// no row at all is no record and no error.
func TestLoadRecord_ReadErrorKeepsItsCause(t *testing.T) {
	ctx := context.Background()
	rec, err := LoadRecord(ctx, transitionsGapsQuerier{err: context.DeadlineExceeded}, uuid.New(), "imp-1")
	if rec != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("LoadRecord on a read that ran out of time = %+v, %v; want no record and an error that is context.DeadlineExceeded", rec, err)
	}
	rec, err = LoadRecordByID(ctx, transitionsGapsQuerier{err: pgx.ErrNoRows}, uuid.New())
	if rec != nil || err != nil {
		t.Errorf("LoadRecordByID on no row = %+v, %v; want no record and no error", rec, err)
	}
}
