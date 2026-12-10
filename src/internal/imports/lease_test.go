package imports

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	natsserver "github.com/nats-io/nats-server/v2/test"
	"github.com/nats-io/nats.go"

	"skein-api/internal/authz"
	"skein-api/internal/errcode"
	"skein-api/internal/outbox"
	"skein-api/internal/push"
)

// shortLease shortens the lease term for the test, so several terms pass
// in seconds.
func shortLease(t *testing.T) {
	setSeam(t, &leaseTerm, 1500*time.Millisecond)
}

// stallPulse skips every renewal of record's lease.
func stallPulse(t *testing.T, record *uuid.UUID) {
	var mu sync.Mutex
	setSeam(t, &pulseSeam, func(id uuid.UUID) bool {
		mu.Lock()
		defer mu.Unlock()
		return id != *record
	})
}

// leaseExpired tells, by the database clock, that the stored lease of
// record has expired (or is gone).
func (e *xEnv) leaseExpired(record uuid.UUID) bool {
	return countOf(e.t, e.pool, `SELECT count(*) FROM import_leases WHERE import_record_id = $1 AND expires_at > clock_timestamp()`, record) == 0
}

// waitingLocks counts the backends waiting for a row or transaction lock.
func (e *xEnv) waitingLocks() int {
	return countOf(e.t, e.pool, `SELECT count(*) FROM pg_locks WHERE NOT granted AND locktype IN ('transactionid', 'tuple')`)
}

// pushSender records the pushes sent.
type pushSender struct {
	mu   sync.Mutex
	sent []sentTo
}

type sentTo struct {
	endpoint string
	payload  []byte
}

func (s *pushSender) Enabled() bool { return true }
func (s *pushSender) Send(_ context.Context, sub push.Subscription, payload []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sent = append(s.sent, sentTo{endpoint: sub.Endpoint, payload: slices.Clone(payload)})
	return nil
}

func (s *pushSender) summaries() []sentTo {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []sentTo
	for _, p := range s.sent {
		if bytes.Contains(p.payload, []byte(`"import_summary"`)) {
			out = append(out, p)
		}
	}
	return out
}

// devices gives one user two devices and nobody else any.
type devices struct{ user uuid.UUID }

func (d devices) ListDeliverableForUser(_ context.Context, userID uuid.UUID) ([]push.Subscription, error) {
	if userID != d.user {
		return nil, nil
	}
	return []push.Subscription{
		{ID: uuid.Must(uuid.NewRandom()), UserID: userID, Endpoint: "https://push.invalid/1", P256dh: "k1", Auth: "a1"},
		{ID: uuid.Must(uuid.NewRandom()), UserID: userID, Endpoint: "https://push.invalid/2", P256dh: "k2", Auth: "a2"},
	}, nil
}

// TestLease_NoClientCall — matrix row 66 (SC-021 1–3).
func TestLease_NoClientCall(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()

	t.Run("(1) death right after the commit", func(t *testing.T) {
		var bobName string
		if err := e.pool.QueryRow(ctx, `SELECT username FROM users WHERE id = $1`, e.bob).Scan(&bobName); err != nil {
			t.Fatal(err)
		}
		dead := make(chan struct{})
		t.Cleanup(func() { close(dead) })
		committed := make(chan struct{})
		setSeam(t, &allCommitSeam, func(uuid.UUID) {
			closeOnce(committed)
			<-dead
		})
		data := tree("x66-1", e.p, "", []string{it("a", `"assignee":`+quote(bobName)), it("b", `"parent":"a","assignee":`+quote(bobName))}, nil)
		out := e.accept(data)
		_ = e.x.Start(e.ctx, out)
		select {
		case <-committed:
		case <-time.After(60 * time.Second):
			t.Fatal("the import never committed")
		}
		if s := e.state(out.RecordID); s != RecordSucceeded {
			t.Fatalf("the record is %s after the commit, want succeeded", s)
		}
		var snap uuid.UUID
		if err := e.pool.QueryRow(ctx, `SELECT id FROM import_result_snapshots WHERE import_record_id = $1`, out.RecordID).Scan(&snap); err != nil {
			t.Fatal(err)
		}
		results := &Results{Pool: e.pool, LinkTTL: time.Minute}
		if _, err := results.Issue(ctx, ResultSource{SnapshotID: snap}, Reader{UserID: e.alice, Scope: authz.ForUser(e.alice)}); err != nil {
			t.Errorf("the result file is not given: %v", err)
		}

		opts := natsserver.DefaultTestOptions
		opts.Port = -1
		opts.NoLog = true
		srv := natsserver.RunServer(&opts)
		t.Cleanup(srv.Shutdown)
		nc, err := nats.Connect(srv.ClientURL())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(nc.Close)
		sub, err := nc.SubscribeSync(fmt.Sprintf("skein.events.project.%s.>", e.p))
		if err != nil {
			t.Fatal(err)
		}
		if err := nc.Flush(); err != nil {
			t.Fatal(err)
		}
		sender := &pushSender{}
		runCtx, stop := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = outbox.New(e.pool, nc, outbox.Options{BatchSize: 500, PollInterval: 20 * time.Millisecond}).Run(runCtx)
		}()
		go func() {
			defer wg.Done()
			_ = outbox.NewPushRunner(e.pool, sender, devices{user: e.bob}, "https://app.invalid",
				outbox.PushOptions{PollInterval: 20 * time.Millisecond}).Run(runCtx)
		}()
		defer func() {
			stop()
			wg.Wait()
		}()

		completed := 0
		deadline := time.Now().Add(60 * time.Second)
		for completed == 0 {
			msg, err := sub.NextMsg(time.Until(deadline))
			if err != nil {
				t.Fatalf("no import.completed of the record was published: %v", err)
			}
			var env outbox.Envelope
			if err := json.Unmarshal(msg.Data, &env); err != nil {
				t.Fatal(err)
			}
			if env.EventType == "import.completed" && bytes.Contains(msg.Data, []byte(out.RecordID.String())) {
				completed++
			}
		}
		eventually(t, "a summary sent to each of bob's devices", func() bool { return len(sender.summaries()) >= 2 })
		time.Sleep(500 * time.Millisecond)
		got := sender.summaries()
		if len(got) != 2 || got[0].endpoint == got[1].endpoint {
			t.Errorf("summaries sent: %d (%v), want one per device", len(got), got)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM events WHERE type = 'import.completed' AND new_data->>'recordId' = $1`, out.RecordID.String()); n != 1 {
			t.Errorf("%d import.completed events, want 1", n)
		}
	})

	t.Run("(2) a live executor that lost its lease", func(t *testing.T) {
		shortLease(t)
		var first uuid.UUID
		stallPulse(t, &first)
		expired, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		setSeam(t, &allWritesSeam, func(_ context.Context, record uuid.UUID) error {
			if record != first {
				return nil
			}
			once.Do(func() {
				eventually(t, "the lease of the first executor expired", func() bool { return e.leaseExpired(record) })
				close(expired)
				<-release
			})
			return nil
		})
		data := tree("x66-2", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil)
		out := e.accept(data)
		first = out.RecordID
		old := e.x.Start(e.ctx, out)
		select {
		case <-expired:
		case <-time.After(60 * time.Second):
			t.Fatal("the lease never expired")
		}
		ended, err := JanitorPass(ctx, e.pool)
		if err != nil || !slices.Contains(ended, first) {
			t.Fatalf("the janitor ended %v (%v), want the record of the stalled executor", ended, err)
		}
		if s := e.state(first); s != RecordFailed {
			t.Fatalf("the record is %s after the janitor", s)
		}
		again, res := e.execute(data)
		if res.State != ResultSucceeded || again.RecordID == first {
			t.Fatalf("the new attempt ended %+v", res)
		}
		close(release)
		if res := e.wait(old); !res.Lost {
			t.Errorf("the old executor ended %+v, want lost", res)
		}
		if ids := e.imported("x66-2"); len(ids) != 2 {
			t.Errorf("the project has %v of the import, want one tree of 2", ids)
		}
		if s := e.state(first); s != RecordFailed {
			t.Errorf("the old record became %s", s)
		}
	})

	t.Run("(3) the executors stop during all", func(t *testing.T) {
		held := make(chan struct{})
		setSeam(t, &allWritesSeam, func(ctx context.Context, _ uuid.UUID) error {
			closeOnce(held)
			<-ctx.Done()
			return ctx.Err()
		})
		out := e.accept(tree("x66-3", e.p, "", []string{it("a", "")}, nil))
		ex := e.x.Start(e.ctx, out)
		select {
		case <-held:
		case <-time.After(60 * time.Second):
			t.Fatal("the writes were never held")
		}
		began := time.Now()
		sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := e.x.Stop(sctx); err != nil {
			t.Fatal(err)
		}
		if s := e.state(out.RecordID); s != RecordFailed {
			t.Errorf("the record is %s when Stop returns, want failed", s)
		}
		if took := time.Since(began); took >= LeaseTerm {
			t.Errorf("Stop took %v: it waited for the lease", took)
		}
		if res := ex.Result(); res.State != ResultFailed || res.Code != errcode.ImportFailed.String() {
			t.Errorf("the execution ended %+v", res)
		}
	})
}

// TestLease_ThreeWindows — matrix row 67 (ADR-2, INV-31, OST-3-4).
func TestLease_ThreeWindows(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	shortLease(t)
	var record uuid.UUID
	stallPulse(t, &record)

	t.Run("before the fence", func(t *testing.T) {
		setSeam(t, &allWritesSeam, func(_ context.Context, id uuid.UUID) error {
			eventually(t, "the lease expired before the fence", func() bool { return e.leaseExpired(id) })
			return nil
		})
		out := e.accept(tree("x67-1", e.p, "", []string{it("a", "")}, nil))
		record = out.RecordID
		if res := e.wait(e.x.Start(e.ctx, out)); !res.Lost {
			t.Fatalf("the executor ended %+v, want lost (no commit)", res)
		}
		if s := e.state(record); s != RecordRunning {
			t.Fatalf("the record is %s, want still running", s)
		}
		if ids := e.imported("x67-1"); len(ids) != 0 {
			t.Errorf("the fenced pass wrote %v", ids)
		}
		const failedSeries = "skein_import_outcomes_total{outcome=failed}"
		before, _ := scrapeImports(t)
		ended, err := JanitorPass(ctx, e.pool)
		if err != nil || !slices.Contains(ended, record) {
			t.Fatalf("the janitor ended %v (%v)", ended, err)
		}
		after, _ := scrapeImports(t)
		if got := after[failedSeries] - before[failedSeries]; got != 1 {
			t.Errorf("the janitor moved the failed pass counter by %v, want 1", got)
		}
		if s := e.state(record); s != RecordFailed {
			t.Errorf("the record is %s after the janitor", s)
		}
		snapshot := e.lastSnapshot(record)
		if want := hex.EncodeToString(out.Sha256[:]); snapshot.Sha256 != want {
			t.Errorf("the janitor's report has digest %q, want %q", snapshot.Sha256, want)
		}
		findings := snapshot.Errors
		if len(findings) != 1 || findings[0].Code != errcode.ImportFailed.String() || findings[0].Reason == "" {
			t.Errorf("the janitor's report has findings %+v, want the failure of the lost executor", findings)
		}
		if n := countOf(t, e.pool, `SELECT count(*) FROM import_storage_reservations WHERE import_record_id = $1 AND charged`, record); n != 0 {
			t.Errorf("the janitor left %d settled import charges in reservations", n)
		}
	})

	// holdAfterFence holds the next pass between its fencing statement and
	// its commit until the lease has expired, and returns the execution.
	holdAfterFence := func(t *testing.T, importID string) (*Execution, chan struct{}) {
		fenced, release := make(chan struct{}), make(chan struct{})
		setSeam(t, &allFenceSeam, func(uuid.UUID) {
			closeOnce(fenced)
			<-release
		})
		out := e.accept(tree(importID, e.p, "", []string{it("a", "")}, nil))
		record = out.RecordID
		ex := e.x.Start(e.ctx, out)
		select {
		case <-fenced:
		case <-time.After(60 * time.Second):
			t.Fatal("the pass never reached its fence")
		}
		eventually(t, "the lease expired after the fence", func() bool { return e.leaseExpired(record) })
		return ex, release
	}

	t.Run("after the fence, a direct call", func(t *testing.T) {
		ex, release := holdAfterFence(t, "x67-2")
		other := boundedPool(t, 4)
		type answer struct {
			ended bool
			err   error
		}
		direct := make(chan answer, 1)
		go func() {
			ended, err := Terminalize(ctx, other, record, TerminalizeBy{Errors: []Diagnostic{DiagExecutorLost()}})
			direct <- answer{ended, err}
		}()
		eventually(t, "the terminalizer waiting on the row of imports", func() bool { return e.waitingLocks() > 0 })
		select {
		case a := <-direct:
			t.Fatalf("the terminalizer did not wait: %+v", a)
		default:
		}
		close(release)
		if res := e.wait(ex); res.State != ResultSucceeded {
			t.Errorf("the fenced pass ended %+v, want committed", res)
		}
		a := <-direct
		if a.err != nil || a.ended {
			t.Errorf("the terminalizer answered %+v, want nothing done", a)
		}
		if s := e.state(record); s != RecordSucceeded {
			t.Errorf("the record is %s", s)
		}
	})

	t.Run("after the fence, the background pass", func(t *testing.T) {
		ex, release := holdAfterFence(t, "x67-3")
		ended, err := JanitorPass(ctx, e.pool)
		if err != nil || slices.Contains(ended, record) {
			t.Fatalf("the janitor pass ended %v (%v); it must skip the held row", ended, err)
		}
		if s := e.state(record); s != RecordRunning {
			t.Errorf("the record is %s before the commit, want running", s)
		}
		close(release)
		if res := e.wait(ex); res.State != ResultSucceeded {
			t.Errorf("the pass ended %+v", res)
		}
		ended, err = JanitorPass(ctx, e.pool)
		if err != nil || slices.Contains(ended, record) {
			t.Errorf("the next pass ended %v (%v)", ended, err)
		}
		if s := e.state(record); s != RecordSucceeded {
			t.Errorf("the record is %s", s)
		}
	})
}

// TestLease_LongTransaction — matrix row 68 (ADR-2).
func TestLease_LongTransaction(t *testing.T) {
	e := newXEnv(t)
	shortLease(t)
	if beat, want := pulseInterval(), 500*time.Millisecond; beat != want {
		t.Errorf("the renewal interval is %v, want %v for the shortened term", beat, want)
	}
	var mu sync.Mutex
	renewals := 0
	setSeam(t, &pulseSeam, func(uuid.UUID) bool {
		mu.Lock()
		renewals++
		mu.Unlock()
		return true
	})
	setSeam(t, &allWritesSeam, func(ctx context.Context, _ uuid.UUID) error {
		select {
		case <-time.After(3 * leaseTerm):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	_, res := e.execute(tree("x68", e.p, "", []string{it("a", ""), it("b", `"parent":"a"`)}, nil))
	if res.State != ResultSucceeded {
		t.Fatalf("the transaction of three lease terms ended %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if renewals < 3 {
		t.Errorf("%d renewals during three terms, want at least 3", renewals)
	}
}

// TestLease_AdmissionClosed — matrix row 75a (INV-20).
func TestLease_AdmissionClosed(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	e.exec(`DELETE FROM import_file_calls WHERE user_id = $1`, e.alice)
	call := func(importID string, enter func(context.Context, Call) (Outcome, error)) (Outcome, error) {
		up, _ := e.pinnedUpload(tree(importID, e.p, "", []string{it("a", "")}, nil))
		c := e.byUpload(up)
		c.Window, c.Options = ResponseWindow, xOptions()
		return enter(e.ctx, c)
	}
	out, err := call("x75a-before", e.intake.Run)
	if err != nil || out.Kind != OutcomeAccepted {
		t.Fatalf("the control call before the stop: %v %+v", err, out)
	}
	if res := e.wait(e.x.Start(e.ctx, out)); res.State != ResultSucceeded {
		t.Fatalf("the control import ended %+v", res)
	}
	slots, calls := slotsOf(t, e.pool, e.alice), callsOf(t, e.pool, e.alice)

	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := e.x.Stop(sctx); err != nil {
		t.Fatal(err)
	}
	_, err = call("x75a-after", e.intake.Answer)
	if !errors.Is(err, ErrAdmissionClosed) {
		t.Fatalf("the call after the stop answered %v, want ErrAdmissionClosed", err)
	}
	if s, c := slotsOf(t, e.pool, e.alice), callsOf(t, e.pool, e.alice); s != slots || c != calls {
		t.Errorf("the refused call took slots %d -> %d, calls %d -> %d", slots, s, calls, c)
	}
	if n := e.records(e.p, "x75a-after"); n != 0 {
		t.Errorf("the refused call left %d records", n)
	}
}

// TestLease_LatePulseAfterTheFence: a pulse that finds the lease expired
// after the fencing statement succeeded does not cancel the commit of the
// fenced pass (INV-31: the fence orders the pass before any end).
func TestLease_LatePulseAfterTheFence(t *testing.T) {
	e := newXEnv(t)
	shortLease(t)
	var (
		mu     sync.Mutex
		record uuid.UUID
		stall  bool
	)
	lost := make(chan bool, 1)
	setSeam(t, &pulseLostSeam, func(id uuid.UUID, fenced bool) {
		mu.Lock()
		mine := id == record
		mu.Unlock()
		if mine {
			select {
			case lost <- fenced:
			default:
			}
		}
	})
	setSeam(t, &pulseSeam, func(id uuid.UUID) bool {
		mu.Lock()
		defer mu.Unlock()
		return id != record || !stall
	})
	setSeam(t, &allFenceSeam, func(id uuid.UUID) {
		mu.Lock()
		mine := id == record
		stall = mine
		mu.Unlock()
		if !mine {
			return
		}
		eventually(t, "the lease expired after the fence", func() bool { return e.leaseExpired(id) })
		mu.Lock()
		stall = false
		mu.Unlock()
		// The commit goes on only after a pulse found the lease expired,
		// on a pass that was fenced by then.
		select {
		case fenced := <-lost:
			if !fenced {
				t.Errorf("the pulse found the lease expired before the fence")
			}
		case <-time.After(30 * time.Second):
			t.Errorf("no pulse found the lease expired after the fence")
		}
	})
	out := e.accept(tree("x19-1", e.p, "", []string{it("a", "")}, nil))
	mu.Lock()
	record = out.RecordID
	mu.Unlock()
	if res := e.wait(e.x.Start(e.ctx, out)); res.State != ResultSucceeded {
		t.Fatalf("the fenced pass ended %+v, want committed", res)
	}
	if s := e.state(out.RecordID); s != RecordSucceeded {
		t.Errorf("the record is %s, want succeeded", s)
	}
	if ids := e.imported("x19-1"); len(ids) != 1 {
		t.Errorf("the project has %v of the import, want the one issue", ids)
	}
}

// TestLease_RenewalEndsWithE — INV-20: a renewal never extends the lease
// past acceptance + E + term − the time the janitor takes to end an
// import, so an executor that dies at the end of E is ended within E +
// term of the acceptance. Early in E a renewal extends it by a full term.
func TestLease_RenewalEndsWithE(t *testing.T) {
	e := newXEnv(t)
	ctx := context.Background()
	out := e.accept(tree("x-lease-e", e.p, "", []string{it("a", "")}, nil))
	l := newLease(out.RecordID, out.ExecutorToken, out.LeaseUntil)
	slots := make(chan struct{}, 1)
	renewAt := func(sinceAccepted time.Duration) (until, bound, floor time.Time) {
		t.Helper()
		e.exec(`UPDATE imports SET accepted_at = clock_timestamp() - ($2::bigint * interval '1 microsecond') WHERE id = $1`,
			out.RecordID, sinceAccepted.Microseconds())
		e.exec(`UPDATE import_leases SET expires_at = clock_timestamp() + interval '1 second' WHERE import_record_id = $1`, out.RecordID)
		held, err := l.renew(ctx, e.pool, slots)
		if err != nil || !held {
			t.Fatalf("the renewal: %v, %v", held, err)
		}
		if err := e.pool.QueryRow(ctx, `
SELECT i.accepted_at + ($2::bigint * interval '1 microsecond'), clock_timestamp()
  FROM imports i WHERE i.id = $1`, out.RecordID, (ExecutionLimit+leaseTerm-leaseEndMargin).Microseconds()).
			Scan(&bound, &floor); err != nil {
			t.Fatal(err)
		}
		return l.until(), bound, floor
	}

	until, bound, now := renewAt(ExecutionLimit)
	if until.After(bound) {
		t.Errorf("at the end of E the lease was renewed until %s, past %s", until, bound)
	}
	if !until.After(now.Add(time.Second)) {
		t.Errorf("at the end of E the lease was not extended: until %s at %s", until, now)
	}
	until, _, now = renewAt(0)
	if until.Before(now.Add(leaseTerm - time.Second)) {
		t.Errorf("early in E the lease was renewed until %s, want a full term after %s", until, now)
	}
}
