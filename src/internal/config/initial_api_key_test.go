package config

import (
	"errors"
	"strings"
	"testing"

	"skein-api/internal/apikeys"
)

// TestLoad_InitialAPIKey — the startup rules of SKEIN_INITIAL_API_KEY from
// the task's acceptance: without the variable nothing changes; a key needs
// SKEIN_INITIAL_ADMIN_EMAIL, and without it startup stops with an error that
// names the variable; a value of the wrong shape stops startup and does not
// appear in the error (main logs the error as it is).
func TestLoad_InitialAPIKey(t *testing.T) {
	const valid = "ska_AbCdEfGhIjKlMnOpQrStUv"
	// Wrong shape (a "+" is outside base64url), with a body that must not
	// leak into the error.
	const malformed = "ska_SecretBody+0123456789"
	cases := []struct {
		name string
		env  map[string]string
		// wantErr names the variables the refusal must name; nil = Load succeeds.
		wantErr    []string
		wantFormat bool
		wantKey    string
	}{
		{name: "unset", env: map[string]string{"SKEIN_INITIAL_ADMIN_EMAIL": "root@example.com"}},
		{name: "valid with the admin email",
			env:     map[string]string{"SKEIN_INITIAL_ADMIN_EMAIL": "root@example.com", "SKEIN_INITIAL_API_KEY": valid},
			wantKey: valid},
		{name: "without the admin email",
			env:     map[string]string{"SKEIN_INITIAL_API_KEY": valid},
			wantErr: []string{"SKEIN_INITIAL_API_KEY", "SKEIN_INITIAL_ADMIN_EMAIL"}},
		{name: "malformed",
			env:        map[string]string{"SKEIN_INITIAL_ADMIN_EMAIL": "root@example.com", "SKEIN_INITIAL_API_KEY": malformed},
			wantErr:    []string{"SKEIN_INITIAL_API_KEY"},
			wantFormat: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withInstallationEnv(t, tc.env)
			cfg, err := Load()
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("Load() = %v, want success", err)
				}
				if cfg.InitialAPIKey != tc.wantKey {
					t.Errorf("InitialAPIKey = %q, want %q", cfg.InitialAPIKey, tc.wantKey)
				}
				return
			}
			if err == nil {
				t.Fatalf("Load() succeeded, want a refusal naming %v", tc.wantErr)
			}
			for _, name := range tc.wantErr {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("refusal %q does not name %s", err, name)
				}
			}
			if got := errors.Is(err, apikeys.ErrInvalidKeyFormat); got != tc.wantFormat {
				t.Errorf("errors.Is(err, ErrInvalidKeyFormat) = %v, want %v (err %v)", got, tc.wantFormat, err)
			}
			if strings.Contains(err.Error(), "SecretBody") {
				t.Errorf("refusal %q quotes the value", err)
			}
		})
	}
}
