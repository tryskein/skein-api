package auth

import (
	"log/slog"
	"net/http"
	"sync"

	"golang.org/x/crypto/bcrypt"
)

// dummyHashOnce lazily computes a sentinel bcrypt hash at the configured
// cost. Used in the prefix-not-found branch so that branch takes
// approximately the same time as a real "prefix found, bad hash"
// verification — see W1 in the R2.1 review. The cost here MUST match the
// cost actually used to hash live keys; otherwise the dummy verify is
// cheaper and the timing oracle remains.
var (
	dummyHashOnce sync.Once
	dummyHash     []byte
)

// computeDummyHash hashes a sentinel value at the supplied cost. We accept
// a cost rather than reading a package-global so tests can pass a low
// cost and the production wiring can pass cfg.BcryptCost — the same
// value used by handler.NewAPIKeysHandler.
func computeDummyHash(cost int) []byte {
	h, err := bcrypt.GenerateFromPassword([]byte("dummy-skein-api-key-hash-target"), cost)
	if err != nil {
		// MinCost ≤ cost ≤ MaxCost is enforced at config-load time; a
		// failure here means cfg.BcryptCost is wrong, which is a
		// programming error worth surfacing immediately.
		panic("auth: failed to compute dummy api-key hash: " + err.Error())
	}
	return h
}

// constantTimeMissCompare runs a bcrypt verify against the package-level
// dummy hash so the prefix-not-found path takes the same wall-clock time
// as a real prefix-hit-with-wrong-key. The return value is intentionally
// discarded — the call exists for its CPU cost only.
//
// Why this is needed: without it, an attacker submitting candidate
// prefixes can distinguish "prefix not in DB" (one SQL round-trip, μs)
// from "prefix in DB but wrong key" (SQL + bcrypt verify, ~250 ms at
// cost 12). The 12-char prefix space makes enumeration impractical, but
// confirming whether a leaked prefix is still active vs revoked is a
// real ops/audit forensics signal we shouldn't leak. Linux crypt(3)
// has done this for decades.
func constantTimeMissCompare(plain string) {
	_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(plain))
}

// writeUnauthenticatedChallenge writes the same generic 401 as
// writeUnauthenticated, preceded by the RFC 9728 §5.1 `WWW-Authenticate`
// challenge that tells the client where this resource's metadata document
// lives (sk-304). The MCP authorization spec makes the header mandatory on a
// 401 from an MCP server and makes it the client's PRIMARY discovery route —
// without it the client has to guess between the root and the path-aware
// well-known URI, and guessing wrong is how sk-304 presented ("resource
// mismatch" → interactive auth → headless agent gives up with a valid key in
// hand).
//
// The challenge carries `resource_metadata` and nothing else. RFC 6750 §3
// adds `error="invalid_token"` only when a credential WAS presented and
// rejected; our 401 covers "no key" and "bad key" identically on purpose
// (see writeUnauthenticated — the body must not let an attacker enumerate the
// failure reason), so a per-reason error code here would leak exactly what
// the shared body withholds.
//
// challenge is precomputed at startup (oauthmeta.Descriptor.Challenge). An
// empty challenge degrades to the plain 401 rather than emitting a malformed
// header — the header is a hint, never the auth decision.
func writeUnauthenticatedChallenge(w http.ResponseWriter, challenge string) {
	if challenge != "" {
		w.Header().Set("WWW-Authenticate", challenge)
	}
	writeUnauthenticated(w)
}

// writeUnauthenticated writes a generic 401. Same body for every failure
// mode (missing header, prefix not found, hash mismatch, revoked key) so
// an attacker cannot enumerate the failure reason.
func writeUnauthenticated(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	if _, err := w.Write([]byte(`{"error":"unauthenticated"}`)); err != nil {
		slog.Warn("write unauthenticated response failed", "error", err)
	}
}
