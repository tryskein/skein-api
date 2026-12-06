package auth_test

// middleware_mcpkey_test.go — matrix rows 3 and 4 (US-2 refusal contract,
// INV-12, SC-002, SC-010, INV-9, P-3, P-5). Reference — the spec, written
// before the code: a conflict, a repeated Authorization with a Skein key and a
// repeated X-Skein-Api-Key are refused with 400, the challenge
// `Bearer error="invalid_request", error_description="<reason>"` and the body
// `{"error":"invalid_request","message":"<reason>"}`, the reasons being the
// three literals of the spec, and no key is checked; a request without a key
// is the generic 401 with the configured challenge (none when the challenge is
// empty); every refusal decided without the database writes exactly one
// Information line with method, path, status, authOutcome and
// foreignBearerDropped, without a session id, a credential value or a mask.
//
// The middleware runs over a closed pool: any key lookup would answer 500, so
// a 400 or a 401 here proves the request was decided without the database.

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/auth"
	"skein-api/internal/logging"
)

const (
	mcpTestChallenge = `Bearer resource_metadata="https://skein-mcp.test/.well-known/oauth-protected-resource/mcp"`
	// mcpTestSessionID is sent on every refused request: it must never reach
	// a log line.
	mcpTestSessionID = "mcp-session-5d1e7a20-never-log-me"
	// mcpForeignToken is a bearer token that is not a Skein key.
	mcpForeignToken = "eyJhbGciOiJSUzI1NiJ9.eyJzdWIiOiJ4In0.c2lnbmF0dXJl"
)

// closedPool returns a pool that was never dialled and is already closed:
// every acquire fails, so a middleware that reached the database would answer
// 500.
func closedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(),
		"postgres://closed-pool-test:closed-pool-test@127.0.0.1:1/closed-pool-test?sslmode=disable")
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	pool.Close()
	return pool
}

// captureProductLog routes the default logger through the service's own log
// handler — the sanitizer included, and the same session-id context attribute
// cmd/api/main.go#newLogger adds — into a buffer for the rest of the test.
func captureProductLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	h := logging.NewDualHandler(&buf, slog.LevelDebug, func(ctx context.Context) []slog.Attr {
		if sid := auth.SessionIDFrom(ctx); sid != "" {
			return []slog.Attr{slog.String("sessionId", sid)}
		}
		return nil
	})
	previous := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

// logLines returns the non-empty lines written to buf.
func logLines(buf *bytes.Buffer) []string {
	var lines []string
	for _, l := range strings.Split(buf.String(), "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// textAttr returns the value of key in a text (logfmt) line, unquoted.
func textAttr(line, key string) (string, bool) {
	rest := " " + line
	i := strings.Index(rest, " "+key+"=")
	if i < 0 {
		return "", false
	}
	rest = rest[i+len(key)+2:]
	if strings.HasPrefix(rest, `"`) {
		if v, err := strconv.QuotedPrefix(rest); err == nil {
			if u, err := strconv.Unquote(v); err == nil {
				return u, true
			}
		}
		return "", false
	}
	if j := strings.IndexByte(rest, ' '); j >= 0 {
		rest = rest[:j]
	}
	return rest, true
}

// checkOutcomes fails the test unless every logged outcome value is readable
// (present, not blanked by the sanitizer) and the values agree with the
// spec's numbering: the same number gives the same value, different numbers
// give different values.
func checkOutcomes(t *testing.T, seen map[int][]string) {
	t.Helper()
	byValue := map[string]int{}
	for n, values := range seen {
		for _, v := range values {
			if v == "" || v == "***" {
				t.Errorf("outcome %d logged as %q, want a readable value", n, v)
				continue
			}
			if v != values[0] {
				t.Errorf("outcome %d logged as both %q and %q", n, values[0], v)
			}
		}
		if other, dup := byValue[values[0]]; dup && other != n {
			t.Errorf("outcomes %d and %d are both logged as %q", other, n, values[0])
		}
		byValue[values[0]] = n
	}
}

// hasTextAttr reports whether a text (logfmt) line carries key=value, the
// value written bare or quoted.
func hasTextAttr(line, key, value string) bool {
	for _, field := range []string{key + "=" + value, key + "=" + strconv.Quote(value)} {
		if strings.Contains(" "+line+" ", " "+field+" ") {
			return true
		}
	}
	return false
}

// refusingNext fails the test if the request reaches the next handler.
func refusingNext(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("next handler reached — the request should have been refused")
		w.WriteHeader(http.StatusOK)
	})
}

type mcpHeaders struct {
	native []string // X-Skein-Api-Key fields
	authz  []string // Authorization fields
}

func (h mcpHeaders) request() *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	for _, v := range h.native {
		req.Header.Add(auth.HeaderAPIKey, v)
	}
	for _, v := range h.authz {
		req.Header.Add("Authorization", v)
	}
	req.Header.Set(auth.HeaderMcpSessionID, mcpTestSessionID)
	return req
}

// The outcomes of the credential classification, numbered as the spec
// numbers them (US-2). The spec fixes no value for them in the log, only that
// the seven are told apart there: tests compare logged values with each other
// by these numbers, never with the package's constants.
const (
	outcomeNone          = 1
	outcomeNative        = 2
	outcomeBearer        = 3
	outcomeBothMatching  = 4
	outcomeConflict      = 5
	outcomeAuthzRepeated = 6
	outcomeNativeRepeat  = 7
)

// invalidRequestCases are the three refused outcomes, each with its reason
// literal as the spec writes it.
var invalidRequestCases = []struct {
	name    string
	headers mcpHeaders
	outcome int // spec outcome number
	reason  string
}{
	{"conflict", mcpHeaders{native: []string{credKeyA}, authz: []string{"Bearer " + credKeyB}},
		outcomeConflict, "X-Skein-Api-Key and Authorization carry different credentials"},
	{"Authorization repeated", mcpHeaders{authz: []string{"Bearer " + credKeyA, "Bearer " + credKeyA}},
		outcomeAuthzRepeated, "Authorization was sent more than once"},
	{"native header in two fields", mcpHeaders{native: []string{credKeyA, credKeyB}},
		outcomeNativeRepeat, "X-Skein-Api-Key was sent more than once"},
	{"native header as a comma list", mcpHeaders{native: []string{credKeyA + ", " + credKeyA}},
		outcomeNativeRepeat, "X-Skein-Api-Key was sent more than once"},
}

func TestRequireMCPKey_InvalidCredentialsAre400WithoutKeyCheck(t *testing.T) {
	mw := auth.RequireMCPKey(closedPool(t), auth.MinBcryptCost, mcpTestChallenge)(refusingNext(t))
	for _, c := range invalidRequestCases {
		t.Run(c.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mw.ServeHTTP(rec, c.headers.request())

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %q)", rec.Code, rec.Body.String())
			}
			wantChallenge := `Bearer error="invalid_request", error_description="` + c.reason + `"`
			if got := rec.Header().Get("WWW-Authenticate"); got != wantChallenge {
				t.Fatalf("WWW-Authenticate = %q, want %q", got, wantChallenge)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json" {
				t.Fatalf("Content-Type = %q, want application/json", got)
			}
			wantBody := `{"error":"invalid_request","message":"` + c.reason + `"}`
			if got := strings.TrimSpace(rec.Body.String()); got != wantBody {
				t.Fatalf("body = %q, want %q", got, wantBody)
			}
		})
	}
}

func TestRequireMCPKey_UnauthenticatedWithoutKeyLookup(t *testing.T) {
	cases := []struct {
		name    string
		headers mcpHeaders
	}{
		{"no credentials", mcpHeaders{}},
		{"blank native header", mcpHeaders{native: []string{"   "}}},
		{"native header with a foreign tag", mcpHeaders{native: []string{"gho_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}},
		{"native header too short", mcpHeaders{native: []string{"ska_x"}}},
		{"foreign bearer without a native header", mcpHeaders{authz: []string{"Bearer " + mcpForeignToken}}},
		{"monitor token in the native header", mcpHeaders{native: []string{auth.MonitorTokenTag + strings.Repeat("a", 43)}}},
	}
	for _, challenge := range []string{mcpTestChallenge, ""} {
		mw := auth.RequireMCPKey(closedPool(t), auth.MinBcryptCost, challenge)(refusingNext(t))
		for _, c := range cases {
			t.Run(c.name+" / challenge "+strconv.Quote(challenge), func(t *testing.T) {
				rec := httptest.NewRecorder()
				mw.ServeHTTP(rec, c.headers.request())

				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("status = %d, want 401 (body %q)", rec.Code, rec.Body.String())
				}
				if got := strings.TrimSpace(rec.Body.String()); got != `{"error":"unauthenticated"}` {
					t.Fatalf("body = %q, want the generic unauthenticated body", got)
				}
				got, present := rec.Header()["Www-Authenticate"]
				if challenge == "" {
					if present {
						t.Fatalf("WWW-Authenticate = %q, want it absent with an empty challenge", got)
					}
					return
				}
				if len(got) != 1 || got[0] != challenge {
					t.Fatalf("WWW-Authenticate = %q, want exactly %q", got, challenge)
				}
			})
		}
	}
}

func TestRequireMCPKey_OneInformationLinePerRefusal(t *testing.T) {
	type refusal struct {
		name    string
		headers mcpHeaders
		status  int
		outcome int // spec outcome number
		dropped bool
	}
	cases := []refusal{
		{"no credentials", mcpHeaders{}, http.StatusUnauthorized, outcomeNone, false},
		{"foreign bearer only", mcpHeaders{authz: []string{"Bearer " + mcpForeignToken}}, http.StatusUnauthorized, outcomeNone, true},
		{"native repeat with a foreign Authorization", mcpHeaders{native: []string{credKeyA, credKeyB}, authz: []string{"Bearer " + mcpForeignToken}},
			http.StatusBadRequest, outcomeNativeRepeat, true},
	}
	for _, c := range invalidRequestCases {
		cases = append(cases, refusal{c.name, c.headers, http.StatusBadRequest, c.outcome, false})
	}

	seen := map[int][]string{}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			buf := captureProductLog(t)
			mw := auth.RequireMCPKey(closedPool(t), auth.MinBcryptCost, mcpTestChallenge)(refusingNext(t))
			rec := httptest.NewRecorder()
			mw.ServeHTTP(rec, c.headers.request())
			if rec.Code != c.status {
				t.Fatalf("status = %d, want %d", rec.Code, c.status)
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
				{"status", strconv.Itoa(c.status)},
				{"foreignBearerDropped", strconv.FormatBool(c.dropped)},
			} {
				if !hasTextAttr(line, want[0], want[1]) {
					t.Errorf("line lacks %s=%s: %s", want[0], want[1], line)
				}
			}
			outcome, ok := textAttr(line, "authOutcome")
			if !ok {
				t.Fatalf("line lacks authOutcome: %s", line)
			}
			seen[c.outcome] = append(seen[c.outcome], outcome)
			for _, banned := range []string{
				"sessionId", mcpTestSessionID, "masked", "***",
				credKeyA, credKeyB, mcpForeignToken, "mcp auth failed",
			} {
				if strings.Contains(line, banned) {
					t.Errorf("line carries %q: %s", banned, line)
				}
			}
		})
	}
	checkOutcomes(t, seen)
}
