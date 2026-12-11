package imports

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/testsupport"
)

// authorityKeyStatus is a KeyStatusReader that answers the status of a key
// as the case sets it: an error, or the status the inner reader reads with
// the owner and the external flag the case gives.
type authorityKeyStatus struct {
	err      error
	inner    KeyStatusReader
	owner    uuid.UUID
	external bool
}

func (s authorityKeyStatus) Status(ctx context.Context, keyID uuid.UUID) (apikeys.KeyStatus, error) {
	if s.err != nil {
		return apikeys.KeyStatus{}, s.err
	}
	st, err := s.inner.Status(ctx, keyID)
	if err != nil {
		return st, err
	}
	if s.owner != uuid.Nil {
		st.UserID = s.owner
	}
	st.IsExternal = s.external
	return st, nil
}

// TestAuthority_RecheckReadingTheKey — INV-30: a key the original call
// lost (deleted, or no longer found) refuses the write as revoked whatever
// the store of keys answers; a failure to read a key that is still named
// is the failure of the store, not a revocation.
func TestAuthority_RecheckReadingTheKey(t *testing.T) {
	storeDown := errors.New("the store of keys is down")
	user := uuid.Must(uuid.NewRandom())
	key := uuid.Must(uuid.NewRandom())
	project := uuid.Must(uuid.NewRandom())
	cases := []struct {
		name    string
		a       Authority
		keys    authorityKeyStatus
		revoked bool
	}{
		{"the key deleted and the store of keys down",
			Authority{UserID: user}, authorityKeyStatus{err: storeDown}, true},
		{"the key no longer found",
			Authority{UserID: user, APIKeyID: key}, authorityKeyStatus{err: apikeys.ErrNotFound}, true},
		{"the store of keys down",
			Authority{UserID: user, APIKeyID: key}, authorityKeyStatus{err: storeDown}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wctx, err := tc.a.Recheck(context.Background(), nil, tc.keys, time.Now().UTC(), project, nil)
			if wctx != nil {
				t.Errorf("recheck gave a context to write under")
			}
			if tc.revoked {
				if !errors.Is(err, ErrGrantRevoked) {
					t.Fatalf("recheck: err = %v, want ErrGrantRevoked", err)
				}
				return
			}
			if !errors.Is(err, storeDown) || errors.Is(err, ErrGrantRevoked) {
				t.Fatalf("recheck: err = %v, want the failure of the store of keys, not a revocation", err)
			}
		})
	}
}

// TestAuthority_RecheckOwnerAndContext — INV-30: the key must still be the
// original user's; the context to write under carries the external flag
// read now and ends with the context of the call, giving its cause.
func TestAuthority_RecheckOwnerAndContext(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	keys := apikeys.New(pool)
	now := time.Now().UTC()
	user, _ := testsupport.SeedUser(t, pool, "user")
	other, _ := testsupport.SeedUser(t, pool, "user")
	target, _ := testsupport.SeedProject(t, pool, user, "authg")
	outside, _ := testsupport.SeedProject(t, pool, other, "authq")
	key := seedKey(t, pool, user, apikeys.Grant{Level: apikeys.LevelWrite, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}})
	a := Authority{UserID: user, APIKeyID: key, SessionID: "mcp-session-original"}

	t.Run("a key that is now another user's", func(t *testing.T) {
		_, err := a.Recheck(context.Background(), pool, authorityKeyStatus{inner: keys, owner: other}, now, target, nil)
		if !errors.Is(err, ErrGrantRevoked) {
			t.Fatalf("recheck: err = %v, want ErrGrantRevoked", err)
		}
	})

	t.Run("the target project listed before an external project out of reach", func(t *testing.T) {
		_, err := a.Recheck(context.Background(), pool, keys, now, target, []uuid.UUID{target, outside})
		if !errors.Is(err, ErrGrantRevoked) {
			t.Fatalf("recheck: err = %v, want ErrGrantRevoked", err)
		}
	})

	t.Run("an external user and the end of the call", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		wctx, err := a.Recheck(ctx, pool, authorityKeyStatus{inner: keys, external: true}, now, target, nil)
		if err != nil {
			t.Fatalf("recheck of an intact grant: %v", err)
		}
		if !auth.IsExternalFrom(wctx) {
			t.Error("the context to write under lost the external flag of the user")
		}
		if err := wctx.Err(); err != nil {
			t.Fatalf("the context to write under ended before the call: %v", err)
		}
		cancel()
		select {
		case <-wctx.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("the context to write under did not end with the call")
		}
		if err := wctx.Err(); !errors.Is(err, context.Canceled) {
			t.Errorf("the context to write under ended with %v, want context.Canceled", err)
		}
	})
}

// TestAuthority_CaptureRefusals — INV-30: the acceptance fixes an identity
// only when the call carries each of its parts — a user, a key with an id
// and a session — and a kind of the allowed set; a failure to resolve the
// defaults fails the acceptance with its cause.
func TestAuthority_CaptureRefusals(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	user, _ := testsupport.SeedUser(t, pool, "user")
	project, _ := testsupport.SeedProject(t, pool, user, "authr")
	key := uuid.Must(uuid.NewRandom())
	in := CallInput{ProjectID: project, Kind: "api"}

	withUser := func(c context.Context) context.Context { return auth.WithUserID(c, user) }
	withKey := func(id uuid.UUID) func(context.Context) context.Context {
		return func(c context.Context) context.Context { return auth.WithAPIKeyID(c, id) }
	}
	withSession := func(c context.Context) context.Context { return auth.WithSessionID(c, "mcp-session-accept") }
	build := func(parts ...func(context.Context) context.Context) context.Context {
		c := ctx
		for _, p := range parts {
			c = p(c)
		}
		return c
	}

	refusals := []struct {
		name string
		call context.Context
		in   CallInput
		want error
	}{
		{"no user", build(withKey(key), withSession), in, ErrNoCallIdentity},
		{"a key id given as zero, no session", build(withUser, withKey(uuid.Nil)), in, ErrNoCallIdentity},
		{"a key id given as zero, with a session", build(withUser, withKey(uuid.Nil), withSession), in, ErrNoCallIdentity},
		{"no session", build(withUser, withKey(key)), in, ErrNoCallIdentity},
		{"a kind outside the allowed set", build(withUser, withKey(key), withSession),
			CallInput{ProjectID: project, Kind: "robot"}, nil},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck // read-only transaction
			a, err := CaptureAuthority(tc.call, tx, tc.in)
			if err == nil {
				t.Fatalf("capture fixed %+v, want a refusal", a)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("capture: err = %v, want %v", err, tc.want)
			}
			if tc.want == nil && errors.Is(err, ErrNoCallIdentity) {
				t.Fatalf("capture: err = %v, want the refusal of the kind", err)
			}
		})
	}

	t.Run("the defaults cannot be resolved", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck // aborted transaction
		// A failed statement aborts the transaction: every later read of
		// it fails with in_failed_sql_transaction.
		if _, err := tx.Exec(ctx, `SELECT 1/0`); err == nil {
			t.Fatal("the statement meant to abort the transaction passed")
		}
		a, err := CaptureAuthority(build(withUser, withKey(key), withSession), tx, in)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "25P02" {
			t.Fatalf("capture: (%+v, %v), want the failure of the read of the defaults (25P02)", a, err)
		}
	})
}

// TestAuthority_LoadFailures — a record that cannot be read, or whose saved
// defaults have the wrong shape, gives the failure of that read, not an
// authority.
func TestAuthority_LoadFailures(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	user, _ := testsupport.SeedUser(t, pool, "user")
	project, _ := testsupport.SeedProject(t, pool, user, "authl")

	t.Run("no record", func(t *testing.T) {
		a, err := LoadAuthority(ctx, pool, uuid.Must(uuid.NewRandom()))
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("load: (%+v, %v), want pgx.ErrNoRows", a, err)
		}
	})

	t.Run("defaults of the wrong shape", func(t *testing.T) {
		var recordID uuid.UUID
		if err := pool.QueryRow(ctx, `
INSERT INTO imports (project_id, import_id, sha256, atomic, dup_check, call_kind, state,
                     created_by, actor_session_id, defaults, finished_at)
VALUES ($1, 'authority-' || left(gen_random_uuid()::text, 8), decode(repeat('ab', 32), 'hex'), 'all', 'off',
        'api', 'failed', $2, 'mcp-session-accept', '{"kind": 5}'::jsonb, now())
RETURNING id`, project, user).Scan(&recordID); err != nil {
			t.Fatalf("insert the record: %v", err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM imports WHERE id = $1`, recordID)
		})
		a, err := LoadAuthority(ctx, pool, recordID)
		var typeErr *json.UnmarshalTypeError
		if !errors.As(err, &typeErr) {
			t.Fatalf("load: (%+v, %v), want the failure of decoding the defaults", a, err)
		}
	})
}
