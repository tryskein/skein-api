package auth_test

// middleware_mcpkey_integ_test.go — matrix row 6 (P-3 kept admission
// behaviour, US-3, INV-4, SC-003, SC-010). Reference — the spec, written
// before the code: the MCP key middleware admits a key by the same rules as
// before, without any surface marker. A warm key that has expired, was
// revoked or whose owner was deactivated is refused with the body of a key
// never issued; a failed status read is the 500 {"error":"internal_error"}
// without a challenge and with the Error line carrying the mask; a key
// without an expiry passes; deactivation refuses the warm key and the REST
// session at once and reactivation brings neither back; a database rejection
// (unknown prefix, hash mismatch) is a 401 with the challenge; an external
// owner is admitted as external, cold and warm; last_used_at is stamped
// throttled and only for the key used, and a failed stamp does not refuse the
// request; identity and Mcp-Session-Id reach the context, Authorization does
// not reach the next handler; the log lines of a rejected key and of an
// opened session follow P-5.
//
// Every test needs TEST_DATABASE_URL (testsupport.NewTestPool skips without it).

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/agents"
	"skein-api/internal/apikeys"
	"skein-api/internal/auth"
	"skein-api/internal/handler"
	"skein-api/internal/testsupport"
	"skein-api/internal/users"
)

// seenRequest is what the next handler observed of an admitted request.
type seenRequest struct {
	reached       bool
	userID        uuid.UUID
	role          string
	isExternal    bool
	keyID         uuid.UUID
	grant         any
	sessionID     string
	authorization []string
}

// mcpKeyRig is RequireMCPKey over pool — one instance, one key cache — in
// front of a handler that records what it saw and answers status.
type mcpKeyRig struct {
	h    http.Handler
	seen *seenRequest
}

func newMCPKeyRig(pool *pgxpool.Pool, challenge string, status int) mcpKeyRig {
	seen := &seenRequest{}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		*seen = seenRequest{reached: true}
		seen.userID, _ = auth.UserIDFrom(ctx)
		seen.role, _ = auth.UserRoleFrom(ctx)
		seen.isExternal = auth.IsExternalFrom(ctx)
		seen.keyID, _ = auth.APIKeyIDFrom(ctx)
		if g, ok := auth.KeyGrantFrom(ctx); ok {
			seen.grant = g
		}
		seen.sessionID = auth.SessionIDFrom(ctx)
		seen.authorization = r.Header.Values("Authorization")
		w.WriteHeader(status)
	})
	return mcpKeyRig{h: auth.RequireMCPKey(pool, auth.MinBcryptCost, challenge)(next), seen: seen}
}

// call sends POST /mcp with the headers set by set and resets what the next
// handler saw.
func (r mcpKeyRig) call(set func(http.Header)) *httptest.ResponseRecorder {
	*r.seen = seenRequest{}
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	if set != nil {
		set(req.Header)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	return rec
}

func nativeKey(plain string) func(http.Header) {
	return func(h http.Header) { h.Set(auth.HeaderAPIKey, plain) }
}

// specMask is the key mask as INV-9 of the spec writes it:
// `ska_xxxx…<4 characters>`, the last four characters of the key.
func specMask(key string) string {
	return "ska_xxxx…" + key[len(key)-4:]
}

// ddlTimeout bounds the DDL of a test fixture on the shared api_keys table:
// CREATE/DROP TRIGGER waits for a table lock, and a held lock must fail the
// test instead of hanging it.
const ddlTimeout = 30 * time.Second

// loggedOutcomes sends one request per classification outcome, numbered as
// the spec numbers them (US-2), over keys that were never issued, and returns
// the authOutcome value of the one Information line each request writes, as
// read after the service's log sanitizer. It fails the test unless the seven
// values are readable and pairwise distinct (SC-010).
func loggedOutcomes(t *testing.T, pool *pgxpool.Pool) map[int]string {
	t.Helper()
	keyA, _, _, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	keyB, _, _, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	requests := []struct {
		outcome int
		status  int
		set     func(http.Header)
	}{
		{outcomeNone, http.StatusUnauthorized, nil},
		{outcomeNative, http.StatusUnauthorized, nativeKey(keyA)},
		{outcomeBearer, http.StatusUnauthorized, func(h http.Header) { h.Set("Authorization", "Bearer "+keyA) }},
		{outcomeBothMatching, http.StatusUnauthorized, func(h http.Header) {
			h.Set(auth.HeaderAPIKey, keyA)
			h.Set("Authorization", "Bearer "+keyA)
		}},
		{outcomeConflict, http.StatusBadRequest, func(h http.Header) {
			h.Set(auth.HeaderAPIKey, keyA)
			h.Set("Authorization", "Bearer "+keyB)
		}},
		{outcomeAuthzRepeated, http.StatusBadRequest, func(h http.Header) {
			h.Add("Authorization", "Bearer "+keyA)
			h.Add("Authorization", "Bearer "+keyA)
		}},
		{outcomeNativeRepeat, http.StatusBadRequest, func(h http.Header) {
			h.Add(auth.HeaderAPIKey, keyA)
			h.Add(auth.HeaderAPIKey, keyB)
		}},
	}
	rig := newMCPKeyRig(pool, "", http.StatusOK)
	seen := map[int][]string{}
	values := map[int]string{}
	for _, r := range requests {
		buf := captureProductLog(t)
		if got := rig.call(r.set); got.Code != r.status {
			t.Fatalf("outcome %d: status = %d, want %d", r.outcome, got.Code, r.status)
		}
		lines := logLines(buf)
		if len(lines) != 1 || !hasTextAttr(lines[0], "level", "INFO") {
			t.Fatalf("outcome %d: want exactly one Information line, got:\n%s", r.outcome, buf.String())
		}
		v, ok := textAttr(lines[0], "authOutcome")
		if !ok {
			t.Fatalf("outcome %d: line lacks authOutcome: %s", r.outcome, lines[0])
		}
		seen[r.outcome] = []string{v}
		values[r.outcome] = v
	}
	checkOutcomes(t, seen)
	return values
}

// TestRequireMCPKey_SevenOutcomesTellApartInLog — SC-010: each of the seven
// outcomes is readable in the log after the sanitizer, and no two share a
// value.
func TestRequireMCPKey_SevenOutcomesTellApartInLog(t *testing.T) {
	if got := loggedOutcomes(t, testsupport.NewTestPool(t)); len(got) != 7 {
		t.Fatalf("logged outcomes = %d, want 7", len(got))
	}
}

func lastUsedAt(t *testing.T, pool *pgxpool.Pool, keyID uuid.UUID) *time.Time {
	t.Helper()
	var ts *time.Time
	if err := pool.QueryRow(context.Background(),
		`SELECT last_used_at FROM api_keys WHERE id = $1`, keyID).Scan(&ts); err != nil {
		t.Fatalf("read last_used_at: %v", err)
	}
	return ts
}

func TestRequireMCPKey_WarmKeyRefusedOnNextRequest(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()

	unknownPlain, _, _, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatal(err)
	}
	unknown := newMCPKeyRig(pool, "", http.StatusOK).call(nativeKey(unknownPlain))
	if unknown.Code != http.StatusUnauthorized {
		t.Fatalf("unknown key = %d, want 401", unknown.Code)
	}

	for _, c := range []struct {
		name   string
		change func(t *testing.T, user, key uuid.UUID)
	}{
		{"expired", func(t *testing.T, _, key uuid.UUID) {
			if _, err := pool.Exec(ctx, `UPDATE api_keys SET expires_at = now() - interval '1 second' WHERE id = $1`, key); err != nil {
				t.Fatal(err)
			}
		}},
		{"revoked", func(t *testing.T, user, key uuid.UUID) {
			if err := apikeys.New(pool).Revoke(ctx, user, key); err != nil {
				t.Fatal(err)
			}
		}},
		{"owner deactivated", func(t *testing.T, user, _ uuid.UUID) {
			if _, err := pool.Exec(ctx, `UPDATE users SET deactivated_at = now() WHERE id = $1`, user); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			u, _ := testsupport.SeedUser(t, pool, "user")
			plain, id := issueKey(t, pool, u)
			rig := newMCPKeyRig(pool, "", http.StatusOK)
			// Cold, then warm: the second request is answered by the cache.
			for i := 0; i < 2; i++ {
				if got := rig.call(nativeKey(plain)); got.Code != http.StatusOK {
					t.Fatalf("request %d before the change = %d, want 200", i+1, got.Code)
				}
			}
			c.change(t, u, id)
			got := rig.call(nativeKey(plain))
			if got.Code != http.StatusUnauthorized {
				t.Fatalf("warm key on the next request = %d, want 401", got.Code)
			}
			if got.Body.String() != unknown.Body.String() {
				t.Fatalf("body = %q, want the unknown-key body %q byte for byte", got.Body.String(), unknown.Body.String())
			}
		})
	}

	t.Run("a migrated key without an expiry passes", func(t *testing.T) {
		u, _ := testsupport.SeedUser(t, pool, "user")
		plain, id := issueKey(t, pool, u)
		if _, err := pool.Exec(ctx, `UPDATE api_keys SET expires_at = NULL WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
		rig := newMCPKeyRig(pool, "", http.StatusOK)
		for i := 0; i < 2; i++ {
			if got := rig.call(nativeKey(plain)); got.Code != http.StatusOK {
				t.Fatalf("request %d = %d %q, want 200", i+1, got.Code, got.Body.String())
			}
		}
	})
}

// TestRequireMCPKey_FailedStatusReadIs500 — a warm key whose status cannot be
// read is the 500 of /mcp: no challenge even when one is configured, and the
// Error line with the key's mask.
func TestRequireMCPKey_FailedStatusReadIs500(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	u, _ := testsupport.SeedUser(t, pool, "user")
	plain, _ := issueKey(t, pool, u)

	own := testsupport.NewTestPool(t)
	rig := newMCPKeyRig(own, mcpTestChallenge, http.StatusOK)
	if got := rig.call(nativeKey(plain)); got.Code != http.StatusOK {
		t.Fatalf("before the failure = %d, want 200", got.Code)
	}
	own.Close()

	buf := captureProductLog(t)
	got := rig.call(nativeKey(plain))
	if got.Code != http.StatusInternalServerError || got.Body.String() != `{"error":"internal_error"}` {
		t.Fatalf("after the failure = %d %q, want 500 {\"error\":\"internal_error\"}", got.Code, got.Body.String())
	}
	if ct := got.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type of the 500 = %q, want application/json", ct)
	}
	if v, present := got.Header()["Www-Authenticate"]; present {
		t.Fatalf("WWW-Authenticate = %q on the 500, want it absent", v)
	}

	lines := logLines(buf)
	if len(lines) != 1 {
		t.Fatalf("log lines = %d, want exactly the Error line:\n%s", len(lines), buf.String())
	}
	var rec map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("the Error line is not JSON: %v: %s", err, lines[0])
	}
	if rec["level"] != "ERROR" {
		t.Errorf("level = %v, want ERROR", rec["level"])
	}
	if want := specMask(plain); rec["masked"] != want {
		t.Errorf("masked = %v, want %q", rec["masked"], want)
	}
	if strings.Contains(lines[0], plain) {
		t.Errorf("the Error line carries the key: %s", lines[0])
	}
}

// TestRequireMCPKey_DeactivationRefusesWarmKeyAndSession — the deactivation
// refuses the warm key and the REST session of the owner in one operation,
// and a reactivation brings neither back.
func TestRequireMCPKey_DeactivationRefusesWarmKeyAndSession(t *testing.T) {
	ctx := context.Background()
	pool := testsupport.NewTestPool(t)
	store := users.NewStore(pool, auth.MinBcryptCost, apikeys.New(pool), "local", "", nil)
	admin, adminName := testsupport.SeedUser(t, pool, "admin")
	u, _ := testsupport.SeedUser(t, pool, "user")
	actor := users.HumanActor(admin, adminName)
	plain, _ := issueKey(t, pool, u)

	rig := newMCPKeyRig(pool, "", http.StatusOK)
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	rest := chi.NewRouter()
	rest.Use(handler.ParseUserHeaders)
	rest.Use(handler.RequireSessionEpoch(pool))
	rest.Get("/probe", ok)
	var epoch int64
	if err := pool.QueryRow(ctx, `SELECT session_epoch FROM users WHERE id = $1`, u).Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	sessionRequest := func() int {
		req := httptest.NewRequest(http.MethodGet, "/probe", nil)
		req.Header.Set(auth.HeaderUserID, u.String())
		req.Header.Set(auth.HeaderUserRole, "user")
		req.Header.Set(auth.HeaderSessionEpoch, strconv.FormatInt(epoch, 10))
		rec := httptest.NewRecorder()
		rest.ServeHTTP(rec, req)
		return rec.Code
	}

	for i := 0; i < 2; i++ {
		if got := rig.call(nativeKey(plain)); got.Code != http.StatusOK {
			t.Fatalf("key before the deactivation (request %d) = %d, want 200", i+1, got.Code)
		}
	}
	if code := sessionRequest(); code != http.StatusOK {
		t.Fatalf("session before the deactivation = %d, want 200", code)
	}

	if err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.Serializable}, func(tx pgx.Tx) error {
		_, _, err := store.DeactivateInTx(ctx, tx, u, actor)
		return err
	}); err != nil {
		t.Fatalf("DeactivateInTx: %v", err)
	}
	if got := rig.call(nativeKey(plain)); got.Code != http.StatusUnauthorized {
		t.Errorf("warm key on the first request after the deactivation = %d, want 401", got.Code)
	}
	if code := sessionRequest(); code != http.StatusUnauthorized {
		t.Errorf("session on the first request after the deactivation = %d, want 401", code)
	}

	if err := store.Reactivate(ctx, u, actor); err != nil {
		t.Fatalf("Reactivate: %v", err)
	}
	if got := rig.call(nativeKey(plain)); got.Code != http.StatusUnauthorized {
		t.Errorf("the key after the reactivation = %d, want 401", got.Code)
	}
	if code := sessionRequest(); code != http.StatusUnauthorized {
		t.Errorf("the previous session after the reactivation = %d, want 401", code)
	}
}

// TestRequireMCPKey_DBRejectionCarriesChallenge — the 401s decided by the
// database (unknown prefix, hash mismatch) carry the discovery challenge, and
// the Information line of a rejected key carries its mask.
func TestRequireMCPKey_DBRejectionCarriesChallenge(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	u, _ := testsupport.SeedUser(t, pool, "user")
	issued, _ := issueKey(t, pool, u)
	unknown, _, _, err := auth.GenerateAPIKey(auth.MinBcryptCost)
	if err != nil {
		t.Fatalf("GenerateAPIKey: %v", err)
	}
	native := loggedOutcomes(t, pool)[outcomeNative]

	for _, c := range []struct {
		name string
		key  string
	}{
		{"prefix not found", unknown},
		{"hash mismatch", tamper(issued)},
	} {
		t.Run(c.name, func(t *testing.T) {
			buf := captureProductLog(t)
			rig := newMCPKeyRig(pool, mcpTestChallenge, http.StatusOK)
			got := rig.call(nativeKey(c.key))
			if got.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 (body %q)", got.Code, got.Body.String())
			}
			if h := got.Header().Get("WWW-Authenticate"); h != mcpTestChallenge {
				t.Fatalf("WWW-Authenticate = %q, want %q", h, mcpTestChallenge)
			}

			lines := logLines(buf)
			if len(lines) != 1 {
				t.Fatalf("log lines = %d, want exactly one:\n%s", len(lines), buf.String())
			}
			line := lines[0]
			for _, want := range [][2]string{
				{"level", "INFO"},
				{"method", http.MethodPost},
				{"path", "/mcp"},
				{"status", "401"},
				{"authOutcome", native},
				{"foreignBearerDropped", "false"},
				{"masked", specMask(c.key)},
			} {
				if !hasTextAttr(line, want[0], want[1]) {
					t.Errorf("line lacks %s=%s: %s", want[0], want[1], line)
				}
			}
			if strings.Contains(line, c.key) {
				t.Errorf("line carries the key: %s", line)
			}
		})
	}
}

// TestRequireMCPKey_AdmissionIgnoresSurface — no surface gate: an internal
// owner's key is admitted without a marker, an external owner's key is
// admitted as external cold and warm, and a forged internal marker changes
// nothing in the identity.
func TestRequireMCPKey_AdmissionIgnoresSurface(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()

	t.Run("internal owner without a marker", func(t *testing.T) {
		u, _ := testsupport.SeedUser(t, pool, "user")
		plain, id := issueKey(t, pool, u)
		rig := newMCPKeyRig(pool, "", http.StatusOK)
		if got := rig.call(nativeKey(plain)); got.Code != http.StatusOK {
			t.Fatalf("status = %d %q, want 200", got.Code, got.Body.String())
		}
		if rig.seen.userID != u || rig.seen.keyID != id || rig.seen.isExternal {
			t.Fatalf("identity = user %s key %s external %v, want %s %s false", rig.seen.userID, rig.seen.keyID, rig.seen.isExternal, u, id)
		}
	})

	t.Run("external owner, cold, warm and with a forged marker", func(t *testing.T) {
		u, _ := testsupport.SeedUser(t, pool, "user")
		if _, err := pool.Exec(ctx, `UPDATE users SET is_external = true WHERE id = $1`, u); err != nil {
			t.Fatal(err)
		}
		plain, id := issueKey(t, pool, u)
		rig := newMCPKeyRig(pool, "", http.StatusOK)

		var reference seenRequest
		for i, set := range []func(http.Header){
			nativeKey(plain), // cold
			nativeKey(plain), // warm
			func(h http.Header) { nativeKey(plain)(h); h.Set("X-Skein-Surface", "internal") },
		} {
			if got := rig.call(set); got.Code != http.StatusOK {
				t.Fatalf("request %d = %d %q, want 200", i+1, got.Code, got.Body.String())
			}
			if !rig.seen.isExternal || rig.seen.userID != u || rig.seen.keyID != id {
				t.Fatalf("request %d: identity = user %s key %s external %v, want %s %s true",
					i+1, rig.seen.userID, rig.seen.keyID, rig.seen.isExternal, u, id)
			}
			if i == 0 {
				reference = *rig.seen
				continue
			}
			if !reflect.DeepEqual(*rig.seen, reference) {
				t.Fatalf("request %d: identity %+v differs from the cold request %+v", i+1, *rig.seen, reference)
			}
		}
	})
}

// TestRequireMCPKey_LastUsedStamp — the stamp is written when it is empty or
// older than the throttle, left alone when fresh, written only for the key
// used, and a failed write does not change the admission but logs a Warn.
func TestRequireMCPKey_LastUsedStamp(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	ctx := context.Background()
	setStamp := func(t *testing.T, id uuid.UUID, age string) time.Time {
		t.Helper()
		var ts time.Time
		if err := pool.QueryRow(ctx,
			`UPDATE api_keys SET last_used_at = now() - $2::interval WHERE id = $1 RETURNING last_used_at`,
			id, age).Scan(&ts); err != nil {
			t.Fatal(err)
		}
		return ts
	}

	t.Run("empty stamp is written", func(t *testing.T) {
		u, _ := testsupport.SeedUser(t, pool, "user")
		plain, id := issueKey(t, pool, u)
		if ts := lastUsedAt(t, pool, id); ts != nil {
			t.Fatalf("precondition: last_used_at = %v, want NULL", *ts)
		}
		if got := newMCPKeyRig(pool, "", http.StatusOK).call(nativeKey(plain)); got.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", got.Code)
		}
		if lastUsedAt(t, pool, id) == nil {
			t.Fatal("last_used_at is still NULL after an admitted request")
		}
	})

	t.Run("stale stamp is written, the sibling key's is not", func(t *testing.T) {
		u, _ := testsupport.SeedUser(t, pool, "user")
		plain, id := issueKey(t, pool, u)
		_, sibling := issueKey(t, pool, u)
		before := setStamp(t, id, "2 minutes")
		siblingBefore := setStamp(t, sibling, "2 minutes")

		if got := newMCPKeyRig(pool, "", http.StatusOK).call(nativeKey(plain)); got.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", got.Code)
		}
		if after := lastUsedAt(t, pool, id); after == nil || !after.After(before) {
			t.Fatalf("last_used_at = %v, want later than %v", after, before)
		}
		if after := lastUsedAt(t, pool, sibling); after == nil || !after.Equal(siblingBefore) {
			t.Fatalf("sibling key's last_used_at = %v, want unchanged %v", after, siblingBefore)
		}
	})

	t.Run("fresh stamp is left alone", func(t *testing.T) {
		u, _ := testsupport.SeedUser(t, pool, "user")
		plain, id := issueKey(t, pool, u)
		before := setStamp(t, id, "10 seconds")
		if got := newMCPKeyRig(pool, "", http.StatusOK).call(nativeKey(plain)); got.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", got.Code)
		}
		if after := lastUsedAt(t, pool, id); after == nil || !after.Equal(before) {
			t.Fatalf("last_used_at = %v, want unchanged %v", after, before)
		}
	})

	t.Run("a failed stamp does not refuse the request", func(t *testing.T) {
		u, _ := testsupport.SeedUser(t, pool, "user")
		plain, id := issueKey(t, pool, u)
		// A trigger that fails the stamp of this one key only.
		name := "test_touch_fail_" + strings.ReplaceAll(id.String(), "-", "")
		ddl := func(sql string) error {
			dctx, cancel := context.WithTimeout(context.Background(), ddlTimeout)
			defer cancel()
			_, err := pool.Exec(dctx, sql)
			return err
		}
		if err := ddl(fmt.Sprintf(`
CREATE FUNCTION %[1]s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'last_used_at write refused by the test'; END $$`, name)); err != nil {
			t.Fatalf("create function: %v", err)
		}
		t.Cleanup(func() {
			if err := ddl(fmt.Sprintf(`DROP FUNCTION IF EXISTS %s()`, name)); err != nil {
				t.Errorf("drop function %s: %v", name, err)
			}
		})
		if err := ddl(fmt.Sprintf(`
CREATE TRIGGER %[1]s BEFORE UPDATE OF last_used_at ON api_keys
FOR EACH ROW WHEN (OLD.id = '%[2]s') EXECUTE FUNCTION %[1]s()`, name, id)); err != nil {
			t.Fatalf("create trigger: %v", err)
		}
		t.Cleanup(func() {
			if err := ddl(fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON api_keys`, name)); err != nil {
				t.Errorf("drop trigger %s: %v", name, err)
			}
		})

		buf := captureProductLog(t)
		rig := newMCPKeyRig(pool, "", http.StatusOK)
		got := rig.call(func(h http.Header) {
			nativeKey(plain)(h)
			h.Set(auth.HeaderMcpSessionID, "mcp-stamp-failure")
		})
		if got.Code != http.StatusOK || !rig.seen.reached {
			t.Fatalf("status = %d reached %v, want 200 and the next handler reached", got.Code, rig.seen.reached)
		}
		if ts := lastUsedAt(t, pool, id); ts != nil {
			t.Fatalf("last_used_at = %v, want NULL: the trigger did not refuse the write", *ts)
		}
		var warns int
		for _, l := range logLines(buf) {
			if hasTextAttr(l, "level", "WARN") {
				warns++
			}
		}
		if warns != 1 {
			t.Fatalf("Warn lines of the failed stamp = %d, want 1:\n%s", warns, buf.String())
		}
	})
}

// TestRequireMCPKey_ContextAndAuthorization — the identity, the grant and the
// Mcp-Session-Id reach the context; Authorization does not reach the next
// handler, whichever header carried the key.
func TestRequireMCPKey_ContextAndAuthorization(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	u, _ := testsupport.SeedUser(t, pool, "user")
	plain, id := issueKey(t, pool, u)
	const sid = "mcp-session-ctx-1"

	for _, c := range []struct {
		name string
		set  func(http.Header)
	}{
		{"native header", nativeKey(plain)},
		{"Bearer", func(h http.Header) { h.Set("Authorization", "Bearer "+plain) }},
		{"both matching", func(h http.Header) {
			h.Set(auth.HeaderAPIKey, plain)
			h.Set("Authorization", "Bearer "+plain)
		}},
		{"native header with a foreign Authorization", func(h http.Header) {
			h.Set(auth.HeaderAPIKey, plain)
			h.Set("Authorization", "Bearer "+mcpForeignToken)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := newMCPKeyRig(pool, "", http.StatusOK)
			got := rig.call(func(h http.Header) {
				c.set(h)
				h.Set(auth.HeaderMcpSessionID, sid)
			})
			if got.Code != http.StatusOK {
				t.Fatalf("status = %d %q, want 200", got.Code, got.Body.String())
			}
			s := rig.seen
			if s.userID != u || s.role != "user" || s.keyID != id || s.grant == nil {
				t.Fatalf("context = user %s role %q key %s grant %v, want %s user %s and a grant", s.userID, s.role, s.keyID, s.grant, u, id)
			}
			if want := agents.MCPSessionHolder(sid); s.sessionID != want {
				t.Fatalf("session id = %q, want %q", s.sessionID, want)
			}
			if len(s.authorization) != 0 {
				t.Fatalf("Authorization reached the next handler: %q", s.authorization)
			}
		})
	}
}

// TestRequireMCPKey_SessionOpeningLine — an admitted request without
// Mcp-Session-Id writes one Information line with the status of the response
// and no session id or mask; a request with a session id writes none.
func TestRequireMCPKey_SessionOpeningLine(t *testing.T) {
	pool := testsupport.NewTestPool(t)
	u, _ := testsupport.SeedUser(t, pool, "user")
	plain, _ := issueKey(t, pool, u)
	outcomes := loggedOutcomes(t, pool)

	for _, c := range []struct {
		name    string
		outcome int
		set     func(http.Header)
	}{
		{"Bearer, without a session id", outcomeBearer, func(h http.Header) { h.Set("Authorization", "Bearer "+plain) }},
		{"both headers matching, without a session id", outcomeBothMatching, func(h http.Header) {
			h.Set(auth.HeaderAPIKey, plain)
			h.Set("Authorization", "Bearer "+plain)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			buf := captureProductLog(t)
			// 202: the line must carry the status the next handler wrote.
			rig := newMCPKeyRig(pool, "", http.StatusAccepted)
			if got := rig.call(c.set); got.Code != http.StatusAccepted {
				t.Fatalf("status = %d, want 202", got.Code)
			}
			lines := logLines(buf)
			if len(lines) != 1 {
				t.Fatalf("log lines = %d, want exactly one:\n%s", len(lines), buf.String())
			}
			line := lines[0]
			for _, want := range [][2]string{
				{"level", "INFO"},
				{"method", http.MethodPost},
				{"path", "/mcp"},
				{"status", "202"},
				{"authOutcome", outcomes[c.outcome]},
				{"foreignBearerDropped", "false"},
			} {
				if !hasTextAttr(line, want[0], want[1]) {
					t.Errorf("line lacks %s=%s: %s", want[0], want[1], line)
				}
			}
			for _, banned := range []string{"sessionId", "masked", plain, "***"} {
				if strings.Contains(line, banned) {
					t.Errorf("line carries %q: %s", banned, line)
				}
			}
		})
	}

	t.Run("with a session id", func(t *testing.T) {
		buf := captureProductLog(t)
		rig := newMCPKeyRig(pool, "", http.StatusOK)
		got := rig.call(func(h http.Header) {
			nativeKey(plain)(h)
			h.Set(auth.HeaderMcpSessionID, "mcp-session-existing")
		})
		if got.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", got.Code)
		}
		if lines := logLines(buf); len(lines) != 0 {
			t.Fatalf("log lines = %d, want none:\n%s", len(lines), buf.String())
		}
	})
}
