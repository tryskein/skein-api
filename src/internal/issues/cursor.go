package issues

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"
)

// cursorPayload is the keyset payload for the issues list. T is whichever
// timestamp the active sort uses (updated_at by default, created_at when
// the caller passed ?sort=created), I is the row's id (issues.id is text
// rather than uuid — store as string).
type cursorPayload struct {
	T time.Time `json:"t"`
	I string    `json:"i"`
}

// ErrInvalidCursor is returned by ListAllIssues for a cursor it cannot
// continue: one it cannot decode, one whose fields contradict each other,
// one from before the walk mode that points into the semantic tier, or one
// that names a walk this search may not take. It is the client's error (400
// at the API boundaries); the client starts the walk again from the first
// page.
var ErrInvalidCursor = errors.New("invalid cursor")

// EncodeCursor base64url-encodes the keyset cursor for the next page.
func EncodeCursor(t time.Time, id string) string {
	p := cursorPayload{T: t.UTC(), I: id}
	b, _ := json.Marshal(p)
	return base64.RawURLEncoding.EncodeToString(b)
}

// cursorDecodePayload is cursorPayload as DecodeCursor reads it: T is a
// pointer, so a cursor without t, or with t null, is told apart from one
// that carries a time.
type cursorDecodePayload struct {
	T *time.Time `json:"t"`
	I string     `json:"i"`
}

// DecodeCursor parses the cursor previously emitted by EncodeCursor.
// Both fields are required: a cursor without its time (t missing or null)
// is malformed, never read as the zero time. Returns a typed error so
// handlers translate to HTTP 400 rather than 500.
func DecodeCursor(s string) (time.Time, string, error) {
	if s == "" {
		return time.Time{}, "", errors.New("empty cursor")
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return time.Time{}, "", errors.New("malformed cursor (not base64)")
	}
	var p cursorDecodePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return time.Time{}, "", errors.New("malformed cursor (not JSON)")
	}
	if p.T == nil {
		return time.Time{}, "", errors.New("malformed cursor (missing time)")
	}
	if p.I == "" {
		return time.Time{}, "", errors.New("malformed cursor (missing id)")
	}
	return p.T.UTC(), p.I, nil
}
