package imports

import (
	"math"
	"strconv"
	"testing"

	"skein-api/internal/issues"
)

// TestRangeIDs_ShortRangeAtAHighCounter — FR-006: the ids of a reserved
// range are prefix.First … prefix.Last whatever the value the counter has
// reached; a range of one value at the top of the int range is one id.
func TestRangeIDs_ShortRangeAtAHighCounter(t *testing.T) {
	cases := []struct {
		name   string
		prefix string
		sep    string
		r      issues.IDRange
		want   []string
	}{
		{"two child ids", "demo-1", ".", issues.IDRange{First: 7, Last: 8}, []string{"demo-1.7", "demo-1.8"}},
		{"one project id at the top of the int range", "demo", "-", issues.IDRange{First: math.MaxInt - 1, Last: math.MaxInt - 1},
			[]string{"demo-" + strconv.Itoa(math.MaxInt-1)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RangeIDs(tc.prefix, tc.sep, tc.r)
			if len(got) != len(tc.want) {
				t.Fatalf("RangeIDs(%+v) = %v, want %v", tc.r, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("RangeIDs(%+v)[%d] = %q, want %q", tc.r, i, got[i], tc.want[i])
				}
			}
		})
	}
}
