package auth

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"

	"skein-api/internal/agents"
)

// Log attribute names of the MCP listener's Information lines. They must stay
// clear of the log sanitizer's secret words (internal/logging/handler.go#
// secretKeyTokens): a sanitized outcome would be unreadable.
const (
	logAttrAuthOutcome          = "authOutcome"
	logAttrForeignBearerDropped = "foreignBearerDropped"
)

// RequireMCPKey returns the middleware that authenticates a request to the
// MCP endpoint of the MCP listener by an API key.
//
// Algorithm:
//
//  1. The credentials are classified by ClassifyMCPCredentials. A conflict, a
//     repeated Authorization with a Skein key or a repeated X-Skein-Api-Key is
//     refused with 400 before any key is checked: the challenge
//     `Bearer error="invalid_request", error_description="<reason>"` and the
//     body `{"error":"invalid_request","message":"<reason>"}`, where reason is
//     MCPCredentials.RejectionReason.
//  2. Otherwise the chosen key (possibly none) is decided by
//     AuthenticateAPIKey. A rejection, whatever its reason, is the same 401
//     `{"error":"unauthenticated"}` with the challenge when one is configured.
//     A failed lookup or status read is 500 `{"error":"internal_error"}`
//     without a challenge, so a transient failure never tells the agent its
//     key is wrong.
//  3. On success the last-use stamp of the key is touched (throttled in SQL;
//     a failure is logged as Warn and does not refuse the request), the
//     identity, the key's grant and the Mcp-Session-Id go into the context,
//     Authorization is removed from the request, and next is called.
//
// Admission does not depend on any inbound surface marker: keys of internal
// and external owners alike are admitted when the key checks pass.
//
// Log: every refusal before next — 400 of the three reasons, 401 without a
// key, 401 of a rejected key — writes exactly one Information line with the
// method, path, status, the classification outcome and whether a foreign
// Authorization was dropped; the line of a rejected key adds the key's mask.
// An authenticated request without Mcp-Session-Id (a session being opened)
// writes one Information line with the same fields and the status of the
// response. Neither line carries a session id or a credential value. The 500
// keeps its Error line with the key's mask.
//
// bcryptCost is the cost used to hash live keys (see NewAPIKeyAuthenticator);
// challenge is the precomputed RFC 9728 challenge, empty when OAuth discovery
// is off.
func RequireMCPKey(pool *pgxpool.Pool, bcryptCost int, challenge string) func(http.Handler) http.Handler {
	if pool == nil {
		panic("RequireMCPKey: pool is nil")
	}
	authn := NewAPIKeyAuthenticator(pool, bcryptCost)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := r.Context()
			creds := ClassifyMCPCredentials(r.Header)
			lineAttrs := func(status int) []any {
				return []any{
					"method", r.Method,
					"path", r.URL.Path,
					"status", status,
					logAttrAuthOutcome, string(creds.Outcome),
					logAttrForeignBearerDropped, creds.ForeignBearerDropped,
				}
			}

			if reason := creds.RejectionReason(); reason != "" {
				slog.InfoContext(ctx, "mcp auth refused", lineAttrs(http.StatusBadRequest)...)
				writeInvalidCredentialsRequest(w, reason)
				return
			}

			out := authn.AuthenticateAPIKey(ctx, creds.Key)
			switch out.Kind {
			case APIKeyAuthenticated:
			case APIKeyRejected:
				attrs := lineAttrs(http.StatusUnauthorized)
				if creds.Key != "" {
					attrs = append(attrs,
						"masked", MaskAPIKey(creds.Key),
						"reason", string(out.Reason),
						"warm", out.Warm,
					)
				}
				slog.InfoContext(ctx, "mcp auth refused", attrs...)
				writeUnauthenticatedChallenge(w, challenge)
				return
			default:
				slog.ErrorContext(ctx, "mcp auth failed: key lookup or status read error",
					"path", r.URL.Path,
					"masked", MaskAPIKey(creds.Key),
					"warm", out.Warm,
					"error", fmt.Sprint(out.Err),
				)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"internal_error"}`))
				return
			}
			key := out.Key

			// Best-effort last_used_at touch, throttled in SQL; the request
			// is already authenticated, so a failure must not refuse it.
			if err := authn.TouchLastUsed(ctx, key.KeyID); err != nil {
				slog.WarnContext(ctx, "failed to touch api key last_used_at",
					"keyId", key.KeyID.String(),
					"error", err.Error(),
				)
			}

			ctx = WithUserID(ctx, key.UserID)
			ctx = WithUserRole(ctx, key.UserRole)
			ctx = WithIsExternal(ctx, key.IsExternal)
			ctx = WithAPIKeyID(ctx, key.KeyID)
			ctx = WithKeyGrant(ctx, RequestGrant(key))

			// The session id is absent only on the request that opens a
			// session (the SDK issues the id in its response). D-6: an id
			// inside the REST holder namespace (api:…) is moved out of it.
			sid := strings.TrimSpace(r.Header.Get(HeaderMcpSessionID))
			if sid != "" {
				ctx = WithSessionID(ctx, agents.MCPSessionHolder(sid))
			}

			// The credential reached the handler only as the chosen key in
			// the context: Authorization does not go further. Clone, so the
			// caller's header map is left as it was.
			inner := r.Clone(ctx)
			inner.Header.Del(headerAuthorization)

			if sid != "" {
				next.ServeHTTP(w, inner)
				return
			}
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, inner)
			slog.InfoContext(ctx, "mcp session opening", lineAttrs(ww.Status())...)
		})
	}
}

// invalidCredentialsRequestBody is the body of the 400 a request with
// contradictory credentials gets.
type invalidCredentialsRequestBody struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

// writeInvalidCredentialsRequest writes the 400 for contradictory
// credentials (RFC 6750 §3.1 invalid_request). reason is one of the Reason*
// literals: free of quotes and backslashes, so it is a valid quoted-string.
func writeInvalidCredentialsRequest(w http.ResponseWriter, reason string) {
	// The error is ignored on purpose: a struct of two strings always marshals.
	body, _ := json.Marshal(invalidCredentialsRequestBody{Error: "invalid_request", Message: reason})
	w.Header().Set("WWW-Authenticate", `Bearer error="invalid_request", error_description="`+reason+`"`)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	if _, err := w.Write(body); err != nil {
		slog.Warn("write invalid credentials response failed", "error", err)
	}
}
