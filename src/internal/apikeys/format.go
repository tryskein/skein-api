package apikeys

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// Key format: ska_<22 base64url chars>.
//
// 16 bytes of crypto/rand entropy → base64.RawURLEncoding (no padding) →
// 22 chars. Total length 26 incl. the literal "ska_" tag. 16 bytes (128
// bits) is the same entropy budget as a UUIDv4 — well past any realistic
// brute-force attack. The "ska_" prefix is for human recognition (similar
// to gh*, glpat-, etc.) and lets log scrapers spot leaked keys at a glance.
//
// The first 12 chars (prefix) are stored alongside the bcrypt hash so the
// middleware can do an O(1) DB lookup before the (relatively expensive)
// bcrypt verify. 12 chars covers "ska_" plus the first 8 random chars,
// which is more than enough to make collisions impossible in practice
// while still giving the audit log something distinctive to display.
//
// The constants live here, in the package that stores keys and imports no
// other package of the service, so configuration can check a key's shape;
// internal/auth generates and hashes keys with them.
const (
	KeyTag         = "ska_"
	KeyRandomBytes = 16 // → 22 base64url chars
	KeyPrefixLen   = 12 // first 12 chars of the plain key
)

// ErrInvalidKeyFormat is returned for a string that does not have the shape
// of a key.
var ErrInvalidKeyFormat = errors.New("invalid api key format")

// keyLen is the length of every generated key: the tag and the base64url
// text of KeyRandomBytes.
var keyLen = len(KeyTag) + base64.RawURLEncoding.EncodedLen(KeyRandomBytes)

// ValidateFormat checks that plain has the shape of a generated key: the
// "ska_" tag followed by exactly 22 characters of the base64url alphabet
// (A–Z, a–z, 0–9, "-", "_"). It is for a key chosen outside Skein
// (SKEIN_INITIAL_API_KEY); a key presented on a request is checked by its
// hash instead. The error wraps ErrInvalidKeyFormat and never contains the
// key or any part of it.
func ValidateFormat(plain string) error {
	rest, ok := strings.CutPrefix(plain, KeyTag)
	if !ok {
		return fmt.Errorf("%w: it must start with %q", ErrInvalidKeyFormat, KeyTag)
	}
	if len(plain) != keyLen {
		return fmt.Errorf("%w: it must be %d characters long: %q and %d base64url characters",
			ErrInvalidKeyFormat, keyLen, KeyTag, keyLen-len(KeyTag))
	}
	for i := 0; i < len(rest); i++ {
		if !isBase64URLChar(rest[i]) {
			return fmt.Errorf("%w: after %q only the characters A-Z, a-z, 0-9, - and _ are allowed",
				ErrInvalidKeyFormat, KeyTag)
		}
	}
	return nil
}

func isBase64URLChar(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
}
