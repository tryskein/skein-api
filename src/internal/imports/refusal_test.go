package imports

// refusal_test.go — the refusals of the import service as both surfaces
// answer them: a refusal is a 422 with its code, anything else a failure
// of the server.

import (
	"errors"
	"fmt"
	"testing"

	"skein-api/internal/errcode"
	"skein-api/internal/issueops"
)

// TestRefusalOf_CallerErrors — an empty project handle, a call naming no
// upload and a refusal of the precheck carry their own codes; an
// internal_error of the precheck and an error of the database stay
// failures of the server. Red when any of them becomes the other.
func TestRefusalOf_CallerErrors(t *testing.T) {
	candidates := []map[string]any{{"id": "p1"}, {"id": "p2"}}
	for _, c := range []struct {
		name       string
		err        error
		code       errcode.Code
		refusal    bool
		candidates bool
	}{
		{name: "an empty project handle",
			err:  fmt.Errorf("resolving: %w", &issueops.ValidationProjectError{Field: "project", Message: "project is required"}),
			code: errcode.ValidationError, refusal: true},
		{name: "a call naming no upload", err: ErrNoFile, code: errcode.UploadNotFound, refusal: true},
		{name: "a refusal of the precheck: forbidden",
			err:  issueops.Fail(errcode.Forbidden.String(), "the caller may not write here", nil),
			code: errcode.Forbidden, refusal: true},
		{name: "a refusal of the precheck: an ambiguous project",
			err: issueops.Fail(errcode.AmbiguousProject.String(), "pick one",
				map[string]any{"q": "web", "candidates": candidates}),
			code: errcode.AmbiguousProject, refusal: true, candidates: true},
		{name: "the window ended in the precheck",
			err: fmt.Errorf("%w: %w", ErrPrecheckTimeout,
				issueops.Fail(errcode.ImportPrecheckTimeout.String(), "late", nil)),
			code: errcode.ImportPrecheckTimeout, refusal: true},
		{name: "an internal_error of the precheck",
			err: issueops.Fail(issueops.ErrCodeInternalError, "the precheck of the import failed", nil)},
		{name: "a precheck code outside the catalogue", err: issueops.Fail("no_such_code", "?", nil)},
		{name: "an error of the database", err: errors.New("conn closed")},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, ok := RefusalOf(c.err)
			if ok != c.refusal {
				t.Fatalf("refusal = %v (%+v), want %v", ok, r, c.refusal)
			}
			if !ok {
				return
			}
			if r.Code != c.code {
				t.Errorf("code = %s, want %s", r.Code, c.code)
			}
			if got := r.Candidates != nil; got != c.candidates {
				t.Errorf("candidates = %v, want present: %v", r.Candidates, c.candidates)
			}
		})
	}
}
