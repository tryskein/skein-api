package publicapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"skein-api/internal/errcode"
	"skein-api/internal/publicapi"
	"skein-api/internal/publicapi/apitest"
)

// origins maps the reference's origin names to the problem writer's.
var origins = map[apitest.Origin]publicapi.Origin{
	apitest.Path:   publicapi.OriginPath,
	apitest.Body:   publicapi.OriginBody,
	apitest.Parse:  publicapi.OriginParse,
	apitest.Domain: publicapi.OriginDomain,
}

// TestWriteProblem_EveryCodeByOrigin — row 54 (spec "Response codes of the
// public API", D-11, OST-3-3). Every code of errcode, written with every
// origin the literal reference allows for it, answers the reference status as
// application/problem+json carrying the code, and retryable: true exactly
// when the reference marks the code transient. Every code of errcode is in
// the reference and every reference code is in errcode. Red when, say,
// locked_by_other is declared a not-found code (404 by path), when a domain
// validation_error answers 400, or when a code changes class in errcode.
func TestWriteProblem_EveryCodeByOrigin(t *testing.T) {
	all := errcode.All()
	if len(all) == 0 {
		t.Fatal("errcode defines no codes")
	}
	for _, code := range all {
		want, ok := apitest.Codes[code.String()]
		if !ok {
			t.Errorf("errcode %q is not in the reference table apitest.Codes", code.String())
			continue
		}
		if len(want.Status) == 0 {
			t.Errorf("reference of %q names no origin", code.String())
		}
		for origin, status := range want.Status {
			t.Run(code.String()+"/"+string(origin), func(t *testing.T) {
				rec := httptest.NewRecorder()
				publicapi.WriteProblem(rec, publicapi.Problem{Code: code, Origin: origins[origin]})

				if rec.Code != status {
					t.Errorf("status %d, reference %d", rec.Code, status)
				}
				if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
					t.Errorf("Content-Type %q, want application/problem+json", ct)
				}
				var body map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatalf("body is not JSON: %v (%q)", err, rec.Body.String())
				}
				if body["code"] != code.String() {
					t.Errorf("code %v, want %q", body["code"], code.String())
				}
				if s, _ := body["status"].(float64); int(s) != status {
					t.Errorf("status member %v, want %d", body["status"], status)
				}
				if _, ok := body["type"].(string); !ok {
					t.Errorf("no type member: %v", body)
				}
				if _, ok := body["title"].(string); !ok {
					t.Errorf("no title member: %v", body)
				}
				retryable, present := body["retryable"]
				switch {
				case want.Retryable && retryable != true:
					t.Errorf("retryable %v, want true", retryable)
				case !want.Retryable && present:
					t.Errorf("retryable %v on a permanent code, want the member absent", retryable)
				}
			})
		}
	}
	for name := range apitest.Codes {
		if _, ok := errcode.Lookup(name); !ok {
			t.Errorf("reference code %q is not defined in errcode", name)
		}
	}
}

// TestWriteProblem_DecidedRetryable — a refusal that decides retryable
// itself (import_failed) states it either way: false is written, not left
// out, and true holds on a permanent code. Red when an explicit false is
// dropped as on a code without a decision.
func TestWriteProblem_DecidedRetryable(t *testing.T) {
	for _, decided := range []bool{false, true} {
		rec := httptest.NewRecorder()
		publicapi.WriteProblem(rec, publicapi.Problem{Code: errcode.ImportFailed,
			Origin: publicapi.OriginDomain, Retryable: &decided})
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("body is not JSON: %v (%q)", err, rec.Body.String())
		}
		if got, present := body["retryable"]; !present || got != decided {
			t.Errorf("decided %v: retryable %v (present %v), want %v", decided, got, present, decided)
		}
	}
}

// TestWriteProblem_NamesTheObjectByOneMember — a refusal names its object
// under one member per code in every operation of the public API: the shared
// operations name the same issue id (or project handle) differently, and the
// client reads it from issueId, project, … whichever operation refused.
// Red when an alias reaches the body or the member is lost.
func TestWriteProblem_NamesTheObjectByOneMember(t *testing.T) {
	cases := []struct {
		code   errcode.Code
		ext    map[string]any
		member string
		want   any
	}{
		{errcode.IssueNotFound, map[string]any{"id": "demo-1"}, "issueId", "demo-1"},
		{errcode.IssueNotFound, map[string]any{"issueId": "demo-2"}, "issueId", "demo-2"},
		{errcode.ProjectNotFound, map[string]any{"q": "nope"}, "project", "nope"},
		{errcode.ProjectNotFound, map[string]any{"projectId": "p-uuid"}, "project", "p-uuid"},
		{errcode.AmbiguousProject, map[string]any{"q": "two", "candidates": []any{}}, "project", "two"},
		{errcode.CommentNotFound, map[string]any{"id": "c1"}, "commentId", "c1"},
		{errcode.UserNotFound, map[string]any{"username": "bob"}, "user", "bob"},
		{errcode.UserNotFound, map[string]any{"userId": "u1"}, "user", "u1"},
		{errcode.MemberNotFound, map[string]any{"userId": "u2"}, "user", "u2"},
	}
	aliases := []string{"id", "q", "projectId", "userId", "username"}
	for _, c := range cases {
		t.Run(c.code.String(), func(t *testing.T) {
			rec := httptest.NewRecorder()
			publicapi.WriteProblem(rec, publicapi.Problem{Code: c.code, Origin: publicapi.OriginPath, Extensions: c.ext})
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode %s: %v", rec.Body.String(), err)
			}
			if body[c.member] != c.want {
				t.Errorf("%s with %v: %s = %v, want %v (body %s)", c.code, c.ext, c.member, body[c.member], c.want, rec.Body.String())
			}
			for _, a := range aliases {
				if _, present := body[a]; present && a != c.member {
					t.Errorf("%s with %v: alias %s is in the body %s", c.code, c.ext, a, rec.Body.String())
				}
			}
		})
	}
}

// TestWriteProblem_LeavesOtherCodesAlone — the members of a code without an
// object member are written as given.
func TestWriteProblem_LeavesOtherCodesAlone(t *testing.T) {
	rec := httptest.NewRecorder()
	publicapi.WriteProblem(rec, publicapi.Problem{Code: errcode.LockedByOther, Origin: publicapi.OriginDomain,
		Extensions: map[string]any{"id": "demo-1", "lockedBy": "s"}})
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["id"] != "demo-1" || body["lockedBy"] != "s" {
		t.Errorf("body %s, want id and lockedBy as given", rec.Body.String())
	}
}

// TestWriteProblem_RequestIDFromTheResponse — row 9 (INV-11): the requestId
// member is the X-Request-Id of the same ResponseWriter, whatever an
// extension says; without the header there is no member.
func TestWriteProblem_RequestIDFromTheResponse(t *testing.T) {
	for _, c := range []struct {
		name, header string
		ext          map[string]any
	}{
		{"header", "req-1", nil},
		{"header over an extension", "req-2", map[string]any{"requestId": "forged"}},
		{"no header", "", nil},
		{"no header, an extension", "", map[string]any{"requestId": "forged"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if c.header != "" {
				rec.Header().Set(publicapi.RequestIDHeader, c.header)
			}
			publicapi.WriteProblem(rec, publicapi.Problem{Code: errcode.DependencyCycle, Origin: publicapi.OriginDomain, Extensions: c.ext})
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode %s: %v", rec.Body.String(), err)
			}
			got, present := body[publicapi.RequestIDAttr]
			switch {
			case c.header == "" && present:
				t.Errorf("without X-Request-Id the body carries requestId %v: %s", got, rec.Body.String())
			case c.header != "" && got != c.header:
				t.Errorf("requestId %v, want the X-Request-Id %q: %s", got, c.header, rec.Body.String())
			}
		})
	}
}

// TestWriteProblem_StatesTheLengthOfALargeBody — the length is stated for a
// body of any size. A problem whose body is far larger than the buffer
// net/http fills before it falls back to chunked encoding is read over a
// real connection: the response carries Content-Length equal to the body it
// delivers and is not chunked.
func TestWriteProblem_StatesTheLengthOfALargeBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(publicapi.RequestIDHeader, "req-large")
		publicapi.WriteProblem(w, publicapi.Problem{Code: errcode.DependencyCycle, Origin: publicapi.OriginDomain,
			Extensions: map[string]any{"note": strings.Repeat("x", 64<<10)}})
	}))
	t.Cleanup(srv.Close)

	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the body: %v", err)
	}
	if len(body) < 64<<10 {
		t.Fatalf("the body holds %d bytes, want the large extension in it", len(body))
	}
	if resp.ContentLength != int64(len(body)) {
		t.Errorf("Content-Length %d, want the length of the body %d", resp.ContentLength, len(body))
	}
	if slices.Contains(resp.TransferEncoding, "chunked") {
		t.Errorf("the response is chunked (%v), want a stated length", resp.TransferEncoding)
	}
}
