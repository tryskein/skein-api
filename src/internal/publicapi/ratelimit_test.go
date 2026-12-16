package publicapi_test

import (
	"slices"
	"sync"
	"testing"
	"time"

	"skein-api/internal/publicapi"
)

// fakeClock is a clock the test moves by hand.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// TestWindowLimiter_FixedMinute — row 59 (US-12, D-9). A fixed window of one
// minute per key: N requests pass, request N+1 is refused with Retry-After =
// the seconds until the window ends, rounded up and at least 1 — also on the
// last fraction of a second; a new window starts afresh; keys are
// independent.
func TestWindowLimiter_FixedMinute(t *testing.T) {
	const n = 3
	clock := newFakeClock()
	l := publicapi.NewWindowLimiter(n, time.Minute, 1000, clock.Now)

	for i := 1; i <= n; i++ {
		if !l.Take("key-a").Allowed {
			t.Fatalf("request %d of %d refused", i, n)
		}
	}

	clock.Advance(20*time.Second + 300*time.Millisecond)
	s := l.Take("key-a")
	if s.Allowed {
		t.Fatalf("request %d admitted, want refused", n+1)
	}
	if got := s.Reset; got != 40 {
		t.Errorf("Retry-After %d after 20.3 s of the window, want 40 (39.7 s rounded up)", got)
	}

	if !l.Take("key-b").Allowed {
		t.Error("another key refused in the same window: keys are not independent")
	}

	clock.Advance(39*time.Second + 600*time.Millisecond) // 0.1 s left
	s = l.Take("key-a")
	if s.Allowed {
		t.Fatal("admitted 0.1 s before the window ends")
	}
	if got := s.Reset; got != 1 {
		t.Errorf("Retry-After %d on the last fraction of a second, want 1", got)
	}

	clock.Advance(100 * time.Millisecond) // the window ended
	for i := 1; i <= n; i++ {
		if !l.Take("key-a").Allowed {
			t.Fatalf("request %d of the new window refused", i)
		}
	}
	if l.Take("key-a").Allowed {
		t.Error("request past the limit of the new window admitted")
	}
}

// TestWindowLimiter_ExceededDoesNotCount — the failed-authentication limit
// reads the window without counting and counts failures with Add.
func TestWindowLimiter_ExceededDoesNotCount(t *testing.T) {
	clock := newFakeClock()
	l := publicapi.NewWindowLimiter(2, time.Minute, 1000, clock.Now)

	for range 5 {
		if over, _ := l.Exceeded("ip"); over {
			t.Fatal("reading the window counted toward it")
		}
	}
	l.Add("ip")
	if over, _ := l.Exceeded("ip"); over {
		t.Fatal("over the limit after 1 of 2 failures")
	}
	l.Add("ip")
	over, retry := l.Exceeded("ip")
	if !over {
		t.Fatal("not over the limit after 2 of 2 failures")
	}
	if got := publicapi.RetryAfterSeconds(retry); got != 60 {
		t.Errorf("Retry-After %d at the start of the window, want 60", got)
	}
	clock.Advance(time.Minute)
	if over, _ := l.Exceeded("ip"); over {
		t.Error("still over the limit after the window ended")
	}
}

// resetAt is the expected Reset of a count at elapsed into a one-minute
// window: the whole seconds left, rounded up.
func resetAt(elapsed time.Duration) int {
	left := time.Minute - elapsed
	s := int(left / time.Second)
	if left%time.Second != 0 {
		s++
	}
	return s
}

// TestWindowLimiter_Snapshot — row 16 (US-7, INV-10): the snapshots of Take
// on the test clock. N counts of one key, each at a later whole-second
// mark: Remaining N−1…0 and Reset the seconds left from the mark, rounded
// up, within 1..60 and never growing; count N+1 is refused with Remaining 0
// and Reset the time left; another key counts from N−1 in the same window;
// a window after the end and a window started anew after an eviction from
// the table of windows count from N−1 with Reset 60.
func TestWindowLimiter_Snapshot(t *testing.T) {
	const n = 5
	clock := newFakeClock()
	l := publicapi.NewWindowLimiter(n, time.Minute, 1000, clock.Now)
	elapsed := time.Duration(0)
	lastReset := 61
	for i := 1; i <= n; i++ {
		s := l.Take("key-a")
		want := publicapi.LimitSnapshot{Allowed: true, Limit: n, Remaining: n - i, Reset: resetAt(elapsed)}
		if s != want {
			t.Errorf("count %d at %v: %+v, want %+v", i, elapsed, s, want)
		}
		if s.Reset < 1 || s.Reset > 60 || s.Reset > lastReset {
			t.Errorf("count %d: Reset %d, want 1..60 and not above %d", i, s.Reset, lastReset)
		}
		lastReset = s.Reset
		step := 7*time.Second + 300*time.Millisecond
		clock.Advance(step)
		elapsed += step
	}
	if s, want := l.Take("key-a"), (publicapi.LimitSnapshot{Limit: n, Remaining: 0, Reset: resetAt(elapsed)}); s != want {
		t.Errorf("count %d at %v: %+v, want %+v", n+1, elapsed, s, want)
	}
	if s, want := l.Take("key-b"), (publicapi.LimitSnapshot{Allowed: true, Limit: n, Remaining: n - 1, Reset: 60}); s != want {
		t.Errorf("another key in the same window: %+v, want %+v", s, want)
	}

	clock.Advance(time.Minute - elapsed) // the window of key-a ended
	if s, want := l.Take("key-a"), (publicapi.LimitSnapshot{Allowed: true, Limit: n, Remaining: n - 1, Reset: 60}); s != want {
		t.Errorf("the window after the end: %+v, want %+v", s, want)
	}

	t.Run("a window started anew after an eviction", func(t *testing.T) {
		clock := newFakeClock()
		l := publicapi.NewWindowLimiter(n, time.Minute, 2, clock.Now)
		l.Take("evicted")
		l.Take("evicted")
		clock.Advance(time.Second)
		l.Take("other")
		clock.Advance(time.Second)
		l.Take("third") // the table is full: the window closest to its end, "evicted", goes
		clock.Advance(1500 * time.Millisecond)
		if s, want := l.Take("evicted"), (publicapi.LimitSnapshot{Allowed: true, Limit: n, Remaining: n - 1, Reset: 60}); s != want {
			t.Errorf("the evicted key: %+v, want %+v (a new window)", s, want)
		}
	})
}

// TestWindowLimiter_ConcurrentTakes — row 17 (INV-10): K concurrent Take of
// one key give exactly the remaining counts {N−1…N−K}, none twice, none
// above the limit. Only a probabilistic check of the snapshot under the
// counting lock; the moment of the snapshot is TestAuthChain_LimitSnapshotOfEachRequest.
func TestWindowLimiter_ConcurrentTakes(t *testing.T) {
	const n, k = 64, 48
	l := publicapi.NewWindowLimiter(n, time.Minute, 1000, newFakeClock().Now)
	got := make([]int, k)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range k {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			s := l.Take("key")
			got[i] = -1
			if s.Allowed && s.Limit == n {
				got[i] = s.Remaining
			}
		}()
	}
	close(start)
	wg.Wait()
	slices.Sort(got)
	want := make([]int, k)
	for i := range k {
		want[i] = n - k + i
	}
	if !slices.Equal(got, want) {
		t.Errorf("Remaining of %d concurrent counts %v, want %v", k, got, want)
	}
}

// TestWindowLimiter_ResetAtMostTheWindow — Reset is within 1 and the length
// of the window: a wait equal to the window gives the window's seconds, and
// a wait longer than the window (the clock stepped back after the window
// started) gives the window's seconds as well, not the longer wait.
func TestWindowLimiter_ResetAtMostTheWindow(t *testing.T) {
	clock := newFakeClock()
	l := publicapi.NewWindowLimiter(5, time.Minute, 1000, clock.Now)

	if got := l.Take("key").Reset; got != 60 {
		t.Errorf("Reset %d for a wait equal to the window, want 60", got)
	}
	clock.Advance(-30 * time.Second) // the window ends 90 s from now
	s := l.Take("key")
	if !s.Allowed || s.Remaining != 3 {
		t.Fatalf("snapshot %+v, want the second count of the same window", s)
	}
	if s.Reset != 60 {
		t.Errorf("Reset %d for a wait of 90 s, want the window's 60", s.Reset)
	}
}
