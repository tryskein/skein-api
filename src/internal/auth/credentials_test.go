package auth_test

// credentials_test.go — matrix row 2 (US-2, D5, INV-5, SC-002). Reference —
// the list of US-2 in the spec, written before the code: a Skein key is a
// value of the key shape whose every byte is ASCII; the native values are the
// non-empty values of X-Skein-Api-Key across fields and comma lists, trimmed
// of outer spaces and tabs; seven outcomes, decided in the order repeated
// Authorization → repeated native header → none/native/bearer/both/conflict;
// a foreign Authorization never becomes a credential and is flagged as
// dropped.

import (
	"net/http"
	"strings"
	"testing"

	"skein-api/internal/auth"
)

// Two distinct ASCII keys of the Skein shape (tag + 8 or more characters).
const (
	credKeyA = "ska_aaaaaaaa1111"
	credKeyB = "ska_bbbbbbbb2222"
)

func TestIsSkeinKeyValue(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"ASCII key of the shape", credKeyA, true},
		{"shortest shape (12 bytes)", "ska_abcdefgh", true},
		{"one byte short", "ska_abcdefg", false},
		{"0x7F is still ASCII", "ska_abcdefg\x7f", true},
		{"one byte above ASCII", "ska_abcdefg\x80", false},
		{"non-ASCII, 12 bytes", "ska_éééé", false},
		{"non-ASCII, 12 UTF-16 characters", "ska_éééééééé", false},
		{"tag in another case", "SKA_abcdefgh", false},
		{"monitor token tag", "skm_abcdefghijkl", false},
		{"empty", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := auth.IsSkeinKeyValue(c.in); got != c.want {
				t.Fatalf("IsSkeinKeyValue(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

func TestClassifyMCPCredentials(t *testing.T) {
	type want struct {
		outcome auth.CredentialOutcome
		dropped bool
		key     string
	}
	cases := []struct {
		name   string
		native []string // X-Skein-Api-Key fields, in order; nil = absent
		authz  []string // Authorization fields, in order; nil = absent
		want   want
	}{
		// The five outcomes with at most one native value.
		{"nothing", nil, nil, want{auth.CredentialsNone, false, ""}},
		{"native header only", []string{credKeyA}, nil, want{auth.CredentialsNative, false, credKeyA}},
		{"native value trimmed of spaces and tabs", []string{" \t" + credKeyA + "\t "}, nil, want{auth.CredentialsNative, false, credKeyA}},
		{"Bearer only", nil, []string{"Bearer " + credKeyA}, want{auth.CredentialsBearer, false, credKeyA}},
		{"scheme in lower case", nil, []string{"bearer " + credKeyA}, want{auth.CredentialsBearer, false, credKeyA}},
		{"scheme in upper case", nil, []string{"BEARER " + credKeyA}, want{auth.CredentialsBearer, false, credKeyA}},
		{"Bearer field with outer spaces and tabs", nil, []string{" \tBearer   " + credKeyA + " \t"}, want{auth.CredentialsBearer, false, credKeyA}},
		{"both matching", []string{credKeyA}, []string{"Bearer " + credKeyA}, want{auth.CredentialsBothMatching, false, credKeyA}},
		{"both differ", []string{credKeyA}, []string{"Bearer " + credKeyB}, want{auth.CredentialsConflict, false, ""}},

		// Empty native values are not values.
		{"empty native field next to a Bearer", []string{""}, []string{"Bearer " + credKeyA}, want{auth.CredentialsBearer, false, credKeyA}},
		{"blank native field next to a Bearer", []string{" \t "}, []string{"Bearer " + credKeyA}, want{auth.CredentialsBearer, false, credKeyA}},
		{"empty field next to one non-empty", []string{"", credKeyA}, nil, want{auth.CredentialsNative, false, credKeyA}},
		{"empty comma part next to one non-empty", []string{credKeyA + ", "}, nil, want{auth.CredentialsNative, false, credKeyA}},

		// Outcome 7: more than one non-empty native value.
		{"two native fields, different", []string{credKeyA, credKeyB}, nil, want{auth.CredentialsNativeRepeated, false, ""}},
		{"two native fields, equal", []string{credKeyA, credKeyA}, nil, want{auth.CredentialsNativeRepeated, false, ""}},
		{"comma list, different", []string{credKeyA + ", " + credKeyB}, nil, want{auth.CredentialsNativeRepeated, false, ""}},
		{"comma list, equal", []string{credKeyA + "," + credKeyA}, nil, want{auth.CredentialsNativeRepeated, false, ""}},

		// Outcome 6: Authorization repeated with a Skein key among its values.
		{"Authorization twice, both Skein keys", nil, []string{"Bearer " + credKeyA, "Bearer " + credKeyA}, want{auth.CredentialsAuthorizationRepeated, false, ""}},
		{"Authorization twice, one Skein key", []string{credKeyA}, []string{"Basic dXNlcjpwYXNz", "Bearer " + credKeyA}, want{auth.CredentialsAuthorizationRepeated, false, ""}},

		// The order of the rules on requests that match several.
		{"both repeats → 6", []string{credKeyA, credKeyB}, []string{"Bearer " + credKeyA, "Bearer " + credKeyB}, want{auth.CredentialsAuthorizationRepeated, false, ""}},
		{"two different native + Bearer equal to one → 7", []string{credKeyA, credKeyB}, []string{"Bearer " + credKeyA}, want{auth.CredentialsNativeRepeated, false, ""}},
		{"two equal native + the same Bearer → 7", []string{credKeyA, credKeyA}, []string{"Bearer " + credKeyA}, want{auth.CredentialsNativeRepeated, false, ""}},

		// A foreign Authorization is dropped and flagged, never a credential.
		{"foreign bearer alone", nil, []string{"Bearer eyJhbGciOiJSUzI1NiJ9.e30.c2ln"}, want{auth.CredentialsNone, true, ""}},
		{"other scheme next to a native key", []string{credKeyA}, []string{"Basic dXNlcjpwYXNz"}, want{auth.CredentialsNative, true, credKeyA}},
		{"repeated foreign Authorization next to a native key", []string{credKeyA}, []string{"Bearer eyJ.a.b", "Bearer eyJ.c.d"}, want{auth.CredentialsNative, true, credKeyA}},
		{"scheme glued to the token", []string{credKeyA}, []string{"Bearer" + credKeyB}, want{auth.CredentialsNative, true, credKeyA}},
		{"the scheme alone", []string{credKeyA}, []string{"Bearer"}, want{auth.CredentialsNative, true, credKeyA}},
		{"a field shorter than the scheme", []string{credKeyA}, []string{"Basic"}, want{auth.CredentialsNative, true, credKeyA}},
		{"another six-letter scheme with a Skein key", []string{credKeyA}, []string{"Digest " + credKeyB}, want{auth.CredentialsNative, true, credKeyA}},
		{"non-ASCII 12 bytes next to a native key", []string{credKeyA}, []string{"Bearer ska_éééé"}, want{auth.CredentialsNative, true, credKeyA}},
		{"non-ASCII 12 UTF-16 characters next to a native key", []string{credKeyA}, []string{"Bearer ska_éééééééé"}, want{auth.CredentialsNative, true, credKeyA}},
		{"tag and eight trailing tabs next to a native key", []string{credKeyA}, []string{"Bearer ska_" + strings.Repeat("\t", 8)}, want{auth.CredentialsNative, true, credKeyA}},
		{"native repeat with a foreign Authorization", []string{credKeyA, credKeyB}, []string{"Bearer eyJ.a.b"}, want{auth.CredentialsNativeRepeated, true, ""}},

		// Only SP and HTAB are trimmed: an inner tab or another control
		// character keeps the value a different key.
		{"inner tab, 13 ASCII bytes, next to another native key", []string{credKeyA}, []string{"Bearer ska_abcd\tefgh"}, want{auth.CredentialsConflict, false, ""}},
		{"trailing vertical tabs are not trimmed", []string{credKeyA}, []string{"Bearer ska_" + strings.Repeat("\v", 8)}, want{auth.CredentialsConflict, false, ""}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := http.Header{}
			for _, v := range c.native {
				h.Add(auth.HeaderAPIKey, v)
			}
			for _, v := range c.authz {
				h.Add("Authorization", v)
			}
			got := auth.ClassifyMCPCredentials(h)
			if got.Outcome != c.want.outcome || got.ForeignBearerDropped != c.want.dropped || got.Key != c.want.key {
				t.Fatalf("ClassifyMCPCredentials = {%s, dropped=%v, key=%q}, want {%s, dropped=%v, key=%q}",
					got.Outcome, got.ForeignBearerDropped, got.Key, c.want.outcome, c.want.dropped, c.want.key)
			}
		})
	}
}

// TestMCPCredentials_RejectionReason — the three refused outcomes carry the
// reason literals the spec fixes as the response contract; the others carry
// none.
func TestMCPCredentials_RejectionReason(t *testing.T) {
	cases := []struct {
		outcome auth.CredentialOutcome
		want    string
	}{
		{auth.CredentialsConflict, "X-Skein-Api-Key and Authorization carry different credentials"},
		{auth.CredentialsAuthorizationRepeated, "Authorization was sent more than once"},
		{auth.CredentialsNativeRepeated, "X-Skein-Api-Key was sent more than once"},
		{auth.CredentialsNone, ""},
		{auth.CredentialsNative, ""},
		{auth.CredentialsBearer, ""},
		{auth.CredentialsBothMatching, ""},
	}
	for _, c := range cases {
		t.Run(string(c.outcome), func(t *testing.T) {
			if got := (auth.MCPCredentials{Outcome: c.outcome}).RejectionReason(); got != c.want {
				t.Fatalf("RejectionReason() = %q, want %q", got, c.want)
			}
		})
	}
}
