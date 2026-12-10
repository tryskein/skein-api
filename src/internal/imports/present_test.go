package imports

// present_test.go — the answer of an outcome (Present): built from the
// rendering its token was issued from (INV-31), and the retryability of a
// failure decided by every finding of the snapshot, not by the findings the
// rendering carries.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"skein-api/internal/authz"
	"skein-api/internal/errcode"
)

// TestPresent_FromTheIssuedRendering — a failed import with
// MaxReportDiagnostics retryable findings and one more that is not, last.
//   - The answer is import_failed with retryable false: the finding past the
//     rendering's cut decides as well. Red when only the rendered findings
//     are counted.
//   - Reading the rendering back by its token would fail (the clock of the
//     tokens moves past the term of the token right after the issue), and
//     the answer still comes, byte for byte the stored rendering the token
//     reads. Red when Present reads the rendering again.
func TestPresent_FromTheIssuedRendering(t *testing.T) {
	e := newWEnv(t)
	importID := "present-cut"
	accepted := e.accept(tree(importID, e.p, "", []string{it("a", "")}, nil))
	findings := make([]Diagnostic, 0, MaxReportDiagnostics+1)
	for i := range MaxReportDiagnostics {
		findings = append(findings, Diagnostic{Code: errcode.ImportFailed.String(), Path: fmt.Sprintf("items[%d]", i),
			Reason: "a retryable finding"})
	}
	findings = append(findings, Diagnostic{Code: errcode.ParentClosed.String(), Path: "root.parentId",
		Reason: "a finding that is not retryable"})
	// The executor's own end: its lease is live, so only its token ends it.
	if ended, err := Terminalize(e.ctx, e.pool, accepted.RecordID,
		TerminalizeBy{Token: accepted.ExecutorToken, Errors: findings}); err != nil || !ended {
		t.Fatalf("failing the record: %v %v", ended, err)
	}
	out, err := e.again(e.ctx, e.alice, importID)
	if err != nil || out.Kind != OutcomeReport {
		t.Fatalf("the report of the failed record: %+v, %v", out, err)
	}

	issued := time.Now()
	calls := 0
	e.intake.Results.now = func() time.Time {
		calls++
		if calls == 1 {
			return issued
		}
		// Every read after the issue: past the term of the token.
		return issued.Add(e.intake.Results.LinkTTL + time.Hour)
	}
	p, err := e.intake.Present(e.ctx, out, Reader{UserID: e.alice, Scope: authz.FromContext(e.ctx)})
	if err != nil {
		t.Fatalf("Present: %v", err)
	}
	if p.ImportID != importID {
		t.Errorf("the failed import is identified as %q, want %q", p.ImportID, importID)
	}
	if got := p.Link.FindingCodes; len(got) != len(findings) {
		t.Fatalf("the link records %d finding codes, want %d", len(got), len(findings))
	}
	for i, finding := range findings {
		if got := p.Link.FindingCodes[i]; got != finding.Code {
			t.Fatalf("finding code %d is %q, want %q", i, got, finding.Code)
		}
	}
	if _, err := e.intake.Results.Read(context.Background(), p.Link.Token); err == nil {
		t.Fatal("the precondition: reading the token back after the issue does not fail")
	}

	renderedCodes := make([]string, 0, len(p.Doc.Errors))
	for _, d := range p.Doc.Errors {
		if d.Code == errcode.ParentClosed.String() {
			t.Fatal("the precondition: the rendering carries the finding that is not retryable")
		}
		renderedCodes = append(renderedCodes, d.Code)
	}
	if len(renderedCodes) == 0 || !FailureRetryable(renderedCodes) {
		t.Error("the rendered findings must be nonempty and contain only retryable codes")
	}
	if !p.Refused || p.Code != errcode.ImportFailed || p.Retryable == nil || *p.Retryable {
		t.Errorf("the answer: refused %v, code %s, retryable %v; want import_failed, retryable false", p.Refused, p.Code, p.Retryable)
	}

	var stored []byte
	if err := e.pool.QueryRow(context.Background(), `SELECT document FROM import_renderings WHERE id = $1`,
		p.Link.RenderingID).Scan(&stored); err != nil {
		t.Fatalf("reading the stored rendering: %v", err)
	}
	if string(p.Document) != string(stored) {
		t.Errorf("the answer is not the stored rendering the token reads:\n got %.300s\nwant %.300s", p.Document, stored)
	}
}
