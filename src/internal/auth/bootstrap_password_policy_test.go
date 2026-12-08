package auth

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// sk-1068: the first administrator's password (SKEIN_INITIAL_ADMIN_PASSWORD)
// obeys the policy of every other password, at least 12 characters and at
// most 72 bytes in UTF-8, when the users table is empty and the password is
// used. With users present it is not used, so it is not checked.

// policyBootstrap is a bootstrap of the first administrator with password.
func policyBootstrap(password string) BootstrapConfig {
	return BootstrapConfig{
		AdminEmail: "admin@example.com", AdminPassword: password,
		AdminUsername: "bootstrap-admin", BcryptCost: bcrypt.MinCost,
	}
}

// TestBootstrap_RefusesInitialPasswordOutsidePolicy — on an empty database a
// password shorter than 12 characters or longer than 72 bytes stops the
// start: the error is the policy's, it does not carry the password, and no
// user is created. Length counts characters, so 11 two-byte characters are
// too short although they are 22 bytes.
func TestBootstrap_RefusesInitialPasswordOutsidePolicy(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	pool, _ := newEmptyBootstrapDatabase(t, ctx)

	cases := []struct {
		name     string
		password string
		want     error
	}{
		{"11 ascii characters", "abcdefghijk", ErrPasswordTooShort},
		{"11 two-byte characters", strings.Repeat("ж", 11), ErrPasswordTooShort},
		{"73 ascii bytes", strings.Repeat("a", 73), ErrPasswordTooLong},
		{"37 two-byte characters, 74 bytes", strings.Repeat("ж", 37), ErrPasswordTooLong},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Bootstrap(ctx, pool, policyBootstrap(tc.password))
			if !errors.Is(err, tc.want) {
				t.Fatalf("Bootstrap error = %v, want %v", err, tc.want)
			}
			if strings.Contains(err.Error(), tc.password) {
				t.Errorf("the error carries the password: %v", err)
			}
			var users int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&users); err != nil {
				t.Fatal(err)
			}
			if users != 0 {
				t.Errorf("%d users created by a refused bootstrap, want none", users)
			}
		})
	}
}

// TestBootstrap_AcceptsInitialPasswordAtPolicyBounds — the bounds themselves
// pass: 12 two-byte characters (the minimum in characters) and 36 two-byte
// characters (exactly 72 bytes) each create the administrator, who signs in
// with that password.
func TestBootstrap_AcceptsInitialPasswordAtPolicyBounds(t *testing.T) {
	for _, password := range []string{strings.Repeat("ж", 12), strings.Repeat("ж", 36)} {
		t.Run(password, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			pool, _ := newEmptyBootstrapDatabase(t, ctx)
			if err := Bootstrap(ctx, pool, policyBootstrap(password)); err != nil {
				t.Fatalf("Bootstrap: %v", err)
			}
			var hash string
			if err := pool.QueryRow(ctx, `SELECT password_hash FROM users WHERE role = 'admin'`).Scan(&hash); err != nil {
				t.Fatalf("read the administrator: %v", err)
			}
			if err := Verify(hash, password); err != nil {
				t.Errorf("the administrator's hash does not match the password: %v", err)
			}
		})
	}
}

// TestBootstrap_IgnoresInitialPasswordPolicyWhenUsersExist — an instance that
// already has users starts even when the variable still holds a password
// the policy refuses: the password is not used, and the existing
// administrator keeps theirs.
func TestBootstrap_IgnoresInitialPasswordPolicyWhenUsersExist(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	pool, _ := newEmptyBootstrapDatabase(t, ctx)
	if err := Bootstrap(ctx, pool, policyBootstrap("test-bootstrap-password")); err != nil {
		t.Fatalf("first start: %v", err)
	}
	if err := Bootstrap(ctx, pool, policyBootstrap("short")); err != nil {
		t.Fatalf("start with users present and a short password: %v", err)
	}
	var users int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&users); err != nil {
		t.Fatal(err)
	}
	if users != 1 {
		t.Errorf("%d users after the second start, want 1", users)
	}
	// Only the length is skipped: an empty password with the email set is
	// refused on a populated database too (docs/env-reference.md).
	if err := Bootstrap(ctx, pool, policyBootstrap("")); err == nil {
		t.Errorf("start with users present and an empty password succeeded, want a refusal")
	}
}
