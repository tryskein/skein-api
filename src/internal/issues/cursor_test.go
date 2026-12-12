package issues

import (
	"encoding/base64"
	"testing"
	"time"
)

// TestDecodeCursor_RequiresBothFields: a list cursor carries the time of
// its row and its id. One without the time — t missing or null — is
// malformed, not a position at the zero time (which would page past every
// row and answer an empty page).
func TestDecodeCursor_RequiresBothFields(t *testing.T) {
	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for _, tc := range []struct{ name, cursor string }{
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
	ts, id, err := DecodeCursor(EncodeCursor(at, "a-1"))
	if err != nil || !ts.Equal(at) || id != "a-1" {
		t.Errorf("DecodeCursor of a cursor of (%v, a-1) = (%v, %q, %v)", at, ts, id, err)
	}
}
