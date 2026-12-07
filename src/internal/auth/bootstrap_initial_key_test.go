package auth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/crypto/bcrypt"

	"skein-api/internal/apikeys"
	"skein-api/internal/logging"
)

// initialKey is the SKEIN_INITIAL_API_KEY of these tests, generated like any
// key; initialKeyBody is its random part, which no log, error or stored
// column may carry.
var (
	initialKey     = generatedTestKey()
	initialKeyBody = initialKey[len(APIKeyTag):]
)

// generatedTestKey returns a fresh key of the production format.
func generatedTestKey() string {
	key, _, _, err := GenerateAPIKey(MinBcryptCost)
	if err != nil {
		panic(err)
	}
	return key
}

// lockedLog collects what the service logger writes.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// captureLog routes the default logger, built as in production, into a
// buffer for the rest of the test.
func captureLog(t *testing.T) *lockedLog {
	t.Helper()
	out := &lockedLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(logging.NewDualHandler(out, slog.LevelDebug)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return out
}

// initialKeyBootstrap is a bootstrap with SKEIN_INITIAL_API_KEY and a default
// lifetime that differs from the maximum, so the key's expiry shows which one
// it took.
func initialKeyBootstrap() BootstrapConfig {
	return BootstrapConfig{
		AdminEmail: "admin@example.com", AdminPassword: "test-bootstrap-password",
		AdminUsername: "bootstrap-admin", BcryptCost: bcrypt.MinCost,
		APIKey: initialKey, APIKeyTTL: apikeys.TTLPolicy{Default: 48 * time.Hour, Max: 72 * time.Hour},
	}
}

// TestBootstrap_RefusesInitialAPIKeyWithoutItsConditions — the refusals of
// the task that need no database: a key without the admin email names both
// variables; a key of the wrong shape names the variable and does not quote
// the value; without a lifetime policy no key could get an expiry. Nothing is
// read or written before them (no pool is given).
func TestBootstrap_RefusesInitialAPIKeyWithoutItsConditions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(*BootstrapConfig)
		names   []string
		isShape bool
	}{
		{"no admin email", func(c *BootstrapConfig) { c.AdminEmail = "" },
			[]string{"SKEIN_INITIAL_API_KEY", "SKEIN_INITIAL_ADMIN_EMAIL"}, false},
		{"malformed key", func(c *BootstrapConfig) { c.APIKey = initialKey[:len(initialKey)-1] + "!" },
			[]string{"SKEIN_INITIAL_API_KEY"}, true},
		{"no lifetime policy", func(c *BootstrapConfig) { c.APIKeyTTL = apikeys.TTLPolicy{} }, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := initialKeyBootstrap()
			tc.mutate(&cfg)
			err := Bootstrap(context.Background(), nil, cfg)
			if err == nil {
				t.Fatal("Bootstrap succeeded, want a refusal")
			}
			for _, name := range tc.names {
				if !strings.Contains(err.Error(), name) {
					t.Errorf("refusal %q does not name %s", err, name)
				}
			}
			if got := errors.Is(err, ErrInvalidAPIKeyFormat); got != tc.isShape {
				t.Errorf("errors.Is(err, ErrInvalidAPIKeyFormat) = %v, want %v", got, tc.isShape)
			}
			if strings.Contains(err.Error(), initialKeyBody[:len(initialKeyBody)-1]) {
				t.Errorf("refusal %q quotes the key", err)
			}
		})
	}
}

// initialKeyRow is what the database holds about a key.
type initialKeyRow struct {
	userID    uuid.UUID
	prefix    string
	hash      string
	level     *string
	isAdmin   bool
	scopeMode string
	members   int
	expiresAt *time.Time
	revokedAt *time.Time
}

// TestBootstrap_InitialAPIKey — the owner's decisions for the key on an empty
// database: it belongs to the new administrator, has level write, no admin
// flag and scope all, lives the policy's default lifetime, is an ordinary
// active key, and only its prefix and bcrypt hash are stored; the log never
// carries it. Without the variable no key appears.
func TestBootstrap_InitialAPIKey(t *testing.T) {
	for _, withKey := range []bool{true, false} {
		name := map[bool]string{true: "with SKEIN_INITIAL_API_KEY", false: "without SKEIN_INITIAL_API_KEY"}[withKey]
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			pool, _ := newEmptyBootstrapDatabase(t, ctx)
			logs := captureLog(t)
			cfg := initialKeyBootstrap()
			if !withKey {
				cfg.APIKey = ""
			}
			before := time.Now().UTC()
			if err := Bootstrap(ctx, pool, cfg); err != nil {
				t.Fatalf("Bootstrap: %v", err)
			}
			after := time.Now().UTC()

			var admin uuid.UUID
			if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE email = $1 AND role = 'admin'`, cfg.AdminEmail).Scan(&admin); err != nil {
				t.Fatalf("the administrator: %v", err)
			}
			rows, err := pool.Query(ctx, `
SELECT user_id, prefix, key_hash, level, is_admin, scope_mode,
       (SELECT count(*) FROM api_key_scope_projects WHERE api_key_id = k.id)
     + (SELECT count(*) FROM api_key_scope_spaces WHERE api_key_id = k.id),
       expires_at, revoked_at
  FROM api_keys k`)
			if err != nil {
				t.Fatal(err)
			}
			var keys []initialKeyRow
			for rows.Next() {
				var k initialKeyRow
				if err := rows.Scan(&k.userID, &k.prefix, &k.hash, &k.level, &k.isAdmin, &k.scopeMode,
					&k.members, &k.expiresAt, &k.revokedAt); err != nil {
					t.Fatal(err)
				}
				keys = append(keys, k)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if !withKey {
				if len(keys) != 0 {
					t.Fatalf("%d keys without SKEIN_INITIAL_API_KEY, want none", len(keys))
				}
				return
			}
			if len(keys) != 1 {
				t.Fatalf("%d keys, want exactly one", len(keys))
			}
			k := keys[0]
			if k.userID != admin {
				t.Errorf("the key belongs to %s, want the administrator %s", k.userID, admin)
			}
			if k.level == nil || *k.level != "write" || k.isAdmin || k.scopeMode != "all" || k.members != 0 {
				t.Errorf("grant: level %v, admin %v, scope %q with %d members; want write, false, all, 0",
					k.level, k.isAdmin, k.scopeMode, k.members)
			}
			if k.revokedAt != nil {
				t.Errorf("the key is revoked at %v, want an active key", k.revokedAt)
			}
			if k.expiresAt == nil || k.expiresAt.Before(before.Add(48*time.Hour).Truncate(time.Microsecond)) ||
				k.expiresAt.After(after.Add(48*time.Hour)) {
				t.Errorf("expires at %v, want the default lifetime 48h after %v..%v", k.expiresAt, before, after)
			}
			if k.prefix != initialKey[:12] {
				t.Errorf("prefix %q, want the first 12 characters of the key", k.prefix)
			}
			if strings.Contains(k.hash, initialKeyBody) {
				t.Error("the stored hash contains the key")
			}
			if err := VerifyAPIKey(k.hash, initialKey); err != nil {
				t.Errorf("the stored hash does not verify the key: %v", err)
			}
			if strings.Contains(logs.String(), initialKeyBody) {
				t.Errorf("the log carries the key:\n%s", logs.String())
			}
		})
	}
}

// TestBootstrap_InitialAPIKeyIgnoredWhenUsersExist — on a database with
// users the key is not created, startup goes on, and a warning is logged
// that does not carry the key.
func TestBootstrap_InitialAPIKeyIgnoredWhenUsersExist(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	pool, _ := newEmptyBootstrapDatabase(t, ctx)
	first := initialKeyBootstrap()
	first.APIKey = ""
	if err := Bootstrap(ctx, pool, first); err != nil {
		t.Fatalf("first start: %v", err)
	}

	logs := captureLog(t)
	if err := Bootstrap(ctx, pool, initialKeyBootstrap()); err != nil {
		t.Fatalf("start with users present: %v", err)
	}
	var keys int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM api_keys`).Scan(&keys); err != nil {
		t.Fatal(err)
	}
	if keys != 0 {
		t.Errorf("%d keys created on a database with users, want none", keys)
	}
	output := logs.String()
	warned := false
	for line := range strings.SplitSeq(output, "\n") {
		if strings.HasPrefix(line, "time=") && strings.Contains(line, "level=WARN") && strings.Contains(line, "SKEIN_INITIAL_API_KEY") {
			warned = true
		}
	}
	if !warned {
		t.Errorf("no warning naming SKEIN_INITIAL_API_KEY; log:\n%s", output)
	}
	if strings.Contains(output, initialKeyBody) {
		t.Errorf("the log carries the key:\n%s", output)
	}
}

// TestBootstrap_AdministratorAndKeyCommitTogether — a failed write of the
// key rolls the administrator back and stops startup, whatever the database
// error is. A unique violation is no exception: with no user committed by a
// competing replica it is not a lost race, so Bootstrap must not report
// success. Once the key can be written, the next start creates both.
func TestBootstrap_AdministratorAndKeyCommitTogether(t *testing.T) {
	for _, tc := range []struct {
		name, raise, sqlState string
	}{
		{"generic error", `RAISE EXCEPTION 'api key insert refused by the test'`, "P0001"},
		{"unique violation", `RAISE unique_violation USING MESSAGE = 'api key insert collides in the test'`, "23505"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			pool, _ := newEmptyBootstrapDatabase(t, ctx)
			// The database refuses every key insert — a failure of the key's
			// write after the administrator's rows are in the transaction.
			if _, err := pool.Exec(ctx, `
CREATE FUNCTION refuse_api_key() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN `+tc.raise+`; END $$;
CREATE TRIGGER refuse_api_key BEFORE INSERT ON api_keys FOR EACH ROW EXECUTE FUNCTION refuse_api_key();`); err != nil {
				t.Fatal(err)
			}
			cfg := initialKeyBootstrap()
			err := Bootstrap(ctx, pool, cfg)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != tc.sqlState {
				t.Fatalf("Bootstrap with the key write refused = %v, want the database error %s", err, tc.sqlState)
			}
			count := func(table string) int {
				t.Helper()
				var n int
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			if users, spaces := count("users"), count("spaces WHERE kind = 'personal'"); users != 0 || spaces != 0 {
				t.Fatalf("after the failed key write: users=%d spaces=%d, want 0/0", users, spaces)
			}

			if _, err := pool.Exec(ctx, `DROP TRIGGER refuse_api_key ON api_keys`); err != nil {
				t.Fatal(err)
			}
			if err := Bootstrap(ctx, pool, cfg); err != nil {
				t.Fatalf("next start: %v", err)
			}
			if users, keys := count("users"), count("api_keys"); users != 1 || keys != 1 {
				t.Errorf("next start: users=%d keys=%d, want 1/1", users, keys)
			}
		})
	}
}
