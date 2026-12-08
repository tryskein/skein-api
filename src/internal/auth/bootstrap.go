package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/accounts"
	"skein-api/internal/apikeys"
	"skein-api/internal/storage/generated"
)

// pgUniqueViolationCode is the SQLSTATE class for "duplicate key value
// violates unique constraint" — emitted by Postgres when two replicas race
// the bootstrap insert and the second one loses on the unique index.
const pgUniqueViolationCode = "23505"

const pgSerializationFailureCode = "40001"
const pgDeadlockDetectedCode = "40P01"

const bootstrapMaxAttempts = 3

// BootstrapConfig is the small slice of skein-api configuration needed by
// the admin-bootstrap path. It is decoupled from internal/config so this
// package can be reused (and tested) without dragging in the whole config
// surface.
type BootstrapConfig struct {
	// AdminEmail is the email address of the very first user. When empty,
	// Bootstrap is a no-op (suitable for environments where admin will be
	// provisioned out-of-band, e.g. via Keycloak).
	AdminEmail string

	// AdminPassword is the plaintext password for the first user. Required
	// whenever AdminEmail is set — Bootstrap returns an error if it isn't,
	// rather than silently inserting a user with no auth path. When the
	// users table is empty it must pass CheckPasswordPolicy, or Bootstrap
	// returns an error and creates nothing.
	AdminPassword string

	// AdminUsername (optional) — when blank, Bootstrap derives one from
	// AdminEmail via UsernameFromEmail.
	AdminUsername string

	// AdminName (optional) — when blank, Bootstrap falls back to the
	// resolved username.
	AdminName string

	// BcryptCost is the bcrypt work factor for the admin password hash and
	// the API key hash. The caller (config.Load) is expected to have
	// validated this; values outside [bcrypt.MinCost, bcrypt.MaxCost] would
	// fail in Hash().
	BcryptCost int

	// APIKey (optional) is the plain API key issued to the admin in the
	// transaction that creates it (SKEIN_INITIAL_API_KEY). It needs
	// AdminEmail and the shape of apikeys.ValidateFormat. The key gets level
	// write, no admin flag and scope all, and lives APIKeyTTL.Default. When
	// users already exist, no key is created and a warning is logged.
	APIKey string

	// APIKeyTTL is the instance's lifetime policy for new keys; required
	// (Default > 0) when APIKey is set.
	APIKeyTTL apikeys.TTLPolicy
}

// InitialAPIKeyLabel is the label of the key created from
// SKEIN_INITIAL_API_KEY, the name its owner sees in the list of keys.
const InitialAPIKeyLabel = "Initial key (SKEIN_INITIAL_API_KEY)"

// initialAPIKeyGrant is what the initial key allows: level write, without
// the admin flag, over every project its owner reaches.
var initialAPIKeyGrant = apikeys.Grant{Level: apikeys.LevelWrite, Scope: apikeys.Scope{Mode: apikeys.ScopeAll}}

// Bootstrap inserts the very first admin user when the users table is
// empty and SKEIN_INITIAL_ADMIN_EMAIL is set. It is safe to call on every
// startup: subsequent runs short-circuit on `count(users) > 0`.
//
// Race protection on multi-replica deployments is two-layered:
//  1. The check-and-insert runs inside a SERIALIZABLE transaction so two
//     replicas observing an empty table at the same instant cannot both
//     succeed. Serialization failures and deadlocks are retried with a fresh
//     snapshot, up to three attempts; the winner's user is then observed.
//  2. As a backstop, a unique violation (23505) is treated as "another
//     replica already bootstrapped" — logged at INFO and returned as nil —
//     when a fresh count then sees users; otherwise it is a startup error.
//
// On an empty users table the password must pass CheckPasswordPolicy;
// otherwise Bootstrap returns an error naming the variable (never its value)
// and creates nothing. With users present its length is not checked: it is
// not used. An empty password with AdminEmail set is refused either way.
//
// With cfg.APIKey set, the key is inserted in the same transaction as the
// admin, so both exist or neither does; only its prefix and bcrypt hash are
// stored. A loser of the race above creates no key and, like a start on a
// populated database, logs that the variable was ignored.
//
// Logging discipline: never log the admin email, password or API key. Only
// the resolved userId and username (which the slog sanitizer cannot redact —
// "password"/"key"/"token" are masked, but plain values aren't).
func Bootstrap(ctx context.Context, pool *pgxpool.Pool, cfg BootstrapConfig) error {
	if cfg.AdminEmail == "" {
		if cfg.APIKey != "" {
			return errors.New("SKEIN_INITIAL_API_KEY requires SKEIN_INITIAL_ADMIN_EMAIL: the key is issued to the initial admin")
		}
		slog.DebugContext(ctx, "bootstrap skipped: SKEIN_INITIAL_ADMIN_EMAIL not set")
		return nil
	}
	if cfg.AdminPassword == "" {
		return errors.New("SKEIN_INITIAL_ADMIN_PASSWORD is required when SKEIN_INITIAL_ADMIN_EMAIL is set")
	}
	if cfg.APIKey != "" {
		if err := apikeys.ValidateFormat(cfg.APIKey); err != nil {
			return fmt.Errorf("SKEIN_INITIAL_API_KEY: %w", err)
		}
		if cfg.APIKeyTTL.Default <= 0 {
			return errors.New("bootstrap: the API key lifetime policy has no default lifetime")
		}
	}

	// Quick pre-check outside a transaction — avoids opening a SERIALIZABLE
	// txn on every startup once the table is populated.
	q := generated.New(pool)
	count, err := q.CountUsers(ctx)
	if err != nil {
		return fmt.Errorf("counting users for bootstrap: %w", err)
	}
	if count > 0 {
		slog.DebugContext(ctx, "bootstrap skipped: users already present", "userCount", count)
		warnInitialAPIKeyIgnored(ctx, cfg)
		return nil
	}

	// The password is used only here, on an empty users table, so the
	// policy is checked only here: an instance that already has users starts
	// whatever the variable still holds.
	if err := CheckPasswordPolicy(cfg.AdminPassword); err != nil {
		return fmt.Errorf("SKEIN_INITIAL_ADMIN_PASSWORD does not meet the password policy "+
			"(at least %d characters, at most %d bytes in UTF-8): %w", PasswordMinLen, PasswordMaxBytes, err)
	}

	username := cfg.AdminUsername
	if username == "" {
		username = UsernameFromEmail(cfg.AdminEmail)
	}
	name := cfg.AdminName
	if name == "" {
		name = username
	}

	hash, err := Hash(cfg.AdminPassword, cfg.BcryptCost)
	if err != nil {
		return fmt.Errorf("hashing bootstrap password: %w", err)
	}

	// UUIDv7 — time-ordered, indexable, monotonic across pods. Same choice
	// the rest of the schema uses for primary keys (see db-schema.md §1).
	id, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("generating user id: %w", err)
	}
	pgID := pgtype.UUID{Bytes: id, Valid: true}

	var keyPrefix, keyHash string
	if cfg.APIKey != "" {
		if keyPrefix, keyHash, err = HashAPIKey(cfg.APIKey, cfg.BcryptCost); err != nil {
			return fmt.Errorf("hashing bootstrap API key: %w", err)
		}
	}
	var keyCreated apikeys.Created

	// Reuse the hash and candidate id, but replay the complete transaction:
	// every losing replica must re-read users in a fresh snapshot.
	created := false
	for attempt := 1; attempt <= bootstrapMaxAttempts; attempt++ {
		created = false
		err = pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
			txq := generated.New(tx)
			// Re-check inside the txn — without this, two replicas can both
			// pass the outer count() check and only collide at INSERT time.
			c, err := txq.CountUsers(ctx)
			if err != nil {
				return fmt.Errorf("re-counting users in bootstrap tx: %w", err)
			}
			if c > 0 {
				return nil
			}
			_, err = txq.CreateUser(ctx, generated.CreateUserParams{
				ID:           pgID,
				Email:        cfg.AdminEmail,
				Username:     username,
				Name:         name,
				Role:         "admin",
				PasswordHash: &hash,
			})
			if err != nil {
				return err
			}
			// sk-674.18 T020: the bootstrap admin gets its "Personal" like every
			// new account (INV-8); main creates the common space right after
			// (accounts.EnsureCommonSpace).
			if err := accounts.ProvisionInTx(ctx, tx, id, accounts.Provision{EmailConfirmed: true}); err != nil {
				return err
			}
			if cfg.APIKey != "" {
				keyCreated, err = apikeys.CreateInTx(ctx, tx, apikeys.NewKey{
					UserID: id,
					Label:  InitialAPIKeyLabel,
					Prefix: keyPrefix,
					Hash:   keyHash,
					Grant:  initialAPIKeyGrant,
				}, cfg.APIKeyTTL)
				if err != nil {
					return fmt.Errorf("creating the initial API key: %w", err)
				}
			}
			created = true
			return nil
		})
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || (pgErr.Code != pgSerializationFailureCode && pgErr.Code != pgDeadlockDetectedCode) || attempt == bootstrapMaxAttempts {
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		slog.DebugContext(ctx, "retrying admin bootstrap after a transaction abort", "attempt", attempt, "sqlState", pgErr.Code)
	}
	if err != nil {
		// A unique violation means another replica won the race only when its
		// user is visible now; any other unique violation (an api_keys or a
		// spaces constraint) is a failure of this bootstrap and stops startup.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolationCode {
			present, countErr := q.CountUsers(ctx)
			if countErr != nil {
				return fmt.Errorf("bootstrap insert: %w (and counting users after it: %v)", err, countErr)
			}
			if present > 0 {
				slog.InfoContext(ctx, "bootstrap admin already created by another replica, skipping",
					"constraint", pgErr.ConstraintName,
				)
				warnInitialAPIKeyIgnored(ctx, cfg)
				return nil
			}
		}
		return fmt.Errorf("bootstrap insert: %w", err)
	}
	if !created {
		slog.DebugContext(ctx, "bootstrap skipped: another replica created the administrator")
		warnInitialAPIKeyIgnored(ctx, cfg)
		return nil
	}

	slog.InfoContext(ctx, "bootstrap admin created",
		"userId", id.String(),
		"username", username,
		"role", "admin",
	)
	if cfg.APIKey != "" {
		slog.InfoContext(ctx, "initial API key created for the bootstrap admin",
			"userId", id.String(),
			"level", string(initialAPIKeyGrant.Level),
			"scope", string(initialAPIKeyGrant.Scope.Mode),
			"expiresAt", keyCreated.ExpiresAt.Format(time.RFC3339),
		)
	}
	return nil
}

// warnInitialAPIKeyIgnored logs, without the value, that SKEIN_INITIAL_API_KEY
// created nothing because the users table was not empty.
func warnInitialAPIKeyIgnored(ctx context.Context, cfg BootstrapConfig) {
	if cfg.APIKey == "" {
		return
	}
	slog.WarnContext(ctx, "SKEIN_INITIAL_API_KEY is ignored: users already exist, so no API key is created; "+
		"issue keys in the account settings instead")
}
