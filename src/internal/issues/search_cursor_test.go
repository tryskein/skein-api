package issues

import (
	"encoding/base64"
	"testing"
)

// TestSearchCursor_ExactPosition: the cursor of a search walk gives back
// the exact key and the walk mode it was written with, so the row right
// after the cursor's row is after it even when the two keys differ by less
// than the 1e-9 the legacy key keeps.
func TestSearchCursor_ExactPosition(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pos, next searchPos
		mode      string
	}{
		{"full-text score", searchPos{key: 0.0607927124, id: "a-2"}, searchPos{key: 0.0607927124 - 1e-12, id: "a-9"}, searchModeFTS},
		{"semantic distance", searchPos{semantic: true, key: 0.25, id: "a-2"}, searchPos{semantic: true, key: 0.25 + 1e-12, id: "a-9"}, searchModeMixed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cur, err := decodeSearchCursor(encodeSearchCursor(tc.pos, tc.mode))
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if cur.pos != tc.pos || cur.mode != tc.mode {
				t.Fatalf("decoded %+v mode %q, want %+v mode %q", cur.pos, cur.mode, tc.pos, tc.mode)
			}
			if !cur.pos.before(tc.next) {
				t.Errorf("%+v is not after the cursor %+v", tc.next, cur.pos)
			}
			if cur.pos.before(tc.pos) {
				t.Errorf("the cursor's own row %+v is after it", tc.pos)
			}
		})
	}
}

// TestSearchCursor_Legacy: a cursor without a walk mode whose t carries the
// score of a full-text row is read as that position, the mode left
// undecided.
func TestSearchCursor_Legacy(t *testing.T) {
	cur, err := decodeSearchCursor(EncodeCursor(scoreToCursorTime(0.5), "a-1"))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if want := (searchPos{key: 0.5, id: "a-1"}); cur.pos != want || cur.mode != "" {
		t.Errorf("decoded %+v mode %q, want %+v and no mode", cur.pos, cur.mode, want)
	}
}

// TestSearchCursor_LegacySemanticRefused: a cursor without a walk mode
// whose t carries a semantic row (similarity − 2, rounded to 1e-9) is
// refused. Its exact distance is lost: read back, the row of the cursor
// itself, whose distance differs from the rounded one by less than 1e-9,
// would be after the cursor and listed again.
func TestSearchCursor_LegacySemanticRefused(t *testing.T) {
	row := searchPos{semantic: true, key: 0.25 + 1e-12, id: "a-1"}
	legacy := EncodeCursor(scoreToCursorTime(row.legacyKey()), row.id)
	if cur, err := decodeSearchCursor(legacy); err == nil {
		t.Fatalf("decoded as %+v mode %q, want a refusal", cur.pos, cur.mode)
	}
}

// TestSearchCursor_Refused: a cursor whose walk mode is unknown, which has
// a mode but no key, or which puts a semantic row in a full-text walk is
// refused rather than read as some position.
func TestSearchCursor_Refused(t *testing.T) {
	for _, payload := range []string{
		`{"t":"1970-01-01T00:00:00.5Z","i":"a-1","m":"semantic","k":0.5}`,
		`{"t":"1970-01-01T00:00:00.5Z","i":"a-1","m":"mixed"}`,
		`{"t":"1970-01-01T00:00:00.5Z","i":"a-1","m":"fts","k":0.5,"s":true}`,
	} {
		if cur, err := decodeSearchCursor(base64.RawURLEncoding.EncodeToString([]byte(payload))); err == nil {
			t.Errorf("%s: decoded as %+v, want a refusal", payload, cur)
		}
	}
}
