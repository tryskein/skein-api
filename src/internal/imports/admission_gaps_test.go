package imports

// admission_gaps_test.go — the failures of the statements of an admission
// and of its slot, and the rounding of a retryAfter; with the injection of
// failures into the statements of a transaction that the gap tests of the
// package share (injTx, injDB).

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/testsupport"
)

// injPoint is where an injected failure strikes a statement.
type injPoint int

const (
	// injStatement fails the statement itself: it never reaches the
	// database, so the transaction stays usable and a caller that went on
	// past the failure would succeed.
	injStatement injPoint = iota
	// injScan runs the query and fails the Scan of its first row.
	injScan
	// injRowsErr runs the query and ends its rows after the first one with
	// the failure (rows.Err), as a stream broken on the way.
	injRowsErr
)

// injRule fails the nth statement (0 — the first) whose SQL contains sql.
type injRule struct {
	sql string
	at  injPoint
	err error
	nth int
}

// injState is the rules of a connection and of the transactions opened on
// it, with what they met.
type injState struct {
	mu    sync.Mutex
	rules []injRule
	seen  []int
	fired []bool
}

func newInjState(rules ...injRule) *injState {
	return &injState{rules: rules, seen: make([]int, len(rules)), fired: make([]bool, len(rules))}
}

// match is the rule that strikes the statement sql, if any.
func (s *injState) match(sql string) (injRule, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, r := range s.rules {
		if !strings.Contains(sql, r.sql) {
			continue
		}
		s.seen[i]++
		if s.seen[i]-1 == r.nth {
			s.fired[i] = true
			return r, true
		}
	}
	return injRule{}, false
}

// wantFired fails the test unless every rule struck a statement: a rule
// that matched nothing proves nothing about the failure it names.
func (s *injState) wantFired(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, r := range s.rules {
		if !s.fired[i] {
			t.Fatalf("no statement met the injected failure at %q (met %d of them)", r.sql, s.seen[i])
		}
	}
}

func (s *injState) exec(ctx context.Context, q interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}, sql string, args []any) (pgconn.CommandTag, error) {
	if r, ok := s.match(sql); ok {
		return pgconn.CommandTag{}, r.err
	}
	return q.Exec(ctx, sql, args...)
}

func (s *injState) query(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, sql string, args []any) (pgx.Rows, error) {
	r, ok := s.match(sql)
	if ok && r.at == injStatement {
		return nil, r.err
	}
	rows, err := q.Query(ctx, sql, args...)
	if !ok || err != nil {
		return rows, err
	}
	return &injRows{Rows: rows, rule: r}, nil
}

func (s *injState) queryRow(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, sql string, args []any) pgx.Row {
	if r, ok := s.match(sql); ok {
		// A row is read by its Scan: the failure of the statement and the
		// failure of the Scan are one failure here.
		return injRow{err: r.err}
	}
	return q.QueryRow(ctx, sql, args...)
}

// injTx is a transaction whose statements meet the rules of its state.
// Batches and copies are not intercepted.
type injTx struct {
	pgx.Tx
	st *injState
}

func (x *injTx) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := x.Tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &injTx{Tx: tx, st: x.st}, nil
}

func (x *injTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return x.st.exec(ctx, x.Tx, sql, args)
}

func (x *injTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return x.st.query(ctx, x.Tx, sql, args)
}

func (x *injTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return x.st.queryRow(ctx, x.Tx, sql, args)
}

// injDB is a pool whose statements, and those of the transactions it
// opens, meet the rules of its state.
type injDB struct {
	*pgxpool.Pool
	st *injState
}

func newInjDB(pool *pgxpool.Pool, rules ...injRule) *injDB {
	return &injDB{Pool: pool, st: newInjState(rules...)}
}

func (d *injDB) Begin(ctx context.Context) (pgx.Tx, error) {
	return d.BeginTx(ctx, pgx.TxOptions{})
}

func (d *injDB) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := d.Pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &injTx{Tx: tx, st: d.st}, nil
}

func (d *injDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return d.st.exec(ctx, d.Pool, sql, args)
}

func (d *injDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return d.st.query(ctx, d.Pool, sql, args)
}

func (d *injDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return d.st.queryRow(ctx, d.Pool, sql, args)
}

// injBegin opens a transaction on pool whose statements meet rules; it is
// rolled back when the test ends.
func injBegin(t *testing.T, pool *pgxpool.Pool, rules ...injRule) (*injTx, *injState) {
	t.Helper()
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	st := newInjState(rules...)
	return &injTx{Tx: tx, st: st}, st
}

type injRow struct{ err error }

func (r injRow) Scan(...any) error { return r.err }

// injRows are rows that meet the failure of their rule.
type injRows struct {
	pgx.Rows
	rule injRule
	read int
	cut  bool
}

func (r *injRows) Next() bool {
	if r.rule.at == injRowsErr && r.read > 0 {
		r.cut = true
		return false
	}
	if !r.Rows.Next() {
		r.cut = r.rule.at == injRowsErr
		return false
	}
	r.read++
	return true
}

func (r *injRows) Scan(dest ...any) error {
	if r.rule.at == injScan {
		return r.rule.err
	}
	return r.Rows.Scan(dest...)
}

func (r *injRows) Err() error {
	if r.cut {
		return r.rule.err
	}
	return r.Rows.Err()
}

// TestAdmissionGaps_StatementFailures — a failed statement of an admission
// is the answer of the call, with its cause, and the admission changes
// nothing: no logged call, no slot, and an expired slot of the user is not
// freed either (the transaction is rolled back).
func TestAdmissionGaps_StatementFailures(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	for _, step := range []struct{ name, sql string }{
		{"the lock of the user", "pg_advisory_xact_lock"},
		{"freeing the expired slots", "DELETE FROM import_report_slots"},
		{"counting the calls", "FROM import_file_calls WHERE"},
		{"counting the slots", "min(deadline)"},
		{"logging the call", "INSERT INTO import_file_calls"},
		{"taking the slot", "INSERT INTO import_report_slots"},
	} {
		t.Run(step.name, func(t *testing.T) {
			user, _ := testsupport.SeedUser(t, pool, "")
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `DELETE FROM import_report_slots WHERE user_id = $1`, user)
				_, _ = pool.Exec(context.Background(), `DELETE FROM import_file_calls WHERE user_id = $1`, user)
			})
			if _, err := pool.Exec(ctx, `
INSERT INTO import_report_slots (user_id, state, deadline) VALUES ($1, 'admitted', now() - interval '1 minute')`,
				user); err != nil {
				t.Fatal(err)
			}
			failure := errors.New("a failure injected into " + step.name)
			db := newInjDB(pool, injRule{sql: step.sql, err: failure})
			adm, err := Admit(ctx, db, user)
			db.st.wantFired(t)
			var limited *ErrRateLimited
			if !errors.Is(err, failure) || errors.As(err, &limited) {
				t.Errorf("Admit with a failure of %s = %v, want that failure as its cause", step.name, err)
			}
			if adm != (Admission{}) {
				t.Errorf("Admit with a failure of %s admitted %+v", step.name, adm)
			}
			if n := callsOf(t, pool, user); n != 0 {
				t.Errorf("Admit with a failure of %s logged %d calls, want none", step.name, n)
			}
			if n := countOf(t, pool, `SELECT count(*) FROM import_report_slots WHERE user_id = $1 AND deadline < now()`,
				user); n != 1 || slotsOf(t, pool, user) != 1 {
				t.Errorf("Admit with a failure of %s left %d slots (%d expired), want the expired one alone",
					step.name, slotsOf(t, pool, user), n)
			}
		})
	}
}

// TestAdmissionGaps_SlotFailures — freeing and giving away the slot of an
// admission: a failed statement is answered with its cause, not as a slot
// already gone; a slot that is no longer admitted cannot be given away.
func TestAdmissionGaps_SlotFailures(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	user, _ := testsupport.SeedUser(t, pool, "")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM import_report_slots WHERE user_id = $1`, user)
		_, _ = pool.Exec(context.Background(), `DELETE FROM import_file_calls WHERE user_id = $1`, user)
	})
	adm, err := Admit(ctx, pool, user)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("a failed release", func(t *testing.T) {
		failure := errors.New("a failure injected into the release")
		db := newInjDB(pool, injRule{sql: "DELETE FROM import_report_slots", err: failure})
		err := adm.Release(ctx, db)
		db.st.wantFired(t)
		if !errors.Is(err, failure) {
			t.Errorf("Release with a failed delete = %v, want that failure as its cause", err)
		}
	})

	for _, give := range []struct {
		name string
		call func(Admission, pgx.Tx) error
	}{
		{"to a record", func(a Admission, tx pgx.Tx) error { return a.ToRecord(ctx, tx, uuid.New()) }},
		{"to a report", func(a Admission, tx pgx.Tx) error { return a.ToReport(ctx, tx, uuid.New()) }},
	} {
		t.Run("a failed hand-over "+give.name, func(t *testing.T) {
			failure := errors.New("a failure injected into the hand-over")
			tx, st := injBegin(t, pool, injRule{sql: "UPDATE import_report_slots", err: failure})
			err := give.call(adm, tx)
			st.wantFired(t)
			if !errors.Is(err, failure) || errors.Is(err, ErrSlotGone) {
				t.Errorf("a hand-over %s with a failed update = %v, want that failure, not ErrSlotGone", give.name, err)
			}
		})
	}

	if err := adm.Release(ctx, pool); err != nil {
		t.Fatal(err)
	}
	for _, give := range []struct {
		name string
		call func(Admission, pgx.Tx) error
	}{
		{"to a record", func(a Admission, tx pgx.Tx) error { return a.ToRecord(ctx, tx, uuid.New()) }},
		{"to a report", func(a Admission, tx pgx.Tx) error { return a.ToReport(ctx, tx, uuid.New()) }},
	} {
		t.Run("a released slot given "+give.name, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if err := give.call(adm, tx); !errors.Is(err, ErrSlotGone) {
				t.Errorf("a released slot given %s = %v, want ErrSlotGone", give.name, err)
			}
		})
	}
}

// TestAdmissionGaps_RunningRetryAfterRoundsUp — the retryAfter of a running
// record is the rest of its execution and lease rounded up to whole
// seconds: a rest a nanosecond over whole seconds waits the next second.
func TestAdmissionGaps_RunningRetryAfterRoundsUp(t *testing.T) {
	accepted := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	end := accepted.Add(ExecutionLimit + LeaseTerm)
	for _, c := range []struct {
		rest time.Duration
		want time.Duration
	}{
		{3 * time.Second, 3 * time.Second},
		{3*time.Second + time.Nanosecond, 4 * time.Second},
		{3*time.Second + 999*time.Millisecond, 4 * time.Second},
	} {
		if got := RunningRetryAfter(accepted, end.Add(-c.rest)); got != c.want {
			t.Errorf("RunningRetryAfter with %s left = %s, want %s", c.rest, got, c.want)
		}
	}
}
