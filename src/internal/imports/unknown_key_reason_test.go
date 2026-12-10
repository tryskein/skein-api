package imports

import (
	"strings"
	"testing"

	"skein-api/internal/errcode"
)

// TestCheckGraph_UnknownKeyReasons — sk-1200: the key of an unknown_key
// finding is the element the reference is on, so its reason names the
// member at the path and what the key is; it never quotes the manifest, so
// the brief finding keeps its whole path even for a key of the longest
// length in four-byte characters.
func TestCheckGraph_UnknownKeyReasons(t *testing.T) {
	long := strings.Repeat("\U0001F600", keyMaxLength)
	m := parsed(t, manifest(topOK,
		[]string{it("a", `"parent":`+quote(long)), it("b", `"status":"closed","closeOutcome":"duplicate","closeTarget":"t-gone"`)},
		[]string{edge(`"from":"f-gone","to":"a","type":"related"`), edge(`"from":"a","to":` + quote(long) + `,"type":"related"`)}))
	type keyReason struct{ key, reason string }
	// The reasons are written out, not taken from the code under test.
	want := map[string]keyReason{
		"items[0].parent":      {"a", "parent is not the key of any item; key is the item that names it"},
		"items[1].closeTarget": {"b", "closeTarget is not the key of any item; key is the item that names it"},
		"edges[0].from":        {"f-gone", "from is not the key of any item; key is that from"},
		"edges[1].to":          {"a", "to is not the key of any item; key is the from of the edge"},
	}
	got := map[string]keyReason{}
	for _, d := range CheckGraph(m, GraphOptions{}).Diagnostics {
		if d.Code != errcode.UnknownKey.String() {
			continue
		}
		got[d.Path] = keyReason{d.Key, d.Reason}
		if strings.Contains(d.Reason, long) || strings.Contains(d.Reason, "gone") {
			t.Errorf("%s: the reason %q quotes the manifest", d.Path, d.Reason)
		}
		if b := d.Brief(); b.Path != d.Path || b.Reason != d.Reason || briefSize(b) > MaxBriefBytes {
			t.Errorf("%s: the brief finding %+v (%d bytes) lost its path or reason", d.Path, b, briefSize(b))
		}
	}
	for path, w := range want {
		if got[path] != w {
			t.Errorf("%s: key and reason %+v, want %+v", path, got[path], w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("unknown_key findings %v, want %v", got, want)
	}
}

// TestPresentation_MessageCountsErrors — sk-1200: one error is "1 error".
func TestPresentation_MessageCountsErrors(t *testing.T) {
	cases := []struct {
		code  errcode.Code
		count int
		want  string
	}{
		{errcode.ImportFailed, 1, "the import failed with 1 error; nothing of it is left"},
		{errcode.ImportFailed, 2, "the import failed with 2 errors; nothing of it is left"},
		{errcode.ImportRejected, 1, "the manifest has 1 error; nothing was written"},
		{errcode.ImportRejected, 250, "the manifest has 250 errors; nothing was written"},
	}
	for _, tc := range cases {
		p := Presentation{Code: tc.code}
		p.Doc.ErrorCount = tc.count
		if got := p.Message(); got != tc.want {
			t.Errorf("%s with %d: %q, want %q", tc.code, tc.count, got, tc.want)
		}
	}
}
