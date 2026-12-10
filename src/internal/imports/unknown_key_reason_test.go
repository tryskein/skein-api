package imports

import (
	"testing"

	"skein-api/internal/errcode"
)

// TestCheckGraph_UnknownKeyNamesTheMissingKey — sk-1200: the key of an
// unknown_key finding is the element the reference is on, so its reason
// names the key no item has.
func TestCheckGraph_UnknownKeyNamesTheMissingKey(t *testing.T) {
	m := parsed(t, manifest(topOK,
		[]string{it("a", `"parent":"p-gone"`), it("b", `"status":"closed","closeOutcome":"duplicate","closeTarget":"t-gone"`)},
		[]string{edge(`"from":"f-gone","to":"a","type":"related"`), edge(`"from":"a","to":"to-gone","type":"related"`)}))
	want := map[string]string{
		"items[0].parent":      `no item has the key "p-gone"`,
		"items[1].closeTarget": `no item has the key "t-gone"`,
		"edges[0].from":        `no item has the key "f-gone"`,
		"edges[1].to":          `no item has the key "to-gone"`,
	}
	got := map[string]string{}
	for _, d := range CheckGraph(m, GraphOptions{}).Diagnostics {
		if d.Code == errcode.UnknownKey.String() {
			got[d.Path] = d.Reason
		}
	}
	for path, reason := range want {
		if got[path] != reason {
			t.Errorf("%s: reason %q, want %q", path, got[path], reason)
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
