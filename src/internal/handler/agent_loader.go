package handler

import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
)

// AgentLoaderHandler serves the monitor loader on GET /agent/v1/monitor-loader.
// The starter of a monitor command downloads it without the monitor token and
// runs it only when its SHA-256 equals SKEIN_LOADER_SHA256 of that command.
// The body is static code of this build: it carries no user data, no token,
// no registry and no instance configuration, so every caller gets the same
// bytes and the route needs no monitor token. The loader reads the token
// itself and downloads the runner from /agent/v1/monitor-script under it.
type AgentLoaderHandler struct {
	body   []byte
	sha256 string
}

// NewAgentLoaderHandler builds the handler over the loader source (the
// assembled loader of internal/mcp/tools, passed in by the caller so this
// package does not import the MCP tools). The digest is computed once here.
// An empty source is a defect of the build: it panics at start-up.
func NewAgentLoaderHandler(source string) *AgentLoaderHandler {
	if source == "" {
		panic("monitor loader: the served loader is empty")
	}
	body := []byte(source)
	sum := sha256.Sum256(body)
	return &AgentLoaderHandler{body: body, sha256: hex.EncodeToString(sum[:])}
}

// SHA256 returns the hex SHA-256 of the exact bytes Loader serves. The mint
// (skein_get_monitor_script) puts it into every start command as
// SKEIN_LOADER_SHA256.
func (h *AgentLoaderHandler) SHA256() string {
	return h.sha256
}

// Loader handles GET /agent/v1/monitor-loader.
//
// @Summary      Serve the agent task-monitor loader (Python)
// @Description  Returns the Python loader of the agent task monitor. The
// @Description  starter in the monitor's start command (the `bootstrap` of a
// @Description  call without `client`, the `preflight` command and the
// @Description  working command of a call with it) downloads this body
// @Description  without the monitor token and without following a redirect,
// @Description  and runs it only when its SHA-256 equals SKEIN_LOADER_SHA256
// @Description  of that command; the starter tells the loader whether it was
// @Description  started with `client`. The body is static code of the server
// @Description  build that minted the command: the same bytes for every
// @Description  caller, with no user data, token, registry or instance
// @Description  configuration, so a server of another build fails the
// @Description  digest check (`runner_mismatch`). The loader then checks and
// @Description  reads the token file and downloads the runner from
// @Description  /agent/v1/monitor-script under the monitor token. Neither
// @Description  branch of the loader (with or without `client`) reads a 403
// @Description  of that download as lost access: a 401 is `token_expired`
// @Description  (its line carries `stoppedAt`, the clock of the agent's machine
// @Description  at the answer, and `missedSince`, the time of the saved poll
// @Description  cursor read before the files go, absent when there is no usable
// @Description  one or, with `client`, when a live runner holds the lock),
// @Description  while a 403 whatever its body (the body of an error answer
// @Description  is not read), a network failure, a timeout or another status
// @Description  is `server_unreachable` (`paused`; the token, the state, the
// @Description  journal and the kept rest stay for the next start). Only a
// @Description  403 of /agent/v1/notifications/poll with the visibility-lost
// @Description  sign ends the monitor as `visibility_lost`. The starter, the
// @Description  loader and the runner send `User-Agent: skein-monitor/1` on
// @Description  every request, this one included. The route is public: it
// @Description  needs no credential and ignores any it is sent. Served by
// @Description  the MCP listener; GET only.
// @Tags         agent-monitor
// @Produce      text/x-python
// @Success      200  {string}  string  "Python loader source"
// @Failure      405  "method other than GET; empty body, Allow: GET"
// @Router       /agent/v1/monitor-loader [get]
func (h *AgentLoaderHandler) Loader(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-python; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(h.body); err != nil {
		slog.WarnContext(r.Context(), "monitor-loader: write response failed", "error", err)
	}
}
