package users

// sk-731 — a serialization abort of a user mutation is a concurrency
// conflict, not a business refusal. Deactivate and UpdateUser used to map
// ANY SQLSTATE 40001 to ErrLastAdmin («would leave zero active admins»), so
// two legal changes racing each other — two admins of three deactivated (or
// demoted) at once, one admin stays — answered the loser with a false
// last_admin_cannot_demote. They now retry the transaction like every
// membership primitive (spaces.WithRetry, K-7): the retry re-reads the
// admin count, so the loser either applies (an admin is left) or meets
// the real ErrLastAdmin in its own recheck.
//
// The race is made deterministic, not left to scheduling: a holder
// transaction takes the events table in EXCLUSIVE mode, so the first
// mutation does its reads and its users UPDATE and then waits on its event
// INSERT; the second waits for the first on the admin removal lock
// (lockAdminRemovals, sk-1144). Only when both wait is the holder
// released: the first commits, and the second, whose snapshot predates
// that commit, fails once with a serialization failure, which is retried.
// The loser's next BEGIN also waits for the peer mutation to commit, a
// second barrier kept from before the admin removal lock.
//
// sk-1144 — the loser of an admin race used to retry while the winner was
// still open, read the same uncommitted state and be aborted again until
// the retries ran out (spaces.ErrConcurrentChange).
// TestUserMutations_RaceWithOpenAdminRemovalWaits keeps the winner open
// on purpose: the loser has to wait for it, not burn its attempts.

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type userMutationRaceKey struct{}

type userMutationRaceParticipant struct {
	begins        atomic.Int32
	committed     chan struct{}
	peerCommitted <-chan struct{}
	// atCommit is closed when the participant's first COMMIT starts, which
	// then waits for holdCommit; both nil when the commit is not held.
	// commitPID is the backend that holds that COMMIT, set before atCommit
	// is closed.
	atCommit    chan struct{}
	holdCommit  <-chan struct{}
	reachedOnce sync.Once
	commitPID   atomic.Uint32
}

type userMutationRaceTracer struct {
	serializationFailures atomic.Int32
}

func (tr *userMutationRaceTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	p, _ := ctx.Value(userMutationRaceKey{}).(*userMutationRaceParticipant)
	if p != nil && p.holdCommit != nil && strings.HasPrefix(data.SQL, "commit") {
		held := false
		p.reachedOnce.Do(func() {
			held = true
			p.commitPID.Store(conn.PgConn().PID())
			close(p.atCommit)
		})
		if held {
			select {
			case <-p.holdCommit:
			case <-ctx.Done():
			}
		}
	}
	if p != nil && p.peerCommitted != nil && strings.HasPrefix(data.SQL, "begin") && p.begins.Add(1) > 1 {
		// This runs before the new transaction's first statement and after
		// the failed attempt has rolled back, so it holds no loser locks
		// and cannot capture a snapshot that predates the peer's commit.
		select {
		case <-p.peerCommitted:
		case <-ctx.Done():
		}
	}
	return ctx
}

func (tr *userMutationRaceTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if ctx.Value(userMutationRaceKey{}) == nil {
		return
	}
	var pgErr *pgconn.PgError
	if errors.As(data.Err, &pgErr) && pgErr.Code == "40001" {
		tr.serializationFailures.Add(1)
	}
}

// raceBehindEventsLock runs a and b concurrently while the events table is
// held, then permits a retry only after the peer mutation commits. The
// observer pool never carries the worker tracer or a participant context.
func raceBehindEventsLock(t *testing.T, pool *pgxpool.Pool, a, b func(context.Context, *Store) error) (error, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	tracer := &userMutationRaceTracer{}
	cfg := pool.Config()
	cfg.MaxConns = 2
	cfg.ConnConfig.Tracer = tracer
	// The barrier below finds the workers by this name: one mutation
	// waits on the holder, the other on the first mutation's admin removal
	// lock, and so on the holder too.
	appName := "users-race-" + uuid.NewString()
	cfg.ConnConfig.RuntimeParams["application_name"] = appName
	workers, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("worker pool: %v", err)
	}
	defer func() {
		cancel()
		workers.Close()
	}()
	store := newTestStore(t, workers)
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("holder begin: %v", err)
	}
	var wg sync.WaitGroup
	defer func() {
		cancel()
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()
		// The holder may already be rolled back; release its lock before
		// joining workers on every failure path.
		_ = holder.Rollback(cleanupCtx)
		wg.Wait()
	}()
	if _, err := holder.Exec(ctx, `LOCK TABLE events IN EXCLUSIVE MODE`); err != nil {
		t.Fatalf("holder lock: %v", err)
	}
	var holderPID uint32
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatalf("holder pid: %v", err)
	}

	pa := &userMutationRaceParticipant{committed: make(chan struct{})}
	pb := &userMutationRaceParticipant{committed: make(chan struct{})}
	pa.peerCommitted, pb.peerCommitted = pb.committed, pa.committed
	errA, errB := make(chan error, 1), make(chan error, 1)
	run := func(p *userMutationRaceParticipant, mutate func(context.Context, *Store) error, result chan<- error) {
		defer wg.Done()
		err := mutate(context.WithValue(ctx, userMutationRaceKey{}, p), store)
		if err == nil {
			close(p.committed)
		}
		result <- err
	}
	wg.Add(2)
	go run(pa, a, errA)
	go run(pb, b, errB)

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		waiting := blockedBy(t, ctx, pool, appName, holderPID)
		if waiting >= 2 {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("%d of the 2 mutations wait on the holder; want both", waiting)
		}
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatalf("holder release: %v", err)
	}
	var ea, eb error
	select {
	case ea = <-errA:
	case <-ctx.Done():
		t.Fatalf("first mutation did not finish: %v", ctx.Err())
	}
	select {
	case eb = <-errB:
	case <-ctx.Done():
		t.Fatalf("second mutation did not finish: %v", ctx.Err())
	}
	if tracer.serializationFailures.Load() == 0 {
		t.Fatal("concurrent mutations did not produce a real serialization failure")
	}
	return ea, eb
}

// blockedBy counts the connections named appName that wait, directly or
// through other waiters, on the backend blocker.
func blockedBy(t *testing.T, ctx context.Context, pool *pgxpool.Pool, appName string, blocker uint32) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, `
WITH RECURSIVE blocked(pid) AS (
    SELECT pid FROM pg_stat_activity WHERE $2::int = ANY(pg_blocking_pids(pid))
  UNION
    SELECT a.pid FROM pg_stat_activity a JOIN blocked b ON b.pid = ANY(pg_blocking_pids(a.pid))
)
SELECT count(*) FROM pg_stat_activity
 WHERE application_name = $1 AND pid IN (SELECT pid FROM blocked)`, appName, int32(blocker)).Scan(&n); err != nil {
		t.Fatalf("find the waiters on %d: %v", blocker, err)
	}
	return n
}

// threeActiveAdmins leaves exactly three active admins — the seeded ones —
// and restores the others on cleanup.
func threeActiveAdmins(t *testing.T, pool *pgxpool.Pool) [3]struct {
	id   uuid.UUID
	name string
} {
	t.Helper()
	onlySeededAdminsActive(t, pool)
	var out [3]struct {
		id   uuid.UUID
		name string
	}
	for i := range out {
		out[i].id, out[i].name = seedUserDirect(t, pool, "admin")
	}
	deleteSeededUsersWithEvents(t, pool, out[0].id, out[1].id, out[2].id)
	return out
}

func TestUserMutations_SerializationConflictIsRetriedNotLastAdmin(t *testing.T) {
	pool := newTestPool(t)
	store := newTestStore(t, pool)
	requireSerialPackages(t)
	ctx := context.Background()
	demote := "user"

	cases := []struct {
		name   string
		mutate func(context.Context, *Store, Actor, uuid.UUID) error
	}{
		{"deactivate", func(ctx context.Context, store *Store, actor Actor, target uuid.UUID) error {
			return store.Deactivate(ctx, target, actor)
		}},
		{"demote", func(ctx context.Context, store *Store, actor Actor, target uuid.UUID) error {
			_, err := store.UpdateUser(ctx, target, UpdateUserInput{Role: &demote}, actor)
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			admins := threeActiveAdmins(t, pool)
			actor := adminActor(admins[0].id, admins[0].name)

			errB, errC := raceBehindEventsLock(t, pool,
				func(ctx context.Context, store *Store) error { return tc.mutate(ctx, store, actor, admins[1].id) },
				func(ctx context.Context, store *Store) error { return tc.mutate(ctx, store, actor, admins[2].id) },
			)
			if errB != nil || errC != nil {
				t.Fatalf("two of three admins %s at once: got %v / %v, want both to apply (one admin stays)", tc.name, errB, errC)
			}
			if n, err := store.CountActiveAdmins(ctx); err != nil || n != 1 {
				t.Fatalf("active admins after the race = %d (err %v), want 1", n, err)
			}
		})
	}
}

// TestUserMutations_RaceWithOpenAdminRemovalWaits — sk-1144. The last two
// active admins are removed at once: the first by a demotion that has done
// all its work and is held just before its COMMIT, the second — a demotion
// or a deactivation — started meanwhile. The second must wait for the
// first: once it commits, one admin is left, so the second is refused with
// ErrLastAdmin and that admin stays active.
//
// Before lockAdminRemovals the second did not wait: it read the same two
// admins and answered while the first was still open, and SERIALIZABLE had
// to abort one of the two. The aborted one retried at once against a peer
// that was still open, and two such removals racing on a loaded CI runner
// spent all three attempts of one side (spaces.ErrConcurrentChange in
// TestUpdateUser_LastAdminConcurrentDemote_OneSucceedsOneGetsLastAdmin).
func TestUserMutations_RaceWithOpenAdminRemovalWaits(t *testing.T) {
	pool := newTestPool(t)
	requireSerialPackages(t)
	demote := "user"

	cases := []struct {
		name   string
		mutate func(context.Context, *Store, Actor, uuid.UUID) error
	}{
		{"deactivate", func(ctx context.Context, store *Store, actor Actor, target uuid.UUID) error {
			return store.Deactivate(ctx, target, actor)
		}},
		{"demote", func(ctx context.Context, store *Store, actor Actor, target uuid.UUID) error {
			_, err := store.UpdateUser(ctx, target, UpdateUserInput{Role: &demote}, actor)
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			onlySeededAdminsActive(t, pool)
			first, firstName := seedUserDirect(t, pool, "admin")
			second, secondName := seedUserDirect(t, pool, "admin")
			deleteSeededUsersWithEvents(t, pool, first, second)

			cfg := pool.Config()
			cfg.MaxConns = 2
			cfg.ConnConfig.Tracer = &userMutationRaceTracer{}
			appName := "users-race-" + uuid.NewString()
			cfg.ConnConfig.RuntimeParams["application_name"] = appName
			workers, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatalf("worker pool: %v", err)
			}
			defer workers.Close()
			store := newTestStore(t, workers)

			release := make(chan struct{})
			releaseOnce := sync.OnceFunc(func() { close(release) })
			holder := &userMutationRaceParticipant{atCommit: make(chan struct{}), holdCommit: release}
			var wg sync.WaitGroup
			// Released and joined before the subtest's cleanups restore the
			// admins, on every path.
			defer func() {
				releaseOnce()
				cancel()
				wg.Wait()
			}()

			firstErr, secondErr := make(chan error, 1), make(chan error, 1)
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := store.UpdateUser(context.WithValue(ctx, userMutationRaceKey{}, holder), first,
					UpdateUserInput{Role: &demote}, adminActor(second, secondName))
				firstErr <- err
			}()
			select {
			case <-holder.atCommit:
			case err := <-firstErr:
				t.Fatalf("the first demotion ended before its commit: %v", err)
			case <-ctx.Done():
				t.Fatal("the first demotion did not reach its commit")
			}

			wg.Add(1)
			go func() {
				defer wg.Done()
				secondErr <- tc.mutate(ctx, store, adminActor(first, firstName), second)
			}()

			// The second must not answer while the first is uncommitted; the
			// first is let commit once the second waits on its backend.
			firstPID := holder.commitPID.Load()
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for waiting := false; !waiting; {
				select {
				case err := <-secondErr:
					t.Fatalf("%s answered %v while the concurrent demotion was still uncommitted; want it to wait for that commit", tc.name, err)
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatalf("%s neither answered nor waited for the uncommitted demotion", tc.name)
				}
				waiting = blockedBy(t, ctx, pool, appName, firstPID) > 0
			}
			releaseOnce()

			select {
			case err := <-firstErr:
				if err != nil {
					t.Fatalf("the first demotion: got %v, want it applied", err)
				}
			case <-ctx.Done():
				t.Fatal("the first demotion did not finish after its commit was released")
			}
			select {
			case err := <-secondErr:
				if !errors.Is(err, ErrLastAdmin) {
					t.Fatalf("%s of the last admin after the concurrent demotion committed: got %v, want ErrLastAdmin", tc.name, err)
				}
			case <-ctx.Done():
				t.Fatalf("%s did not finish after the concurrent demotion committed", tc.name)
			}
			var stillAdmin bool
			if err := pool.QueryRow(ctx, `SELECT role = 'admin' AND deactivated_at IS NULL FROM users WHERE id = $1`, second).Scan(&stillAdmin); err != nil || !stillAdmin {
				t.Fatalf("the last admin is an active admin = %v (err %v), want true", stillAdmin, err)
			}
		})
	}
}

// deleteSeededUsersWithEvents deletes, on cleanup, the given seeded users
// and the events they are actor or subject of first: an event's actor
// reference keeps the user from being deleted (ON DELETE RESTRICT). It runs
// before the cleanups of seedUserDirect, which then find nothing.
func deleteSeededUsersWithEvents(t *testing.T, pool *pgxpool.Pool, ids ...uuid.UUID) {
	t.Helper()
	subjects := make([]string, len(ids))
	for i, id := range ids {
		subjects[i] = id.String()
	}
	t.Cleanup(func() {
		ctx := context.Background()
		if _, err := pool.Exec(ctx, `
DELETE FROM events WHERE actor_user_id = ANY($1) OR (entity_type = 'user' AND entity_id = ANY($2))`, ids, subjects); err != nil {
			t.Errorf("delete the seeded users' events: %v", err)
			return
		}
		if _, err := pool.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, ids); err != nil {
			t.Errorf("delete the seeded users: %v", err)
		}
	})
}

// onlySeededAdminsActive deactivates every active admin, so that only the
// admins the test seeds afterwards are active, and on cleanup reactivates
// exactly the rows it deactivated.
func onlySeededAdminsActive(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
UPDATE users SET deactivated_at = now() WHERE role = 'admin' AND deactivated_at IS NULL RETURNING id`)
	if err != nil {
		t.Fatalf("squash existing admins: %v", err)
	}
	squashed, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		t.Fatalf("squash existing admins: %v", err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `UPDATE users SET deactivated_at = NULL WHERE id = ANY($1)`, squashed); err != nil {
			t.Errorf("restore the squashed admins: %v", err)
		}
	})
}

// TestUserMutations_DeletingAnOrdinaryUserDoesNotHoldAdminRemovals —
// sk-1144: only the removal of an active admin takes the admin removal
// lock. The deletion of an ordinary account is held on its own row by
// another transaction; meanwhile the demotion of one of two admins must
// finish, not queue behind the unrelated deletion.
func TestUserMutations_DeletingAnOrdinaryUserDoesNotHoldAdminRemovals(t *testing.T) {
	pool := newTestPool(t)
	requireSerialPackages(t)
	store := newTestStore(t, pool)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	onlySeededAdminsActive(t, pool)
	first, firstName := seedUserDirect(t, pool, "admin")
	second, _ := seedUserDirect(t, pool, "admin")
	victim, victimName := seedUserDirect(t, pool, "user")
	deleteSeededUsersWithEvents(t, pool, first, second, victim)
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `
DELETE FROM reserved_identities
 WHERE (kind = 'email' AND value_hash = sha256(convert_to($1, 'UTF8')))
    OR (kind = 'username' AND value_hash = sha256(convert_to($2, 'UTF8')))`, victimName+"@test.local", victimName); err != nil {
			t.Errorf("delete the victim's reserved identities: %v", err)
		}
	})

	cfg := pool.Config()
	cfg.MaxConns = 1
	appName := "users-race-" + uuid.NewString()
	cfg.ConnConfig.RuntimeParams["application_name"] = appName
	workers, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("worker pool: %v", err)
	}
	defer workers.Close()
	deleter := newTestStore(t, workers)

	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("holder begin: %v", err)
	}
	var wg sync.WaitGroup
	defer func() {
		_ = holder.Rollback(context.Background())
		cancel()
		wg.Wait()
	}()
	if _, err := holder.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, victim); err != nil {
		t.Fatalf("holder lock: %v", err)
	}
	var holderPID uint32
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holderPID); err != nil {
		t.Fatalf("holder pid: %v", err)
	}

	deleted := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		deleted <- deleter.DeleteAccount(ctx, victim, "", adminActor(first, firstName))
	}()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for blockedBy(t, ctx, pool, appName, holderPID) == 0 {
		select {
		case err := <-deleted:
			t.Fatalf("the deletion answered %v while its account row was held", err)
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("the deletion did not wait on its held account row")
		}
	}

	demoteCtx, demoteCancel := context.WithTimeout(ctx, 10*time.Second)
	defer demoteCancel()
	demote := "user"
	if _, err := store.UpdateUser(demoteCtx, second, UpdateUserInput{Role: &demote}, adminActor(first, firstName)); err != nil {
		t.Fatalf("demotion while an ordinary account's deletion waits: got %v, want it applied", err)
	}
	select {
	case err := <-deleted:
		t.Fatalf("the deletion answered %v before its account row was released", err)
	default:
	}

	if err := holder.Rollback(ctx); err != nil {
		t.Fatalf("holder release: %v", err)
	}
	select {
	case err := <-deleted:
		if err != nil {
			t.Fatalf("the deletion after its row was released: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the deletion did not finish after its row was released")
	}
}
