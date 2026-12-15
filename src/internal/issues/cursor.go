package issues

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"
)

// The sort pair of a list: the column the keyset walks (SortBy) and its
// direction (Order). "" reads as the default of each.
const (
	SortUpdated = "updated"
	SortCreated = "created"
	OrderDesc   = "desc"
	OrderAsc    = "asc"
)

// normalizePair is the sort pair with the defaults filled in: updated,
// desc.
func normalizePair(sortBy, order string) (string, string) {
	if sortBy == "" {
		sortBy = SortUpdated
	}
	if order == "" {
		order = OrderDesc
	}
	return sortBy, order
}

// cursorPayload is the keyset payload for the issues list. T is whichever
// timestamp the active sort uses (updated_at by default, created_at when
// the caller passed ?sort=created), I is the row's id (issues.id is text
// rather than uuid — store as string). SB and OB are the sort pair the
// cursor was written for. Their JSON names are free on purpose: t, i, m,
// k and s are taken by the search cursor (search_cursor.go), whose s is a
// boolean.
type cursorPayload struct {
	T  time.Time `json:"t"`
	I  string    `json:"i"`
	SB string    `json:"sb"`
	OB string    `json:"ob"`
}

// ErrInvalidCursor is returned by ListAllIssues for a cursor it cannot
// continue: one it cannot decode, one whose fields contradict each other,
// one from before the walk mode that points into the semantic tier, or one
// that names a walk this search may not take. It is the client's error (400
// at the API boundaries); the client starts the walk again from the first
// page. CheckCursorOrder returns it for a cursor of another sort pair.
var ErrInvalidCursor = errors.New("invalid cursor")

// EncodeCursor base64url-encodes the keyset cursor for the next page of a
// walk sorted by the pair sortBy/order ("" — the default of each).
func EncodeCursor(t time.Time, id, sortBy, order string) string {
	sortBy, order = normalizePair(sortBy, order)
	p := cursorPayload{T: t.UTC(), I: id, SB: sortBy, OB: order}
	b, _ := json.Marshal(p)
	return base64.RawURLEncoding.EncodeToString(b)
}

// cursorDecodePayload is cursorPayload as the decoder reads it: every
// field is a pointer, so a missing or null one is told apart from a zero
// value. Only t, i, sb and ob are read; the fields of a search cursor are
// left to decodeSearchCursor.
type cursorDecodePayload struct {
	T  *time.Time `json:"t"`
	I  string     `json:"i"`
	SB *string    `json:"sb"`
	OB *string    `json:"ob"`
}

// CursorPosition is a decoded list cursor: the keyset position and, when
// the cursor carries it (HasPair), the sort pair it was written for. A
// cursor written before the pair existed has HasPair false.
type CursorPosition struct {
	Time    time.Time
	ID      string
	SortBy  string
	Order   string
	HasPair bool
}

// DecodeCursorPosition parses a cursor emitted by EncodeCursor, or by an
// earlier version without the sort pair. The time and the id are required:
// a cursor without its time (t missing or null) is malformed, never read as
// the zero time. The pair is both sb and ob or neither, each one of its
// known values. Returns a typed error so handlers translate to HTTP 400
// rather than 500.
func DecodeCursorPosition(s string) (CursorPosition, error) {
	if s == "" {
		return CursorPosition{}, errors.New("empty cursor")
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return CursorPosition{}, errors.New("malformed cursor (not base64)")
	}
	var p cursorDecodePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return CursorPosition{}, errors.New("malformed cursor (not JSON)")
	}
	if p.T == nil {
		return CursorPosition{}, errors.New("malformed cursor (missing time)")
	}
	if p.I == "" {
		return CursorPosition{}, errors.New("malformed cursor (missing id)")
	}
	pos := CursorPosition{Time: p.T.UTC(), ID: p.I}
	switch {
	case p.SB == nil && p.OB == nil:
	case p.SB == nil || p.OB == nil:
		return CursorPosition{}, errors.New("malformed cursor (half a sort pair)")
	case *p.SB != SortUpdated && *p.SB != SortCreated:
		return CursorPosition{}, errors.New("malformed cursor (unknown sort column)")
	case *p.OB != OrderAsc && *p.OB != OrderDesc:
		return CursorPosition{}, errors.New("malformed cursor (unknown order)")
	default:
		pos.SortBy, pos.Order, pos.HasPair = *p.SB, *p.OB, true
	}
	return pos, nil
}

// DecodeCursor parses the cursor previously emitted by EncodeCursor into
// its position; the sort pair is not looked at. See DecodeCursorPosition.
func DecodeCursor(s string) (time.Time, string, error) {
	pos, err := DecodeCursorPosition(s)
	if err != nil {
		return time.Time{}, "", err
	}
	return pos.Time, pos.ID, nil
}

// CheckCursorOrder is the one rule a cursor's sort pair is checked by,
// against the pair of the request ("" — the defaults updated, desc). A
// cursor of another pair is ErrInvalidCursor. A cursor without a pair was
// written before the pair existed, for the default descending walk: it is
// accepted with order desc, and refused with asc.
//
// Only the public API calls it; the list domain does not re-check the
// cursor, and the MCP tools and the internal API keep their behaviour.
func CheckCursorOrder(pos CursorPosition, sortBy, order string) error {
	sortBy, order = normalizePair(sortBy, order)
	if !pos.HasPair {
		if order == OrderAsc {
			return ErrInvalidCursor
		}
		return nil
	}
	if pos.SortBy != sortBy || pos.Order != order {
		return ErrInvalidCursor
	}
	return nil
}
