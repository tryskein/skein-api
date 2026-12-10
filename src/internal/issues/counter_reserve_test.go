package issues

// counter_reserve_test.go — matrix rows 27, 28, 29, 30, 30a, 30b, 31, 31a
// and 32: the arbitration of the id counters between the import's range
// reservations (keys P, Q, K) and ordinary creates (shared K on a pinned
// connection), and the counters of new parents (InitChildCounter).
//
// Every wait is observed in pg_locks, never guessed from a sleep; the
// advisory keys are read back from their names exactly as retry.go takes
// them.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const arbitrationWait = 15 * time.Second

// longHold is a budget no test reaches: the segment is held by the test.
var longHold = ReserveOptions{Budget: time.Minute}

// advisoryLocksOf counts the advisory locks on the key name: granted and
// waiting, of one mode ("" for any).
func advisoryLocksOf(t *testing.T, pool *pgxpool.Pool, name, mode string) (granted, waiting int) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `
WITH k AS (SELECT hashtextextended($1, 0) AS h)
SELECT count(*) FILTER (WHERE l.granted), count(*) FILTER (WHERE NOT l.granted)
  FROM pg_locks l, k
 WHERE l.locktype = 'advisory' AND l.objsubid = 1
   AND l.classid::text::bigint = ((k.h >> 32) & 4294967295)
   AND l.objid::text::bigint = (k.h & 4294967295)
   AND ($2 = '' OR l.mode = $2)`, name, mode).Scan(&granted, &waiting)
	if err != nil {
		t.Fatalf("read pg_locks for %s: %v", name, err)
	}
	return granted, waiting
}

// holderPID is the backend that holds the key name in mode.
func holderPID(t *testing.T, pool *pgxpool.Pool, name, mode string) int32 {
	t.Helper()
	var pid int32
	err := pool.QueryRow(context.Background(), `
WITH k AS (SELECT hashtextextended($1, 0) AS h)
SELECT l.pid FROM pg_locks l, k
 WHERE l.locktype = 'advisory' AND l.objsubid = 1 AND l.granted AND l.mode = $2
   AND l.classid::text::bigint = ((k.h >> 32) & 4294967295)
   AND l.objid::text::bigint = (k.h & 4294967295)
 LIMIT 1`, name, mode).Scan(&pid)
	if err != nil {
		t.Fatalf("holder of %s (%s): %v", name, mode, err)
	}
	return pid
}

func advisoryLocksOfPID(t *testing.T, pool *pgxpool.Pool, pid int32) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND pid = $1`, pid).Scan(&n); err != nil {
		t.Fatalf("advisory locks of %d: %v", pid, err)
	}
	return n
}

func backendAlive(t *testing.T, pool *pgxpool.Pool, pid int32) bool {
	t.Helper()
	var alive bool
	if err := pool.QueryRow(context.Background(),
		`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE pid = $1)`, pid).Scan(&alive); err != nil {
		t.Fatalf("pg_stat_activity: %v", err)
	}
	return alive
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(arbitrationWait)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting until %s", what)
}

// singleConnPool is a pool of one connection: a reused connection is the
// same backend.
func singleConnPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv(testDatabaseURL)
	if url == "" {
		t.Skipf("set %s to run DB-backed tests", testDatabaseURL)
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatalf("parse %s: %v", testDatabaseURL, err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func suffixOf(t *testing.T, id, sep string) int {
	t.Helper()
	k, err := strconv.Atoi(id[strings.LastIndex(id, sep)+1:])
	if err != nil {
		t.Fatalf("id %q has no numeric suffix: %v", id, err)
	}
	return k
}

func kName(key CounterKey) string { return key.LockName() }
func qName(key CounterKey) string { return advisoryCounterQueue + string(key) }
func pName(project uuid.UUID) string {
	return advisoryImportTarget + project.String()
}

// arbEnv: a user, the project of the neighbours and an existing parent in it.
type arbEnv struct {
	t      *testing.T
	pool   *pgxpool.Pool
	store  *Store
	user   uuid.UUID
	actor  Actor
	pid    uuid.UUID
	prefix string
	parent string
}

func newArbEnv(t *testing.T) *arbEnv {
	t.Helper()
	pool := newTestPool(t)
	e := &arbEnv{t: t, pool: pool, store: NewStore(pool)}
	e.user = seedUser(t, pool)
	e.actor = HumanActor(e.user, readUsername(t, pool, e.user))
	e.pid, e.prefix = seedProject(t, pool, e.user)
	e.parent = e.prefix + "-900"
	seedIssue(t, pool, e.pid, e.user, e.parent, "parent")
	return e
}

func (e *arbEnv) project() (uuid.UUID, string) {
	e.t.Helper()
	return seedProject(e.t, e.pool, e.user)
}

// child creates an ordinary child of parent through the store of pool.
func (e *arbEnv) child(store *Store, parent string) (string, error) {
	p := parent
	dto, err := store.CreateIssue(context.Background(), e.pid, e.prefix, "counter",
		CreateIssueInput{Title: "neighbour", Type: "task", Priority: 2, ParentID: &p}, e.user, e.actor)
	if err != nil {
		return "", err
	}
	return dto.ID, nil
}

type rangeResult struct {
	r   IDRange
	err error
}

// heldSegment is WhileHeld that announces the segment and holds it until
// release is closed or the budget ends.
func heldSegment(entered chan<- struct{}, release <-chan struct{}) func(ctx context.Context) {
	return func(ctx context.Context) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
}

func await[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(arbitrationWait):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

// TestReserve_NeighbourBetweenImporters — row 27: importer A holds the
// parent's counter, importer B (another pool) asks, an ordinary child
// arrives. Released, the neighbour's id lies after A's range and before
// B's: the neighbour took K before B.
func TestReserve_NeighbourBetweenImporters(t *testing.T) {
	e := newArbEnv(t)
	poolA, poolB := newTestPool(t), newTestPool(t)
	key := ChildCounterKey(e.parent)

	entered, release := make(chan struct{}), make(chan struct{})
	aDone, bDone := make(chan rangeResult, 1), make(chan rangeResult, 1)
	go func() {
		r, err := ReserveChildRange(context.Background(), poolA, e.pid, e.parent, 5,
			ReserveOptions{Budget: time.Minute, WhileHeld: heldSegment(entered, release)})
		aDone <- rangeResult{r, err}
	}()
	await(t, "A to hold its segment", entered)

	go func() {
		r, err := ReserveChildRange(context.Background(), poolB, e.pid, e.parent, 5, longHold)
		bDone <- rangeResult{r, err}
	}()
	waitUntil(t, "B waits behind A", func() bool { _, w := advisoryLocksOf(t, e.pool, pName(e.pid), ""); return w == 1 })

	type created struct {
		id  string
		err error
	}
	nDone := make(chan created, 1)
	go func() { id, err := e.child(e.store, e.parent); nDone <- created{id, err} }()
	waitUntil(t, "the neighbour waits for K shared", func() bool {
		_, w := advisoryLocksOf(t, e.pool, kName(key), "ShareLock")
		return w == 1
	})

	close(release)
	a, n, b := await(t, "A", aDone), await(t, "the neighbour", nDone), await(t, "B", bDone)
	if a.err != nil || n.err != nil || b.err != nil {
		t.Fatalf("A %v, neighbour %v, B %v", a.err, n.err, b.err)
	}
	if k := suffixOf(t, n.id, "."); !(a.r.Last < k && k < b.r.First) {
		t.Errorf("A %v, neighbour %s, B %v: want A < neighbour < B", a.r, n.id, b.r)
	}
}

// TestReserve_OneImporterPerProject — row 28: two imports of one target
// project on different counters (the project's and a parent's): the second
// waits at P while the first holds its segment; an import into another
// project gets its segment meanwhile.
func TestReserve_OneImporterPerProject(t *testing.T) {
	e := newArbEnv(t)
	other, _ := e.project()

	entered, release := make(chan struct{}), make(chan struct{})
	aDone, bDone := make(chan rangeResult, 1), make(chan rangeResult, 1)
	go func() {
		r, err := ReserveCounterRange(context.Background(), e.pool, e.pid, 2,
			ReserveOptions{Budget: time.Minute, WhileHeld: heldSegment(entered, release)})
		aDone <- rangeResult{r, err}
	}()
	await(t, "A to hold its segment", entered)
	go func() {
		r, err := ReserveChildRange(context.Background(), e.pool, e.pid, e.parent, 2, longHold)
		bDone <- rangeResult{r, err}
	}()
	waitUntil(t, "B waits at P", func() bool { _, w := advisoryLocksOf(t, e.pool, pName(e.pid), "ExclusiveLock"); return w == 1 })

	if _, err := ReserveCounterRange(context.Background(), e.pool, other, 2, longHold); err != nil {
		t.Errorf("an import into another project while A holds: %v", err)
	}
	select {
	case b := <-bDone:
		t.Fatalf("B got a segment while A held one: %+v", b)
	default:
	}
	close(release)
	if a, b := await(t, "A", aDone), await(t, "B", bDone); a.err != nil || b.err != nil {
		t.Fatalf("A %v, B %v", a.err, b.err)
	}
}

// TestReserve_QueueOfACounter — row 29: imports into two projects under one
// parent of a third project wait in one queue Q; an import on another
// counter does not join it.
func TestReserve_QueueOfACounter(t *testing.T) {
	e := newArbEnv(t)
	targetA, _ := e.project()
	targetB, _ := e.project()
	elsewhere, _ := e.project()
	key := ChildCounterKey(e.parent)

	entered, release := make(chan struct{}), make(chan struct{})
	aDone, bDone := make(chan rangeResult, 1), make(chan rangeResult, 1)
	go func() {
		r, err := ReserveChildRange(context.Background(), e.pool, targetA, e.parent, 2,
			ReserveOptions{Budget: time.Minute, WhileHeld: heldSegment(entered, release)})
		aDone <- rangeResult{r, err}
	}()
	await(t, "A to hold its segment", entered)
	go func() {
		r, err := ReserveChildRange(context.Background(), e.pool, targetB, e.parent, 2, longHold)
		bDone <- rangeResult{r, err}
	}()
	waitUntil(t, "B waits in Q", func() bool { _, w := advisoryLocksOf(t, e.pool, qName(key), ""); return w == 1 })
	if granted, _ := advisoryLocksOf(t, e.pool, pName(targetB), ""); granted != 1 {
		t.Errorf("B holds P of its own project %d times, want 1: it must wait in Q, not at P", granted)
	}

	if _, err := ReserveCounterRange(context.Background(), e.pool, elsewhere, 2, longHold); err != nil {
		t.Errorf("an import on another counter while A holds: %v", err)
	}
	if _, w := advisoryLocksOf(t, e.pool, qName(key), ""); w != 1 {
		t.Errorf("%d waiters in the parent's queue, want B alone", w)
	}
	close(release)
	a, b := await(t, "A", aDone), await(t, "B", bDone)
	if a.err != nil || b.err != nil {
		t.Fatalf("A %v, B %v", a.err, b.err)
	}
	if !(a.r.Last < b.r.First) {
		t.Errorf("ranges A %v and B %v overlap or are out of order", a.r, b.r)
	}
}

// TestReserve_CancelledHolderReleases — row 30.
func TestReserve_CancelledHolderReleases(t *testing.T) {
	e := newArbEnv(t)
	poolA := singleConnPool(t)
	key := ChildCounterKey(e.parent)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered := make(chan struct{})
	aDone := make(chan rangeResult, 1)
	go func() {
		r, err := ReserveChildRange(ctx, poolA, e.pid, e.parent, 3,
			ReserveOptions{Budget: time.Minute, WhileHeld: heldSegment(entered, nil)})
		aDone <- rangeResult{r, err}
	}()
	await(t, "A to hold its segment", entered)
	pidA := holderPID(t, e.pool, kName(key), "ExclusiveLock")

	nDone := make(chan error, 1)
	go func() { _, err := e.child(e.store, e.parent); nDone <- err }()
	waitUntil(t, "the neighbour waits for K", func() bool { _, w := advisoryLocksOf(t, e.pool, kName(key), "ShareLock"); return w == 1 })

	cancel()
	if a := await(t, "A", aDone); !errors.Is(a.err, context.Canceled) {
		t.Fatalf("A after cancellation: %+v, want context.Canceled", a)
	}
	waitUntil(t, "A's session holds no advisory lock", func() bool { return advisoryLocksOfPID(t, e.pool, pidA) == 0 })
	if err := await(t, "the neighbour", nDone); err != nil {
		t.Fatalf("the neighbour: %v", err)
	}

	var reused int32
	if err := poolA.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&reused); err != nil {
		t.Fatal(err)
	}
	if reused != pidA {
		t.Errorf("the pool gave backend %d, want A's connection %d back", reused, pidA)
	}
	if _, err := e.child(NewStore(poolA), e.parent); err != nil {
		t.Errorf("an ordinary create on the reused connection: %v", err)
	}
}

// TestReserve_BudgetEndsTheHold — row 30a: a live holder past its budget
// ends with its own error, holds nothing, and the neighbour gets K while
// the segment's hook is still in place.
func TestReserve_BudgetEndsTheHold(t *testing.T) {
	e := newArbEnv(t)
	key := ChildCounterKey(e.parent)

	entered, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	aDone := make(chan rangeResult, 1)
	go func() {
		r, err := ReserveChildRange(context.Background(), e.pool, e.pid, e.parent, 3,
			ReserveOptions{Budget: 500 * time.Millisecond, WhileHeld: heldSegment(entered, release)})
		aDone <- rangeResult{r, err}
	}()
	await(t, "A to hold its segment", entered)
	pidA := holderPID(t, e.pool, kName(key), "ExclusiveLock")

	nDone := make(chan error, 1)
	go func() { _, err := e.child(e.store, e.parent); nDone <- err }()

	if a := await(t, "A", aDone); !errors.Is(a.err, ErrCounterHoldExpired) {
		t.Fatalf("A past its budget: %+v, want ErrCounterHoldExpired", a)
	}
	if err := await(t, "the neighbour", nDone); err != nil {
		t.Fatalf("the neighbour: %v", err)
	}
	waitUntil(t, "A's session holds no advisory lock", func() bool { return advisoryLocksOfPID(t, e.pool, pidA) == 0 })
}

// TestReserve_FailedReleaseClosesTheConnection — row 30b.
func TestReserve_FailedReleaseClosesTheConnection(t *testing.T) {
	e := newArbEnv(t)
	poolA := singleConnPool(t)
	key := ChildCounterKey(e.parent)

	var once sync.Once
	prev := counterUnlockSeam
	counterUnlockSeam = func(_ context.Context, name string) bool {
		failed := false
		if name == kName(key) {
			once.Do(func() { failed = true })
		}
		return !failed
	}
	t.Cleanup(func() { counterUnlockSeam = prev })

	entered, release := make(chan struct{}), make(chan struct{})
	aDone := make(chan rangeResult, 1)
	go func() {
		r, err := ReserveChildRange(context.Background(), poolA, e.pid, e.parent, 3,
			ReserveOptions{Budget: time.Minute, WhileHeld: heldSegment(entered, release)})
		aDone <- rangeResult{r, err}
	}()
	await(t, "A to hold its segment", entered)
	pidA := holderPID(t, e.pool, kName(key), "ExclusiveLock")

	nDone := make(chan error, 1)
	go func() { _, err := e.child(e.store, e.parent); nDone <- err }()
	waitUntil(t, "the neighbour waits for K", func() bool { _, w := advisoryLocksOf(t, e.pool, kName(key), "ShareLock"); return w == 1 })

	close(release)
	if a := await(t, "A", aDone); a.err != nil {
		t.Fatalf("A: %v (the range is committed; only its release fails)", a.err)
	}
	waitUntil(t, "A's backend is gone", func() bool { return !backendAlive(t, e.pool, pidA) })
	if err := await(t, "the neighbour", nDone); err != nil {
		t.Fatalf("the neighbour: %v", err)
	}
	for i := range 5 {
		var pid int32
		if err := poolA.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			t.Fatalf("acquisition %d: %v", i, err)
		}
		if pid == pidA {
			t.Fatalf("acquisition %d returned the connection whose lock was not released (%d)", i, pidA)
		}
	}
}

// TestReserve_FailedReleaseStaysInTheHoldTerm — row 30b, its bound: a
// release of K the server does not answer and the closing after it share
// one term, twice the budget from taking K (2·Lr ≤ L); neither gets a term
// of its own. The deadlines are read from the contexts, not from a clock.
func TestReserve_FailedReleaseStaysInTheHoldTerm(t *testing.T) {
	e := newArbEnv(t)
	poolA := singleConnPool(t)
	key := ChildCounterKey(e.parent)
	const budget = 300 * time.Millisecond

	var unlockEnd, closeEnd time.Time
	var unlockHasEnd, closeHasEnd bool
	prevUnlock, prevClose := counterUnlockSeam, counterCloseSeam
	counterUnlockSeam = func(ctx context.Context, name string) bool {
		if name != kName(key) {
			return true
		}
		unlockEnd, unlockHasEnd = ctx.Deadline()
		<-ctx.Done() // no answer within the term
		return false
	}
	counterCloseSeam = func(ctx context.Context) { closeEnd, closeHasEnd = ctx.Deadline() }
	t.Cleanup(func() { counterUnlockSeam, counterCloseSeam = prevUnlock, prevClose })

	var segmentEnd time.Time
	var segmentHasEnd bool
	r, err := ReserveChildRange(context.Background(), poolA, e.pid, e.parent, 3, ReserveOptions{
		Budget:    budget,
		WhileHeld: func(ctx context.Context) { segmentEnd, segmentHasEnd = ctx.Deadline() },
	})
	if err != nil {
		t.Fatalf("A: %v (the range is committed; only its release fails)", err)
	}
	if r.Last-r.First != 2 {
		t.Errorf("range %+v, want 3 values", r)
	}
	if !segmentHasEnd || !unlockHasEnd || !closeHasEnd {
		t.Fatalf("deadlines: segment %v, unlock %v, close %v — every step must be bounded", segmentHasEnd, unlockHasEnd, closeHasEnd)
	}
	if want := segmentEnd.Add(budget); !unlockEnd.Equal(want) {
		t.Errorf("the release of K ends at %v, want the end of the term %v (the transaction's end plus one budget)", unlockEnd, want)
	}
	if !closeEnd.Equal(unlockEnd) {
		t.Errorf("the closing ends at %v, want the same end of the term %v, not a term of its own", closeEnd, unlockEnd)
	}
}

// forcedRetry is a class-40 abort, as the retry loop sees a real one.
var forcedRetry = &pgconn.PgError{Code: pgSerializationFailure, Message: "forced by the test"}

// sharedKAttempts drives an ordinary create through retries while an
// importer waits for its counter. Every attempt reads from pg_locks the
// backend that holds K shared and records it, checks that the attempt runs
// on another backend (a connection of the main pool, not the one holding
// K) and that the importer still waits.
func sharedKAttempts(t *testing.T, e *arbEnv, key CounterKey, failFirst int, startImporter func()) *[]int32 {
	t.Helper()
	holders := &[]int32{}
	prev := counterAttemptSeam
	counterAttemptSeam = func(ctx context.Context, tx pgx.Tx, k CounterKey, attempt int) error {
		if k != key {
			return nil
		}
		if attempt == 1 {
			startImporter()
			waitUntil(t, "the importer waits for K", func() bool {
				_, w := advisoryLocksOf(t, e.pool, kName(key), "ExclusiveLock")
				return w == 1
			})
		}
		if g, _ := advisoryLocksOf(t, e.pool, kName(key), "ShareLock"); g != 1 {
			t.Errorf("attempt %d: K shared is granted %d times, want once", attempt, g)
		}
		holder := holderPID(t, e.pool, kName(key), "ShareLock")
		*holders = append(*holders, holder)
		var pid int32
		if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
			return err
		}
		if pid == holder {
			t.Errorf("attempt %d runs on backend %d, the holder of K shared: attempts belong to the main pool", attempt, pid)
		}
		if _, w := advisoryLocksOf(t, e.pool, kName(key), "ExclusiveLock"); w != 1 {
			t.Errorf("attempt %d: the importer no longer waits for K", attempt)
		}
		if attempt <= failFirst {
			return forcedRetry
		}
		return nil
	}
	t.Cleanup(func() { counterAttemptSeam = prev })
	return holders
}

// assertOneHolder — K shared stayed with one backend through every attempt
// and the rollbacks between them.
func assertOneHolder(t *testing.T, holders []int32, attempts int) {
	t.Helper()
	if len(holders) != attempts {
		t.Fatalf("%d attempts recorded, want %d", len(holders), attempts)
	}
	for i, h := range holders {
		if h != holders[0] {
			t.Errorf("attempt %d: K shared is held by backend %d, at attempt 1 by %d", i+1, h, holders[0])
		}
	}
}

// TestCreateIssue_SharedKOneHolder — row 31.
func TestCreateIssue_SharedKOneHolder(t *testing.T) {
	e := newArbEnv(t)
	key := ChildCounterKey(e.parent)
	const fail = 4 // fewer than createMaxAttempts
	importer := make(chan rangeResult, 1)
	importerPool := newTestPool(t)
	holders := sharedKAttempts(t, e, key, fail, func() {
		go func() {
			r, err := ReserveChildRange(context.Background(), importerPool, e.pid, e.parent, 3, longHold)
			importer <- rangeResult{r, err}
		}()
	})

	id, err := e.child(e.store, e.parent)
	if err != nil {
		t.Fatalf("the neighbour: %v", err)
	}
	assertOneHolder(t, *holders, fail+1)
	imp := await(t, "the importer", importer)
	if imp.err != nil {
		t.Fatalf("the importer: %v", imp.err)
	}
	if n := suffixOf(t, id, "."); n >= imp.r.First {
		t.Errorf("neighbour .%d, importer %v: the importer took K between the attempts", n, imp.r)
	}
}

// TestCreateEpic_SharedKOneHolder — row 31a.
func TestCreateEpic_SharedKOneHolder(t *testing.T) {
	e := newArbEnv(t)
	key := ProjectCounterKey(e.pid)
	const fail = 4 // fewer than epicCreateMaxAttempts
	importer := make(chan rangeResult, 1)
	importerPool := newTestPool(t)
	holders := sharedKAttempts(t, e, key, fail, func() {
		go func() {
			r, err := ReserveCounterRange(context.Background(), importerPool, e.pid, 3, longHold)
			importer <- rangeResult{r, err}
		}()
	})

	epic, _, err := e.store.CreateEpicWithChildren(context.Background(), e.pid, e.prefix, "counter",
		CreateIssueInput{Title: "epic", Type: "epic", Priority: 2},
		[]CreateIssueInput{{Title: "child", Type: "task", Priority: 2}},
		"human", e.user, e.actor)
	if err != nil {
		t.Fatalf("the epic: %v", err)
	}
	assertOneHolder(t, *holders, fail+1)
	imp := await(t, "the importer", importer)
	if imp.err != nil {
		t.Fatalf("the importer: %v", imp.err)
	}
	if n := suffixOf(t, epic.ID, "-"); n >= imp.r.First {
		t.Errorf("epic %s, importer %v: the importer took K between the attempts", epic.ID, imp.r)
	}
}

func insertBareIssue(ctx context.Context, tx pgx.Tx, id string, projectID, creator uuid.UUID) error {
	_, err := tx.Exec(ctx, `
INSERT INTO issues (id, project_id, version, title, description, type, priority, status, pinned,
                    source, design, acceptance_criteria, notes, created_by, created_at, updated_at, metadata)
VALUES ($1, $2, 1, 'new parent', '', 'task', 2, 'open', false, 'human', '', '', '', $3, now(), now(), '{}'::jsonb)`,
		id, projectID, creator)
	return err
}

// TestChildCounters_NewParentAndReservations — row 32.
func TestChildCounters_NewParentAndReservations(t *testing.T) {
	e := newArbEnv(t)
	ctx := context.Background()

	t.Run("a new parent's counter is set past its planned children", func(t *testing.T) {
		parent := e.prefix + "-910"
		const n = 3
		err := pgx.BeginTxFunc(ctx, e.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
			if err := insertBareIssue(ctx, tx, parent, e.pid, e.user); err != nil {
				return err
			}
			s, err := OccupiedChildSuffix(ctx, tx, parent)
			if err != nil {
				return err
			}
			return InitChildCounter(ctx, tx, parent, s+n)
		})
		if err != nil {
			t.Fatalf("the transaction of the parent: %v", err)
		}
		t.Cleanup(func() {
			_, _ = e.pool.Exec(ctx, `DELETE FROM issues WHERE id LIKE $1 || '.%'`, parent)
			_, _ = e.pool.Exec(ctx, `DELETE FROM issues WHERE id = $1`, parent)
		})
		id, err := e.child(e.store, parent)
		if err != nil || id != fmt.Sprintf("%s.%d", parent, n+1) {
			t.Fatalf("an ordinary child before the planned ones: %q, %v; want %s.%d", id, err, parent, n+1)
		}
		for k := 1; k <= n; k++ {
			p := parent
			if _, err := e.store.CreateIssue(ctx, e.pid, e.prefix, "counter", CreateIssueInput{
				Title: "planned", Type: "task", Priority: 2, ParentID: &p,
				Import: &ImportCreate{ImportID: "imp-ids", Status: StatusOpen, PresetID: fmt.Sprintf("%s.%d", parent, k)},
			}, e.user, e.actor); err != nil {
				t.Errorf("the planned child %s.%d: %v", parent, k, err)
			}
		}
	})

	t.Run("a rolled back parent leaves no issue and no counter", func(t *testing.T) {
		parent := e.prefix + "-911"
		rollback := errors.New("roll back")
		err := pgx.BeginTxFunc(ctx, e.pool, pgx.TxOptions{}, func(tx pgx.Tx) error {
			if err := insertBareIssue(ctx, tx, parent, e.pid, e.user); err != nil {
				return err
			}
			if err := InitChildCounter(ctx, tx, parent, 4); err != nil {
				return err
			}
			return rollback
		})
		if !errors.Is(err, rollback) {
			t.Fatalf("the transaction: %v", err)
		}
		var issues, counters int
		if err := e.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM issues WHERE id = $1), (SELECT count(*) FROM child_counters WHERE parent_id = $1)`,
			parent).Scan(&issues, &counters); err != nil {
			t.Fatal(err)
		}
		if issues != 0 || counters != 0 {
			t.Errorf("after the rollback: %d issues, %d counter rows; want none", issues, counters)
		}
	})

	t.Run("the first reservation under an existing parent creates its counter", func(t *testing.T) {
		parent := e.prefix + "-912"
		seedIssue(t, e.pool, e.pid, e.user, parent, "existing parent")
		r, err := ReserveChildRange(ctx, e.pool, e.pid, parent, 3, longHold)
		if err != nil || r != (IDRange{First: 1, Last: 3}) {
			t.Fatalf("reservation: %v, %v; want 1..3", r, err)
		}
		t.Cleanup(func() { _, _ = e.pool.Exec(ctx, `DELETE FROM issues WHERE id LIKE $1 || '.%'`, parent) })
		if id, err := e.child(e.store, parent); err != nil || id != parent+".4" {
			t.Errorf("the next ordinary child: %q, %v; want %s.4", id, err, parent)
		}
	})

	t.Run("parallel reservations do not overlap", func(t *testing.T) {
		const workers, n = 8, 3
		results := make(chan rangeResult, workers)
		for range workers {
			go func() {
				r, err := ReserveCounterRange(ctx, e.pool, e.pid, n, longHold)
				results <- rangeResult{r, err}
			}()
		}
		var got []IDRange
		for range workers {
			res := await(t, "a reservation", results)
			if res.err != nil {
				t.Fatalf("reservation: %v", res.err)
			}
			got = append(got, res.r)
		}
		sort.Slice(got, func(i, j int) bool { return got[i].First < got[j].First })
		for i, r := range got {
			if r.Last-r.First+1 != n {
				t.Errorf("range %v is not %d long", r, n)
			}
			if i > 0 && r.First <= got[i-1].Last {
				t.Errorf("ranges %v and %v overlap", got[i-1], r)
			}
		}
	})
}

// TestReserve_CounterSkipsTakenIDsEverywhere — a counter range starts past
// every canonical prefix-N any issue holds, in any project and over the
// whole range of the counter; an id with leading zeros is not a number of
// the counter; a range past the largest counter value is refused; an
// ordinary create after a reservation takes the next number.
func TestReserve_CounterSkipsTakenIDsEverywhere(t *testing.T) {
	e := newArbEnv(t)
	ctx := context.Background()
	q, qp := e.project()
	other, _ := e.project()
	var c int
	if err := e.pool.QueryRow(ctx, `SELECT counter FROM project_counters WHERE project_id = $1`, q).Scan(&c); err != nil {
		t.Fatal(err)
	}
	create := func(cell string) string {
		t.Helper()
		dto, err := e.store.CreateIssue(ctx, q, qp, "counter",
			CreateIssueInput{Title: "ordinary", Type: "task", Priority: 2}, e.user, e.actor)
		if err != nil {
			t.Fatalf("%s: the ordinary create: %v", cell, err)
		}
		return dto.ID
	}
	reserve := func(cell string, n int) IDRange {
		t.Helper()
		r, err := ReserveCounterRange(ctx, e.pool, q, n, longHold)
		if err != nil {
			t.Fatalf("%s: reserve: %v", cell, err)
		}
		return r
	}

	// The next number of q is held by an issue of another project; a
	// number with a leading zero far ahead is not a number of the counter.
	seedIssue(t, e.pool, other, e.user, fmt.Sprintf("%s-%d", qp, c+1), "the next number, in another project")
	seedIssue(t, e.pool, other, e.user, fmt.Sprintf("%s-0%d", qp, c+50), "a leading zero")
	if r := reserve("past another project", 2); r.First != c+2 || r.Last != c+3 {
		t.Errorf("the range %+v, want %d..%d: past %s-%d of another project, not past %s-0%d", r, c+2, c+3, qp, c+1, qp, c+50)
	}
	if id, want := create("after the range"), fmt.Sprintf("%s-%d", qp, c+4); id != want {
		t.Errorf("the ordinary create after the range got %s, want %s", id, want)
	}

	// A ten-digit number is a number of the counter.
	seedIssue(t, e.pool, other, e.user, qp+"-2000000000", "ten digits")
	if r := reserve("past ten digits", 1); r.First != 2000000001 || r.Last != 2000000001 {
		t.Errorf("the range %+v, want 2000000001", r)
	}
	if id, want := create("after ten digits"), qp+"-2000000002"; id != want {
		t.Errorf("the ordinary create got %s, want %s", id, want)
	}

	// The range must fit the counter: past its largest value it is refused
	// and the counter does not move.
	seedIssue(t, e.pool, other, e.user, qp+"-2147483646", "the value before the largest")
	if _, err := ReserveCounterRange(ctx, e.pool, q, 2, longHold); !errors.Is(err, ErrCounterRangeExhausted) {
		t.Errorf("a range past the largest counter value: %v, want ErrCounterRangeExhausted", err)
	}
	if r := reserve("the last value", 1); r.First != 2147483647 || r.Last != 2147483647 {
		t.Errorf("the range %+v, want the largest counter value 2147483647", r)
	}
}
