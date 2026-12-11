package imports

// quota_gaps_test.go — the reservations of the import storage quota: the
// refused reservations of a defective caller, the failures of each
// statement, the quota of a personal space, a reservation repeated for one
// pass, and the release and the settling of the charges of one record.

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/testsupport"
)

func quotaReservationsOf(t *testing.T, e *resultEnv, record uuid.UUID) int {
	t.Helper()
	return countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1`, record)
}

// TestQuotaGaps_DefectiveReservation — a reservation of no bytes or of a
// pass number below one is ErrQuotaReservation before any statement.
func TestQuotaGaps_DefectiveReservation(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	record := e.record(e.p, "running")
	for _, c := range []struct {
		name   string
		passNo int
		bytes  int64
	}{
		{"no bytes", 1, 0},
		{"negative bytes", 1, -1},
		{"pass zero", 0, 100},
	} {
		t.Run(c.name, func(t *testing.T) {
			tx, st := injBegin(t, e.pool, injRule{sql: "", err: errors.New("a statement of a refused reservation")})
			err := (Quota{}).Reserve(ctx, tx, e.p, record, c.passNo, c.bytes, e.alice)
			if !errors.Is(err, ErrQuotaReservation) {
				t.Errorf("Reserve(pass %d, %d bytes) = %v, want ErrQuotaReservation", c.passNo, c.bytes, err)
			}
			if st.fired[0] {
				t.Errorf("Reserve(pass %d, %d bytes) ran a statement", c.passNo, c.bytes)
			}
		})
	}
	if n := quotaReservationsOf(t, e, record); n != 0 {
		t.Errorf("%d reservations after the refused ones, want none", n)
	}
}

// TestQuotaGaps_StatementFailures — a failed statement of a reservation is
// its answer, with its cause, and reserves nothing.
func TestQuotaGaps_StatementFailures(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	limit := int64(1 << 40)
	q := Quota{SpaceBytes: &limit, PersonalBytes: &limit}
	for _, step := range []struct{ name, sql string }{
		{"reading the space", "FROM projects p JOIN spaces s"},
		{"the lock of the space", "skein.import_quota:"},
		{"reading the storage", "FROM import_storage_reservations r WHERE r.space_id"},
		{"the insert", "INSERT INTO import_storage_reservations"},
	} {
		t.Run(step.name, func(t *testing.T) {
			record := e.record(e.p, "running")
			failure := errors.New("a failure injected into " + step.name)
			tx, st := injBegin(t, e.pool, injRule{sql: step.sql, err: failure})
			err := q.Reserve(ctx, tx, e.p, record, 1, 100, e.alice)
			st.wantFired(t)
			if !errors.Is(err, failure) || errors.Is(err, ErrStorageQuotaExceeded) || errors.Is(err, ErrQuotaReservation) {
				t.Errorf("Reserve with a failure of %s = %v, want that failure as its cause", step.name, err)
			}
			var n int
			if err := tx.Tx.QueryRow(ctx, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1`,
				record).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if n != 0 {
				t.Errorf("Reserve with a failure of %s reserved %d rows, want none", step.name, n)
			}
		})
	}
}

// TestQuotaGaps_PersonalSpaceQuota — a project of a personal space is held
// to the personal quota, one of a shared space to the quota of spaces.
func TestQuotaGaps_PersonalSpaceQuota(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	owner, _ := testsupport.SeedUser(t, e.pool, "user")
	personal, _ := testsupport.SeedProjectInSpace(t, e.pool, owner,
		testsupport.SeedSpaceOfKind(t, e.pool, owner, "personal"), "qpers")
	shared, _ := testsupport.SeedProjectInSpace(t, e.pool, owner, testsupport.SeedSpace(t, e.pool, owner), "qshar")
	none, plenty := int64(0), int64(1<<40)
	for _, c := range []struct {
		name    string
		project uuid.UUID
		q       Quota
		refused bool
	}{
		{"personal space, no personal bytes", personal, Quota{SpaceBytes: &plenty, PersonalBytes: &none}, true},
		{"personal space, personal bytes left", personal, Quota{SpaceBytes: &none, PersonalBytes: &plenty}, false},
		{"shared space, no space bytes", shared, Quota{SpaceBytes: &none, PersonalBytes: &plenty}, true},
		{"shared space, space bytes left", shared, Quota{SpaceBytes: &plenty, PersonalBytes: &none}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			record := e.record(c.project, "running")
			err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
				return c.q.Reserve(ctx, tx, c.project, record, 1, 100, owner)
			})
			if c.refused != errors.Is(err, ErrStorageQuotaExceeded) || (!c.refused && err != nil) {
				t.Errorf("Reserve = %v, want refused %v", err, c.refused)
			}
		})
	}
}

// TestQuotaGaps_RepeatedReservation — a second reservation of one pass is
// ErrQuotaReservation and leaves the first one alone.
func TestQuotaGaps_RepeatedReservation(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	record := e.record(e.p, "running")
	reserve := func(bytes int64) error {
		return pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
			return (Quota{}).Reserve(ctx, tx, e.p, record, 1, bytes, e.alice)
		})
	}
	if err := reserve(100); err != nil {
		t.Fatalf("the first reservation: %v", err)
	}
	if err := reserve(200); !errors.Is(err, ErrQuotaReservation) {
		t.Errorf("the second reservation of the pass = %v, want ErrQuotaReservation", err)
	}
	if n := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1 AND bytes = 100`,
		record); n != 1 || quotaReservationsOf(t, e, record) != 1 {
		t.Errorf("after a repeated reservation the pass has %d reservations, want the first one alone",
			quotaReservationsOf(t, e, record))
	}
}

// TestQuotaGaps_ReleaseAndSettleFailures — a failed release or settling is
// answered with its cause and leaves the reservation for the next try.
func TestQuotaGaps_ReleaseAndSettleFailures(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	record := e.record(e.p, "running")
	e.exec(`INSERT INTO import_storage_reservations (space_id, import_record_id, pass_no, bytes, charged)
SELECT space_id, $2, 1, 100, true FROM projects WHERE id = $1`, e.p, record)

	t.Run("release", func(t *testing.T) {
		failure := errors.New("a failure injected into the release")
		tx, st := injBegin(t, e.pool, injRule{sql: "DELETE FROM import_storage_reservations", err: failure})
		err := ReleaseReservation(ctx, tx, record, 1)
		st.wantFired(t)
		if !errors.Is(err, failure) {
			t.Errorf("ReleaseReservation with a failed delete = %v, want that failure as its cause", err)
		}
	})
	t.Run("settling", func(t *testing.T) {
		failure := errors.New("a failure injected into the settling")
		db := newInjDB(e.pool, injRule{sql: "WITH charged AS", err: failure})
		n, err := SettleCharges(ctx, db, record)
		db.st.wantFired(t)
		if !errors.Is(err, failure) || n != 0 {
			t.Errorf("SettleCharges with a failed statement = %d, %v, want 0 and that failure as its cause", n, err)
		}
	})
	if n := quotaReservationsOf(t, e, record); n != 1 {
		t.Errorf("%d reservations after the failures, want the charged one kept", n)
	}
}

// TestQuotaGaps_SettleOneRecord — settling the charges of one record moves
// its charge alone; the charge of another record stays held.
func TestQuotaGaps_SettleOneRecord(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	space := testsupport.SeedSpace(t, e.pool, e.alice)
	project, _ := testsupport.SeedProjectInSpace(t, e.pool, e.alice, space, "qsettle")
	settled, kept := e.record(project, "running"), e.record(project, "running")
	for _, r := range []struct {
		record uuid.UUID
		bytes  int64
	}{{settled, 100}, {kept, 7}} {
		e.exec(`INSERT INTO import_storage_reservations (space_id, import_record_id, pass_no, bytes, charged)
VALUES ($1, $2, 1, $3, true)`, space, r.record, r.bytes)
	}
	n, err := SettleCharges(ctx, e.pool, settled)
	if err != nil || n != 1 {
		t.Fatalf("SettleCharges of one record = %d, %v, want 1", n, err)
	}
	if left := quotaReservationsOf(t, e, kept); left != 1 {
		t.Errorf("the other record has %d held charges after settling one record, want 1", left)
	}
	if left := quotaReservationsOf(t, e, settled); left != 0 {
		t.Errorf("the settled record has %d held charges, want none", left)
	}
	if used := spaceUsage(t, e, space); used != 100 {
		t.Errorf("the space counts %d bytes after settling one record, want its 100", used)
	}
}
