package imports

import (
	"testing"

	"skein-api/internal/issues"
)

// TestCreateInput_ReviewDefault — the review default fixed at acceptance
// applies to an item that starts open or in progress and says nothing of
// review; an explicit flag wins, and an item in any other status gets none.
func TestCreateInput_ReviewDefault(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		name   string
		status string
		wants  *bool
		want   *bool
	}{
		{name: "open by default", status: "", want: &yes},
		{name: "in progress", status: issues.StatusInProgress, want: &yes},
		{name: "closed", status: issues.StatusClosed, want: nil},
		{name: "standing", status: issues.StatusStanding, want: nil},
		{name: "in progress with an explicit flag", status: issues.StatusInProgress, wants: &no, want: &no},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := createInput(Item{Key: "a", Type: "task", Title: "T", Status: tc.status, WantsReview: tc.wants},
				Defaults{Review: true}, false, "imp", "P-1")
			got := in.ReviewRequired
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Errorf("review required %s, want %s", flag(got), flag(tc.want))
			}
		})
	}
}

// TestCreateInput_DefaultAssignee — the creator is assigned by default
// only to an item that names no assignee, is not explicitly unassigned,
// is not standing and has no one else's ancestor above it.
func TestCreateInput_DefaultAssignee(t *testing.T) {
	bob := "bob"
	d := Defaults{Assignee: "alice"}
	for _, tc := range []struct {
		name    string
		item    Item
		foreign bool
		want    string
		byDflt  bool
	}{
		{name: "an ordinary item", item: Item{}, want: "alice", byDflt: true},
		{name: "explicitly unassigned", item: Item{Unassigned: true}},
		{name: "standing", item: Item{Status: issues.StatusStanding}},
		{name: "under someone else's ancestor", item: Item{}, foreign: true},
		{name: "an explicit assignee", item: Item{Assignee: &bob}, want: "bob"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			it := tc.item
			it.Key, it.Type, it.Title = "a", "task", "T"
			in := createInput(it, d, tc.foreign, "imp", "P-1")
			got := ""
			if in.Assignee != nil {
				got = *in.Assignee
			}
			if got != tc.want || in.Import.DefaultAssignee != tc.byDflt {
				t.Errorf("assignee %q (by default %v), want %q (by default %v)", got, in.Import.DefaultAssignee, tc.want, tc.byDflt)
			}
		})
	}
}

func flag(b *bool) string {
	if b == nil {
		return "unset"
	}
	if *b {
		return "true"
	}
	return "false"
}
