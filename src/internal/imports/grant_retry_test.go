package imports

// grant_retry_test.go — the authority of the original call is checked by
// each attempt of a write transaction, a retry after a serialization
// failure as well (INV-30), in both modes.

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/errcode"
	"skein-api/internal/testsupport"
)

// serializationFailure is the error a write attempt ends with when it
// loses a serialization race.
func serializationFailure() error {
	return &pgconn.PgError{Code: "40001", Message: "could not serialize access (forced by the test)"}
}

// changeOnRetry sets the attempt seam: the first attempt of the n-th write
// transaction of the test runs change and then fails with a serialization
// failure, so the change lands between the attempt and its retry. It
// returns the count of attempts of that transaction.
func changeOnRetry(t *testing.T, n int, change func()) *atomic.Int32 {
	t.Helper()
	var (
		txs      atomic.Int32
		attempts atomic.Int32
	)
	setSeam(t, &writeAttemptSeam, func(_ uuid.UUID, attempt int) error {
		if attempt == 1 {
			txs.Add(1)
		}
		if txs.Load() != int32(n) {
			return nil
		}
		attempts.Add(1)
		if attempt == 1 {
			change()
			return serializationFailure()
		}
		return nil
	})
	return &attempts
}

func TestImport_GrantCheckedByEachAttempt(t *testing.T) {
	e := newPNEnv(t)
	ctx := context.Background()

	// originalKey is the key of the calls made so far; later calls get a
	// key of their own.
	originalKey := func(t *testing.T) uuid.UUID {
		t.Helper()
		key, ok := auth.APIKeyIDFrom(e.ctx)
		if !ok {
			t.Fatal("the call carries no key")
		}
		return key
	}

	t.Run("all: a key revoked before the retry ends the pass", func(t *testing.T) {
		key := originalKey(t)
		attempts := changeOnRetry(t, 1, func() {
			if err := apikeys.New(e.pool).Revoke(ctx, e.alice, key); err != nil {
				t.Errorf("revoke: %v", err)
			}
		})
		out, res := e.execute(tree("x-grant-all", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil))
		e.widenKey()
		if attempts.Load() < 2 {
			t.Fatalf("%d attempts, want the retry after the serialization failure", attempts.Load())
		}
		if res.State != ResultFailed || res.Code != errcode.ImportGrantRevoked.String() {
			t.Errorf("the pass ended %+v, want failed with %s", res, errcode.ImportGrantRevoked)
		}
		if got := e.imported("x-grant-all"); len(got) != 0 {
			t.Errorf("the retry wrote %v", got)
		}
		if s := e.state(out.RecordID); s != RecordFailed {
			t.Errorf("the record is %s", s)
		}
	})

	t.Run("per-node: a key revoked before the retry of a unit ends the pass", func(t *testing.T) {
		key := originalKey(t)
		// The unit of a commits; the unit of b meets the revoked key.
		attempts := changeOnRetry(t, 2, func() {
			if err := apikeys.New(e.pool).Revoke(ctx, e.alice, key); err != nil {
				t.Errorf("revoke: %v", err)
			}
		})
		out := e.file(tree("pn-grant-revoked", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil))
		e.widenKey()
		if attempts.Load() < 2 {
			t.Fatalf("%d attempts of the unit of b, want the retry", attempts.Load())
		}
		s := e.snap(out.SnapshotID)
		if s.State != ResultPartial || s.Partial == nil || !slices.Equal(s.Partial.Committed, []string{"a"}) ||
			!sameMap(codeMap(s), map[string]int{errcode.ImportGrantRevoked.String(): 1}) {
			t.Errorf("the pass: %s, %v, %+v; want a written and the pass ended by %s", s.State, codeMap(s), s.Partial,
				errcode.ImportGrantRevoked)
		}
	})

	t.Run("per-node: a key narrowed past the target of a unit before its retry refuses the unit", func(t *testing.T) {
		q, qPrefix := e.project("")
		target := testsupport.SeedIssue(t, e.pool, q, e.alice, qPrefix+"-grt", "external", "open", 2)
		key := originalKey(t)
		attempts := changeOnRetry(t, 2, func() {
			g := projectsGrant(e.p, e.far)
			if err := e.pool.QueryRow(ctx, `SELECT expires_at FROM api_keys WHERE id = $1`, key).Scan(&g.ExpiresAt); err != nil {
				t.Errorf("reading the key: %v", err)
				return
			}
			if err := apikeys.New(e.pool).Narrow(ctx, e.alice, key, g); err != nil {
				t.Errorf("narrow: %v", err)
			}
		})
		out := e.file(tree("pn-grant-narrowed", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)},
			[]string{edge(`"from":"b","toId":` + quote(target) + `,"type":"waits-for"`)}))
		e.widenKey()
		if attempts.Load() < 2 {
			t.Fatalf("%d attempts of the unit of b, want the retry", attempts.Load())
		}
		s := e.snap(out.SnapshotID)
		if s.State != ResultPartial || s.Partial == nil || !slices.Equal(s.Partial.Committed, []string{"a"}) {
			t.Fatalf("the pass: %s, %+v; want a written and the record partial", s.State, s.Partial)
		}
		if len(s.Partial.Failed) != 1 || s.Partial.Failed[0].Key != "b" ||
			s.Partial.Failed[0].Code != errcode.ImportGrantRevoked.String() {
			t.Errorf("partial.failed %+v, want b refused with %s", s.Partial.Failed, errcode.ImportGrantRevoked)
		}
		if len(s.Errors) != 1 || s.Errors[0].Path != "edges[0].toId" {
			t.Errorf("errors %+v, want one at edges[0].toId", s.Errors)
		}
	})
}
