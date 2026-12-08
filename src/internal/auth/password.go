// Package auth implements skein-api's standalone authentication primitives:
// password hashing/verification, header parsing for the
// skein-web (BFF) → skein-api hop, and the admin bootstrap path that seeds
// the very first user from environment variables.
//
// All public symbols here are stable across the auth-related slices (R1.1,
// R5.x). Higher-level orchestration (login, /me, logout) lives in the
// handler package — this package only provides primitives.
package auth

import (
	"errors"
	"fmt"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

// PasswordMinLen is the minimum length of a new password in CHARACTERS
// (Unicode code points, utf8.RuneCountInString), not bytes: 12 since
// sk-977.7.20. Enforced on every path that sets a password: the users store
// (CreateUser, UpdateUser, ChangePassword, the self-service routes) and the
// creation of the first administrator (Bootstrap). Existing passwords are
// never re-checked: sign-in compares the hash only.
const PasswordMinLen = 12

// PasswordMaxBytes is bcrypt's structural ceiling (Blowfish key schedule),
// not a version-specific quirk: bcrypt.GenerateFromPassword refuses a longer
// input regardless of cost. A password need not be long in characters to
// cross it: 64 Cyrillic characters (2 bytes each) or 64 emoji (up to 4) are
// past it.
const PasswordMaxBytes = 72

// ErrPasswordTooShort and ErrPasswordTooLong are the two refusals of
// CheckPasswordPolicy.
var (
	ErrPasswordTooShort = fmt.Errorf("password is shorter than %d characters", PasswordMinLen)
	ErrPasswordTooLong  = fmt.Errorf("password exceeds %d bytes when UTF-8 encoded", PasswordMaxBytes)
)

// CheckPasswordPolicy is the length policy of a new password: at least
// PasswordMinLen characters and at most PasswordMaxBytes bytes. It is
// checked before any bcrypt call, so a too long password is refused as such
// rather than failing inside Hash.
func CheckPasswordPolicy(p string) error {
	if utf8.RuneCountInString(p) < PasswordMinLen {
		return ErrPasswordTooShort
	}
	if len(p) > PasswordMaxBytes {
		return ErrPasswordTooLong
	}
	return nil
}

// MinBcryptCost is the reduced bcrypt cost (bcrypt.DefaultCost, 10) that
// tests pass to Hash, GenerateAPIKey and the stores to keep hashing fast;
// some tests go lower still (bcrypt.MinCost). It is NOT the production
// floor and nothing enforces it: the configured cost is validated by
// config.Load against config.MinBcryptCost (12).
const MinBcryptCost = bcrypt.DefaultCost

// MaxBcryptCost is the ceiling enforced by golang.org/x/crypto/bcrypt itself
// (cost 31). Re-exported as a constant so config validation has a single
// source of truth.
const MaxBcryptCost = bcrypt.MaxCost

// ErrPasswordMismatch is returned by Verify when the supplied plaintext
// does not match the stored bcrypt hash. Wrapping the bcrypt sentinel into
// our own error keeps callers from importing golang.org/x/crypto just to
// branch on auth failure.
var ErrPasswordMismatch = errors.New("password mismatch")

// Hash returns a bcrypt hash of plain at the given cost. The cost should
// come from config (default 12) — tests may pass a lower value (e.g. 4) to
// keep suites fast, but production code paths must use the configured
// SKEIN_BCRYPT_COST.
func Hash(plain string, cost int) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(plain), cost)
	if err != nil {
		return "", fmt.Errorf("bcrypt hash: %w", err)
	}
	return string(b), nil
}

// Verify checks that plain matches the bcrypt hash. Returns
// ErrPasswordMismatch on a clean negative result and a wrapped error on
// any other bcrypt failure (e.g. malformed hash). Callers must treat the
// mismatch case as a generic "invalid credentials" — never echo back which
// side failed (existence vs password).
func Verify(hashed, plain string) error {
	err := bcrypt.CompareHashAndPassword([]byte(hashed), []byte(plain))
	if err == nil {
		return nil
	}
	if errors.Is(err, bcrypt.ErrMismatchedHashAndPassword) {
		return ErrPasswordMismatch
	}
	return fmt.Errorf("bcrypt compare: %w", err)
}
