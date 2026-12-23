package imports

// quota_test.go — matrix row 50: the storage quota of snapshots and
// renderings. Charges equal the octet_length of the snapshot and of each
// rendering, the removal of a rendering gives its bytes back; reservations
// of one space at the edge of the quota let exactly one pass, the active
// reservations count, and a neighbouring space is not held.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"skein-api/internal/attachments"
	"skein-api/internal/authz"
	"skein-api/internal/issues"
	"skein-api/internal/testsupport"
)

// spaceUsage is the K-8 counter of space.
func spaceUsage(t *testing.T, e *resultEnv, space uuid.UUID) int64 {
	t.Helper()
	var n int64
	if err := e.pool.QueryRow(context.Background(),
		`SELECT COALESCE((SELECT bytes FROM space_storage_usage WHERE space_id = $1), 0)`, space).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestQuota_ChargesAndReservations(t *testing.T) {
	e := newResultEnv(t)
	ctx := context.Background()
	space := testsupport.SeedSpace(t, e.pool, e.alice)
	project, _ := testsupport.SeedProjectInSpace(t, e.pool, e.alice, space, "resquota")
	neighbourSpace := testsupport.SeedSpace(t, e.pool, e.alice)
	neighbour, _ := testsupport.SeedProjectInSpace(t, e.pool, e.alice, neighbourSpace, "resnb")
	results := &Results{Pool: e.pool, LinkTTL: 10 * time.Minute}
	a := e.imported("a", issues.StatusOpen, "")

	record := e.record(project, "running")
	m := &Manifest{ImportID: "res-import", Items: []Item{{Key: "a"}}}
	s := e.snapshot(SnapshotInput{ImportID: "res-import", Project: project, State: ResultSucceeded, Manifest: m,
		IssueIDs: []string{a}, EdgeStates: []string{}})

	var snapshot uuid.UUID
	e.inTx(func(tx pgx.Tx) error {
		if err := (Quota{}).Reserve(ctx, tx, project, record, 1, 4096, e.alice); err != nil {
			return err
		}
		var err error
		snapshot, _, err = RecordSnapshot(ctx, tx, record, project, 1, s, true)
		return err
	})
	var size, octets int64
	if err := e.pool.QueryRow(ctx, `SELECT size_bytes, octet_length(document::text) FROM import_result_snapshots WHERE id = $1`,
		snapshot).Scan(&size, &octets); err != nil {
		t.Fatal(err)
	}
	if used := spaceUsage(t, e, space); size != octets || used != octets {
		t.Fatalf("snapshot of %d bytes (octet_length %d), the space charged %d", size, octets, used)
	}

	tok, err := results.Issue(ctx, ResultSource{SnapshotID: snapshot}, Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)})
	if err != nil {
		t.Fatal(err)
	}
	var rendering int64
	if err := e.pool.QueryRow(ctx, `SELECT octet_length(document::text) FROM import_renderings WHERE id = $1`,
		tok.RenderingID).Scan(&rendering); err != nil {
		t.Fatal(err)
	}
	if used := spaceUsage(t, e, space); used != octets+rendering {
		t.Errorf("after the rendering the space has %d, want %d + %d", used, octets, rendering)
	}

	t.Run("a rendering with a live token stays; without one it goes and gives its bytes back", func(t *testing.T) {
		// The sweep runs over the whole database, where renderings of other
		// tests may have expired meanwhile: the test follows its own
		// rendering, not the count the sweep returns.
		sweep := func() {
			e.inTx(func(tx pgx.Tx) error {
				_, err := SweepRenderings(ctx, tx, time.Now())
				return err
			})
		}
		kept := func() int {
			var n int
			if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM import_renderings WHERE id = $1`, tok.RenderingID).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		sweep()
		if n := kept(); n != 1 {
			t.Errorf("the sweep with a live token left %d of the rendering, want it kept", n)
		}
		if used := spaceUsage(t, e, space); used != octets+rendering {
			t.Errorf("a sweep with a live token: the space has %d, want %d", used, octets+rendering)
		}
		e.exec(`UPDATE import_result_tokens SET expires_at = now() - interval '1 second' WHERE rendering_id = $1`, tok.RenderingID)
		sweep()
		if n := kept(); n != 0 {
			t.Errorf("the sweep left %d of the idle rendering, want it removed", n)
		}
		if used := spaceUsage(t, e, space); used != octets {
			t.Errorf("after the removal the space has %d, want the snapshot's %d", used, octets)
		}
	})

	t.Run("competing reservations at the edge of the quota", func(t *testing.T) {
		const reservationBytes = 100
		quota := octets + reservationBytes
		q := Quota{SpaceBytes: &quota}
		records := []uuid.UUID{e.record(project, "running"), e.record(project, "running")}
		neighbourRecord := e.record(neighbour, "running")
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 3)
		reserve := func(i int, project, record uuid.UUID) {
			defer wg.Done()
			<-start
			errs[i] = pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
				return q.Reserve(ctx, tx, project, record, 1, reservationBytes, e.alice)
			})
		}
		wg.Add(3)
		go reserve(0, project, records[0])
		go reserve(1, project, records[1])
		go reserve(2, neighbour, neighbourRecord)
		close(start)
		wg.Wait()
		refused := 0
		for _, err := range errs[:2] {
			var figures *attachments.ErrStorageQuota
			switch {
			case err == nil:
			case errors.Is(err, ErrStorageQuotaExceeded) && errors.As(err, &figures):
				refused++
				if figures.StorageQuotaBytes != quota || figures.StorageUsedBytes != octets {
					t.Errorf("the refusal carries %+v, want used %d of %d", figures, octets, quota)
				}
			default:
				t.Errorf("a reservation failed: %v", err)
			}
		}
		if refused != 1 {
			t.Errorf("%d of two competing reservations refused, want exactly one: %v", refused, errs[:2])
		}
		if errs[2] != nil {
			t.Errorf("the neighbouring space: %v", errs[2])
		}

		// The charged bytes alone are still under the quota: what refuses
		// a third pass is the active reservation.
		third := e.record(project, "running")
		err := pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
			return q.Reserve(ctx, tx, project, third, 1, 1, e.alice)
		})
		if spaceUsage(t, e, space) >= quota || !errors.Is(err, ErrStorageQuotaExceeded) {
			t.Errorf("a reservation behind an active one: %v (used %d of %d)", err, spaceUsage(t, e, space), quota)
		}
		var reserved int64
		if err := e.pool.QueryRow(ctx, `SELECT COALESCE(sum(bytes), 0) FROM import_storage_reservations WHERE space_id = $1`,
			space).Scan(&reserved); err != nil {
			t.Fatal(err)
		}
		if reserved != reservationBytes {
			t.Errorf("%d bytes reserved in the space, want the one winner's %d", reserved, reservationBytes)
		}
	})
}
