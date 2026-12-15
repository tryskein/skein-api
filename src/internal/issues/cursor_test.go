package issues

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// legacyCursor is a list cursor in the form written before the sort pair
// existed: the t and i fields alone. Built from a literal payload, not by
// EncodeCursor, which now always writes the pair.
func legacyCursor(at time.Time, id string) string {
	b, _ := json.Marshal(struct {
		T time.Time `json:"t"`
		I string    `json:"i"`
	}{T: at.UTC(), I: id})
	return base64.RawURLEncoding.EncodeToString(b)
}

// TestDecodeCursor_RequiresBothFields: a list cursor carries the time of
// its row and its id. One without the time — t missing or null — is
// malformed, not a position at the zero time (which would page past every
// row and answer an empty page). An empty cursor is malformed too.
func TestDecodeCursor_RequiresBothFields(t *testing.T) {
	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for _, tc := range []struct{ name, cursor string }{
		{"empty", ""},
		{"t missing", b64(`{"i":"a-1"}`)},
		{"t null", b64(`{"t":null,"i":"a-1"}`)},
		{"i missing", b64(`{"t":"2026-01-02T03:04:05Z"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if ts, id, err := DecodeCursor(tc.cursor); err == nil {
				t.Errorf("DecodeCursor = (%v, %q, nil), want an error", ts, id)
			}
		})
	}

	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	ts, id, err := DecodeCursor(EncodeCursor(at, "a-1", "", ""))
	if err != nil || !ts.Equal(at) || id != "a-1" {
		t.Errorf("DecodeCursor of a cursor of (%v, a-1) = (%v, %q, %v)", at, ts, id, err)
	}
}

// TestCursorPosition_Pair: a cursor written now carries the sort pair it
// was written for, the defaults filled in; a cursor written before the
// pair existed decodes to the same position without one; a half or
// unknown pair is malformed. The old DecodeCursor reads every well-formed
// cursor to the same position.
func TestCursorPosition_Pair(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

	for _, tc := range []struct {
		name, cursor  string
		sortBy, order string
		hasPair       bool
	}{
		{"defaults", EncodeCursor(at, "a-1", "", ""), SortUpdated, OrderDesc, true},
		{"created asc", EncodeCursor(at, "a-1", SortCreated, OrderAsc), SortCreated, OrderAsc, true},
		{"updated asc", EncodeCursor(at, "a-1", SortUpdated, OrderAsc), SortUpdated, OrderAsc, true},
		{"legacy", legacyCursor(at, "a-1"), "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pos, err := DecodeCursorPosition(tc.cursor)
			if err != nil {
				t.Fatalf("DecodeCursorPosition: %v", err)
			}
			want := CursorPosition{Time: at, ID: "a-1", SortBy: tc.sortBy, Order: tc.order, HasPair: tc.hasPair}
			if !pos.Time.Equal(want.Time) || pos.ID != want.ID || pos.SortBy != want.SortBy ||
				pos.Order != want.Order || pos.HasPair != want.HasPair {
				t.Errorf("DecodeCursorPosition = %+v, want %+v", pos, want)
			}
			ts, id, err := DecodeCursor(tc.cursor)
			if err != nil || !ts.Equal(at) || id != "a-1" {
				t.Errorf("DecodeCursor = (%v, %q, %v), want (%v, a-1, nil)", ts, id, err, at)
			}
		})
	}

	for _, tc := range []struct{ name, cursor string }{
		{"sb alone", b64(`{"t":"2026-01-02T03:04:05Z","i":"a-1","sb":"updated"}`)},
		{"ob alone", b64(`{"t":"2026-01-02T03:04:05Z","i":"a-1","ob":"asc"}`)},
		{"unknown column", b64(`{"t":"2026-01-02T03:04:05Z","i":"a-1","sb":"title","ob":"asc"}`)},
		{"unknown order", b64(`{"t":"2026-01-02T03:04:05Z","i":"a-1","sb":"updated","ob":"up"}`)},
		{"sb not a string", b64(`{"t":"2026-01-02T03:04:05Z","i":"a-1","sb":true,"ob":"asc"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if pos, err := DecodeCursorPosition(tc.cursor); err == nil {
				t.Errorf("DecodeCursorPosition = %+v, want an error", pos)
			}
		})
	}
}

// TestCheckCursorOrder: the one rule a cursor's pair is checked by. A
// cursor of the request's pair goes on; a cursor of another pair, by the
// column or by the direction, is ErrInvalidCursor. A cursor written before
// the pair existed was written for the default descending walk: accepted
// with desc (explicit or by default), refused with asc. The defaults of the
// request are updated and desc.
func TestCheckCursorOrder(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	decode := func(t *testing.T, c string) CursorPosition {
		t.Helper()
		pos, err := DecodeCursorPosition(c)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		return pos
	}
	legacy := legacyCursor(at, "a-1")
	for _, tc := range []struct {
		name          string
		cursor        string
		sortBy, order string
		ok            bool
	}{
		{"legacy, default order", legacy, "", "", true},
		{"legacy, desc", legacy, SortUpdated, OrderDesc, true},
		{"legacy, created desc", legacy, SortCreated, OrderDesc, true},
		{"legacy, asc", legacy, "", OrderAsc, false},
		{"legacy, created asc", legacy, SortCreated, OrderAsc, false},
		{"same pair, defaults", EncodeCursor(at, "a-1", "", ""), "", "", true},
		{"same pair, explicit defaults", EncodeCursor(at, "a-1", "", ""), SortUpdated, OrderDesc, true},
		{"same pair, created asc", EncodeCursor(at, "a-1", SortCreated, OrderAsc), SortCreated, OrderAsc, true},
		{"other column", EncodeCursor(at, "a-1", SortCreated, OrderDesc), SortUpdated, OrderDesc, false},
		{"other column, defaults", EncodeCursor(at, "a-1", SortCreated, OrderDesc), "", "", false},
		{"other order", EncodeCursor(at, "a-1", SortUpdated, OrderAsc), SortUpdated, OrderDesc, false},
		{"other order, desc cursor", EncodeCursor(at, "a-1", "", ""), "", OrderAsc, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckCursorOrder(decode(t, tc.cursor), tc.sortBy, tc.order)
			switch {
			case tc.ok && err != nil:
				t.Errorf("CheckCursorOrder = %v, want nil", err)
			case !tc.ok && !errors.Is(err, ErrInvalidCursor):
				t.Errorf("CheckCursorOrder = %v, want ErrInvalidCursor", err)
			}
		})
	}
}

// TestSearchCursor_NotReadAsPair: a search cursor keeps its own s (a
// semantic row) and carries no pair. The list decoder reads its position
// without the pair, and decodeSearchCursor reads it as before.
func TestSearchCursor_NotReadAsPair(t *testing.T) {
	row := searchPos{semantic: true, key: 0.25, id: "a-1"}
	c := encodeSearchCursor(row, searchModeMixed)
	pos, err := DecodeCursorPosition(c)
	if err != nil || pos.HasPair || pos.ID != "a-1" {
		t.Errorf("DecodeCursorPosition of a search cursor = %+v, %v; want its position without a pair", pos, err)
	}
	cur, err := decodeSearchCursor(c)
	if err != nil || cur.pos != row || cur.mode != searchModeMixed {
		t.Errorf("decodeSearchCursor = %+v, %v; want %+v in mode %q", cur, err, row, searchModeMixed)
	}
}
