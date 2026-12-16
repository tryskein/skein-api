package issues

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// The walk of a cross-project search is fixed by its first page and carried
// by its cursor, so every page of one walk reads the same list whatever the
// state of the embedder when the page is asked for.
const (
	// searchModeFTS pages through the full-text matches only: the
	// semantic layer did not take part on the first page (the match set
	// was not thin, no embedder is configured, or the layer could not be
	// read and the first page fell back to full text).
	searchModeFTS = "fts"
	// searchModeMixed pages through the full-text matches followed by the
	// rows only the semantic layer finds. Every page needs the semantic
	// layer; a page that cannot read it is refused with
	// ErrSemanticSearchUnavailable.
	searchModeMixed = "mixed"
)

// semanticTierOffset places a semantic row below every full-text score in
// the legacy key of a search cursor: the key of a semantic row was its
// similarity minus this offset, which is < 0 while a full-text score is
// ≥ 0. Cursors written before the walk mode carry only that key; the field
// is still written for an instance of that version reading a newer cursor.
const semanticTierOffset = 2.0

// searchPos is a position in the order a search walk pages by: every
// full-text match first, by score descending; then the semantic rows, by
// cosine distance ascending (the order their top-K is cut in); id
// descending breaks ties in both tiers. key is the exact value the
// database returned, so the cursor and the rows compare on equal terms.
type searchPos struct {
	semantic bool
	key      float64
	id       string
}

// before reports whether a comes before b in the walk order.
func (a searchPos) before(b searchPos) bool {
	if a.semantic != b.semantic {
		return !a.semantic
	}
	if a.key != b.key {
		if a.semantic {
			return a.key < b.key
		}
		return a.key > b.key
	}
	return a.id > b.id
}

// legacyKey is the single rank key cursors carried before the walk mode:
// the score of a full-text match, similarity − semanticTierOffset of a
// semantic row.
func (a searchPos) legacyKey() float64 {
	if a.semantic {
		return (1 - a.key) - semanticTierOffset
	}
	return a.key
}

// searchCursor is a decoded cursor of a search walk. mode is "" for a
// cursor written before the walk mode existed.
type searchCursor struct {
	pos  searchPos
	mode string
}

// searchCursorPayload is the JSON of a search cursor. T and I keep the
// shape of cursorPayload, so DecodeCursor (which callers use to refuse a
// malformed cursor before the query) still reads it and an instance that
// predates M, K and S still pages by T. K is the exact key of the position,
// S marks a semantic row, M is the walk mode.
type searchCursorPayload struct {
	T time.Time `json:"t"`
	I string    `json:"i"`
	M string    `json:"m,omitempty"`
	K *float64  `json:"k,omitempty"`
	S bool      `json:"s,omitempty"`
}

// encodeSearchCursor is the cursor after pos in a walk of mode.
func encodeSearchCursor(pos searchPos, mode string) string {
	k := pos.key
	b, _ := json.Marshal(searchCursorPayload{
		T: scoreToCursorTime(pos.legacyKey()),
		I: pos.id,
		M: mode,
		K: &k,
		S: pos.semantic,
	})
	return base64.RawURLEncoding.EncodeToString(b)
}

// errListCursorInSearch refuses a cursor of the issue list given to a
// search (decodeSearchCursor).
var errListCursorInSearch = errors.New("a cursor of the issue list, not of a search")

// maxLegacyCursorTime is the latest time a search cursor without a walk
// mode carries: its legacy key is at most maxCursorScore seconds.
var maxLegacyCursorTime = time.Unix(maxCursorScore, 0)

// CheckSearchCursor reports whether s is a search cursor this version can
// continue, by the same reading the search walk applies. It needs no
// database, so a caller can refuse a malformed cursor before it decides an
// answer without the walk (an unknown author gives an empty list).
func CheckSearchCursor(s string) error {
	_, err := decodeSearchCursor(s)
	return err
}

// decodeSearchCursor reads a search cursor. A cursor without a mode was
// written before the mode existed: a non-negative legacy key is the score
// of a full-text row, read as that position with the mode left "", and the
// walk continues as full text. A negative legacy key points into
// the semantic tier and is refused: it holds the similarity rounded to
// 1e-9, while the tier is now paged by the exact distance, so the row of
// the cursor itself could be read as after it and listed again. The client
// starts the walk again.
//
// A cursor of the issue list is not a search cursor and is refused: one
// that carries a sort pair (a search cursor never writes sb or ob), and
// one written before the pair existed, whose time lies beyond the legacy
// key of any search cursor (maxCursorScore seconds from the epoch).
func decodeSearchCursor(s string) (*searchCursor, error) {
	listPos, err := DecodeCursorPosition(s)
	if err != nil {
		return nil, err
	}
	if listPos.HasPair {
		return nil, errListCursorInSearch
	}
	t, id := listPos.Time, listPos.ID
	raw, _ := base64.RawURLEncoding.DecodeString(s) // DecodeCursorPosition read it
	var p searchCursorPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, errors.New("malformed cursor (not JSON)")
	}
	switch p.M {
	case "":
		// The bounds are compared as times, before the key is read: the
		// nanoseconds of a time far from the epoch overflow int64, and the
		// key read from them could land inside the range.
		if t.After(maxLegacyCursorTime) {
			return nil, errListCursorInSearch
		}
		if t.Before(time.Unix(0, 0)) {
			return nil, errors.New("a cursor of the semantic rows written before the walk mode; restart the search")
		}
		return &searchCursor{pos: searchPos{key: scoreFromCursorTime(t), id: id}}, nil
	case searchModeFTS, searchModeMixed:
	default:
		return nil, fmt.Errorf("malformed cursor (unknown walk mode %q)", p.M)
	}
	if p.K == nil {
		return nil, errors.New("malformed cursor (missing key)")
	}
	if p.S && p.M != searchModeMixed {
		return nil, errors.New("malformed cursor (a semantic row in a full-text walk)")
	}
	return &searchCursor{pos: searchPos{semantic: p.S, key: *p.K, id: id}, mode: p.M}, nil
}
