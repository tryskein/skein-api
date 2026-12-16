package publicapi_test

// cursor_test.go — the list primitives of cursor.go: a cursor bound to its
// list (row 20) and the envelope of a list without a cursor (row 21).

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"skein-api/internal/authz"
	"skein-api/internal/publicapi"
)

// ownedPosition is the keyset position of the test lists.
type ownedPosition struct {
	At int64  `json:"at"`
	ID string `json:"id"`
}

// TestOwnedCursor — row 20 (INV-5): a cursor continues the list of its own
// owner and returns its position; a cursor of issue:A given to issue:B, one
// of project:<uuid> given to me, and a broken token are ErrBadCursor, which
// WriteParseError answers 400 validation_error. So is an envelope with a
// valid owner and position that carries an unknown member or data after it.
// A position JSON cannot encode gives an error and no cursor.
func TestOwnedCursor(t *testing.T) {
	pos := ownedPosition{At: 1765760000, ID: "demo-7"}
	issueA, err := publicapi.EncodeOwnedCursor("issue:demo-1", pos)
	if err != nil {
		t.Fatal(err)
	}
	project, err := publicapi.EncodeOwnedCursor("project:7f9c1f0e-2a7b-4c8e-9a51-6d0b1b2c3d4e", pos)
	if err != nil {
		t.Fatal(err)
	}
	var got ownedPosition
	if err := publicapi.DecodeOwnedCursor(issueA, "issue:demo-1", &got); err != nil || got != pos {
		t.Fatalf("own list: %+v, %v; want %+v", got, err, pos)
	}
	if _, err := publicapi.EncodeOwnedCursor("", pos); err == nil {
		t.Error("a cursor without an owner was encoded")
	}
	if _, err := publicapi.EncodeOwnedCursor("issue:demo-1", nil); err == nil {
		t.Error("a cursor without a position (null) was encoded")
	}
	var nilPos *ownedPosition
	if _, err := publicapi.EncodeOwnedCursor("issue:demo-1", nilPos); err == nil {
		t.Error("a cursor with a nil pointer position (null) was encoded")
	}
	for name, unencodable := range map[string]any{"a channel": make(chan int), "a function": func() {}} {
		if token, err := publicapi.EncodeOwnedCursor("issue:demo-1", unencodable); err == nil || token != "" {
			t.Errorf("a position JSON cannot encode (%s): cursor %q, error %v; want no cursor and an error", name, token, err)
		}
	}
	t.Run("a null position leaves a filled position untouched", func(t *testing.T) {
		token := base64.RawURLEncoding.EncodeToString([]byte(`{"o":"issue:demo-1","p":null}`))
		prefilled := ownedPosition{At: 42, ID: "kept"}
		if err := publicapi.DecodeOwnedCursor(token, "issue:demo-1", &prefilled); !errors.Is(err, publicapi.ErrBadCursor) {
			t.Errorf("error %v, want ErrBadCursor", err)
		}
		if prefilled != (ownedPosition{At: 42, ID: "kept"}) {
			t.Errorf("the position changed to %+v", prefilled)
		}
	})
	plain, err := publicapi.EncodeCursor(pos)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, cursor, owner string }{
		{"issue:A for issue:B", issueA, "issue:demo-2"},
		{"a project's for me", project, "me"},
		{"the same feed name, another project", project, "project:00000000-0000-0000-0000-000000000001"},
		{"a broken token", "!!not-base64!!", "issue:demo-1"},
		{"not JSON", base64.RawURLEncoding.EncodeToString([]byte("nope")), "issue:demo-1"},
		{"a cursor without an owner", plain, "issue:demo-1"},
		{"a null position", base64.RawURLEncoding.EncodeToString([]byte(`{"o":"issue:demo-1","p":null}`)), "issue:demo-1"},
		{"no position", base64.RawURLEncoding.EncodeToString([]byte(`{"o":"issue:demo-1"}`)), "issue:demo-1"},
		{"an owned cursor with a foreign position", mustOwned(t, "issue:demo-1", map[string]any{"other": 1}), "issue:demo-1"},
		{"a valid envelope with an unknown member",
			base64.RawURLEncoding.EncodeToString([]byte(`{"o":"issue:demo-1","p":{"at":1765760000,"id":"demo-7"},"x":1}`)), "issue:demo-1"},
		{"a valid envelope with data after it",
			base64.RawURLEncoding.EncodeToString([]byte(`{"o":"issue:demo-1","p":{"at":1765760000,"id":"demo-7"}} {}`)), "issue:demo-1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var p ownedPosition
			err := publicapi.DecodeOwnedCursor(c.cursor, c.owner, &p)
			if !errors.Is(err, publicapi.ErrBadCursor) {
				t.Fatalf("error %v, want ErrBadCursor", err)
			}
			rec := httptest.NewRecorder()
			rec.Header().Set(publicapi.RequestIDHeader, "cursor-test")
			publicapi.WriteParseError(rec, err)
			var body map[string]any
			if jerr := json.Unmarshal(rec.Body.Bytes(), &body); jerr != nil {
				t.Fatalf("decode %s: %v", rec.Body.String(), jerr)
			}
			if rec.Code != http.StatusBadRequest || body["code"] != "validation_error" {
				t.Errorf("%d %s, want 400 validation_error", rec.Code, rec.Body.String())
			}
		})
	}
}

func mustOwned(t *testing.T, owner string, position any) string {
	t.Helper()
	c, err := publicapi.EncodeOwnedCursor(owner, position)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestBounded — row 21 (US-9, US-11): a Bounded list answers {items,
// hasMore} without nextCursor, an empty list as [], and fields= projects
// its items keeping id.
func TestBounded(t *testing.T) {
	route := func(id, path string, v any) publicapi.Route {
		return publicapi.Route{OperationID: id, Method: http.MethodGet, Path: path,
			Auth: publicapi.AuthKey, Key: authz.KeyRequirement{Right: authz.KeyRightRead},
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				publicapi.WriteJSON(w, r, http.StatusOK, v)
			})}
	}
	h := publicapi.NewRouter(publicapi.RouterOptions{OperationTimeout: 30 * time.Second}, []publicapi.Route{
		route("testBounded", "/api/v1/bounded", publicapi.Bounded[thing]{
			Items: []thing{{ID: "t1", A: "a1", B: "b1"}, {ID: "t2", A: "a2", B: "b2"}}, HasMore: true}),
		route("testBoundedEmpty", "/api/v1/bounded-empty", publicapi.Bounded[thing]{}),
	})

	_, obj := getJSON(t, h, http.MethodGet, "/api/v1/bounded")
	if obj == nil {
		t.Fatal("the bounded list did not answer 200")
	}
	if got := keysOf(obj); got != "hasMore,items" {
		t.Errorf("members %s, want hasMore,items", got)
	}
	if string(obj["hasMore"]) != "true" {
		t.Errorf("hasMore %s, want true", obj["hasMore"])
	}

	_, obj = getJSON(t, h, http.MethodGet, "/api/v1/bounded-empty")
	if obj == nil {
		t.Fatal("the empty list did not answer 200")
	}
	if string(obj["items"]) != "[]" || string(obj["hasMore"]) != "false" || keysOf(obj) != "hasMore,items" {
		t.Errorf("empty list %v, want items [] and hasMore false only", obj)
	}

	_, obj = getJSON(t, h, http.MethodGet, "/api/v1/bounded?fields=a")
	if obj == nil {
		t.Fatal("fields=a did not answer 200")
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(obj["items"], &items); err != nil || len(items) != 2 {
		t.Fatalf("items %s: %v", obj["items"], err)
	}
	for _, it := range items {
		if got := keysOf(it); got != "a,id" {
			t.Errorf("item members %s, want a,id", got)
		}
	}
	if keysOf(obj) != "hasMore,items" {
		t.Errorf("envelope %s after fields=, want hasMore,items", keysOf(obj))
	}
	if rec, _ := getJSON(t, h, http.MethodGet, "/api/v1/bounded?fields=nope"); rec.Code != http.StatusBadRequest {
		t.Errorf("fields=nope: %d, want 400", rec.Code)
	}
}
