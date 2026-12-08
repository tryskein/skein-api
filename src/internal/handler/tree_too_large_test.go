package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"skein-api/internal/issues"
)

// sk-966 — the 422 of both tree endpoints names the part of the answer that
// is over the limit: no `exceeded` key when the walk itself is (every answer
// before sk-966 had this shape), `exceeded: "links"` when a tree anchored at
// rootId fits but its link rows do not.
func TestWriteTreeTooLarge(t *testing.T) {
	cases := []struct {
		name         string
		err          error
		wantExceeded any // nil: the key must be absent
	}{
		{"walk over the limit", &issues.ErrTreeTooLarge{Limit: 1000}, nil},
		{"link rows over the limit", &issues.ErrTreeTooLarge{Limit: 1000, Exceeded: issues.TreeExceededLinks}, "links"},
		{"wrapped", fmt.Errorf("walking: %w", &issues.ErrTreeTooLarge{Limit: 7, Exceeded: issues.TreeExceededLinks}), "links"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if !writeTreeTooLarge(rec, tc.err) {
				t.Fatalf("writeTreeTooLarge(%v) = false, want the 422 written", tc.err)
			}
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422", rec.Code)
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode body %q: %v", rec.Body.String(), err)
			}
			if body["error"] != "tree_too_large" {
				t.Errorf("error = %v, want tree_too_large", body["error"])
			}
			var tl *issues.ErrTreeTooLarge
			errors.As(tc.err, &tl)
			if body["limit"] != float64(tl.Limit) {
				t.Errorf("limit = %v, want %d", body["limit"], tl.Limit)
			}
			got, present := body["exceeded"]
			switch {
			case tc.wantExceeded == nil && present:
				t.Errorf("exceeded = %v, want the key absent", got)
			case tc.wantExceeded != nil && got != tc.wantExceeded:
				t.Errorf("exceeded = %v (present %v), want %v", got, present, tc.wantExceeded)
			}
		})
	}

	t.Run("other errors are not written", func(t *testing.T) {
		rec := httptest.NewRecorder()
		if writeTreeTooLarge(rec, errors.New("boom")) {
			t.Fatalf("writeTreeTooLarge(boom) = true, want false")
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("body = %q, want nothing written", rec.Body.String())
		}
	})
}
