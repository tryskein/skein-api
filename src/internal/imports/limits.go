package imports

import "time"

// Published limits of the import (FR-012). W, E and the lease are product
// constants, not settings; no environment variable changes any of them.
const (
	// ResponseWindow is W: one call (MCP or REST) waits for the outcome of
	// an import no longer than this, then answers "in progress".
	ResponseWindow = 20 * time.Second
	// ExecutionLimit is E: the execution of one pass ends within it. An
	// atomic import that exceeds it fails with import_timeout.
	ExecutionLimit = 120 * time.Second
	// LeaseTerm is the term of the executor's lease of a running import.
	// An executor that has not renewed it within the term loses the import.
	LeaseTerm = 30 * time.Second
	// LockHold is L: the longest time a write transaction of the import
	// holds a lock that ordinary writes of the project wait for.
	LockHold = 5 * time.Second
	// LockHoldRenew is Lr: the hold is renewed or released within half of L.
	LockHoldRenew = LockHold / 2
	// RetryWindow is R: a pinned upload can be repeated within this time
	// after pinning; calls do not extend it.
	RetryWindow = 24 * time.Hour
	// MultipartReadLimit is the time allowed to read the body of a
	// multipart import request.
	MultipartReadLimit = 60 * time.Second
	// PinAttemptTerm is the time an attempt to pin an upload has to write
	// its copy; an attempt still writing after it is abandoned.
	PinAttemptTerm = 60 * time.Second
	// SweepQuietTerm is how long the sweeper keeps deleting the object of a
	// lost or abandoned pin attempt: a late write of that attempt within the
	// term is removed too.
	SweepQuietTerm = 10 * time.Minute
)

// AdmissionToReportLimit is D: the longest delay from admitting an import
// call to creating its report — reading the body, the response window, the
// execution and the lease of an executor that died (INV-25).
const AdmissionToReportLimit = MultipartReadLimit + ResponseWindow + ExecutionLimit + LeaseTerm

// reportHoldHours is how long a report is physically held after it is
// created, in hours: available for 24 h, removed by the sweeper within 1 h
// more.
const reportHoldHours = 25

// ReportSlotCeiling is the most report slots one user holds for an hourly
// limit of import calls with a file and a delay d from admission to report
// (INV-25): (⌈25 + d/1 h⌉ + 1) × hourly, and 27 × hourly when d < 1 h.
func ReportSlotCeiling(d time.Duration, hourly int) int {
	if d < time.Hour {
		return (reportHoldHours + 2) * hourly
	}
	span := time.Duration(reportHoldHours)*time.Hour + d
	hours := int((span + time.Hour - 1) / time.Hour)
	return (hours + 1) * hourly
}

// OperationWindow is ω: the window a REST import call waits for its
// outcome, for an operation timeout (SKEIN_PUBLIC_API_WRITE_TIMEOUT):
// min(W, timeout) (INV-19). The write deadline of the public server exceeds
// the operation timeout by a margin (publicapi.WriteTimeout), so the window
// is positive for any valid timeout.
func OperationWindow(operationTimeout time.Duration) time.Duration {
	return min(ResponseWindow, operationTimeout)
}

// Clock is the time source of the import: the check window, the term E and
// the wait for W or ω read it. The process passes SystemClock; tests pass a
// clock they move themselves.
type Clock interface {
	Now() time.Time
	NewTimer(d time.Duration) Timer
	// Elapsed is a reading of a monotonic clock, from an origin of the
	// clock: the difference of two readings is the time between them,
	// whatever is done to the wall clock meanwhile.
	Elapsed() time.Duration
}

// Timer is a timer of a Clock.
type Timer interface {
	// C delivers the time once the timer fires.
	C() <-chan time.Time
	// Stop prevents the timer from firing; it reports whether the call
	// stopped it.
	Stop() bool
}

// SystemClock is the Clock of the running process.
type SystemClock struct{}

// Now returns the current time in UTC.
func (SystemClock) Now() time.Time { return time.Now().UTC() }

// systemOrigin is the origin of the monotonic readings of SystemClock.
var systemOrigin = time.Now()

// Elapsed is the time since the origin of the process, read from the
// monotonic clock (Now drops that reading with UTC).
func (SystemClock) Elapsed() time.Duration { return time.Since(systemOrigin) }

// NewTimer starts a timer that fires after d.
func (SystemClock) NewTimer(d time.Duration) Timer { return systemTimer{time.NewTimer(d)} }

type systemTimer struct{ t *time.Timer }

func (s systemTimer) C() <-chan time.Time { return s.t.C }
func (s systemTimer) Stop() bool          { return s.t.Stop() }
