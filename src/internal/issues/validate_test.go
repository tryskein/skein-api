package issues

import (
	"strings"
	"testing"
)

// TestValidateStatus_AcceptsStanding pins sk-118 (F2a): 'standing' is now
// a valid stored status. ValidateStatus must return it canonicalised and
// without error. The remaining cases keep the pre-existing contract green
// (the 4 lifecycle statuses accepted, 'blocked' rejected with the derived
// code, and a garbage value rejected with invalid_status).
func TestValidateStatus_AcceptsStanding(t *testing.T) {
	got, err := ValidateStatus("standing")
	if err != nil {
		t.Fatalf("ValidateStatus(standing) returned error: %v", err)
	}
	if got != StatusStanding {
		t.Fatalf("ValidateStatus(standing) = %q, want %q", got, StatusStanding)
	}

	// Trims surrounding whitespace, same as the other statuses.
	got, err = ValidateStatus("  standing  ")
	if err != nil {
		t.Fatalf("ValidateStatus(padded standing) returned error: %v", err)
	}
	if got != StatusStanding {
		t.Fatalf("ValidateStatus(padded standing) = %q, want %q", got, StatusStanding)
	}
}

// TestValidateStatus_ExistingCasesStillGreen guards against regressions in
// the rest of the closed set while F2a widens it.
func TestValidateStatus_ExistingCasesStillGreen(t *testing.T) {
	for _, s := range []string{StatusOpen, StatusInProgress, StatusDeferred, StatusClosed} {
		got, err := ValidateStatus(s)
		if err != nil {
			t.Errorf("ValidateStatus(%q) returned error: %v", s, err)
			continue
		}
		if got != s {
			t.Errorf("ValidateStatus(%q) = %q, want %q", s, got, s)
		}
	}

	// 'blocked' is still rejected with its dedicated derived-status code.
	if _, err := ValidateStatus(StatusBlocked); err == nil {
		t.Errorf("ValidateStatus(blocked) should error")
	} else if ve, ok := IsValidationError(err); !ok || ve.Code != "blocked_is_derived" {
		t.Errorf("ValidateStatus(blocked) code = %v, want blocked_is_derived", err)
	}

	// An unknown value is rejected with invalid_status.
	if _, err := ValidateStatus("bogus"); err == nil {
		t.Errorf("ValidateStatus(bogus) should error")
	} else if ve, ok := IsValidationError(err); !ok || ve.Code != "invalid_status" {
		t.Errorf("ValidateStatus(bogus) code = %v, want invalid_status", err)
	}
}

// TestValidateTitle_LengthInCharacters — every surface documents the title
// as 1..1000 characters; a title is counted in characters, not in the bytes
// of its UTF-8 form, so a non-ASCII title is held to the same limit.
func TestValidateTitle_LengthInCharacters(t *testing.T) {
	cases := []struct {
		name  string
		title string
		ok    bool
	}{
		{"1000 ASCII characters", strings.Repeat("a", 1000), true},
		{"1001 ASCII characters", strings.Repeat("a", 1001), false},
		{"1000 Cyrillic characters", strings.Repeat("ж", 1000), true},
		{"1001 Cyrillic characters", strings.Repeat("ж", 1001), false},
		{"surrounding spaces are not counted", "  " + strings.Repeat("ж", 1000) + "  ", true},
		{"blank", "   ", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ValidateTitle(c.title)
			if (err == nil) != c.ok {
				t.Fatalf("ValidateTitle(%d runes) = %v, want ok=%v", len([]rune(c.title)), err, c.ok)
			}
			if err != nil {
				if ve, ok := IsValidationError(err); !ok || ve.Code != "invalid_title" {
					t.Errorf("ValidateTitle error = %v, want code invalid_title", err)
				}
			}
		})
	}
}

// TestValidateLabel_LengthInCharacters — a label is at most 100
// characters, counted as characters like the title, not as UTF-8 bytes.
func TestValidateLabel_LengthInCharacters(t *testing.T) {
	cases := []struct {
		name  string
		label string
		ok    bool
	}{
		{"100 ASCII characters", strings.Repeat("a", 100), true},
		{"101 ASCII characters", strings.Repeat("a", 101), false},
		{"100 Cyrillic characters", strings.Repeat("ж", 100), true},
		{"101 Cyrillic characters", strings.Repeat("ж", 101), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ValidateLabel(c.label)
			if (err == nil) != c.ok {
				t.Fatalf("ValidateLabel(%d runes) = %v, want ok=%v", len([]rune(c.label)), err, c.ok)
			}
			if err != nil {
				if ve, ok := IsValidationError(err); !ok || ve.Code != "invalid_label" {
					t.Errorf("ValidateLabel error = %v, want code invalid_label", err)
				}
			}
		})
	}
}

// TestValidFullID: the forms of a full issue id the generators make are
// accepted — counter, hash, custom suffix (one ending with a dot too),
// children and grandchildren, a prefix with a hyphen, any case — within the
// length of the id column; forms no generator makes, and whitespace
// anywhere, are refused.
func TestValidFullID(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a", n) }
	for _, tc := range []struct {
		name string
		id   string
		ok   bool
	}{
		{"counter", "p-42", true},
		{"hash", "p-k7x2m9", true},
		{"custom suffix", "demo-migration-0_4", true},
		{"custom root ending with a dot", "demo-42.", true},
		{"child", "p-42.1", true},
		{"grandchild", "p-42.5.1", true},
		{"prefix with a hyphen", "my-proj-7", true},
		{"upper case", "DEMO-42", true},
		{"root suffix of 500", "p-" + long(500), true},
		{"root suffix of 501", "p-" + long(501), false},
		{"root suffix of 500 with a child", "p-" + long(500) + ".1", true},
		{"1000 characters", "p-" + long(400) + strings.Repeat(".1", 299), true},
		{"1001 characters", "p-" + long(401) + strings.Repeat(".1", 299), false},
		{"empty", "", false},
		{"hyphen alone", "-", false},
		{"no suffix", "demo-", false},
		{"no prefix", "-42", false},
		{"prefix not starting with a letter", "1demo-42", false},
		{"suffix not starting with a letter or digit", "demo-_42", false},
		{"slash", "demo-4/2", false},
		{"double quote", `demo-"42`, false},
		{"single quote", "demo-'42", false},
		{"leading space", " demo-42", false},
		{"trailing space", "demo-42 ", false},
		{"space left of the hyphen", "demo -42", false},
		{"space right of the hyphen", "demo- 42", false},
		{"space left of the dot", "demo-42 .1", false},
		{"space right of the dot", "demo-42. 1", false},
		{"tab inside", "demo-4\t2", false},
		{"no hyphen", "demo42", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidFullID(tc.id); got != tc.ok {
				t.Errorf("ValidFullID(%q) = %v, want %v", tc.id, got, tc.ok)
			}
		})
	}
}
