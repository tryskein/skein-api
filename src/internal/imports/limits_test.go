package imports_test

import (
	"testing"
	"time"

	"skein-api/internal/imports"
	"skein-api/internal/publicapi"
)

// TestProductLimits — FR-012, INV-19, INV-32: the product constants the
// specification fixes or bounds, and D made of the multipart read limit, W, E
// and the lease (INV-25).
func TestProductLimits(t *testing.T) {
	if imports.ResponseWindow != 20*time.Second {
		t.Errorf("W = %v, want 20s", imports.ResponseWindow)
	}
	if imports.ExecutionLimit <= 0 || imports.ExecutionLimit > 120*time.Second {
		t.Errorf("E = %v, want within (0, 120s]", imports.ExecutionLimit)
	}
	if imports.LeaseTerm <= 0 || imports.LeaseTerm > 30*time.Second {
		t.Errorf("lease = %v, want within (0, 30s]", imports.LeaseTerm)
	}
	if imports.LockHold <= 0 || imports.LockHold > 5*time.Second {
		t.Errorf("L = %v, want within (0, 5s]", imports.LockHold)
	}
	if imports.LockHoldRenew <= 0 || imports.LockHoldRenew > imports.LockHold/2 {
		t.Errorf("Lr = %v, want within (0, L/2 = %v]", imports.LockHoldRenew, imports.LockHold/2)
	}
	if imports.RetryWindow != 24*time.Hour {
		t.Errorf("R = %v, want 24h", imports.RetryWindow)
	}
	if imports.MultipartReadLimit <= 0 {
		t.Errorf("multipart read limit = %v, want positive", imports.MultipartReadLimit)
	}
	wantD := imports.MultipartReadLimit + imports.ResponseWindow + imports.ExecutionLimit + imports.LeaseTerm
	if imports.AdmissionToReportLimit != wantD {
		t.Errorf("D = %v, want read limit + W + E + lease = %v", imports.AdmissionToReportLimit, wantD)
	}
}

// TestReportSlotCeiling — INV-25: (⌈25 + D/1 h⌉ + 1) × hourly limit, and
// 27 × the hourly limit when D < 1 h. Expected values are worked out by hand
// from the formula of the specification.
func TestReportSlotCeiling(t *testing.T) {
	cases := []struct {
		name   string
		d      time.Duration
		hourly int
		want   int
	}{
		{"zero delay", 0, 1, 27},
		{"just under an hour", time.Hour - time.Nanosecond, 1, 27},
		{"exactly an hour", time.Hour, 1, 27},
		{"just over an hour rounds up", time.Hour + time.Nanosecond, 1, 28},
		{"two hours", 2 * time.Hour, 1, 28},
		{"two and a half hours", 2*time.Hour + 30*time.Minute, 1, 29},
		{"a day", 24 * time.Hour, 1, 50},
		{"published D under an hour, limit 7", imports.AdmissionToReportLimit, 7, 189},
		{"two and a half hours, limit 7", 2*time.Hour + 30*time.Minute, 7, 203},
		{"limit 0", 3 * time.Hour, 0, 0},
	}
	if imports.AdmissionToReportLimit >= time.Hour {
		t.Fatalf("D = %v is not under an hour; the case of the published D needs a new expectation", imports.AdmissionToReportLimit)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := imports.ReportSlotCeiling(c.d, c.hourly); got != c.want {
				t.Errorf("ReportSlotCeiling(%v, %d) = %d, want %d", c.d, c.hourly, got, c.want)
			}
		})
	}
}

// TestOperationWindow — INV-19: ω = min(W, SKEIN_PUBLIC_API_WRITE_TIMEOUT),
// positive for any valid timeout, and the write deadline of the public
// server exceeds ω by at least the 8 s margin (ReadBackTimeout +
// ResponseWriteMargin).
func TestOperationWindow(t *testing.T) {
	cases := []struct {
		timeout time.Duration
		want    time.Duration
	}{
		{30 * time.Second, 20 * time.Second},
		{20 * time.Second, 20 * time.Second},
		{19 * time.Second, 19 * time.Second},
		{8 * time.Second, 8 * time.Second},
		{time.Second, time.Second},
		{time.Nanosecond, time.Nanosecond},
	}
	for _, c := range cases {
		t.Run(c.timeout.String(), func(t *testing.T) {
			got := imports.OperationWindow(c.timeout)
			if got != c.want {
				t.Errorf("OperationWindow(%v) = %v, want %v", c.timeout, got, c.want)
			}
			if margin := publicapi.WriteTimeout(c.timeout) - got; margin < 8*time.Second {
				t.Errorf("write deadline %v exceeds ω %v by %v, want at least 8s",
					publicapi.WriteTimeout(c.timeout), got, margin)
			}
		})
	}
}
