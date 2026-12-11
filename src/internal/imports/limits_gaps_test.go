package imports

import (
	"testing"
	"time"
)

// TestSystemClock_ReadsTheProcessClocks — the Clock of the running process:
// Now is the current time in UTC, and the difference of two Elapsed
// readings covers the time between them on the monotonic clock.
func TestSystemClock_ReadsTheProcessClocks(t *testing.T) {
	var c SystemClock

	before := time.Now()
	now := c.Now()
	after := time.Now()
	if now.Location() != time.UTC {
		t.Errorf("Now() is in %v, want UTC", now.Location())
	}
	if now.Before(before.Truncate(0)) || now.After(after.Truncate(0)) {
		t.Errorf("Now() = %v, want within [%v, %v]", now, before.UTC(), after.UTC())
	}

	first := c.Elapsed()
	start := time.Now()
	for time.Since(start) <= 0 {
		// Wait until the monotonic clock has moved at all.
	}
	between := time.Since(start)
	second := c.Elapsed()
	if first <= 0 {
		t.Errorf("Elapsed() = %v after the process started, want positive", first)
	}
	if second-first < between {
		t.Errorf("two Elapsed() readings differ by %v, want at least the %v measured between them", second-first, between)
	}
}
