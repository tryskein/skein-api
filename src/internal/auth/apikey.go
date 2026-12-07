package auth

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"

	"golang.org/x/crypto/bcrypt"

	"skein-api/internal/apikeys"
)

// API key format: ska_<22 base64url chars>. The format and its reasons are
// described in internal/apikeys/format.go, where the constants live; these
// names are the ones the rest of the service uses.
const (
	APIKeyTag         = apikeys.KeyTag
	APIKeyRandomBytes = apikeys.KeyRandomBytes
	APIKeyPrefixLen   = apikeys.KeyPrefixLen
)

// ErrInvalidAPIKeyFormat is the sentinel of a string that does not have the
// shape of an API key (apikeys.ValidateFormat). Real auth failures come
// from the LookupByPrefix → bcrypt path.
var ErrInvalidAPIKeyFormat = apikeys.ErrInvalidKeyFormat

// GenerateAPIKey returns a fresh API key plus the derived prefix and
// bcrypt hash, suitable for storage. The plain string is shown to the
// user exactly once (via the create response) and never persisted.
//
// Errors:
//   - rand.Read failures (extremely rare; surfaced verbatim).
//   - bcrypt.GenerateFromPassword failures (cost out of range, etc.).
func GenerateAPIKey(bcryptCost int) (plain, prefix, hash string, err error) {
	buf := make([]byte, APIKeyRandomBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", "", "", fmt.Errorf("api key entropy: %w", err)
	}
	plain = APIKeyTag + base64.RawURLEncoding.EncodeToString(buf)
	prefix, hash, err = HashAPIKey(plain, bcryptCost)
	if err != nil {
		return "", "", "", err
	}
	return plain, prefix, hash, nil
}

// HashAPIKey derives what the store keeps for the key plain: its prefix and
// its bcrypt hash at bcryptCost. GenerateAPIKey uses it for a fresh key;
// a key chosen outside Skein is hashed the same way after
// apikeys.ValidateFormat.
func HashAPIKey(plain string, bcryptCost int) (prefix, hash string, err error) {
	hashBytes, err := bcrypt.GenerateFromPassword([]byte(plain), bcryptCost)
	if err != nil {
		return "", "", fmt.Errorf("bcrypt hash api key: %w", err)
	}
	return ExtractPrefix(plain), string(hashBytes), nil
}

// ExtractPrefix slices off the first APIKeyPrefixLen characters of plain.
// Returns empty string for too-short input — callers should treat this as
// a malformed key and return 401 without hitting the DB. We intentionally
// don't validate the "ska_" tag here: forwarding a wrong-tag key into
// LookupByPrefix gives the same 401 outcome and means the format check
// lives in exactly one place (ParseAndAuthenticate-side, not here).
func ExtractPrefix(plain string) string {
	if len(plain) < APIKeyPrefixLen {
		return ""
	}
	return plain[:APIKeyPrefixLen]
}

// VerifyAPIKey compares the supplied plaintext against a stored bcrypt
// hash. Returns ErrPasswordMismatch on a clean negative, a wrapped error
// on malformed-hash / oversized-input cases, and nil on success. We
// reuse the password Verify primitive instead of duplicating bcrypt
// branching logic — the mismatch sentinel is shared so the middleware
// can map both password and api-key failures to the same 401.
func VerifyAPIKey(hash, plain string) error {
	return Verify(hash, plain)
}

// MaskAPIKey renders an API key for safe logging. The full plaintext is a
// credential and must NEVER appear in logs; the masked form keeps just
// enough to correlate audit entries (last 4 chars) without leaking
// material that could be used to authenticate.
//
// Examples:
//
//	"ska_abc123def456ghi789jklm" → "ska_xxxx…jklm"
//	""                            → "<empty>"
//	"too-short"                   → "<malformed>"
func MaskAPIKey(plain string) string {
	if plain == "" {
		return "<empty>"
	}
	if len(plain) < len(APIKeyTag)+8 {
		return "<malformed>"
	}
	last4 := plain[len(plain)-4:]
	return APIKeyTag + "xxxx…" + last4
}

// IsAPIKeyShape returns true when s is at least long enough and starts with
// the "ska_" tag — a cheap filter the middleware can use to short-circuit
// obviously-invalid inputs before doing a DB lookup. Not a security check;
// only a hint.
func IsAPIKeyShape(s string) bool {
	return len(s) >= len(APIKeyTag)+8 && strings.HasPrefix(s, APIKeyTag)
}
