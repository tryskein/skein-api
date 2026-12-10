package issues

// retry.go — arbitration of the id counters between ordinary creates and the
// issue-tree import (NFR L, FR-012).
//
// Four advisory keys, all session-level, all on a connection pinned for
// the operation:
//
//   - K, the counter itself: project_counters of a project or child_counters
//     of a parent. An ordinary create (CreateIssue, CreateEpicWithChildren)
//     holds it SHARED for the whole operation, every attempt of its retry
//     loop included, on a connection of the pool of counter-lock
//     connections while the attempts run on the main pool; an importer
//     holds it EXCLUSIVE only for the one short transaction that advances
//     the counter by a range.
//   - C, the turn of the ordinary creates of one counter: a create takes it
//     EXCLUSIVE on the same connection right after K and holds it for its
//     whole retry loop. Every create advances the one counter row, so of
//     two SERIALIZABLE transactions of one counter that overlap, one is
//     aborted (40001); taken before the first attempt begins, C lets each
//     create begin after the one before it has committed, so the creates
//     of one counter wait for each other instead of aborting each other
//     until their attempts run out. Only creates take C, always while
//     holding K, and never wait for K holding it.
//   - Q, the queue of importers of one counter: at most one importer stands
//     at K, so an ordinary create that asks for K while an importer holds it
//     is next in line, ahead of any other importer.
//   - P, the target project of the import: at most one importer of a
//     project holds a segment at a time.
//
// Every importer takes them in the order P → Q → K and releases them in the
// order K → Q → P, so they cannot deadlock. The importer's hold of K is one
// term of twice its budget Lr (2·Lr ≤ L) from taking K: the transaction that
// advances the counter runs within the budget, its statements bounded on
// the server by the same budget, and the release of K — and, when that
// fails, the closing of the connection — gets only what is left of the
// term, never a term of its own. The release runs in a defer, under a
// context detached from the caller's, on error and cancellation too; a
// connection a lock may be left on is closed and never returns to the pool.
// The server drops the session locks of a closed connection when it reads
// the close: the connection is then idle or in a statement the budget ends.
// An ordinary create therefore waits for K at most L, plus that reaction
// of the server when a release fails, whatever the number of imports; for
// C it waits for the creates of its counter ahead of it, as it waited for
// their commits when it was aborted and retried behind them.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/signals"
)

// CounterKey names one id counter: the project counter of a project or the
// child counter of a parent issue. The empty key is "no counter" (custom
// and hash ids, ids issued in advance).
type CounterKey string

// ProjectCounterKey is the key of project_counters of projectID.
func ProjectCounterKey(projectID uuid.UUID) CounterKey {
	return CounterKey("project:" + projectID.String())
}

// ChildCounterKey is the key of child_counters of parentID.
func ChildCounterKey(parentID string) CounterKey {
	return CounterKey("child:" + parentID)
}

// LockName is the name of the counter's advisory lock K, the argument of
// hashtextextended: how pg_locks is matched to the counter when its waits
// are observed.
func (k CounterKey) LockName() string { return advisoryCounter + string(k) }

// The advisory key namespaces (hashtextextended of the prefixed name, the
// form the other advisory locks of this code base use).
const (
	advisoryCounter       = "skein.id_counter:"
	advisoryCounterCreate = "skein.id_counter_create:"
	advisoryCounterQueue  = "skein.id_counter_queue:"
	advisoryImportTarget  = "skein.import_project:"
)

// counterReleaseTimeout bounds the release of a session lock while no
// importer holds K on the connection (Q, P, a create's shared K) and the
// closing of such a connection; past it the connection is closed instead.
// While an importer holds K, its hold term bounds both (sessionLocks.holdEnd).
const counterReleaseTimeout = 2 * time.Second

// ErrCounterHoldExpired — the importer held a counter longer than its
// budget; the range was not reserved and the counter is free again.
var ErrCounterHoldExpired = errors.New("counter_hold_expired: the counter was held past the budget; nothing was reserved")

// Test seams; nil in production, assigned only by tests of this package,
// which restore the previous value.
var (
	// counterAttemptSeam runs at the start of every attempt of an ordinary
	// create holding K shared; an error it returns is the attempt's error.
	counterAttemptSeam func(ctx context.Context, tx pgx.Tx, key CounterKey, attempt int) error
	// counterUnlockSeam replaces the answer of one advisory unlock: false
	// makes the release fail. It runs under the release's context and may
	// wait on it, as an unlock the server does not answer does.
	counterUnlockSeam func(ctx context.Context, name string) bool
	// counterCloseSeam observes the context a connection is closed under.
	counterCloseSeam func(ctx context.Context)
	// counterHeldSeam runs when an ordinary create has been granted K
	// shared, before its first attempt; overflow tells its path.
	counterHeldSeam func(ctx context.Context, key CounterKey, overflow bool)
)

// createCounterKey is the counter an ordinary create takes its id from, as
// createIssueInTx chooses it: the parent's child counter, the project
// counter in counter mode, none for custom and hash ids or an id issued in
// advance.
func createCounterKey(projectID uuid.UUID, defaultIDMode string, input *CreateIssueInput) CounterKey {
	if importPresetID(input) != "" {
		return ""
	}
	if input.ParentID != nil && *input.ParentID != "" {
		return ChildCounterKey(*input.ParentID)
	}
	switch defaultIDMode {
	case "custom", "hash":
		return ""
	}
	return ProjectCounterKey(projectID)
}

// sessionLocks is a pinned connection and the advisory locks taken on it,
// in order.
type sessionLocks struct {
	conn  *pgxpool.Conn
	held  []sessionLock
	close bool // set when a lock may be left on the connection
	// holdEnd, when set, ends an importer's term on K, held at
	// held[holdAt]: the release of K and the closing of a connection K may
	// be left on finish by it. Cleared once K is released.
	holdEnd time.Time
	holdAt  int
}

// releaseContext is the context one release step runs under: detached from
// the caller's, ending with the hold term while an importer's K may be on
// the connection, else after counterReleaseTimeout.
func (l *sessionLocks) releaseContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if !l.holdEnd.IsZero() {
		return context.WithDeadline(context.WithoutCancel(ctx), l.holdEnd)
	}
	return context.WithTimeout(context.WithoutCancel(ctx), counterReleaseTimeout)
}

type sessionLock struct {
	name   string
	shared bool
}

func acquirePinned(ctx context.Context, pool *pgxpool.Pool) (*sessionLocks, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquiring a connection for the counter: %w", err)
	}
	return &sessionLocks{conn: conn}, nil
}

// lock takes one session lock, waiting as long as ctx allows. A failed
// wait marks the connection to be closed: whether the server granted the
// lock as the wait was cancelled cannot be told from here.
func (l *sessionLocks) lock(ctx context.Context, name string, shared bool) error {
	fn := "pg_advisory_lock"
	if shared {
		fn = "pg_advisory_lock_shared"
	}
	if _, err := l.conn.Exec(ctx, `SELECT `+fn+`(hashtextextended($1, 0))`, name); err != nil {
		l.close = true
		return fmt.Errorf("waiting for %s: %w", name, err)
	}
	l.held = append(l.held, sessionLock{name: name, shared: shared})
	return nil
}

// unlockLast releases the most recent lock. A failed release marks the
// connection to be closed and returns false.
func (l *sessionLocks) unlockLast(ctx context.Context) bool {
	if len(l.held) == 0 {
		return true
	}
	last := l.held[len(l.held)-1]
	l.held = l.held[:len(l.held)-1]
	if l.close {
		return false
	}
	fn := "pg_advisory_unlock"
	if last.shared {
		fn = "pg_advisory_unlock_shared"
	}
	rctx, cancel := l.releaseContext(ctx)
	defer cancel()
	var ok bool
	if err := l.conn.QueryRow(rctx, `SELECT `+fn+`(hashtextextended($1, 0))`, last.name).Scan(&ok); err != nil {
		ok = false
	}
	if counterUnlockSeam != nil {
		ok = ok && counterUnlockSeam(rctx, last.name)
	}
	if !ok {
		l.close = true
		return false
	}
	if !l.holdEnd.IsZero() && len(l.held) <= l.holdAt {
		l.holdEnd = time.Time{}
	}
	return true
}

// release drops every lock still held, newest first, and gives the
// connection back — or closes it when any lock may be left on it. A failed
// release of an importer's K leaves the closing only the rest of its term.
func (l *sessionLocks) release(ctx context.Context) {
	for len(l.held) > 0 {
		l.unlockLast(ctx)
	}
	if l.close {
		cctx, cancel := l.releaseContext(ctx)
		if counterCloseSeam != nil {
			counterCloseSeam(cctx)
		}
		_ = l.conn.Conn().Close(cctx)
		cancel()
	}
	l.conn.Release()
}

// withCounterShared runs the retry loop of an ordinary create holding its
// counter shared, in a slot of the counted creates of the store's main pool
// (counter_locks.go), taken under the caller's deadline before any
// connection:
//
//   - in a lock slot, K shared is held on a connection of the pool of
//     counter-lock connections until the loop is over, while every attempt
//     — begin, statements, commit or rollback, the signals after the
//     commit — runs on a connection of the main pool, as the loop does
//     without K. Waiting for K holds no connection of the main pool;
//   - in an overflow slot, K shared is held on a connection of the main
//     pool and every attempt runs on that connection.
//
// Holding K, the create takes C, the turn of the creates of its counter, on
// the same connection, and holds it as long as K: the creates of one counter
// run their retry loops one after another, waiting for C where they wait
// for K. K and C are held until the retry loop is over: the work after the
// commit (afterCommit, the read back) runs without them. The connection is
// released before the slot. An importer asking for K exclusively waits for the
// create. A create that has queued for K while an importer holds it waits
// at most the importer's hold, L, on either path; what comes before the
// queue — the slot, and on the overflow path a connection of the main
// pool — is waited for under the caller's deadline. Without a counter it
// is the ordinary loop on the pool.
func (s *Store) withCounterShared(ctx context.Context, key CounterKey, op string, attempts int, fn func(tx pgx.Tx) error) error {
	if key == "" {
		return s.withSerializableRetry(ctx, op, attempts, fn)
	}
	cl, err := s.counterLocks(ctx)
	if err != nil {
		return err
	}
	slot, err := cl.take(ctx)
	if err != nil {
		return err
	}
	defer slot.release()
	pool, attemptsOn := cl.pool, signals.TxBeginner(s.pool)
	if slot.overflow {
		pool = s.pool
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquiring a connection for the counter: %w", err)
	}
	locks := &sessionLocks{conn: conn}
	defer locks.release(ctx)
	if slot.overflow {
		attemptsOn = conn
	}
	if err := locks.lock(ctx, advisoryCounter+string(key), true); err != nil {
		return err
	}
	// C after K: the creates of one counter take turns, each beginning
	// its first attempt after the one before it has ended.
	if err := locks.lock(ctx, advisoryCounterCreate+string(key), false); err != nil {
		return err
	}
	if counterHeldSeam != nil {
		counterHeldSeam(ctx, key, slot.overflow)
	}
	attempt := 0
	return retrySerializable(ctx, attemptsOn, op, attempts, func(tx pgx.Tx) error {
		attempt++
		if counterAttemptSeam != nil {
			if err := counterAttemptSeam(ctx, tx, key, attempt); err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

// IDRange is a range of counter values an importer reserved: First … Last.
type IDRange struct{ First, Last int }

// ReserveOptions bound and observe one reservation.
type ReserveOptions struct {
	// Budget is Lr: from taking K, the transaction that advances the
	// counter ends within it, or the reservation ends with
	// ErrCounterHoldExpired. The whole hold of K — that transaction, the
	// release of K and, when the release fails, the closing of the
	// connection — ends within twice the budget (≤ L).
	Budget time.Duration
	// WhileHeld, when set, runs with K held, before the counter moves,
	// under the budget's context. It observes the segment (instrumentation
	// and tests hold it open with it); the importer passes nil.
	WhileHeld func(ctx context.Context)
}

// ReserveCounterRange reserves n values of the project counter of
// projectID for an import into that project: the counter moves past them,
// and the ids prefix-First … prefix-Last are the import's to insert.
// Values a failed import does not use stay unused (gaps are allowed). The
// range starts past the counter and past every number any issue already
// holds as the canonical prefix-N — ids are unique across projects, and an
// id given explicitly (idMode=custom) does not move the counter — so no
// value of the range is taken. A range that would pass the largest counter
// value is ErrCounterRangeExhausted.
func ReserveCounterRange(ctx context.Context, pool *pgxpool.Pool, projectID uuid.UUID, n int, opts ReserveOptions) (IDRange, error) {
	return reserveRange(ctx, pool, projectID, ProjectCounterKey(projectID), n, opts,
		func(ctx context.Context, tx pgx.Tx) (int, error) {
			var prefix string
			err := tx.QueryRow(ctx, `SELECT id_prefix FROM projects WHERE id = $1`, projectID).Scan(&prefix)
			if err != nil {
				return 0, fmt.Errorf("reading the prefix of project %s: %w", projectID, err)
			}
			var last int
			err = tx.QueryRow(ctx, `
WITH taken AS (
    SELECT COALESCE(MAX(v), 0) AS max_taken
      FROM (SELECT CAST(substring(id from $3) AS bigint) AS v FROM issues WHERE id ~ $3) n
     WHERE v <= $4
)
UPDATE project_counters SET counter = GREATEST(counter, (SELECT max_taken FROM taken)) + $2
 WHERE project_id = $1 AND GREATEST(counter, (SELECT max_taken FROM taken)) + $2 <= $4
RETURNING counter`,
				projectID, n, counterSuffixRegex(prefix), int64(math.MaxInt32)).Scan(&last)
			if !errors.Is(err, pgx.ErrNoRows) {
				return last, err
			}
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM project_counters WHERE project_id = $1)`,
				projectID).Scan(&exists); err != nil {
				return 0, fmt.Errorf("reading the counter of project %s: %w", projectID, err)
			}
			if !exists {
				return 0, ErrCounterNotInitialised
			}
			return 0, ErrCounterRangeExhausted
		})
}

// counterSuffixRegex matches an id prefix-N as the counter writes it — N
// without leading zeros, of at most ten digits — and captures N; the
// caller drops the numbers past the largest counter value.
func counterSuffixRegex(prefix string) string {
	return "^" + regexpEscape(prefix) + `-([1-9][0-9]{0,9})$`
}

// ErrCounterRangeExhausted — the project counter has no room for the
// range: it would pass the largest value of the counter.
var ErrCounterRangeExhausted = errors.New("the project counter has no room for the reserved range")

// ReserveChildRange reserves n child suffixes of the existing issue
// parentID for an import into targetProject (the parent may live in
// another project of the space): parentID.First … parentID.Last. The
// counter is reconciled with the children that exist, as nextChildID does,
// and created when the parent has none.
func ReserveChildRange(ctx context.Context, pool *pgxpool.Pool, targetProject uuid.UUID, parentID string, n int, opts ReserveOptions) (IDRange, error) {
	return reserveRange(ctx, pool, targetProject, ChildCounterKey(parentID), n, opts,
		func(ctx context.Context, tx pgx.Tx) (int, error) {
			var last int
			err := tx.QueryRow(ctx, `
WITH children AS (
    SELECT COALESCE(MAX(CAST(substring(id from $3) AS int)), 0) AS max_existing
      FROM issues WHERE id ~ $3
)
INSERT INTO child_counters (parent_id, last_child)
VALUES ($1, (SELECT max_existing FROM children) + $2)
ON CONFLICT (parent_id) DO UPDATE
   SET last_child = GREATEST(child_counters.last_child, (SELECT max_existing FROM children)) + $2
RETURNING last_child`, parentID, n, childSuffixRegex(parentID)).Scan(&last)
			return last, err
		})
}

// reserveRange is the importer's side of the protocol: P, Q, K on a pinned
// connection, then one short transaction under the budget, then K, Q, P
// released.
func reserveRange(ctx context.Context, pool *pgxpool.Pool, targetProject uuid.UUID, key CounterKey, n int,
	opts ReserveOptions, advance func(ctx context.Context, tx pgx.Tx) (int, error),
) (IDRange, error) {
	budget := opts.Budget
	if budget <= 0 {
		return IDRange{}, fmt.Errorf("reserving values of %s: the budget must be positive", key)
	}
	if n <= 0 {
		return IDRange{}, fmt.Errorf("reserving %d values of %s: the count must be positive", n, key)
	}
	locks, err := acquirePinned(ctx, pool)
	if err != nil {
		return IDRange{}, err
	}
	defer locks.release(ctx)
	if err := locks.lock(ctx, advisoryImportTarget+targetProject.String(), false); err != nil {
		return IDRange{}, err
	}
	if err := locks.lock(ctx, advisoryCounterQueue+string(key), false); err != nil {
		return IDRange{}, err
	}
	// The term on K starts when K is granted. A wait for K that fails may
	// have been granted as it ended, so its closing is bounded the same way.
	locks.holdAt = len(locks.held)
	err = locks.lock(ctx, advisoryCounter+string(key), false)
	taken := time.Now()
	locks.holdEnd = taken.Add(2 * budget)
	if err != nil {
		return IDRange{}, err
	}

	bctx, cancel := context.WithDeadline(ctx, taken.Add(budget))
	defer cancel()
	if opts.WhileHeld != nil {
		opts.WhileHeld(bctx)
	}
	// A hold that ended before the transaction began leaves nothing in
	// flight: the locks are released as usual and the connection goes back
	// to the pool. Beginning anyway would fail, and pgx closes a connection
	// whose begin fails.
	if bctx.Err() != nil {
		if err := ctx.Err(); err != nil {
			return IDRange{}, fmt.Errorf("reserving %d values of %s: %w", n, key, err)
		}
		return IDRange{}, ErrCounterHoldExpired
	}
	var last int
	err = pgx.BeginTxFunc(bctx, locks.conn, pgx.TxOptions{}, func(tx pgx.Tx) error {
		// The server ends the statements by the budget too, so a connection
		// closed past it is not left in one.
		ms := max(time.Until(taken.Add(budget)).Milliseconds(), 1)
		for _, setting := range []string{"lock_timeout", "statement_timeout"} {
			if _, err := tx.Exec(bctx, fmt.Sprintf(`SET LOCAL %s = %d`, setting, ms)); err != nil {
				return err
			}
		}
		var aerr error
		last, aerr = advance(bctx, tx)
		return aerr
	})
	if err != nil {
		if ctx.Err() == nil && (errors.Is(bctx.Err(), context.DeadlineExceeded) || isTimeoutError(err)) {
			// The budget, not the caller, ended the hold. The connection
			// may be mid-statement: never give it back with K on it.
			locks.close = true
			return IDRange{}, ErrCounterHoldExpired
		}
		return IDRange{}, fmt.Errorf("reserving %d values of %s: %w", n, key, err)
	}
	// Release K at once: the rest of the segment does not need it.
	locks.unlockLast(ctx)
	return IDRange{First: last - n + 1, Last: last}, nil
}

// isTimeoutError tells the server's lock_timeout and statement_timeout.
func isTimeoutError(err error) bool {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		switch pgErr.SQLState() {
		case "55P03", "57014":
			return true
		}
	}
	return false
}

// InitChildCounter sets the child counter of parentID to at least last: the
// transaction that inserted the parent calls it with s + N, so the N
// children the import planned (parentID.(s+1) … parentID.(s+N)) are taken
// and the next ordinary child gets parentID.(s+N+1). The row cannot exist
// before the parent (child_counters references issues); it commits or
// rolls back with the parent.
func InitChildCounter(ctx context.Context, tx pgx.Tx, parentID string, last int) error {
	if _, err := tx.Exec(ctx, `
INSERT INTO child_counters (parent_id, last_child) VALUES ($1, $2)
ON CONFLICT (parent_id) DO UPDATE SET last_child = GREATEST(child_counters.last_child, EXCLUDED.last_child)`,
		parentID, last); err != nil {
		return fmt.Errorf("initialising the child counter of %s: %w", parentID, err)
	}
	return nil
}

// OccupiedChildSuffix is the highest child suffix taken under parentID, as
// nextChildID reconciles it: the stored counter or the highest existing
// child, whichever is larger. Nothing is written.
func OccupiedChildSuffix(ctx context.Context, tx pgx.Tx, parentID string) (int, error) {
	var s int
	err := tx.QueryRow(ctx, `
SELECT GREATEST(
    COALESCE((SELECT last_child FROM child_counters WHERE parent_id = $1), 0),
    COALESCE((SELECT MAX(CAST(substring(id from $2) AS int)) FROM issues WHERE id ~ $2), 0))`,
		parentID, childSuffixRegex(parentID)).Scan(&s)
	if err != nil {
		return 0, fmt.Errorf("reading the occupied child suffix of %s: %w", parentID, err)
	}
	return s, nil
}

// NewHashID draws one hash id of the project prefix, as nextHashID does,
// without probing: the import plans its hash ids up front, and a
// collision is the unique violation of its insert.
func NewHashID(prefix string) (string, error) {
	suffix, err := randomHashSuffix(hashSuffixLength)
	if err != nil {
		return "", fmt.Errorf("generating hash suffix: %w", err)
	}
	return prefix + "-" + suffix, nil
}

func childSuffixRegex(parentID string) string {
	return "^" + regexpEscape(parentID) + `\.(\d+)$`
}
