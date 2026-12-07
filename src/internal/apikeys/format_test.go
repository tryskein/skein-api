package apikeys_test

import (
	"errors"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
)

// TestValidateFormat — the shape SKEIN_INITIAL_API_KEY must have, from the
// task: the "ska_" tag, the length and the alphabet of the keys
// auth.GenerateAPIKey issues (16 random bytes in unpadded base64url, 22
// characters). A refusal wraps ErrInvalidKeyFormat and quotes no part of the
// value.
func TestValidateFormat(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		ok    bool
	}{
		{"every base64url character", "ska_AZaz09-_AZaz09-_AZaz09", true},
		{"empty", "", false},
		{"tag only", "ska_", false},
		{"other tag", "skm_AbCdEfGhIjKlMnOpQrStUv", false},
		{"upper-case tag", "SKA_AbCdEfGhIjKlMnOpQrStUv", false},
		{"one character short", "ska_AbCdEfGhIjKlMnOpQrStU", false},
		{"one character long", "ska_AbCdEfGhIjKlMnOpQrStUvW", false},
		{"standard base64 plus", "ska_AbCdEfGhIjKlMnOpQrSt+v", false},
		{"standard base64 slash", "ska_AbCdEfGhIjKlMnOpQrSt/v", false},
		{"padding", "ska_AbCdEfGhIjKlMnOpQrSt==", false},
		{"inner space", "ska_AbCdEfGhIjK MnOpQrStUv", false},
		{"trailing newline", "ska_AbCdEfGhIjKlMnOpQrStU\n", false},
		{"non-ASCII letter", "ska_AbCdEfGhIjKlMnOpQrStЖ", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := apikeys.ValidateFormat(tc.value)
			if tc.ok {
				if err != nil {
					t.Fatalf("ValidateFormat = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, apikeys.ErrInvalidKeyFormat) {
				t.Fatalf("ValidateFormat = %v, want ErrInvalidKeyFormat", err)
			}
			if body := strings.TrimPrefix(tc.value, "ska_"); len(body) >= 4 && strings.Contains(err.Error(), body[:4]) {
				t.Errorf("refusal %q quotes the value", err)
			}
		})
	}
}

// TestValidateFormat_AcceptsGeneratedKeys — every key the service issues has
// the accepted shape: a key copied from the API keys page is a valid value.
func TestValidateFormat_AcceptsGeneratedKeys(t *testing.T) {
	for range 64 {
		plain, _, _, err := auth.GenerateAPIKey(bcrypt.MinCost)
		if err != nil {
			t.Fatal(err)
		}
		if err := apikeys.ValidateFormat(plain); err != nil {
			t.Fatalf("ValidateFormat(generated key) = %v", err)
		}
	}
}
