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
// INSERT; the second waits on the first one's admin row locks (sk-1144).
// Only when both wait is the holder released: the first commits, and the
// second's wait ends in a serialization failure, which is retried. The
// loser's next BEGIN also waits for the peer mutation to commit, a second
// barrier kept from before the admin row locks.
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
}

type userMutationRaceTracer struct {
	serializationFailures atomic.Int32
}

func (tr *userMutationRaceTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	p, _ := ctx.Value(userMutationRaceKey{}).(*userMutationRaceParticipant)
	if p != nil && strings.HasPrefix(data.SQL, "begin") && p.begins.Add(1) > 1 {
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
	// The barrier below counts the workers' lock waits by this name: one
	// mutation waits on the holder, the other on the holder or, once it
	// reaches the admin row locks, on the first mutation.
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
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
 WHERE wait_event_type = 'Lock' AND application_name = $1`, appName).Scan(&waiting); err != nil {
			t.Fatalf("count waiters: %v", err)
		}
		if waiting >= 2 {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("%d of the 2 mutations wait on a lock; want both", waiting)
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

// threeActiveAdmins leaves exactly three active admins — the seeded ones —
// and restores the others on cleanup.
func threeActiveAdmins(t *testing.T, pool *pgxpool.Pool) [3]struct {
	id   uuid.UUID
	name string
} {
	t.Helper()
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `UPDATE users SET deactivated_at = now() WHERE role='admin' AND deactivated_at IS NULL`); err != nil {
		t.Fatalf("squash existing admins: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `UPDATE users SET deactivated_at = NULL WHERE role='admin'`)
	})
	var out [3]struct {
		id   uuid.UUID
		name string
	}
	for i := range out {
		out[i].id, out[i].name = seedUserDirect(t, pool, "admin")
	}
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

// TestUserMutations_RaceWithOpenAdminRemovalWaits — sk-1144. Of the last
// two active admins, one is being demoted by a SERIALIZABLE transaction
// that has read the admin count and written its demotion but not yet
// committed. Removing the other admin meanwhile — a demotion or a
// deactivation — must wait for that transaction: once it commits, one
// admin is left, so the answer is ErrLastAdmin and that admin stays.
//
// Before the admin row locks it did not wait: it read the same two admins,
// wrote its own change and answered while the other was still open, and
// SERIALIZABLE had to abort one of the two. The aborted one retried at
// once against a peer that was still open, and two such removals racing
// on a loaded CI runner spent all three attempts of one side
// (spaces.ErrConcurrentChange in
// TestUpdateUser_LastAdminConcurrentDemote_OneSucceedsOneGetsLastAdmin).
func TestUserMutations_RaceWithOpenAdminRemovalWaits(t *testing.T) {
	pool := newTestPool(t)
	store := newTestStore(t, pool)
	requireSerialPackages(t)
	demote := "user"

	cases := []struct {
		name   string
		mutate func(context.Context, Actor, uuid.UUID) error
	}{
		{"deactivate", func(ctx context.Context, actor Actor, target uuid.UUID) error {
			return store.Deactivate(ctx, target, actor)
		}},
		{"demote", func(ctx context.Context, actor Actor, target uuid.UUID) error {
			_, err := store.UpdateUser(ctx, target, UpdateUserInput{Role: &demote}, actor)
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := pool.Exec(ctx, `UPDATE users SET deactivated_at = now() WHERE role='admin' AND deactivated_at IS NULL`); err != nil {
				t.Fatalf("squash existing admins: %v", err)
			}
			t.Cleanup(func() {
				_, _ = pool.Exec(context.Background(), `UPDATE users SET deactivated_at = NULL WHERE role='admin'`)
			})
			first, firstName := seedUserDirect(t, pool, "admin")
			second, _ := seedUserDirect(t, pool, "admin")

			// The open demotion of first: the same reads and write as a
			// demotion, held uncommitted.
			holder, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
			if err != nil {
				t.Fatalf("holder begin: %v", err)
			}
			defer func() { _ = holder.Rollback(context.Background()) }()
			var admins int
			if err := holder.QueryRow(ctx, `SELECT count(*) FROM users WHERE role = 'admin' AND deactivated_at IS NULL`).Scan(&admins); err != nil || admins != 2 {
				t.Fatalf("holder admin count = %d (err %v), want 2", admins, err)
			}
			if _, err := holder.Exec(ctx, `UPDATE users SET role = 'user' WHERE id = $1`, first); err != nil {
				t.Fatalf("holder demotion: %v", err)
			}
			holderPID := holder.Conn().PgConn().PID()

			result := make(chan error, 1)
			go func() { result <- tc.mutate(ctx, adminActor(first, firstName), second) }()

			// The mutation must block on the holder; an answer before the
			// holder commits is the defect (retries spent against it).
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			for blocked := false; !blocked; {
				select {
				case err := <-result:
					t.Fatalf("%s answered %v while the concurrent demotion was still open; want it to wait for that commit", tc.name, err)
				case <-ticker.C:
				case <-ctx.Done():
					t.Fatalf("%s neither answered nor waited on the open demotion", tc.name)
				}
				if err := pool.QueryRow(ctx, `SELECT count(*) > 0 FROM pg_stat_activity
 WHERE wait_event_type = 'Lock' AND $1::int = ANY(pg_blocking_pids(pid))`, holderPID).Scan(&blocked); err != nil {
					t.Fatalf("look for the waiter: %v", err)
				}
			}
			if err := holder.Commit(ctx); err != nil {
				t.Fatalf("holder commit: %v", err)
			}

			select {
			case err := <-result:
				if !errors.Is(err, ErrLastAdmin) {
					t.Fatalf("%s of the last admin after the concurrent demotion committed: got %v, want ErrLastAdmin", tc.name, err)
				}
			case <-ctx.Done():
				t.Fatalf("%s did not finish after the concurrent demotion committed", tc.name)
			}
			var stillAdmin bool
			if err := pool.QueryRow(ctx, `SELECT role = 'admin' AND deactivated_at IS NULL FROM users WHERE id = $1`, second).Scan(&stillAdmin); err != nil || !stillAdmin {
				t.Fatalf("the last admin is active admin = %v (err %v), want true", stillAdmin, err)
			}
		})
	}
}
