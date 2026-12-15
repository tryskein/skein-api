// Command api is the entry point for skein-api — Skein's Go backend service.
//
// It loads configuration from the environment, sets up the slog dual-format
// logger, connects to Postgres and applies pending migrations, builds the
// chi router with health/ready/metrics endpoints, and runs an HTTP server
// with graceful shutdown on SIGTERM/SIGINT.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"

	"skein-api/internal/accounts"
	"skein-api/internal/apikeys"
	"skein-api/internal/attachments"
	"skein-api/internal/auth"
	"skein-api/internal/authz"
	"skein-api/internal/config"
	"skein-api/internal/dashboard"
	"skein-api/internal/dependencies"
	"skein-api/internal/handler"
	"skein-api/internal/idempotency"
	"skein-api/internal/imports"
	"skein-api/internal/invitations"
	"skein-api/internal/issueops"
	"skein-api/internal/issues"
	"skein-api/internal/issues/lockreap"
	"skein-api/internal/logging"
	"skein-api/internal/mail"
	mcppkg "skein-api/internal/mcp"
	mcptools "skein-api/internal/mcp/tools"
	"skein-api/internal/mcpentry"
	"skein-api/internal/monitorcreds"
	"skein-api/internal/monitorregistry"
	"skein-api/internal/notifications"
	"skein-api/internal/nudges"
	"skein-api/internal/oauthmeta"
	"skein-api/internal/operator"
	"skein-api/internal/outbox"
	"skein-api/internal/projects"
	"skein-api/internal/publicapi"
	"skein-api/internal/push"
	"skein-api/internal/pwned"
	"skein-api/internal/reminders"
	"skein-api/internal/search"
	"skein-api/internal/signals"
	"skein-api/internal/spaces"
	"skein-api/internal/storage"
	"skein-api/internal/themes"
	"skein-api/internal/users"
)

// shutdownTimeout bounds the graceful shutdown phase. Must be smaller than
// the Kubernetes terminationGracePeriodSeconds so in-flight requests can
// drain cleanly before SIGKILL.
//
// sk-303.16 finding: the API deployment manifest
// set no terminationGracePeriodSeconds, which meant the cluster default of
// 30s applied. This constant used to also BE 30s — equal, not smaller,
// despite what its own comment said. With both clocks starting at the same
// SIGTERM instant, srv.Shutdown's own deadline and the kubelet's SIGKILL
// landed within scheduling jitter of each other: on a timeout this code
// path called os.Exit(1) immediately (skipping the NATS-drain / runner
// teardown below), so there was effectively no slack for that exit to
// complete, let alone for a graceful drain to finish, before SIGKILL could
// hit first. Lowered to a real margin below the 30s default so the
// documented invariant was actually true again.
//
// sk-353 — worst-case budget of the FULL shutdown chain (this timeout plus
// everything registered in runTeardown below), and what changed:
//
//   - MEASURED, not assumed: a freshly built binary against a real
//     Postgres + NATS, SIGTERM sent while idle (no in-flight requests, all
//     background workers healthy) — the entire chain (srv.Shutdown → NATS
//     drain → all three runner awaits) completed in ~8ms. Repeated with
//     NATS killed out from under the process before SIGTERM: nats.go's
//     Drain() detected the dead connection and returned an error
//     immediately (logged as "nats drain error") rather than blocking on
//     the 10s ceiling — total was ~13ms. Neither run got anywhere near a
//     ceiling; the ceilings only matter when something genuinely fails to
//     observe cancellation, which these two runs did not exercise.
//   - THEORETICAL WORST CASE (something IS stuck): shutdownTimeout's own
//     25s, plus runTeardown's now-PARALLEL fan-out of the NATS drain and
//     the three runner awaits — each individually still capped at
//     runnerShutdownTimeout/10s, but no longer summed because they run
//     concurrently on one WaitGroup (see runTeardown's comment for why
//     the previous two-defer shape made them sequential by accident).
//     Worst case is now 25 + max(10, 10, 10, 10) = 35s, down from the
//     previous 25 + (10 + 10×3) = 65s.
//   - ROUND 2 (found in review, same sk-353): the "10" for the NATS leg
//     above was not actually true on first landing — the leg's own wait
//     on dispatcherDone (the outbox dispatcher stopping) had NO ceiling
//     at all, so a dispatcher that missed workerCtx's cancellation hung
//     that goroutine, and therefore wg.Wait(), forever; on the
//     srv.Shutdown-error branch that meant os.Exit(1) was never reached
//     either. Fixed by folding the dispatcher-stop wait into the SAME
//     natsDrainTimeout budget the drain-completion wait already used,
//     via one shared timer covering both (see runTeardown's NATS-leg
//     comment) — not two independent 10s ceilings chained end to end,
//     which would have silently doubled this leg's worst case to 20s and
//     the total below to 45s. With the shared timer the leg's own worst
//     case is genuinely natsDrainTimeout (10s) again, so the arithmetic
//     below is unchanged by this round.
//     Worst case is still 25 + max(10, 10, 10, 10) = 35s.
//   - sk-720: the import executors stop before the servers (afterSignal),
//     within importStopBudget (5s), which the chain now starts with.
//     Worst case is 5 + 35 = 40s.
//   - terminationGracePeriodSeconds is set to 45s in the API deployment
//     manifest (it lives in the deployment repository, not this one —
//     sk-353) — 5s of real margin over the 40s
//     worst case, not a value equal to or below it. Change either number
//     and re-check the other: this margin is the whole point of setting
//     terminationGracePeriodSeconds explicitly instead of leaving it to
//     the cluster default (see the sk-303.16 paragraph above for what
//     "explicit vs. implicit default" cost the previous time nobody
//     re-checked it).
const shutdownTimeout = 25 * time.Second

// dbConnectTimeout caps the very first Postgres connection on startup. With
// no upper bound, a wrong DATABASE_URL or unreachable host hangs the pod
// until K8s liveness eventually kills it; 30s gives a clear "couldn't connect"
// error on stdout instead.
const dbConnectTimeout = 30 * time.Second

// openDatabasePools opens the two pools of the process, each of
// storage.PoolSize(maxConns) connections (max(2, DATABASE_MAX_CONNS)): the
// main pool and, outside its budget, the
// pool of counter-lock connections, which opens its connections lazily. The
// lock pool is attached to the main pool for every issue store built on it.
func openDatabasePools(ctx context.Context, databaseURL string, maxConns int32) (pool, counterLocks *pgxpool.Pool, err error) {
	pool, err = storage.NewPool(ctx, databaseURL, maxConns)
	if err != nil {
		return nil, nil, err
	}
	counterLocks, err = storage.NewCounterLockPool(ctx, databaseURL, maxConns)
	if err != nil {
		pool.Close()
		return nil, nil, fmt.Errorf("counter-lock connections: %w", err)
	}
	issues.AttachCounterLockPool(pool, counterLocks)
	return pool, counterLocks, nil
}

// runnerShutdownTimeout bounds the wait for a background runner to exit after
// its context is cancelled. Same ceiling as the NATS drain below, and for the
// same reason: a wait with no ceiling turns a runner that missed cancellation
// into a pod that never exits and is SIGKILLed mid-transaction instead of
// finishing its own rollback.
//
// A var, not a const, and only for one reason (repair A/8, second round): the
// assertion that the ceiling exists must run THIS function, not a copy of it
// with an injectable timeout. Ten seconds of real waiting per test is not a
// price worth paying, so the test lowers this and restores it. Nothing else
// writes it — main() reads it once during shutdown.
//
// ⚠ CONSTRAINT THAT COMES WITH THE var (recorded at repair A/8, third round —
// the observation, not a change): a package-level variable written by a test is
// shared mutable state, and awaitRunner reads it from ANOTHER goroutine. Today
// that is safe for exactly one reason — no test in ./cmd/api calls
// t.Parallel(), so the lower-and-restore in TestAwaitRunner_* never overlaps
// another test. The safety is in the ABSENCE of parallelism, not in anything
// this code does; the first t.Parallel() added to this package makes the write
// race with awaitRunner's read (a real -race failure, and a flaky ceiling for
// whoever is running concurrently). Add parallelism here and the ceiling must
// stop being a package var first — pass it in, or guard it.
var runnerShutdownTimeout = 10 * time.Second

// natsDrainTimeout bounds the ENTIRE NATS leg of runTeardown as ONE shared
// budget, not two independent windows chained end to end: waiting for the
// outbox dispatcher to report it has stopped (so no further Publish calls
// can be issued) AND waiting for nc.Drain()'s async close to finish,
// together. runTeardown's NATS-leg goroutine starts a single timer against
// this value and reads from it in both waits, so a dispatcher that takes
// most of the budget to stop leaves correspondingly less of it for the
// drain to complete — the leg's own worst case stays natsDrainTimeout,
// never 2×natsDrainTimeout. See runTeardown's NATS-leg comment for why a
// shared timer instead of two fresh ones matters to the arithmetic in
// shutdownTimeout's doc comment above. Same value and same reasoning as
// runnerShutdownTimeout otherwise — a wait with no ceiling turns a stuck
// drain into a pod that never exits — and the same var-not-const /
// single-threaded-tests constraint applies (sk-353 reused the pattern
// rather than inventing a second one; see runnerShutdownTimeout's doc for
// the full explanation of why it must stay a var and why that is only safe
// absent t.Parallel() in this package).
var natsDrainTimeout = 10 * time.Second

// awaitRunner blocks until the runner closes its done channel, or the ceiling
// expires — in which case it says so and moves on. Saying so matters: an
// exceeded ceiling is the only external evidence that a runner ignores
// cancellation, and swallowing it would leave the next incident with nothing
// to read.
//
// Both halves are held by TestAwaitRunner_* (repair A/8, second round): until
// then the mutation "replace the select with a bare <-done" — which removes
// the ceiling AND the evidence at once — was green everywhere, ./cmd/api
// included.
func awaitRunner(name string, done <-chan struct{}) {
	select {
	case <-done:
		return
	default:
	}
	// The runner is still running: the teardown waits for it.
	if awaitRunnerSeam != nil {
		awaitRunnerSeam(name)
	}
	select {
	case <-done:
	case <-time.After(runnerShutdownTimeout):
		slog.Warn("background runner did not stop within the shutdown ceiling",
			"runner", name, "ceiling", runnerShutdownTimeout)
	}
}

// awaitRunnerSeam, when set by a test, runs when the teardown found the
// runner name still running, right before it waits for it.
var awaitRunnerSeam func(name string)

// teardownDeps bundles everything runTeardown needs to fan the shutdown
// wait out across its independent legs. A struct, not five-plus
// positional parameters of the same channel type — main() and
// TestRunTeardown_* both name each field, so a channel can't be
// transposed into the wrong slot by argument order.
type teardownDeps struct {
	// stopWorker cancels workerCtx, the shared context every background
	// runner and the outbox dispatcher select on. Called exactly once, at
	// the very start of runTeardown, so every leg below observes
	// cancellation at the same instant.
	stopWorker func()

	// pushRunnerDone / cleanupDone / nudgeDone close when the
	// correspondingly named background goroutine (main()'s pushRunner,
	// cleanupRunner, nudgeScheduler) returns after observing workerCtx's
	// cancellation.
	pushRunnerDone <-chan struct{}
	cleanupDone    <-chan struct{}
	nudgeDone      <-chan struct{}

	// notificationWorkersDone closes when every worker started by
	// startNotificationWorkers (sk-622.21: the retention sweep and the
	// assignee re-resolution) has
	// returned. nil skips the leg — main always sets it; tests that build
	// teardownDeps for other legs leave it out.
	notificationWorkersDone <-chan struct{}

	// emailWorkersDone closes when every worker started by
	// startEmailWorkers (sk-674.18 T022: the mail worker and the mail
	// cleanup) has returned. nil skips the leg — main always sets it.
	emailWorkersDone <-chan struct{}

	// importJanitorDone closes when the import janitor (imports.RunJanitor)
	// has returned. nil skips the leg — main always sets it.
	importJanitorDone <-chan struct{}

	// importCleanerDone closes when the import sweeper
	// (imports.RunCleaner) has returned. nil skips the leg — main always
	// sets it.
	importCleanerDone <-chan struct{}

	// countsGateDone closes when every batch computation of the
	// header-counts gate (handler/countsgate.go) has returned after
	// workerCtx is cancelled. nil skips the leg — main always sets it.
	countsGateDone <-chan struct{}

	// nc is the NATS connection to drain. nil disables the NATS leg
	// entirely (NATS_URL unset, or connectNATS failed) — runTeardown
	// then waits only on the three runner legs.
	nc *nats.Conn
	// dispatcherDone closes once the outbox dispatcher goroutine has
	// returned (so no further Publish calls can be in flight when Drain
	// is called). natsClosed closes once nc's own disconnect handler
	// observes the drain actually finishing on the wire.
	dispatcherDone <-chan struct{}
	natsClosed     <-chan struct{}
}

// runTeardown fans the shutdown-phase waits out across goroutines joined
// by one sync.WaitGroup and blocks until every leg finishes or hits its
// own ceiling.
//
// sk-353 — this replaces what used to be TWO separate `defer`s in main():
// one waiting on the three runners, one waiting on the NATS drain. None
// of the four waits reads another's done channel — they are genuinely
// independent — but Go's LIFO defer ordering made them run SEQUENTIALLY
// anyway, purely as an accident of "two defers happen to execute in
// registration-reverse order," not because anything depended on that
// order. The real worst case was therefore their SUM: ≤10s (NATS) +
// ≤10s×3 (runners, awaited one after another) = ≤40s, stacked on top of
// shutdownTimeout's own 25s ceiling for a theoretical total of ≤65s —
// comfortably past any terminationGracePeriodSeconds a reasonable deploy
// would set. See shutdownTimeout's doc comment for the measured (not
// theoretical) numbers this was actually costing, and for the
// terminationGracePeriodSeconds value chosen to replace the old implicit
// cluster default.
//
// Run the four legs concurrently instead: stopWorker cancels workerCtx
// once, all four goroutines start observing that same cancellation
// instant, and the combined phase is bounded by whichever ONE of them
// takes longest — ≤10s in the worst case (runnerShutdownTimeout and
// natsDrainTimeout are both currently 10s), not ≤40s.
//
// Callers needing this to run exactly once despite being invoked from
// two different code paths (the normal deferred teardown, and the
// srv.Shutdown-error branch that also wants a chance at it before
// os.Exit) are responsible for their own sync.Once — see main()'s
// teardownOnce/runTeardownOnce. runTeardown itself is unconditionally
// safe to call more than once (every leg only reads from channels /
// calls Drain, which nats.go itself tolerates being called again), but a
// second call duplicates the wait for no benefit, hence the caller-side
// Once.
func runTeardown(d teardownDeps) {
	d.stopWorker()
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); awaitRunner("push runner", d.pushRunnerDone) }()
	go func() { defer wg.Done(); awaitRunner("push cleanup runner", d.cleanupDone) }()
	go func() { defer wg.Done(); awaitRunner("nudge scheduler", d.nudgeDone) }()
	if d.notificationWorkersDone != nil {
		wg.Add(1)
		go func() { defer wg.Done(); awaitRunner("notification workers", d.notificationWorkersDone) }()
	}
	if d.emailWorkersDone != nil {
		wg.Add(1)
		go func() { defer wg.Done(); awaitRunner("email workers", d.emailWorkersDone) }()
	}
	if d.countsGateDone != nil {
		wg.Add(1)
		go func() { defer wg.Done(); awaitRunner("header counts gate", d.countsGateDone) }()
	}
	if d.importJanitorDone != nil {
		wg.Add(1)
		go func() { defer wg.Done(); awaitRunner("import janitor", d.importJanitorDone) }()
	}
	if d.importCleanerDone != nil {
		wg.Add(1)
		go func() { defer wg.Done(); awaitRunner("import sweeper", d.importCleanerDone) }()
	}
	if d.nc != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Ordered WITHIN this one goroutine (unchanged from before):
			// dispatcherDone before Drain before natsClosed. Only the
			// ACROSS-goroutine ordering against the three runner awaits
			// changed.
			//
			//   1. workerCtx already cancelled (by stopWorker above) →
			//      dispatcher.Run observes ctx.Done and exits its loop
			//      after the current tick.
			//   2. block on dispatcherDone, sharing the SAME deadline as
			//      step 4 below → no new Publish calls can be issued once
			//      we move on.
			//   3. nc.Drain() kicks off the async drain (returns nil
			//      immediately on success).
			//   4. block on natsClosed, against whatever is LEFT of the
			//      shared deadline after step 2 → guarantees in-flight
			//      publishes either flushed or hit the timeout before the
			//      process exits.
			//
			// sk-353, found in review — step 2 used to be a
			// bare `<-d.dispatcherDone` with NO ceiling at all: a
			// dispatcher that somehow missed workerCtx's cancellation
			// (future regression, a stuck DB call, whatever) hung this
			// goroutine — and therefore wg.Wait() — forever. On the
			// srv.Shutdown-error branch that means main() never reaches
			// os.Exit(1) either. That directly contradicted this leg's
			// own advertised natsDrainTimeout ceiling and, through it,
			// shutdownTimeout's "35s worst case" doc comment above.
			//
			// Fixed with ONE shared timer covering BOTH waits, not two
			// independent fresh natsDrainTimeout windows chained
			// end to end. Two independent ceilings would let this single
			// goroutine run for up to 2×natsDrainTimeout (20s at the
			// current value) — silently doubling the leg's contribution
			// to the "max(10, 10, 10, 10) = 35s" arithmetic to 45s, which
			// is exactly the deployed terminationGracePeriodSeconds (zero
			// margin left). A shared deadline keeps this leg's own worst
			// case at natsDrainTimeout, matching every other leg.
			//
			// On a step-2 timeout: do NOT call nc.Drain() and do NOT wait
			// on natsClosed. Waiting longer buys nothing — a dispatcher
			// that ignored cancellation might still be mid-Publish, so
			// nothing stops it enqueuing another message the instant
			// after Drain() starts, regardless of how long this goroutine
			// waited first — and every outbox event is durably recorded
			// in Postgres BEFORE the dispatcher ever calls Publish (see
			// outbox.New's doc comment: "events continue to be written to
			// the audit table for the next replay window"), so a message
			// this abnormal dispatcher never got to publish is not lost —
			// the next process's dispatcher republishes it on its first
			// tick.
			deadline := time.NewTimer(natsDrainTimeout)
			defer deadline.Stop()

			select {
			case <-d.dispatcherDone:
			case <-deadline.C:
				slog.Warn("outbox dispatcher did not stop within the shutdown ceiling; skipping nats drain",
					"ceiling", natsDrainTimeout)
				return
			}

			if err := d.nc.Drain(); err != nil {
				slog.Warn("nats drain error", "error", err.Error())
				return
			}
			select {
			case <-d.natsClosed:
			case <-deadline.C:
				slog.Warn("nats drain did not complete within the shutdown ceiling",
					"ceiling", natsDrainTimeout)
			}
		}()
	}
	wg.Wait()
}

// operatorServer is the operator's API server built from cfg (sk-674.18
// T042, US-11): nil while SKEIN_OPERATOR_API_ENABLED=false — nothing listens
// on SKEIN_OPERATOR_API_PORT — otherwise a server on that port whose router
// carries only the operator's routes behind SKEIN_OPERATOR_API_KEY.
func operatorServer(cfg *config.Config, ops operator.Operations) *http.Server {
	if !cfg.OperatorAPIEnabled {
		return nil
	}
	return operator.NewServer(":"+cfg.OperatorAPIPort, operator.NewRouter(cfg.OperatorAPIKey, ops))
}

// publicAPIURLVariable is the variable naming the external address of the
// public API; publicServer warns once when it is unset.
const publicAPIURLVariable = "SKEIN_PUBLIC_API_URL"

// publicServer is the public API server built from cfg (plan D-1): nil while
// SKEIN_PUBLIC_API_ENABLED=false — nothing listens on SKEIN_PUBLIC_API_PORT
// and nothing is logged — otherwise a server on that port whose router
// carries only the public API's route table. Enabled without
// SKEIN_PUBLIC_API_URL it logs one warning naming the variable: the API
// works, but its OpenAPI document carries no servers. chain is the request
// chain put in front of every operation that authenticates with a key
// (publicapi.NewProductChain in production); deps are the stores its
// operations read and write through (Doc is filled here).
func publicServer(cfg *config.Config, chain publicapi.RouteWrapper, deps publicapi.Deps, logger *slog.Logger) (*http.Server, error) {
	if !cfg.PublicAPIEnabled {
		return nil, nil
	}
	if cfg.PublicAPIURL == "" {
		logger.Warn("public API address is not set: the OpenAPI document is served without servers",
			"variable", publicAPIURLVariable)
	}
	doc, err := publicapi.NewOpenAPIDocument(cfg.PublicAPIURL)
	if err != nil {
		return nil, err
	}
	deps.Doc = doc
	deps.Outcomes = idempotency.Hooks{}
	router := publicapi.NewRouter(
		publicapi.RouterOptions{
			OperationTimeout: cfg.PublicAPIWriteTimeout,
			Chain:            chain,
			Versions:         publicapi.IssueVersions{Pool: deps.Pool, Issues: deps.Issues},
			Idempotency:      idempotency.NewMiddleware(deps.Pool, cfg.PublicAPIWriteTimeout),
			ImportReadLimit:  imports.MultipartReadLimit,
			ReadTimeout:      publicapi.ReadTimeout,
		},
		publicapi.ProductRoutes(deps),
	)
	return publicapi.NewServer(":"+cfg.PublicAPIPort, router, cfg.PublicAPIWriteTimeout), nil
}

// publicImportDeps are the import services of the public API: those of
// skein_import, with the result file read at the import-result path of the
// agent listener.
func publicImportDeps(cfg *config.Config, svc *importService) publicapi.ImportDeps {
	return publicapi.ImportDeps{Uploads: svc.Uploads, Intake: svc.Intake,
		ResultURL: strings.TrimRight(cfg.AgentPublicURL, "/") + imports.ResultPath}
}

// publicAPIServer is the public API server of the process, wired from cfg:
// the request chain with the limits and the trusted proxies of the
// configuration (publicapi.NewProductChain) in front of the product route
// table over pool and the stores of deps, with the operation deadline of
// SKEIN_PUBLIC_API_WRITE_TIMEOUT. nil while SKEIN_PUBLIC_API_ENABLED=false.
func publicAPIServer(cfg *config.Config, pool *pgxpool.Pool, deps publicapi.Deps, logger *slog.Logger) (*http.Server, error) {
	var chain publicapi.RouteWrapper
	if cfg.PublicAPIEnabled {
		chain = publicapi.NewProductChain(pool, cfg.BcryptCost,
			cfg.PublicAPIRateLimitPerMinute, cfg.PublicAPIAuthFailuresPerMinute, cfg.PublicAPITrustedProxies)
	}
	deps.Pool = pool
	deps.DefaultVisibility = cfg.ProjectDefaultVisibility
	return publicServer(cfg, chain, deps, logger)
}

// main wires and runs skein-api.
//
// swag general API info. Only the security schemes are declared here; the
// rest of the general block (title, version) is not maintained in this
// service yet.
//
// @securityDefinitions.apikey InternalSecretAuth
// @in header
// @name X-Skein-Internal-Secret
// @description Service secret shared by skein-web and skein-api. Every request to the internal API (/ui/v1 and the transitional /api/v1) must carry it; without it the answer is 401 on any path. The service routes (no user headers; called by skein-web's own calls only) also require ServiceCallMarker.
//
// @securityDefinitions.apikey ServiceCallMarker
// @in header
// @name X-Skein-Service-Call
// @description Service-call marker, exactly one value equal to "1" (no other value, no repeated header). Required, on top of InternalSecretAuth, by every service route of the internal API: OIDC provision, hub project access, instance config, signup, username suggestions, password reset, email confirmation, the invitation link, login and logout. skein-web sets it on its own calls only and strips X-Skein-* from the browser requests it proxies. Without it a service route answers 403 service_call_required. The value is not a secret.
func main() {
	cfg, err := config.Load()
	if err != nil {
		logConfigFailure(os.Stdout, err)
		os.Exit(1)
	}

	setupLogger(cfg)

	slog.Info("starting skein-api",
		"port", cfg.Port,
		"environment", cfg.Environment,
		"logLevel", cfg.LogLevel,
	)

	// sk-304 review F1 — OAuth discovery is optional and degrades quietly, so
	// say out loud when it is off. Without this line a deployment missing the
	// variable looks identical to a healthy one until an MCP client fails to
	// discover anything, which is the invisible-failure shape that let sk-280
	// be closed on a green probe. /mcp itself is unaffected either way: a
	// static `ska_` api key on X-Skein-Api-Key is the live credential.
	if !oauthmeta.Enabled(cfg.OAuthAuthorizationServers) {
		slog.Warn("oauth protected resource discovery disabled: "+
			"SKEIN_OAUTH_AUTHORIZATION_SERVERS is not set, so "+
			"/.well-known/oauth-protected-resource[/mcp] is not served and 401s "+
			"from /mcp carry no WWW-Authenticate challenge; MCP clients with a "+
			"static api key are unaffected",
			"wellKnownPath", oauthmeta.WellKnownRootPath,
		)
	}

	// Connect to Postgres before doing anything else: a missing/broken DB is
	// fatal and we want to fail fast with a clear error rather than serve
	// /healthz successfully while every business endpoint 500s.
	connectCtx, cancelConnect := context.WithTimeout(context.Background(), dbConnectTimeout)
	pool, counterLocks, err := openDatabasePools(connectCtx, cfg.DatabaseURL, cfg.DatabaseMaxConns)
	cancelConnect()
	if err != nil {
		slog.Error("failed to connect to database", "error", err.Error())
		os.Exit(1)
	}
	defer counterLocks.Close()
	defer pool.Close()
	// Every counted create of the process takes its counter-lock connection
	// from counterLocks; a database pool without one is an error, never an
	// extra pool built on the fly.
	if _, err := issues.RequireCounterLockPools(pool); err != nil {
		slog.Error("failed to set up the counter-lock connections", "error", err.Error())
		os.Exit(1)
	}
	// Pool metrics (skein_db_pool_*, skein_db_counter_lock_pool_*) read the
	// Stat() of these pools at scrape time.
	storage.ObservePool(pool)
	storage.ObserveCounterLockPool(counterLocks)
	slog.Info("connected to database")
	// The background work of the imports takes a share of the pool; below
	// the recommended size it leaves ordinary requests fewer connections.
	if maxConns := pool.Config().MaxConns; imports.PoolBelowRecommended(maxConns) {
		slog.Warn("database pool smaller than recommended for the imports",
			"maxConns", maxConns, "recommended", imports.RecommendedPoolConnections)
	}

	// Apply pending migrations in-process. The project guidelines on migrations
	// allows this for dev workflow; in production it is also safe because
	// golang-migrate uses an advisory lock so multi-replica startup races
	// resolve to a single applier — the others see ErrNoChange.
	//
	// sk-674.18 (K-19, K-2) — the migration runs inside PrepareDatabase:
	// settings that contradict the data refuse startup before the schema is
	// touched or right after it, and the admin flag is written into
	// instance_settings for the database access function.
	if err := config.PrepareDatabase(context.Background(), cfg, pool, func() error {
		return storage.RunMigrations(cfg.DatabaseURL, cfg.MigrationsPath)
	}); err != nil {
		slog.Error("database startup failed", "error", err.Error())
		os.Exit(1)
	}

	if err := runPostMigrationMaintenance(context.Background(), pool); err != nil {
		slog.Error("post-migration maintenance failed", "error", err.Error())
		os.Exit(1)
	}

	// R4.2 — S3 client (optional). When S3_URL is empty the
	// attachments subsystem is disabled: every /ui/v1/.../attachments/*
	// endpoint returns 503 and the cleanup goroutine is not started.
	// This mirrors how NATS_URL gates the outbox dispatcher, so an
	// offline dev environment can still bring up the rest of the API.
	var s3Client *storage.S3Client
	if cfg.S3URL != "" {
		s3Ctx, cancelS3 := context.WithTimeout(context.Background(), 10*time.Second)
		s3Client, err = storage.NewS3Client(s3Ctx, storage.S3Config{
			Endpoint:       cfg.S3URL,
			PublicEndpoint: cfg.S3PublicURL,
			AccessKey:      cfg.S3AccessKey,
			SecretKey:      cfg.S3SecretKey,
			Bucket:         cfg.S3Bucket,
			UseSSL:         cfg.S3UseSSL,
			PublicUseSSL:   cfg.S3UseSSL,
			Region:         cfg.S3Region,
			CORSOrigins:    cfg.S3CORSAllowedOrigins,
		})
		cancelS3()
		if err != nil {
			slog.Error("failed to connect to S3", "error", err.Error())
			os.Exit(1)
		}
		ensureCtx, cancelEnsure := context.WithTimeout(context.Background(), 10*time.Second)
		if err := s3Client.EnsureBucket(ensureCtx); err != nil {
			cancelEnsure()
			slog.Error("failed to ensure S3 bucket", "error", err.Error())
			os.Exit(1)
		}
		cancelEnsure()
		slog.Info("S3 connected", "bucket", cfg.S3Bucket)
	} else {
		slog.Warn("attachments disabled: S3_URL not set")
		// The MINIO_* variables were renamed to S3_* without a transition.
		// An operator who still sets them would otherwise see attachments
		// switch off with nothing pointing at the cause.
		if os.Getenv("MINIO_URL") != "" {
			slog.Warn("MINIO_URL is set but ignored: the MINIO_* variables were renamed to S3_* (see docs/env-reference.md)")
		}
	}

	// Bootstrap the very first admin user (R1.1). No-op when users exist
	// or when SKEIN_INITIAL_ADMIN_EMAIL isn't set. SERIALIZABLE-protected
	// against multi-replica races; logs at INFO when a user is created.
	bootstrapCtx, cancelBootstrap := context.WithTimeout(context.Background(), 10*time.Second)
	if err := auth.Bootstrap(bootstrapCtx, pool, auth.BootstrapConfig{
		AdminEmail:    cfg.InitialAdminEmail,
		AdminPassword: cfg.InitialAdminPassword,
		AdminUsername: cfg.InitialAdminUsername,
		AdminName:     cfg.InitialAdminName,
		BcryptCost:    cfg.BcryptCost,
		APIKey:        cfg.InitialAPIKey,
		APIKeyTTL:     apikeys.TTLPolicy{Default: cfg.APIKeyDefaultTTL, Max: cfg.APIKeyMaxTTL},
	}); err != nil {
		cancelBootstrap()
		slog.Error("admin bootstrap failed", "error", err.Error())
		os.Exit(1)
	}
	cancelBootstrap()

	// sk-674.18 T020 (US-2 "common space outside the transition", INV-22): with
	// SKEIN_COMMON_SPACE_ENABLED the common space exists — created here,
	// after the bootstrap admin, when it is missing and an active admin can
	// own it; otherwise the first admin to appear through SSO creates it.
	commonCtx, cancelCommon := context.WithTimeout(context.Background(), 30*time.Second)
	if err := accounts.EnsureCommonSpace(commonCtx, pool); err != nil {
		cancelCommon()
		slog.Error("creating the common space failed", "error", err.Error())
		os.Exit(1)
	}
	cancelCommon()

	// R5.1 — OIDC auto-provisioner. Wired regardless of AuthMode so the
	// route stays available; the handler short-circuits with 410 when
	// provisioner is nil. AutoProvision=false (default) flips the
	// behaviour to "match-only": unknown subs get 403 user_not_provisioned
	// instead of triggering an INSERT.
	provisioner := auth.NewProvisioner(pool, cfg.AutoProvision, cfg.OIDCDefaultRole, cfg.BootstrapAdminEmail)

	authHandler, err := handler.NewAuthHandler(pool, cfg.BcryptCost, cfg.AuthMode, cfg.BreakGlassAdmin, provisioner)
	if err != nil {
		slog.Error("failed to build auth handler", "error", err.Error())
		os.Exit(1)
	}
	componentsHandler := handler.NewComponentsHandler(pool)

	// R1.5 search wiring. Constructed BEFORE depsStore so we can wire
	// the embedder into dependencies.NewStoreWithEmbedder for R4.1
	// layer-2 vector duplicate detection. We build the embedder + worker
	// only when OLLAMA_URL is set; otherwise the service runs in
	// permanent FTS-only mode (the Result.degraded flag will always be
	// true). This lets a developer run skein-api offline without
	// breaking the /search endpoint shape.
	searchSvc, searchH, err := buildSearchStack(pool, cfg)
	if err != nil {
		slog.Error("failed to build search stack", "error", err.Error())
		os.Exit(1)
	}

	// projectsHandler reuses the same embedder so GET /ui/v1/projects?q=
	// can do FTS + semantic rerank when the FTS layer returns thin
	// results. typed-nil dance: avoid passing a nil *search.Embedder
	// boxed in an interface (the classic Go gotcha where iface != nil
	// because the header type pointer is non-nil even with a nil
	// concrete value). When the search service has no embedder we
	// leave projectsEmbedder as the true-nil interface.
	var projectsEmbedder projects.QueryEmbedder
	if e := searchSvc.Embedder(); e != nil {
		projectsEmbedder = e
	}
	projectsHandler := handler.NewProjectsHandler(pool, projectsEmbedder)
	projectsHandler.SetDefaultVisibility(cfg.ProjectDefaultVisibility)
	projectsHandler.SetPrefixMinLength(cfg.ProjectPrefixMinLength)
	projectsHandler.SetProjectQuotas(cfg.QuotaPersonalProjects, cfg.QuotaSpaceProjects)

	// One depsStore feeds three handlers: dependencies CRUD, /ready, and
	// /issues/check-duplicates. Sharing the instance keeps the connection
	// pool wiring single-source.
	//
	// R4.1 — embedder injected via the dependencies.QueryEmbedder
	// interface for layer-2 duplicate detection. *search.Embedder
	// satisfies the interface structurally (EmbedSingle + Available);
	// when searchSvc.Embedder() is nil (no OLLAMA_URL) the store falls
	// back to trigram-only without ever calling out.
	//
	// We must NOT pass a typed-nil *search.Embedder into the interface
	// slot — that's the classic Go gotcha where `iface != nil` because
	// the interface header carries a non-nil type pointer even though
	// the concrete value is nil. Convert the nil case to a true-nil
	// interface by leaving depsEmbedder zero-valued.
	var depsEmbedder dependencies.QueryEmbedder
	if e := searchSvc.Embedder(); e != nil {
		depsEmbedder = e
	}
	depsStore := dependencies.NewStoreWithEmbedder(pool, depsEmbedder)

	// projectsStore reused by issues handler for id_prefix / default_id_mode
	// lookups when minting issue IDs. Building it once and sharing avoids a
	// duplicate *Store allocation per handler.
	issuesStore := issues.NewStore(pool)
	// projectsStore is shared by issues (id_prefix / default_id_mode lookups)
	// and the users handler (GET /me/memberships → ListMembershipsForUser).
	projectsStore := projects.NewStore(pool)
	projectsStore.SetPrefixMinLength(cfg.ProjectPrefixMinLength)
	projectsStore.SetProjectQuotas(cfg.QuotaPersonalProjects, cfg.QuotaSpaceProjects)
	issuesHandler := handler.NewIssuesHandler(pool, projectsStore, depsStore)
	depsHandler := handler.NewDependenciesHandler(pool, depsStore, issuesStore)
	readyHandler := handler.NewReadyHandler(pool, depsStore)
	// R1.6 — watchers + notifications inbox + bulk ops.
	notificationsHandler := handler.NewNotificationsHandler(pool)
	bulkHandler := handler.NewBulkHandler(pool, issuesStore)
	// R3.3 — caller-scoped /me/assigned-by + /me/assigned-to wrappers.
	issuesMeHandler := handler.NewIssuesMeHandler(pool, issuesStore)
	// Sc3 — cross-project /ui/v1/issues for the "All projects" Tasks
	// column. Shares the same embedder as the projects FTS path so
	// semantic rerank lights up when the FTS layer returns thin results.
	// typed-nil dance — see the projectsEmbedder block above; we mirror
	// that pattern here so a nil embedder collapses to FTS-only without
	// hitting the iface != nil gotcha.
	var issuesAllEmbedder issues.QueryEmbedder
	if e := searchSvc.Embedder(); e != nil {
		issuesAllEmbedder = e
	}
	issuesAllHandler := handler.NewIssuesAllHandler(pool, issuesStore, issuesAllEmbedder)
	// Phase 2 ui-redesign (B6) — consolidated header counts endpoint.
	// Shared notifications store — REST /me/watching + MCP tools — and the
	// /me handler (header counts, the Watching column), composed with the
	// Watching window from cfg (sk-622.21 US-5, R16: one composition
	// function for main and its wiring test).
	notifStore, meHandler := newNotificationReads(pool, cfg, issuesStore)
	// R3.4 — activity feed (per-project + /me cross-project). Reuses
	// the shared issuesStore + depsStore so visibility resolution lines
	// up with the rest of the /me/* surface.
	activityHandler := handler.NewActivityHandler(pool, issuesStore)
	// sk-17 — dashboard scoring (3-axis × 3-window throughput matrix
	// + leaderboards) and the dashboard activity feed.
	dashboardStore := dashboard.New(pool)
	dashboardHandler := handler.NewDashboardHandler(pool, dashboardStore, issuesStore)
	// R2.1 — long-lived API keys (CRUD via Settings UI). MCP middleware
	// reuses the apikeys.Store directly; the handler is only for /me.
	apiKeysHandler := handler.NewAPIKeysHandler(pool, cfg.BcryptCost, handler.APIKeysSettings{
		TTL:              apikeys.TTLPolicy{Default: cfg.APIKeyDefaultTTL, Max: cfg.APIKeyMaxTTL},
		PublicAPIEnabled: cfg.PublicAPIEnabled,
		PublicAPIURL:     cfg.PublicAPIURL,
		KeyCreatedNotifier: func() apikeys.CreatedNotifier {
			// sk-977.7.49: the owner gets an email about every new or
			// reissued key — only when this instance sends mail.
			if !cfg.EmailEnabled {
				return nil
			}
			return mail.APIKeyNotifier{DeliveryTTL: cfg.EmailDeliveryTTL}
		}(),
	})

	// R3.1 — admin user management. usersStore wraps the users package
	// and holds the apikeys.Store reference for the deactivation cascade
	// (Deactivate → RevokeAllForUser in the same SERIALIZABLE tx).
	apikeysStore := apikeys.New(pool)

	// sk-303.20 — Pwned Passwords k-anonymity check for self-service
	// password change. pwnedChecker is deliberately declared as the plain
	// interface zero value and assigned a concrete *pwned.Client ONLY
	// inside the enabled branch: assigning a typed-nil *pwned.Client in the
	// disabled branch would box a non-nil interface (Go's classic
	// typed-nil-in-interface trap), which would make
	// usersStore.PwnedCheckEnabled() report true even though the feature is
	// off. On by default since sk-977.7.20 (SKEIN_PWNED_PASSWORDS_ENABLED=true;
	// an unreachable service is skipped, never blocking) — see the
	// config.Config.PwnedPasswordsEnabled doc comment.
	var pwnedChecker users.PwnedChecker
	if cfg.PwnedPasswordsEnabled {
		pwnedChecker = pwned.NewClient(cfg.PwnedPasswordsBaseURL, cfg.PwnedPasswordsTimeout)
	}
	usersStore := users.NewStore(pool, cfg.BcryptCost, apikeysStore, cfg.AuthMode, cfg.BreakGlassAdmin, pwnedChecker)
	usersStore.SetSpaceMemberLimit(cfg.SpaceMemberLimit)
	// projectsStore feeds GET /ui/v1/me/memberships (R3.2c).
	usersHandler := handler.NewUsersHandler(pool, usersStore, projectsStore)
	usersHandler.SetPwnedClientHint(strings.TrimRight(cfg.PwnedPasswordsBaseURL, "/") == pwned.PublicBaseURL)

	// R4.2 — attachments handler. s3Access is nil when S3_URL is
	// unset; every endpoint short-circuits with 503 in that case.
	var s3Access attachments.S3Access
	if s3Client != nil {
		s3Access = &attachments.S3ClientAdapter{C: s3Client}
	}
	attachmentsHandler := handler.NewAttachmentsHandler(pool, s3Access,
		cfg.S3Bucket, cfg.AttachmentMaxSizeBytes, cfg.AttachmentURLTTLSeconds)
	attachmentsHandler.SetStorageQuotas(cfg.QuotaPersonalStorageBytes, cfg.QuotaSpaceStorageBytes)

	// sk-62.2 — reminders. Shared store backs the REST handler, the MCP
	// tools, and (separately, via its own store instance above) the
	// scheduler worker.
	remindersStore := reminders.NewStore(pool)
	remindersHandler := handler.NewRemindersHandler(pool, remindersStore, issuesStore, projectsStore)

	// Web Push foundation — subscription storage + VAPID public-key
	// discovery. The handler degrades gracefully when VAPIDPublic is empty
	// (config returns an empty key; the frontend feature-detects). The Send
	// helper (push.NewSender, push/send.go) is part of this package but is
	// NOT yet constructed/wired into the event/notification fan-out — that
	// dispatcher wiring is a separate ticket.
	pushStore := push.NewStore(pool)
	// push delivery is "enabled" only when BOTH VAPID keys are present —
	// config.Load() has already rejected a half-configured keypair, so this
	// is a clean both-or-neither check. /push/config surfaces the public key
	// only when enabled (a public key with no private key can never deliver).
	pushEnabled := cfg.VAPIDPublic != "" && cfg.VAPIDPrivate != ""
	pushHandler := handler.NewPushHandler(pool, pushStore, cfg.VAPIDPublic, pushEnabled)
	// sk-62.3.2 — the Sender is the delivery side of push: the outbox
	// dispatcher uses it to web-push notifications stamped with a
	// push_category. NewSender is a no-op (Enabled()==false) when VAPID keys
	// are absent, so the dispatcher simply skips push in that case.
	pushSender := push.NewSender(pushStore, push.NewGuardedClient(), cfg.VAPIDPublic, cfg.VAPIDPrivate, cfg.VAPIDSubject)

	// sk-10.1 — user-customizable themes. CRUD over /themes lives on
	// ThemesHandler; the per-user active selection (/me/theme) lives on
	// MeThemeHandler. Both wrap the same shared *themes.Store.
	//
	// sk-10.3 — extended with the inspect cache and the NATS-backed
	// themes publisher. The cache is process-local in-memory with a
	// background cleanup goroutine; the publisher is a no-op when
	// NATS_URL is unset (so the rest of the surface still boots).
	themesStore := themes.NewStore(pool)
	themesHandler := handler.NewThemesHandler(pool)
	inspectCache := themes.NewInspectCache(cfg.ThemeInspectLimits())
	meThemeHandler := handler.NewMeThemeHandler(pool, inspectCache)

	// R3.2a outbox dispatcher needs a NATS connection. sk-10.3 also
	// needs one for the themes publisher (skein_theme with
	// action="set_variables" / "preview_variables"). Connect ONCE here, share the
	// *nats.Conn between the dispatcher and the publisher.
	//
	// NATS_URL is intentionally optional: when empty (typical in offline
	// dev / CI) we log a warning, build a no-op publisher (preview /
	// updated calls return preview_unavailable to the agent), and skip
	// the dispatcher entirely. Events continue to be written to the
	// audit table; the next deploy with NATS_URL set drains the
	// backlog on first tick.
	//
	// When NATS_URL is set but the server is down at startup, connectNATS
	// still returns a connection (sk-622.21 R21, RetryOnFailedConnect): it
	// dials in the background, the dispatcher runs and retries its batch
	// on each tick until the connection lands. ncErr is left only for a
	// configuration error that retrying cannot fix.
	natsClosed := make(chan struct{})
	nc, ncErr := connectNATS(cfg, natsClosed)
	if ncErr != nil {
		slog.Error("NATS connect failed; outbox dispatcher disabled",
			"natsUrl", redactNATSURL(cfg.NATSURL), "error", ncErr.Error())
	}
	themesPublisher := themes.NewPublisher(nc)
	// sk-622.21 T014: personal signals (`skein.user.{uid}.signal`) are
	// published after COMMIT by signals.BeginTxFunc through this one
	// process-wide connection. nil nc (NATS_URL unset, or a configuration
	// error) keeps them a no-op, like the themes publisher. A server that
	// is merely unreachable at startup does NOT make nc nil (R21): signals
	// published before the background connect lands go to the reconnect
	// buffer, best-effort per D6. Configured before the router and the
	// workers start, so no committed write runs ahead of it.
	signals.Configure(nc)

	// The monitor registry is loaded and validated before the router is
	// built: an invalid registry stops the process before any route exists
	// or any listener opens.
	routers, err := buildServingRouter(monitorregistry.Embedded(), func(reg *monitorregistry.Registry, doc []byte) servingRouters {
		return buildRouterWithRegistry(doc, reg, pool, cfg, authHandler, projectsHandler, componentsHandler, issuesHandler, depsHandler, readyHandler, searchH, notificationsHandler, bulkHandler, apiKeysHandler, usersHandler, issuesMeHandler, issuesAllHandler, activityHandler, dashboardHandler, usersStore, issuesStore, depsStore, projectsStore, notifStore, remindersStore, searchSvc, s3Client, attachmentsHandler, meHandler, themesHandler, meThemeHandler, themesStore, themesPublisher, inspectCache, remindersHandler, pushHandler)
	})
	if err != nil {
		slog.Error("monitor registry is invalid", "error", err.Error())
		os.Exit(1)
	}

	// Embedding backfill worker — single goroutine, lifetime tied to ctx
	// (ServerCtx below).  We keep this simple: one worker per replica,
	// SKIP LOCKED makes multi-replica safe.  The worker is a no-op when
	// the embedder is nil (no Ollama configured).
	//
	// The context is DECLARED server-internal (authz.WithUnrestricted):
	// background workers have no principal by construction and must still
	// see the whole tree — a worker whose reads are horizon-filtered
	// reports the database as empty. Since sk-243's security follow-up an
	// undeclared context sees NOTHING, so the reach the workers need is
	// stated here, once, instead of being inherited from the absence of a
	// principal (which is also what a dropped request context looks like).
	workerCtx, stopWorker := context.WithCancel(authz.WithUnrestricted(context.Background()))
	defer stopWorker()

	// sk-10.3 — inspect cache TTL sweeper. Single goroutine; lifetime
	// tied to workerCtx so SIGTERM stops it alongside the other workers.
	// No-op when no entries exist; cheap when populated.
	inspectCache.StartCleanup(workerCtx)
	if searchSvc != nil && searchSvc.Embedder() != nil {
		go search.RunBackfillWorker(workerCtx, pool, searchSvc.Embedder(),
			cfg.EmbeddingWorkerInterval, cfg.EmbeddingBatchSize)
	} else {
		slog.Warn("embedding worker disabled: OLLAMA_URL not set")
	}

	// R4.2 — attachments cleanup goroutine. Stale-pending sweep + S3
	// orphan reconcile. Skipped entirely when S3 is disabled (no
	// presigned uploads = no pending rows can be created).
	if s3Access != nil {
		go attachments.RunCleanupWorker(workerCtx, pool, s3Access, attachments.CleanupConfig{
			Interval:           cfg.AttachmentCleanupInterval,
			PendingMaxAge:      cfg.AttachmentPendingMaxAge,
			OrphanScanInterval: cfg.AttachmentOrphanScanInterval,
			BatchSize:          100,
		})
	}

	// R5.3a — stale lock reaper. Single goroutine, lifetime tied to
	// workerCtx so SIGTERM stops it alongside the other workers.
	// Releases issues.locked_by/locked_at where locked_at is older than
	// StaleLockThreshold AND the holding MCP session has been silent for
	// StaleLockAgentIdle (sk-243 — the timer is aimed at agents that fell
	// off, not at agents that are busy elsewhere in the tree); emits
	// issue.unclaimed events with reason="auto-released-stale-lock" so the
	// previous lock-holder gets a notification (FanOut treats
	// actorUserID=uuid.Nil as "no actor" and skips self-action exclusion).
	// See plan §D.
	reaper := lockreap.New(pool, lockreap.Config{
		Interval:  cfg.StaleLockInterval,
		Threshold: cfg.StaleLockThreshold,
		AgentIdle: cfg.StaleLockAgentIdle,
		BatchSize: 200,
	})
	go reaper.Run(workerCtx)

	// sk-62.2 — reminder scheduler. Single goroutine, lifetime tied to
	// workerCtx (SIGTERM stops it alongside the reaper). Each tick claims
	// due-and-un-notified reminders (FOR UPDATE SKIP LOCKED — multi-replica
	// safe), materialises a bell notification for each owner, and stamps
	// notified_at. The notification rows are published to
	// skein.user.{uid}.notification by the existing outbox dispatcher, so
	// no new live-push transport is needed.
	reminderScheduler := reminders.NewScheduler(reminders.NewStore(pool), reminders.Config{
		Interval:  cfg.ReminderInterval,
		BatchSize: cfg.ReminderBatchSize,
	})
	go reminderScheduler.Run(workerCtx)

	// sk-303.14 — the nudge (repeat-reminder) runner. One goroutine,
	// lifetime tied to workerCtx.
	//
	// Started UNCONDITIONALLY and BEFORE the NATS branch: reminders live as
	// rows in the database, and the live feed and push are different
	// transports. A runner tied to bus availability would stay silent on
	// an empty NATS_URL or a failed connect, and the whole repeat mechanic
	// would quietly be absent from such a deployment — exactly the breakage
	// an earlier change pulled the push path out from under this branch to fix.
	//
	// Completion is waited on a separate channel: the tick runs
	// transactions (consuming a window together with writing a
	// notification), and shutdown must let them finish rather than drop
	// the connection with an unclosed transaction.
	nudgeDone := make(chan struct{})
	nudgeScheduler := nudges.NewScheduler(nudges.NewStore(pool), nudges.Config{
		Interval:       cfg.NudgeInterval,
		BatchSize:      cfg.NudgeBatchSize,
		BatchesPerTick: cfg.NudgeBatchesPerTick,
	})
	go func() {
		defer close(nudgeDone)
		nudgeScheduler.Run(workerCtx)
	}()

	// sk-142.1 — monitor-credential cleanup worker. Single goroutine,
	// lifetime tied to workerCtx (SIGTERM stops it alongside the other
	// workers). Each sweep hard-deletes monitor_credentials rows that can
	// never authenticate again (past absolute deadline) plus revoked rows
	// older than the retention window, so the table doesn't accumulate dead
	// short-lived skm_ tokens.
	go monitorcreds.RunCleanupWorker(workerCtx, monitorcreds.New(pool, cfg.MonitorTokenIdleTTL), monitorcreds.CleanupConfig{
		Interval:         cfg.MonitorCredentialCleanupInterval,
		RevokedRetention: cfg.MonitorCredentialRevokedRetention,
	})

	// sk-878.3.1 T021 — the cleanup of public API Idempotency-Key outcomes
	// past their 24-hour retention. Started whether or not the public API is
	// enabled now: rows of an earlier enabled run must still go.
	go idempotency.RunCleanup(workerCtx, idempotency.NewStore(pool), idempotency.CleanupInterval)

	// sk-720 — the executor of accepted imports and the janitor that ends
	// the imports whose executor is gone (INV-20). The janitor runs on
	// every replica with the workers; the executor is stopped first after
	// the signal, before the servers (afterSignal).
	importExecutor := routers.imports.Executor
	importJanitorDone := make(chan struct{})
	go imports.RunJanitor(workerCtx, pool, importJanitorDone)
	// The sweeper of the import: pin attempts, uploads of both paths,
	// terms of reports and renderings, the object queue and the imports/
	// prefix (INV-32). Without a storage its object steps wait for one.
	importCleaner := &imports.Cleaner{Pool: pool, PendingMaxAge: cfg.AttachmentPendingMaxAge}
	if s3Access != nil {
		importCleaner.Objects = s3Access
	}
	importCleanerDone := make(chan struct{})
	go imports.RunCleaner(workerCtx, importCleaner, importCleanerDone)

	// R3.2a — outbox dispatcher. Single goroutine, sibling to the
	// embedding worker. Lifetime is tied to workerCtx so SIGTERM cancels
	// both in lockstep before HTTP server shutdown begins.
	//
	// nc + natsClosed are connected upstream (before themesPublisher).
	// nil nc here means "NATS_URL unset or connect failed" — we skip
	// the dispatcher entirely; events continue to be written to the
	// audit table for the next replay window.
	// sk-303.13 / T010 — the PUSH runner is started here, unconditionally and
	// BEFORE the NATS branch below, because that is the whole point of the
	// split: web push and the live feed are different transports serving
	// different promises, and until this wave an empty NATS_URL (or a failed
	// connect) silently disabled every push in the deployment.
	//
	// It is started even when VAPID is not configured. A deployment with no
	// keys still has rows queued by the write path, and the runner is what
	// finalises them as configuration_no_send — "a disabled sender does
	// not leave a forever-pending".
	pushRunnerDone := make(chan struct{})
	pushRunner := outbox.NewPushRunner(pool, pushSender, pushStore, cfg.AppBaseURL, outbox.PushOptions{})
	go func() {
		defer close(pushRunnerDone)
		if err := pushRunner.Run(workerCtx); err != nil {
			slog.Error("push runner exited with error", "error", err.Error())
		}
	}()
	// sk-303.13 / T013 — the retention sweep for invisible push-only rows.
	// It shares the workers' context (SIGTERM stops it with the rest) and
	// nothing else: it is housekeeping, so it must never be able to hold up
	// delivery or shutdown.
	cleanupDone := make(chan struct{})
	cleanupRunner := outbox.NewCleanupRunner(pool, outbox.CleanupOptions{})
	go func() {
		defer close(cleanupDone)
		if err := cleanupRunner.Run(workerCtx); err != nil {
			slog.Error("push cleanup runner exited with error", "error", err.Error())
		}
	}()

	// sk-622.21 (T019, T025) — the notification retention sweep and the
	// assignee re-resolution, started through
	// the one wiring function the wiring test calls too (decision R16). It
	// shares workerCtx and is awaited at shutdown: a batch is a transaction
	// that should finish rather than be cut.
	notificationWorkersDone, err := startNotificationWorkers(workerCtx, pool, cfg)
	if err != nil {
		slog.Error("starting notification workers failed", "error", err.Error())
		os.Exit(1)
	}

	// sk-674.18 T022 — outgoing mail: the worker (only with
	// SKEIN_EMAIL_ENABLED=true) and the cleanup, through the one wiring
	// function the wiring test calls too. Awaited at shutdown: an attempt
	// in flight records its outcome under the lease it holds.
	emailWorkersDone, err := startEmailWorkers(workerCtx, pool, cfg)
	if err != nil {
		slog.Error("starting email workers failed", "error", err.Error())
		os.Exit(1)
	}

	// The header-counts gate's batch
	// computations are detached from their requests; they end with
	// workerCtx and are awaited at shutdown like the workers.
	countsGateDone := meHandler.BindCountsLifetime(workerCtx)

	dispatcherDone := make(chan struct{})
	if nc != nil {
		// sk-622.21 T027: issue events carry the phase-2 neutral row,
		// one statement per tick (K16).
		dispatcher := outbox.New(pool, nc, outbox.Options{Rows: issues.NeutralRowSource{}})
		go func() {
			defer close(dispatcherDone)
			if err := dispatcher.Run(workerCtx); err != nil {
				slog.Error("outbox dispatcher exited with error", "error", err.Error())
			}
		}()
	} else if cfg.NATSURL == "" {
		// No dispatcher to drain, but still close the channel so the
		// (dispatcherDone) read above never blocks accidentally if a
		// future change re-enables it conditionally.
		close(dispatcherDone)
		slog.Warn("outbox dispatcher disabled: NATS_URL not set")
	} else {
		// connectNATS returned an error; same closure as above.
		close(dispatcherDone)
	}

	// sk-353 — the shutdown teardown fan-out (see the package-level
	// teardownDeps/runTeardown doc for the full worst-case-math story).
	// teardownOnce, not a bare defer: the srv.Shutdown-error branch below
	// also needs to run this exact teardown, and must be safe to call
	// twice (once explicitly there, once via this defer).
	teardown := teardownDeps{
		stopWorker:     stopWorker,
		pushRunnerDone: pushRunnerDone,
		cleanupDone:    cleanupDone,
		nudgeDone:      nudgeDone,
		nc:             nc,
		dispatcherDone: dispatcherDone,
		natsClosed:     natsClosed,

		notificationWorkersDone: notificationWorkersDone,
		emailWorkersDone:        emailWorkersDone,
		importJanitorDone:       importJanitorDone,
		importCleanerDone:       importCleanerDone,
		countsGateDone:          countsGateDone,
	}
	var teardownOnce sync.Once
	runTeardownOnce := func() { teardownOnce.Do(func() { runTeardown(teardown) }) }
	// LIFO: this defer runs BEFORE the bare `defer stopWorker()` above and
	// BEFORE `defer pool.Close()`, and AFTER srv.Shutdown (invoked inline
	// below, not via defer) — same position the two original defers held.
	defer runTeardownOnce()

	// The connection limits are shared with the MCP listener
	// (mcpentry.ReadHeaderTimeout and the rest; see their doc comment).
	// Request bodies here are small JSON; attachments go to S3 by presigned
	// URL. No WriteTimeout: the shared limits are those of reading, and this
	// port has never had a write limit; the MCP streams and the monitor's
	// long-polls are served by the MCP listener, not here.
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           routers.internal,
		ReadHeaderTimeout: mcpentry.ReadHeaderTimeout,
		ReadTimeout:       mcpentry.ReadTimeout,
		IdleTimeout:       mcpentry.IdleTimeout,
	}

	// The MCP listener: the MCP endpoint, the task-monitor routes and the
	// OAuth documents, on its own port (SKEIN_MCP_PORT).
	mcpSrv := mcpListenerServer(routers, cfg.MCPPort)

	// sk-674.18 T042 — the operator's API, its own server on its own port
	// (nil when SKEIN_OPERATOR_API_ENABLED=false).
	opSrv := operatorServer(cfg, operator.NewAccounts(pool, usersStore))

	// The public API, its own server on its own port (nil when
	// SKEIN_PUBLIC_API_ENABLED=false).
	var pubIssuesEmbedder issues.QueryEmbedder
	if e := searchSvc.Embedder(); e != nil {
		pubIssuesEmbedder = e
	}
	pubSrv, err := publicAPIServer(cfg, pool, publicapi.Deps{
		Projects:         projectsStore,
		Users:            usersStore,
		ProjectsEmbedder: projectsEmbedder,
		Issues:           issuesStore,
		Dependencies:     depsStore,
		Search:           searchSvc,
		IssuesEmbedder:   pubIssuesEmbedder,
		Notifications:    notifStore,
		Reminders:        remindersStore,
		// The spaces service as the MCP tools get it (addSpaceMember).
		Spaces: spaces.NewService(pool, spacesOptions(cfg)),
		// The attachment store and storage of the MCP tool; S3 nil when
		// S3_URL is unset — the operations then answer attachments_unavailable.
		Attachments: issueops.AttachmentDeps{
			Store: attachmentsStoreWithQuotas(pool, cfg), S3: s3Access, Bucket: cfg.S3Bucket,
			MaxSize: cfg.AttachmentMaxSizeBytes, URLTTL: time.Duration(cfg.AttachmentURLTTLSeconds) * time.Second,
		},
		// The import service of skein_import (buildRouter).
		Imports: publicImportDeps(cfg, routers.imports),
		// The theme store, publisher and inspector selections of
		// skein_theme (RegisterTheme).
		Themes:         themesStore,
		ThemePublisher: themesPublisher,
		InspectCache:   inspectCache,
	}, slog.Default())
	if err != nil {
		slog.Error("public API setup failed", "error", err.Error())
		os.Exit(1)
	}

	// The stop signals are caught from here on, before any server starts: a
	// SIGTERM that arrives while the servers start goes through the stop
	// below instead of killing the process.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()

	// Bind every port — the MCP listener's first — then serve each in its
	// own goroutine (startServers): the internal port, and so /ready, serves
	// nothing until the MCP port is taken. A bind failure stops the process
	// before anything serves; a Serve failure of any server, the MCP
	// listener's included, later ends the wait below.
	others := []servedServer{{addr: srv.Addr, srv: srv}}
	var stopOthers []stoppedServer
	if opSrv != nil {
		others = append(others, servedServer{name: "operator API", addr: opSrv.Addr, srv: opSrv})
		stopOthers = append(stopOthers, stoppedServer{name: "operator API", srv: opSrv})
	}
	if pubSrv != nil {
		others = append(others, servedServer{name: "public API", addr: pubSrv.Addr, srv: pubSrv})
		stopOthers = append(stopOthers, stoppedServer{name: "public API", srv: pubSrv})
	}
	serverErr, err := startServers(&servedServer{
		name: "MCP listener", addr: mcpSrv.HTTP.Addr, srv: mcpSrv.HTTP, bind: mcpentry.Bind,
	}, others...)
	if err != nil {
		slog.Error("HTTP server error", "error", err.Error())
		os.Exit(1)
	}

	// Block until SIGTERM/SIGINT or a server fails on its own.
	if out := waitOutcome(ctx, serverErr); out.err != nil {
		slog.Error("HTTP server error", "error", out.err.Error())
		os.Exit(1)
	}
	slog.Info("shutdown signal received")

	// Every HTTP server stops in one window (stopServers); teardown runs
	// after them. sk-353: os.Exit bypasses the defers, so on a failed
	// Shutdown of the internal server stopServers has already run the
	// teardown (NATS drain, runner awaits) itself; pool.Close is
	// deliberately left to the defer on the clean path only — an abrupt
	// Postgres disconnect is well handled server-side.
	switch afterSignal(importExecutor, srv, stopOthers, &mcpListenerStop{srv: mcpSrv.HTTP, gate: mcpSrv.Inflight}, runTeardownOnce) {
	case shutdownInternalError, shutdownHandlersRunning:
		os.Exit(1)
	}

	slog.Info("skein-api stopped")
}

// mcpRegisterTools is the single seam where MCP tools are wired into
// the server. R2.1b ships zero tools; R2.1c lights up `skein_whoami` and
// `skein_get_instructions`. Keeping it as a function pointer in main.go
// lets us add tools without touching the server-construction code.
//
// Implemented in cmd/api/mcp_tools.go.

// connectNATS dials the NATS server with reconnect-forever semantics and
// returns the connection. Returns (nil, nil) when NATS_URL is empty — that
// case is treated as "outbox disabled" (an explicit dev-mode degradation).
//
// sk-622.21 R21: a server that is unreachable AT STARTUP no longer yields
// nil. RetryOnFailedConnect(true) makes nats.Connect return the connection
// in the RECONNECTING state (no error) and keep dialling in the background
// with the same MaxReconnects/ReconnectWait as a dropped connection;
// publishes made meanwhile are buffered up to ReconnectBufSize, and the
// ReconnectHandler fires on the first successful asynchronous connect.
// Before this, one failed dial at pod start disabled the outbox dispatcher
// and the personal signal publisher for the whole life of the replica.
// An error is now returned only for what retrying cannot fix (a malformed
// URL, a bad option), so the operator still sees misconfiguration in logs.
//
// closed is closed by the nats.ClosedHandler when the connection has
// finished its async drain (or was Close()d). The caller waits on it
// during shutdown to guarantee in-flight publishes are flushed before
// the process exits — nats.Conn.Drain() itself returns immediately and
// runs the actual drain in an internal goroutine.
//
// Reconnect strategy:
//   - MaxReconnects = -1 → retry forever; the dispatcher's own backoff
//     handles the publish-side errors during NATS downtime.
//   - ReconnectWait = 2s → matches the dispatcher's max backoff order
//     of magnitude so a NATS rolling restart converges quickly.
//   - Name = "skein-api-outbox" → shows up in NATS monitoring (8222/connz)
//     so operators can attribute connections to this service.
func connectNATS(cfg *config.Config, closed chan<- struct{}) (*nats.Conn, error) {
	if cfg.NATSURL == "" {
		return nil, nil
	}
	nc, err := nats.Connect(cfg.NATSURL,
		nats.Name("skein-api-outbox"),
		nats.RetryOnFailedConnect(true),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(2*time.Second),
		nats.ClosedHandler(func(_ *nats.Conn) {
			// Fires once after Drain (or Close) finishes the async
			// teardown. Closing the channel unblocks shutdown so the
			// process can exit cleanly.
			close(closed)
		}),
		nats.DisconnectErrHandler(func(_ *nats.Conn, e error) {
			if e != nil {
				slog.Warn("nats disconnected", "error", e.Error())
			}
		}),
		nats.ReconnectHandler(func(c *nats.Conn) {
			slog.Info("nats reconnected", "url", redactNATSURL(c.ConnectedUrl()))
		}),
	)
	if err != nil {
		// A url.Error quotes the raw URL, credentials included: keep only
		// its cause.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return nil, fmt.Errorf("nats connect %s: %w", redactNATSURL(cfg.NATSURL), err)
	}
	if nc.IsConnected() {
		slog.Info("nats connected", "url", redactNATSURL(nc.ConnectedUrl()))
	} else {
		// RetryOnFailedConnect: the first dial failed and the client keeps
		// dialling in the background; ConnectedUrl() is empty until then.
		// "nats reconnected" (ReconnectHandler) marks the moment it lands.
		slog.Warn("nats unreachable at startup; connecting in background",
			"natsUrl", redactNATSURL(cfg.NATSURL))
	}
	return nc, nil
}

// redactNATSURL renders NATS_URL (a comma-separated server list) for logs
// and errors without its userinfo: NATS credentials travel in the URL as
// user:password or as a bare token in the user part, and url.URL.Redacted
// masks only a password. A schemeless entry gets the nats:// scheme first,
// as the client does, so "user:pass@host" is not read as a scheme. An entry
// that does not parse is replaced, never echoed.
func redactNATSURL(raw string) string {
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, ",")
	for i, part := range parts {
		part = strings.TrimSpace(part)
		if !strings.Contains(part, "://") {
			part = "nats://" + part
		}
		u, err := url.Parse(part)
		if err != nil {
			parts[i] = "<invalid url>"
			continue
		}
		u.User = nil
		parts[i] = u.String()
	}
	return strings.Join(parts, ",")
}

// setupLogger installs a slog default logger using DualHandler:
// logfmt for < Error and JSON for >= Error. SERVICE_NAME is attached to
// every record.
func setupLogger(cfg *config.Config) {
	level := logging.ParseLevel(cfg.LogLevel)
	if cfg.Environment == "development" {
		// In development always show debug-level logs unless explicitly raised.
		if level > slog.LevelDebug {
			level = slog.LevelDebug
		}
	}
	// Every log line written while serving an MCP call carries the caller's
	// Mcp-Session-Id. api_key identifies the USER, and one user routinely
	// runs a lead agent and its subagents at once — without the session id
	// no aggregation over the logs can tell them apart. Wiring it here
	// rather than at each call site is deliberate: there are ~75 success
	// lines, and a field present on only some of them is unusable for
	// exactly the aggregation it exists to serve.
	slog.SetDefault(newLogger(cfg, os.Stdout, level))
}

// logConfigFailure logs a refused configuration before the service logger
// exists: the same DualHandler format (JSON for the error record) and the
// same service / installation attributes, taken by config.EarlyLogConfig
// with Load's variables and defaults.
func logConfigFailure(w io.Writer, err error) {
	newLogger(config.EarlyLogConfig(), w, slog.LevelInfo).
		Error("failed to load config", "error", err.Error())
}

// newLogger builds the service logger writing to w. Every record carries
// SERVICE_NAME and the installation name (SKEIN_INSTANCE_NAME, attribute
// skein_instance — the same label the metrics carry, see instance_label.go).
func newLogger(cfg *config.Config, w io.Writer, level slog.Level) *slog.Logger {
	h := logging.NewDualHandler(w, level, func(ctx context.Context) []slog.Attr {
		// The request id of the public API, while its response has not
		// ended.
		attrs := publicapi.RequestIDAttrs(ctx)
		if sid := auth.SessionIDFrom(ctx); sid != "" {
			attrs = append(attrs, slog.String("sessionId", sid))
		}
		return attrs
	})
	return slog.New(h).With("service", cfg.ServiceName, instanceLabel, cfg.InstanceName)
}

// buildSearchStack constructs the search.Service and HTTP handler. If
// OLLAMA_URL is empty we still build the service (FTS-only mode), but
// pass a nil embedder so the worker stays disabled.  This keeps the
// /search endpoint live even without external dependencies — useful in
// local dev and CI.
func buildSearchStack(pool *pgxpool.Pool, cfg *config.Config) (*search.Service, *handler.SearchHandler, error) {
	store := search.NewStore(pool)

	var embedder *search.Embedder
	if cfg.OllamaURL != "" {
		e, err := search.NewEmbedder(search.EmbedConfig{
			BaseURL:   cfg.OllamaURL,
			Model:     cfg.OllamaModel,
			APIKey:    cfg.OllamaAPIKey,
			Dim:       cfg.OllamaEmbeddingDim,
			CacheSize: cfg.SearchQueryEmbedCacheSize,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("building embedder: %w", err)
		}
		embedder = e
	}

	svc, err := search.NewService(store, embedder, cfg.SearchResultCacheTTL)
	if err != nil {
		return nil, nil, fmt.Errorf("building search service: %w", err)
	}
	return svc, handler.NewSearchHandler(svc), nil
}

// buildServingRouter is the step of the startup path that turns the monitor
// registry document into the routers of both ports. It loads and validates the document
// first and calls build only when the registry is valid, so a broken
// registry returns an error before a router is built and before main opens
// any listener. main passes the embedded registry.json; a test passes its
// own document.
func buildServingRouter(registryDoc []byte, build func(*monitorregistry.Registry, []byte) servingRouters) (servingRouters, error) {
	reg, err := monitorregistry.Load(registryDoc)
	if err != nil {
		return servingRouters{}, fmt.Errorf("loading monitor registry: %w", err)
	}
	return build(reg, registryDoc), nil
}

// buildRouter assembles the chi router. Public probes (/healthz, /ready,
// /metrics) sit at the root with NO auth — they're consumed by Kubernetes
// and Prometheus, which can't carry the internal-secret header.
//
// The internal API of the frontend is served under /ui/v1 and, for one
// transitional release, under /api/v1 (mountInternalAPI). Every request under
// either prefix — matched route or not, any method — goes through
// RequireInternalSecret first: every request from the BFF must present the
// shared secret. Direct ingress from outside the cluster has no way to hold
// this secret, so this is the channel-auth boundary.
//
// Inside it the routes fall into two groups:
//   - the service group (mountServiceGroup): the routes only skein-web's own
//     calls reach — OIDC provision, hub access, instance config, the account
//     routes of a visitor, login and logout. RequireServiceCall refuses a
//     request without the service-call marker X-Skein-Service-Call: 1 with
//     403 service_call_required. skein-web strips X-Skein-* from the browser
//     requests it proxies, so a browser cannot reach these routes. No user
//     headers are read.
//   - the user group (mountUserAPI), which adds:
//     1. ParseUserHeaders — best-effort decode of X-Skein-User-* headers into
//     the request context; user-bound routes compose RequireUser on top.
//     2. RequireSessionEpoch — a request that carries a user is refused with
//     401 session_revoked when the session's epoch is not the user's
//     current one or the user is deactivated or deleted (K-16).
//
// buildRouter is buildRouterWithRegistry with the embedded monitor registry.
func buildRouter(
	pool *pgxpool.Pool,
	cfg *config.Config,
	authH *handler.AuthHandler,
	projectsH *handler.ProjectsHandler,
	componentsH *handler.ComponentsHandler,
	issuesH *handler.IssuesHandler,
	depsH *handler.DependenciesHandler,
	readyH *handler.ReadyHandler,
	searchH *handler.SearchHandler,
	notifH *handler.NotificationsHandler,
	bulkH *handler.BulkHandler,
	apiKeysH *handler.APIKeysHandler,
	usersH *handler.UsersHandler,
	issuesMeH *handler.IssuesMeHandler,
	issuesAllH *handler.IssuesAllHandler,
	activityH *handler.ActivityHandler,
	dashboardH *handler.DashboardHandler,
	usersStore *users.Store,
	issuesStore *issues.Store,
	depsStore *dependencies.Store,
	projectsStore *projects.Store,
	notifStore *notifications.Store,
	remindersStore *reminders.Store,
	searchSvc *search.Service,
	s3Client *storage.S3Client,
	attachmentsH *handler.AttachmentsHandler,
	meH *handler.MeHandler,
	themesH *handler.ThemesHandler,
	meThemeH *handler.MeThemeHandler,
	themesStore *themes.Store,
	themesPublisher themes.Publisher,
	inspectCache *themes.InspectCache,
	remindersH *handler.RemindersHandler,
	pushH *handler.PushHandler,
) servingRouters {
	return buildRouterWithRegistry(nil, nil,
		pool, cfg, authH, projectsH, componentsH, issuesH, depsH, readyH, searchH, notifH, bulkH, apiKeysH, usersH, issuesMeH, issuesAllH, activityH, dashboardH, usersStore, issuesStore, depsStore, projectsStore, notifStore, remindersStore, searchSvc, s3Client, attachmentsH, meH, themesH, meThemeH, themesStore, themesPublisher, inspectCache, remindersH, pushH)
}

// buildRouterWithRegistry assembles the chi router; registryDoc is the
// monitor registry document the served runner body carries (nil: the
// embedded registry.json) and registry the same document as
// buildServingRouter already loaded and validated it (nil: loaded here).
// It is the seam through which a test hands the router a fixture registry;
// buildServingRouter validates the document the same way for production
// and for that test before the router is built.
func buildRouterWithRegistry(
	registryDoc []byte,
	registry *monitorregistry.Registry,
	pool *pgxpool.Pool,
	cfg *config.Config,
	authH *handler.AuthHandler,
	projectsH *handler.ProjectsHandler,
	componentsH *handler.ComponentsHandler,
	issuesH *handler.IssuesHandler,
	depsH *handler.DependenciesHandler,
	readyH *handler.ReadyHandler,
	searchH *handler.SearchHandler,
	notifH *handler.NotificationsHandler,
	bulkH *handler.BulkHandler,
	apiKeysH *handler.APIKeysHandler,
	usersH *handler.UsersHandler,
	issuesMeH *handler.IssuesMeHandler,
	issuesAllH *handler.IssuesAllHandler,
	activityH *handler.ActivityHandler,
	dashboardH *handler.DashboardHandler,
	usersStore *users.Store,
	issuesStore *issues.Store,
	depsStore *dependencies.Store,
	projectsStore *projects.Store,
	notifStore *notifications.Store,
	remindersStore *reminders.Store,
	searchSvc *search.Service,
	s3Client *storage.S3Client,
	attachmentsH *handler.AttachmentsHandler,
	meH *handler.MeHandler,
	themesH *handler.ThemesHandler,
	meThemeH *handler.MeThemeHandler,
	themesStore *themes.Store,
	themesPublisher themes.Publisher,
	inspectCache *themes.InspectCache,
	remindersH *handler.RemindersHandler,
	pushH *handler.PushHandler,
) servingRouters {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	// No middleware.RealIP: every caller of this router is the BFF (or another
	// holder of the internal secret), and RealIP would let any of them, and any
	// client header the BFF forwards, rewrite RemoteAddr from True-Client-IP /
	// X-Real-IP / X-Forwarded-For. RemoteAddr stays the transport peer; the
	// real client address travels in X-Skein-Client-Ip.
	// sk-255.9 — http_requests_total / http_request_duration_seconds.
	// Registered BEFORE Recoverer on purpose: chi middleware wraps in
	// registration order, so this sits OUTSIDE the recovery boundary and a
	// panicking handler is observed with the status the client actually
	// received instead of unwinding past the observation unrecorded (that
	// is 500 in the common case; handler.HTTPMetrics documents the two
	// cases where it is not). Probe and scrape paths (/healthz, /ready,
	// /metrics) are filtered inside the middleware. The order is pinned by
	// TestBuildRouter_PanicIsObservedAsServerError — it panics on a probe
	// route through THIS router and reads the count back off /metrics.
	r.Use(handler.HTTPMetrics)
	r.Use(middleware.Recoverer)
	// One read of the caller's visible set per request (sk-674.18 T009):
	// every authz.Scope.Bind of the request shares it.
	r.Use(authz.RequestCache)

	// s3Ready is the optional health-probe seam used by /ready.
	// nil when S3 is disabled — Ready short-circuits the probe.
	var s3Ready handler.S3HealthChecker
	// s3Access is the MCP-side adapter (interface bundle); nil when
	// S3 is disabled, in which case the attachments MCP tools return
	// the stable attachments_unavailable error code.
	var s3Access attachments.S3Access
	if s3Client != nil {
		s3Ready = s3Client
		s3Access = &attachments.S3ClientAdapter{C: s3Client}
	}

	r.Get("/healthz", handler.Health())
	// s3Ready is nil when S3 is disabled (S3_URL empty); the
	// Ready handler short-circuits the S3 probe in that case.
	r.Get("/ready", handler.Ready(pool, s3Ready))
	r.Handle("/metrics", metricsHandler(cfg.InstanceName))

	// sk-304 — OAuth 2.0 Protected Resource Metadata (RFC 9728) for the MCP
	// endpoint. The documents are served by the MCP listener (mcpentry), not
	// by this router; the descriptor is computed here once.
	//
	// The whole block is OPTIONAL (sk-304 review F1). With no authorization
	// server configured the documents are not served and the /mcp 401 carries
	// no challenge, so the endpoint keeps working with a static api key.
	//
	// When it IS configured, cfg.Load() already ran Describe over these same
	// inputs and refused to start on a bad one, so an error here means the two
	// validations have drifted apart — a programming error at the composition
	// root, not an operator mistake. Panicking beats silently serving a wrong
	// document.
	var oauthMeta *oauthmeta.Descriptor
	if oauthmeta.Enabled(cfg.OAuthAuthorizationServers) {
		d, err := oauthmeta.Describe(cfg.AgentPublicURL, cfg.OAuthAuthorizationServers)
		if err != nil {
			panic("buildRouter: protected resource metadata: " + err.Error())
		}
		oauthMeta = d

		// sk-304 review F8 — the path-aware well-known URI is COMPUTED from
		// SKEIN_AGENT_PUBLIC_URL, but the routes of the edge and the nginx
		// of skein-frontend that lead to the MCP listener are written by hand
		// and forward only the pathless form. With a base path the URI this
		// process advertises in every challenge is answered by somebody else
		// — a 404 or an SPA's index.html — and nothing in this repo can
		// detect it, so say it out loud at startup.
		if oauthMeta.WellKnownPath != oauthmeta.WellKnownMCPPath {
			slog.Warn("oauth metadata well-known URI is not the default path: "+
				"SKEIN_AGENT_PUBLIC_URL carries a base path, so the routes of the "+
				"edge (and the nginx of skein-frontend, if used) must forward this "+
				"exact path to the MCP listener — they forward only the pathless "+
				"form out of the box",
				"wellKnownPath", oauthMeta.WellKnownPath,
				"defaultWellKnownPath", oauthmeta.WellKnownMCPPath,
				"resource", oauthMeta.ResourceID,
			)
		}
	}

	// sk-674.18 T038 — the public account routes of a visitor without a
	// session (contract: accounts/contract.go), mounted by mountInternalAPI
	// below. The services are built once here: both prefixes of the
	// transitional release share them, and with them the rate limits.
	turnstile := accounts.NewTurnstile(cfg.TurnstileSecret, accounts.TurnstileVerifyURL)
	accountsSvc := accounts.NewService(
		accounts.ServiceConfig{
			SignupEnabled: cfg.SignupEnabled, EmailEnabled: cfg.EmailEnabled,
			EmailDeliveryTTL: cfg.EmailDeliveryTTL,
			AuthMode:         cfg.AuthMode, BreakGlassAdmin: cfg.BreakGlassAdmin,
		},
		pool, usersStore, accounts.NewDirectory(pool), turnstile, accounts.NewRateLimiter())
	// sk-674.18 T040 — invitations: one spaces service decides the rights
	// and seats for the spaces routes and for the invitations; the
	// anonymous invitation routes of accounts answer through it.
	spacesSvc := spaces.NewService(pool, spacesOptions(cfg))
	invitationsSvc := invitations.NewService(pool, spacesSvc, turnstile, invitations.Options{
		SignupEnabled: cfg.SignupEnabled, EmailEnabled: cfg.EmailEnabled,
		InviteTTL: cfg.SpaceInviteTTL, InvitesPerDay: cfg.SpaceInvitesPerDay,
		DeliveryTTL: cfg.EmailDeliveryTTL,
	})
	accountsSvc.UseInvitations(invitationsSvc)
	accountsH := handler.NewAccountsHandler(accountsSvc)

	// R2.1 — the programmatic surface: the MCP endpoint, the task-monitor
	// routes and the OAuth documents. Its components are built once here and
	// served by the MCP listener (mcpentry.NewRouter), never by this router.
	//
	// R2.2a — read tools depend on the issues, dependencies, projects
	// stores and the search service. We build mcpDeps once and capture
	// it in the registration closure so the existing Setup seam
	// (callback that takes (server, pool)) doesn't need to change.
	// projectsEmbedder is the same embedder instance used by the
	// HTTP /ui/v1/projects handler for FTS+semantic rerank. We pull
	// it from searchSvc rather than parameterising buildRouter — the
	// search service is already in scope here. typed-nil dance: when
	// searchSvc.Embedder() returns nil we leave projectsEmbedder as
	// the true-nil interface (not a typed-nil-boxed-in-interface).
	var projectsEmbedder projects.QueryEmbedder
	var issuesEmbedder issues.QueryEmbedder
	if e := searchSvc.Embedder(); e != nil {
		projectsEmbedder = e
		issuesEmbedder = e
	}
	// sk-551.5 — the caller's interface-appearance settings. Built here from
	// the pool rather than threaded through the parameter list: it has no
	// collaborators to share with other handlers.
	meUIPrefsH := handler.NewMeUIPrefsHandler(pool)
	// sk-142.7 — built once here and reused for both the skein_get_monitor_script
	// MCP tool (mint path) and the /agent/v1 RequireMonitorToken door below.
	// sk-579 — the renewal window comes from cfg (config.Load), so mint and
	// validate-and-renew both slide by the configured window (INV-1).
	monitorStore := monitorcreds.New(pool, cfg.MonitorTokenIdleTTL)
	// sk-142.6 — the Python poll runner served on the /agent/v1 door below;
	// built here because the mint tool bakes the digest of its body into
	// every bootstrap.
	// sk-579 — every runner timing comes from the single derivation that
	// config.Load checked the stall threshold against (INV-6).
	runnerTimings := config.RunnerTimings(cfg.MonitorRunnerPollInterval)
	if registryDoc == nil {
		registryDoc = monitorregistry.Embedded()
	}
	// The MCP tool and the served runner body read this one document. A
	// caller hands either the embedded document or one buildServingRouter
	// validated, so a refusal here is a defect of the build.
	monitorRegistry := registry
	if monitorRegistry == nil {
		loaded, err := monitorregistry.Load(registryDoc)
		if err != nil {
			panic(fmt.Sprintf("monitor registry: the document the router is built with is invalid: %v", err))
		}
		monitorRegistry = loaded
	}
	agentScriptHandler := handler.NewAgentScriptHandlerWithRegistry(
		registryDoc,
		runnerTimings.PollIntervalSec,
		runnerTimings.BackoffCeiling,
		runnerTimings.RequestLimit,
		cfg.MonitorStallThreshold,
		cfg.MonitorTokenIdleTTL,
	)
	// The loader the starter of every monitor command downloads from the
	// /agent/v1 door below without the monitor token; the mint bakes the
	// digest of its body into every start command (SKEIN_LOADER_SHA256).
	agentLoaderHandler := handler.NewAgentLoaderHandler(mcptools.ServedLoader())
	// Reuse the same store instances main() already built for REST —
	// stores are stateless over the pool; no observable behaviour change,
	// just one fewer NewStore allocation per process for projects /
	// notifications / reminders.
	mcpDepsBundle := mcpDeps{
		pool:             pool,
		issuesStore:      issuesStore,
		depsStore:        depsStore,
		projectsStore:    projectsStore,
		usersStore:       usersStore,
		notifStore:       notifStore,
		searchSvc:        searchSvc,
		projectsEmbedder: projectsEmbedder,
		issuesEmbedder:   issuesEmbedder,
		// R4.2 — attachments deps. s3Access is nil when S3_URL
		// unset; the tools return attachments_unavailable in that case.
		attachmentsStore:   attachmentsStoreWithQuotas(pool, cfg),
		s3Access:           s3Access,
		attachmentBucket:   cfg.S3Bucket,
		attachmentMaxBytes: cfg.AttachmentMaxSizeBytes,
		attachmentURLTTL:   time.Duration(cfg.AttachmentURLTTLSeconds) * time.Second,
		// sk-10.3 — agent-driven theme editing.
		themesStore:     themesStore,
		themesPublisher: themesPublisher,
		inspectCache:    inspectCache,
		// sk-62.2 — reminders MCP tools share a store with the REST
		// handler family (stateless over the pool).
		remindersStore: remindersStore,
		// sk-142.7 — agent task-monitor setup tool deps.
		monitorCredsStore:   monitorStore,
		agentPublicURL:      cfg.AgentPublicURL,
		monitorTokenIdleTTL: cfg.MonitorTokenIdleTTL,
		monitorRegistry:     monitorRegistry,
		runnerSHA256:        agentScriptHandler.SHA256(),
		loaderSHA256:        agentLoaderHandler.SHA256(),
		// sk-674.18 T024 — the space of a new project and the admin agent
		// adding to a space: the same service and defaults as REST.
		spacesSvc:                spaces.NewService(pool, spacesOptions(cfg)),
		projectDefaultVisibility: cfg.ProjectDefaultVisibility,
	}
	// The issue-tree import: one service per process over the pool and the
	// storage passed in. skein_import on /mcp runs on its executor, and
	// main stops that executor after the signal (afterSignal), so the
	// imports /mcp accepted end before the process does (INV-20).
	importSvc := newImportService(pool, cfg, issuesStore, projectsStore, depsStore, s3Client)
	mcpDepsBundle.imports = mcptools.ImportDeps{
		Projects:       projectsStore,
		Uploads:        importSvc.Uploads,
		Intake:         importSvc.Intake,
		AgentPublicURL: cfg.AgentPublicURL,
	}
	// drainMCPStreams (sk-303.16) is wired into RegisterOnShutdown of the MCP
	// listener's server by the caller (main()) — it cancels every open
	// standalone GET (SSE) stream's request context so Shutdown drains them
	// instead of blocking on its own deadline. See mcppkg.Setup's doc comment
	// for the mechanism. Setup runs once per process: one MCP handler.
	mcpHandler, drainMCPStreams := mcppkg.Setup(pool, cfg.MCPHeartbeatInterval, mcpRegisterToolsFn(mcpDepsBundle))

	// sk-142.4 — agent task-monitor data plane. monitorStore is built once
	// above (mcpDepsBundle) and shared with the skein_get_monitor_script MCP
	// tool — the mint side of this same door.
	agentPollHandler := handler.NewAgentPollHandler(pool, cfg.MonitorPollSafetyLag)
	importUploads, importResults := importSvc.Uploads, importSvc.Intake.Results
	surface := programmaticSurface{
		mcp:           mcpHandler,
		monitorToken:  auth.RequireMonitorToken(monitorStore, "notifications:poll"),
		monitorLoader: http.HandlerFunc(agentLoaderHandler.Loader),
		monitorScript: http.HandlerFunc(agentScriptHandler.Script),
		monitorPoll:   http.HandlerFunc(agentPollHandler.Poll),
		importUpload:  handler.AgentImportUpload{Uploads: importUploads},
		importResult:  handler.AgentImportResult{Results: importResults},
		oauth:         oauthMeta,
	}
	mcpRouter, inflight := newMCPListenerRouter(pool, cfg, surface)

	// The internal API of the frontend (contract for skein-web: the BFF
	// proxies the browser's /api/v1/* here as /ui/v1/* and makes its service
	// calls on /ui/v1/*). mountInternalAPI is the one place these routes are
	// registered; it is mounted on both prefixes below.
	hubAccessH := handler.NewHubAccessHandler(pool)
	instanceConfigH := handler.NewInstanceConfigHandler(cfg)
	spacesH := handler.NewSpacesHandler(spacesSvc)
	invitationsH := handler.NewInvitationsHandler(invitationsSvc)
	accountDeletionH := handler.NewAccountDeletionHandler(usersStore, cfg.SignupEnabled)

	// mountUserAPI is the user group of the internal API: every route below
	// is reached with the BFF's user headers. The channel secret is checked
	// by mountInternalAPI for the whole prefix.
	mountUserAPI := func(r chi.Router) {
		r.Use(handler.ParseUserHeaders)
		// sk-674.18 K-16: a session whose epoch was raised (password reset,
		// deactivation, account deletion) is refused on its next request.
		r.Use(handler.RequireSessionEpoch(pool))

		// Global cross-entity search (R1.5). Sibling to /projects so
		// callers can search across all visible projects in one call.
		// RequireUser is mandatory — every result is filtered by
		// project_members membership of the caller.
		r.With(handler.RequireUser).Get("/search", searchH.Search)

		// Lightweight ID-prefix lookup (sk-11). Sibling to /search,
		// shares the SearchHandler. Powers the typeahead direct-jump
		// UX in the tasks-column search box on the new shell: skips
		// the full hybrid pipeline and returns up to 10 issue/project
		// rows that match the typed id prefix.
		r.With(handler.RequireUser).Get("/search/lookup-id", searchH.LookupID)

		// Batch exact-id resolve (sk-47.1). Sibling to /search/lookup-id,
		// shares the SearchHandler. POST {"ids":[...]} — resolves up to
		// 100 EXACT issue ids in one visibility-filtered query, returning
		// the found+visible rows in the same Item shape as /search. Backs
		// the "paste a blob of text → extract task codes → render the
		// tasks" frontend feature.
		r.With(handler.RequireUser).Post("/search/lookup-id-batch", searchH.LookupIDBatch)

		// sk-17 — dashboard surface (scoring matrix + live feed). Two
		// endpoints sit at the top level of the internal API (not under /me)
		// because the URL is consumed by a dedicated /activity SPA
		// route and the convention across the codebase is that
		// org-wide cross-project surfaces (/search, /issues, /search/
		// lookup-id) live at the top.
		r.With(handler.RequireUser).Get("/dashboard/scoring", dashboardH.Scoring)
		r.With(handler.RequireUser).Get("/dashboard/feed", dashboardH.Feed)
		// sk-29 — race chart: per-user cumulative leaderboard over a
		// rolling window. Cross-project across the caller's horizon;
		// supports metric=closed|commits|created|comments and
		// window=7d|30d|90d|all with topN=1..20 (default 8).
		r.With(handler.RequireUser).Get("/dashboard/race", dashboardH.Race)
		// sk-17 — "now working" snapshot. status='in_progress' OR
		// locked_by IS NOT NULL, visibility-filtered. Pairs with the
		// existing SignalR `event` channel — the frontend subscribes
		// to issue.claimed / unclaimed / status_changed / accepted /
		// closed and re-fetches this endpoint when any of those
		// envelopes land.
		r.With(handler.RequireUser).Get("/dashboard/in-progress", dashboardH.InProgress)
		// sk-22 — per-user MCP-session counts (live 15m / 24h / 7d /
		// 30d) for the /activity dashboard's `agents` zone. Polled
		// 30s on the frontend; no SignalR push (agents.Upsert is
		// silent so there's no event to subscribe to).
		r.With(handler.RequireUser).Get("/dashboard/agents", dashboardH.Agents)
		// sk-183.1 - per-project activity leaderboard. Cross-project
		// (war-room shaped, like its siblings above), but redaction here
		// is project-identity-only: a non-member row keeps every count
		// and every username, only projectId/name/prefix are stripped.
		// See DashboardHandler.Projects doc comment.
		r.With(handler.RequireUser).Get("/dashboard/projects", dashboardH.Projects)

		// sk-303.13 (C1) — catalogue of subscription event types. The
		// registry is the same for everyone and holds no private data, so
		// it lives next to the feed, not under /me.
		r.With(handler.RequireUser).Get("/notification-event-types", notifH.GetSubscriptionEventTypes)

		// R1.6 — notifications inbox (top-level endpoints, not nested
		// under /projects). Caller-scoped: every row is filtered by
		// user_id = caller, so no project visibility check is needed.
		r.Route("/notifications", func(r chi.Router) {
			r.Use(handler.RequireUser)
			r.Get("/", notifH.ListNotifications)
			r.Get("/count", notifH.CountNotifications)
			r.Post("/mark-all-read", notifH.MarkAllRead)
			r.Post("/mark-read-by-entity", notifH.MarkReadByEntity)
			r.Route("/{id}", func(r chi.Router) {
				r.Post("/read", notifH.MarkRead)
				r.Post("/unread", notifH.MarkUnread)
				r.Post("/archive", notifH.Archive)
			})
		})

		// sk-62.2 — reminders. Top-level, caller-scoped: every row is
		// filtered by user_id = caller. GET returns the caller's list +
		// the ringing-task badge count; snooze / dismiss target a single
		// reminder by id (owner-scoped — another user's reminder reads as
		// 404). Creating a reminder is per-issue, nested under
		// /projects/{pid}/issues/{iid}/reminders below.
		r.Route("/reminders", func(r chi.Router) {
			r.Use(handler.RequireUser)
			r.Get("/", remindersH.List)
			r.Post("/{reminderID}/snooze", remindersH.Snooze)
			r.Delete("/{reminderID}", remindersH.Dismiss)
		})

		// Web Push, REST contract v2 (internal/push/contract.go). Every
		// response of the group carries Skein-Push-Contract: 2; a 401 of
		// RequireSessionEpoch above is produced before the group and does
		// not. /config exposes only the PUBLIC key (200 always, empty when
		// push is unconfigured — the frontend feature-detects).
		r.Route("/push", func(r chi.Router) {
			r.Use(handler.PushContractV2)
			r.Use(handler.RequireUser)
			r.Get("/config", pushH.Config)
			r.Get("/subscriptions", pushH.List)
			r.Post("/subscriptions", pushH.Subscribe)
			r.Delete("/subscriptions", pushH.Unsubscribe)
			r.Post(push.RouteDeviceRevocations, pushH.RevokeDevice)
			r.Post(push.RouteDeviceRemovals, pushH.RemoveDevice)
			// Removal by id of pages that predate contract v2; same effect
			// as POST /device-removals. chi distinguishes /subscriptions
			// from /subscriptions/{id}.
			r.Delete("/subscriptions/{id}", pushH.DeleteByID)
		})

		// Sc3 — cross-project list of every visible issue. Sibling to
		// /projects/{pid}/issues, but visibility-filtered to the
		// caller's project_members horizon (admins see all). Powers
		// the "All projects" pseudo-row in the new shell's Projects
		// column — clicking it surfaces a flat, server-paginated list
		// of all tasks the caller can see, with q / status / type /
		// origin / assignee / createdBy / acceptedAt filters. Same
		// IssueSummary wire shape as the project-scoped list, plus an
		// exact Total for the absolute counter.
		r.With(handler.RequireUser).Get("/issues", issuesAllH.List)
		// sk-36 — cross-project layered tree view. Sibling to /issues
		// (the list endpoint). Visibility-filtered to the caller's
		// project_members horizon at the store level. Same wire shape
		// as the project-scoped /projects/{pid}/issues/tree.
		r.With(handler.RequireUser).Get("/issues/tree", issuesAllH.Tree)

		// R1.6 — issue-level watchers. Sibling to /projects/.../issues
		// because the issue id alone is enough; the handler resolves
		// the project via issues.project_id and runs visibility check.
		r.Route("/issues/{issueID}", func(r chi.Router) {
			r.Use(handler.RequireUser)
			r.Post("/watch", notifH.WatchIssue)
			r.Delete("/watch", notifH.UnwatchIssue)
			r.Get("/watchers", notifH.ListIssueWatchers)

			// Phase 2 ui-redesign — POST /accept marks the issue as
			// acknowledged by the current assignee. Idempotent on
			// already-accepted; permission gate (only the assignee —
			// owner rights and role=admin do not count) lives in the store. Path is non-project-scoped so the
			// REST UI doesn't have to plumb projectID through every
			// "Accept" button click.
			r.Post("/accept", issuesH.Accept)

			// sk-34 — Delegated chain opt-out. POST /dismiss appends
			// the caller to issues.dismissed_by + runs the explicit
			// unwatch (subscription deleted, opt-out recorded when there
			// was one — couples bell-silence). POST /undismiss is the
			// inverse for dismissed_by only.
			// Visibility check runs identically to /accept.
			r.Post("/dismiss", issuesH.Dismiss)
			r.Post("/undismiss", issuesH.Undismiss)

			// R4.2 — attachment listing + upload-URL minting under the
			// same issue-scoped path. Confirm / download / delete live
			// under /ui/v1/attachments/{id} below since they need
			// only the attachment uuid.
			r.Get("/attachments", attachmentsH.List)
			r.Post("/attachments/upload-url", attachmentsH.UploadURL)
		})

		// R4.2 — attachment lifecycle endpoints keyed by the
		// attachment's own uuid. Each handler resolves the parent
		// issue and runs visibility internally.
		r.Route("/attachments/{id}", func(r chi.Router) {
			r.Use(handler.RequireUser)
			r.Post("/confirm", attachmentsH.Confirm)
			r.Get("/download-url", attachmentsH.DownloadURL)
			r.Delete("/", attachmentsH.Delete)
		})

		// sk-674.18 T023 — spaces (contract: spaces/contract.go). Every
		// route needs a user; who may do what is spaces.Service's decision
		// (owner, member, the effective admin read from the database). The
		// two admin-only routes also sit behind RequireAdmin, whose refusal
		// (403 not_admin) is the contract's. T040 — invitations
		// (spaces/contract.go): sending, the Inbox answers and the link with
		// a session.
		// R1.6 — per-user notification preferences. /me/* lives under
		// auth conceptually but the prefs are notification-domain.
		// R2.1 added /me/api-keys/* under the same group — same gate
		// (RequireUser), same scoping ("the calling user's own data").
		// sk-674.18 T041 — the account deletes itself (open registration
		// only; the operator's deletion of T042 uses the same store).
		r.Route("/me", func(r chi.Router) {
			r.Use(handler.RequireUser)
			r.Delete("/", accountDeletionH.DeleteMe)
			r.Get("/deletion-preview", accountDeletionH.DeletionPreview)
			// sk-674.18 T039 — a new confirmation email to the caller.
			r.Post("/email/confirmation", accountsH.RequestConfirmationEmail)
			r.Get("/notification-prefs", notifH.GetPrefs)
			r.Put("/notification-prefs", notifH.PutPrefs)

			// sk-303.13 (C1) — unified prefs form: a row = a reason, two
			// independent channels. Replaces the two previous prefs
			// contracts (feed event types and push categories); their
			// endpoints come down with the code that still reads them.
			r.Get("/notification-reasons", notifH.GetReasonPrefs)
			r.Put("/notification-reasons", notifH.PutReasonPrefs)

			// sk-303.14 (C4) — review-mechanic prefs: a master switch, the
			// flag's personal default, and three schedule parameters.
			// A separate contract, not an extension of the reasons form:
			// reasons are "what to notify about", and here it is the
			// mechanic as a whole, its default on issue create, and the
			// repeat arithmetic. Mixing them would force the reasons form
			// to know about schedule bounds.
			r.Get("/review-prefs", notifH.GetReviewPrefs)
			r.Put("/review-prefs", notifH.PutReviewPrefs)

			// sk-565 (C-REST, D8) — «assign the issues my agent creates to
			// me». A contract of its own, not a field of review-prefs: the
			// review form is the acknowledgement mechanic, self-assignment on
			// MCP create is not part of it.
			r.Get("/issue-create-prefs", notifH.GetIssueCreatePrefs)
			r.Put("/issue-create-prefs", notifH.PutIssueCreatePrefs)

			// sk-62.3.2 — web-push category opt-outs (push-only; distinct
			// from the bell/notify event-type filter above).
			r.Get("/push-prefs", notifH.GetPushPrefs)
			r.Put("/push-prefs", notifH.PutPushPrefs)

			// sk-340 - quiet hours: the recipient's timezone and the window bounds. Two
			// contracts, not one: the timezone is written by TWO roads with different write
			// rights (detection from the browser yields to a manual edit),
			// the window is one. They silence only the PUSH: the feed row is created as
			// usual and waits for the person in the morning.
			r.Get("/timezone", notifH.GetTimezone)
			r.Put("/timezone", notifH.PutTimezone)
			r.Get("/quiet-hours", notifH.GetQuietHours)
			r.Put("/quiet-hours", notifH.PutQuietHours)

			// sk-878.3.1 T007 — the key's grant: narrowing in place,
			// reissue, and the page settings (public API, lifetimes).
			r.Route("/api-keys", func(r chi.Router) {
				r.Get("/", apiKeysH.List)
				r.Post("/", apiKeysH.Create)
				r.Get("/settings", apiKeysH.Settings)
				r.Patch("/{id}", apiKeysH.Narrow)
				r.Delete("/{id}", apiKeysH.Revoke)
				r.Post("/{id}/reissue", apiKeysH.Reissue)
			})

			// R3.1 — self-service password change. Available to every
			// authenticated user, NOT admin-gated.
			r.Post("/password", usersH.ChangeMyPassword)

			// sk-303.20 — tells the frontend whether the server-side Pwned
			// Passwords check is enabled, so the client's own hint lookup
			// (a browser-side fetch to the breach-check service) only ever
			// fires when the operator opted in server-side. Same
			// RequireUser gate as /password itself.
			r.Get("/password/policy", usersH.PasswordPolicy)

			// R3.2c — project memberships hint for the SignalR Hub. The
			// hub needs the caller's project_ids (plus a synthetic
			// "admin" row per project for org-admins) to compute event
			// filters at connect time.
			r.Get("/memberships", usersH.GetMyMemberships)

			// R3.3 — consolidated /me/watchers (issues + projects +
			// custom) and CRUD over custom_watchers. The custom-watcher
			// CREATE handler enforces the per-user cap (10) inside a
			// SERIALIZABLE transaction.
			r.Get("/watchers", notifH.GetMyWatchers)
			r.Get("/custom-watchers", notifH.ListMyCustomWatchers)
			r.Post("/custom-watchers", notifH.CreateCustomWatcher)
			r.Delete("/custom-watchers/{id}", notifH.DeleteCustomWatcher)

			// R3.3 — caller-scoped issue lists for the dashboard /
			// home views. Both walk every project the caller can see;
			// admin sees all projects, non-admin only their member set.
			r.Get("/assigned-by", issuesMeH.AssignedBy)
			r.Get("/assigned-to", issuesMeH.AssignedTo)
			// Phase 2 ui-redesign (B7) — cross-project Outbox surface
			// ("tasks I originated"). Same scope predicate as
			// /me/assigned-by (i.created_by = caller); coexists for the
			// distinct UI surface name. Supports the same status /
			// origin / acceptedAt filters as the project-scoped list.
			r.Get("/created-by", issuesMeH.CreatedBy)

			// R3.4 — global activity feed for the dashboard "recent
			// activity" panel. Caller-scoped: admin sees all, non-admin
			// limited to their visible projects.
			r.Get("/activity", activityH.ListMyActivity)

			// Phase 2 ui-redesign (B6) — header navigation counts.
			// Returns inbox / outbox / mentions / watching unread tallies
			// in one round-trip so the header refreshes against a single
			// endpoint instead of fanning out to four separate calls.
			r.Get("/notification-counts", meH.NotificationCounts)

			// sk-39 — Watching feed for the shell's left-sidebar
			// Watching tab. Per-issue projection (IssueSummary + reasons
			// + unreadEventsCount + recentEvents) sorted by most-recent
			// activity. /me/watchers stays as the consolidated R3.3
			// surface for the standalone /watching page; this route
			// powers the new shell column specifically.
			r.Get("/watching", meH.GetWatching)
			// sk-551.10 — bulk unwatch: an explicit selection or a
			// state filter, only the caller's own subscriptions.
			r.Post("/watching/unwatch", meH.BulkUnwatch)
			// sk-622.21 T023 (US-7) — "read the card": every unread
			// notification of the caller carded to {issueId}.
			r.Post("/watching/{issueId}/read", meH.MarkCardRead)

			// sk-10.1 — per-user active theme preference (mode +
			// builtinTheme + customThemeId). GET returns the three
			// users-row columns; PUT replaces all three atomically.
			r.Get("/theme", meThemeH.GetTheme)
			r.Put("/theme", meThemeH.SetTheme)
			// sk-10.3 — inspector selection capture. POST-only;
			// returns 204 No Content; appends to the in-memory inspect
			// cache shared with the MCP layer (skein_theme(action="describe")
			// re-emits the list under selectedTargets; sk-10.6 made the
			// cache multi-entry so the agent sees every click, not just
			// the last one).
			r.Post("/theme/inspect", meThemeH.Inspect)

			// sk-551.5 — personal interface-appearance settings (today: the
			// task views that open a selected issue as a centred pop-up
			// window). PUT is partial: an absent field keeps its value, so
			// the next settings (density, left-panel mode) can join the
			// same body without resetting this one.
			r.Get("/ui-prefs", meUIPrefsH.GetUIPrefs)
			r.Put("/ui-prefs", meUIPrefsH.PutUIPrefs)
			// sk-674.18 T023 — the caller's spaces (spaces/contract.go).
			r.Get("/spaces", spacesH.MySpaces)
			// T040 — the pending invitations to the caller and his answers.
			r.Get("/invitations", invitationsH.Mine)
			r.Post("/invitations/{invId}/accept", invitationsH.AcceptMine)
			r.Post("/invitations/{invId}/decline", invitationsH.DeclineMine)
		})

		// sk-10.1 — user-customizable themes. Every authenticated user
		// can list / create / read / update / delete every theme. No
		// per-theme permissions in MVP — see ThemesHandler doc-comment.
		r.Route("/themes", func(r chi.Router) {
			r.Use(handler.RequireUser)
			r.Get("/", themesH.List)
			r.Post("/", themesH.Create)
			r.Get("/{id}", themesH.Get)
			r.Patch("/{id}", themesH.Patch)
			r.Delete("/{id}", themesH.Delete)
		})

		r.Route("/spaces", func(r chi.Router) {
			r.Use(handler.RequireUser)
			r.Post("/", spacesH.Create)
			r.Route("/{id}", func(r chi.Router) {
				r.Get("/", spacesH.Get)
				r.Patch("/", spacesH.Rename)
				r.Delete("/", spacesH.Delete)
				r.Get("/deletion-preview", spacesH.DeletionPreview)
				r.Post("/leave", spacesH.Leave)
				r.Get("/members/{userId}/removal-preview", spacesH.RemovalPreview)
				r.Delete("/members/{userId}", spacesH.RemoveMember)
				r.With(handler.RequireAdmin).Post("/members", spacesH.AddMember)
				r.With(handler.RequireAdmin).Post("/owner", spacesH.ChangeOwner)
				// T040 — invitations (the owner and the admin).
				r.Post("/invitations", invitationsH.Create)
				r.Post("/invitations/{invId}/resend", invitationsH.Resend)
				r.Delete("/invitations/{invId}", invitationsH.Revoke)
			})
		})

		// T040 — the link of the invitation email, with a session.
		r.Route("/invitations/{token}", func(r chi.Router) {
			r.Use(handler.RequireUser)
			r.Get("/", invitationsH.View)
			r.Post("/accept", invitationsH.AcceptByToken)
			r.Post("/decline", invitationsH.DeclineByToken)
		})

		// R4.3 — public user profile lookup by username. RequireUser
		// only — any authenticated user can resolve mentions to a
		// profile page. Email + deactivation status are admin-gated
		// inside the handler (non-admin viewers get the trimmed shape).
		// Sits OUTSIDE the admin-gated /users block below; chi routes
		// the more specific path (/users/profile/{username}) before
		// /users/{id}. Mounted with a separate Route so we don't have
		// to weave non-admin endpoints through the admin middleware.
		r.Group(func(r chi.Router) {
			r.Use(handler.RequireUser)
			r.Get("/users/profile/{username}", usersH.GetUserProfile)
			// sk-79 — non-admin user directory (lean id/username/name list)
			// backing the assignee picker on the cross-project "All projects"
			// Tasks surface. Registered in this RequireUser-only group, NOT
			// the admin-gated /users block below. The literal "/users/directory"
			// is more specific than "/users/{id}", but {id} lives under a
			// SEPARATE r.Route("/users", …) subtree — so to be safe against
			// chi's mux ordering this exact path is declared here, ahead of
			// that subtree's registration.
			r.Get("/users/directory", usersH.ListDirectory)
		})

		// R3.1 — admin user management. RequireUser provides the auth
		// floor; RequireAdmin adds the admin gate (403 not_admin for
		// non-admin callers). Both middlewares run before any handler.
		r.Route("/users", func(r chi.Router) {
			r.Use(handler.RequireUser)
			r.Use(handler.RequireAdmin)
			r.Post("/", usersH.Create)
			r.Get("/", usersH.List)
			r.Route("/{id}", func(r chi.Router) {
				r.Get("/", usersH.Get)
				r.Patch("/", usersH.Update)
				r.Post("/deactivate", usersH.Deactivate)
				// sk-674.18 T037 — the user's spaces (the admin's checkboxes;
				// the owner rows name the deactivation dialog's "Owns: ...").
				r.Get("/spaces", spacesH.UserSpaces)
				r.Put("/spaces", spacesH.PutUserSpaces)
				r.Post("/spaces/preview", spacesH.PreviewUserSpaces)
				r.Post("/reactivate", usersH.Reactivate)
			})
		})

		r.Route("/auth", func(r chi.Router) {
			// /me operates on behalf of an already-authenticated user
			// (cookie issued by skein-web), so it gates on RequireUser.
			// Login and logout need no user and are service routes: they
			// are registered in the service group by mountInternalAPI.
			r.With(handler.RequireUser).Get("/me", authH.Me)
		})

		// /projects/* — every endpoint requires an authenticated user.
		// Wiring follows the spec from R1.2: list/create at the root,
		// resolve as a sibling, and per-project nested resources for
		// repos, aliases, members, and components.
		r.Route("/projects", func(r chi.Router) {
			r.Use(handler.RequireUser)

			r.Get("/", projectsH.List)
			r.Post("/", projectsH.Create)
			r.Get("/resolve", projectsH.Resolve)
			// sk-674.18 T025 — prefix suggestions and check (rate-limited per caller).
			r.Get("/prefix-suggestions", projectsH.PrefixSuggestions)
			r.Get("/prefix-check", projectsH.PrefixCheck)

			r.Route("/{projectID}", func(r chi.Router) {
				r.Get("/", projectsH.Get)
				r.Patch("/", projectsH.Patch)
				// DELETE on /projects/{id} is intentionally NOT supported —
				// projects are soft-archived. Clients see 405 + Allow header.
				r.Method(http.MethodDelete, "/", handler.Method405("GET, PATCH, POST"))
				r.Post("/archive", projectsH.Archive)
				r.Post("/unarchive", projectsH.Unarchive)

				r.Route("/repos", func(r chi.Router) {
					r.Post("/", projectsH.AddRepo)
					r.Patch("/{repoID}", projectsH.UpdateRepo)
					r.Delete("/{repoID}", projectsH.RemoveRepo)
				})

				r.Route("/aliases", func(r chi.Router) {
					r.Get("/", projectsH.ListAliases)
					r.Post("/", projectsH.AddAlias)
					r.Delete("/{alias}", projectsH.RemoveAlias)
				})

				r.Route("/members", func(r chi.Router) {
					r.Get("/", projectsH.ListMembers)
					r.Put("/{userID}", projectsH.UpsertMember)
					r.Delete("/{userID}", projectsH.RemoveMember)
				})

				r.Route("/components", func(r chi.Router) {
					r.Get("/", componentsH.List)
					r.Post("/", componentsH.Create)
					r.Route("/{componentID}", func(r chi.Router) {
						r.Get("/", componentsH.Get)
						r.Patch("/", componentsH.Patch)
						r.Delete("/", componentsH.Delete) // soft-archive alias
						r.Post("/archive", componentsH.Archive)
						r.Post("/unarchive", componentsH.Unarchive)
					})
				})

				// R1.6 — project-level watchers + bulk operations. Both
				// require project visibility (the route group already
				// enforces that via RequireUser; the handlers themselves
				// run EnsureProjectVisible).
				r.Post("/watch", notifH.WatchProject)
				r.Delete("/watch", notifH.UnwatchProject)
				r.Get("/watchers", notifH.ListProjectWatchers)
				// R3.3 — update event_types whitelist on existing project
				// watcher row. Requires the watcher to already exist
				// (POST /watch first); 404 watcher_not_found otherwise.
				r.Patch("/watch", notifH.PatchProjectWatcher)

				// Issues are nested under their project for permission
				// scoping and so the URL contains both the project UUID
				// (for ACL) and the issue's hierarchical ID (for the row).
				// Issue IDs may contain '.' (demo-42.1.3) but never '/' —
				// chi's URL params handle dots fine.
				r.Route("/issues", func(r chi.Router) {
					r.Get("/", issuesH.List)
					r.Post("/", issuesH.Create)
					// /issues/check-duplicates — sibling to the list endpoint
					// (no issueID required). Pure read-only trigram search.
					r.Post("/check-duplicates", issuesH.CheckDuplicates)
					// sk-36 — layered tree view (project-scoped). Sibling
					// to /list; types[]=parent-child by default, with all
					// six non-hierarchical types available as togglable
					// lenses. Returns a flat pre-order list — frontend
					// renders the connectors per edge type.
					r.Get("/tree", issuesH.Tree)
					// R1.6 — bulk close/reopen/pin/unpin/archive across
					// many issue ids in one request. 207 on partial success.
					r.Post("/bulk", bulkH.Bulk)
					r.Route("/{issueID}", func(r chi.Router) {
						r.Get("/", issuesH.Get)
						r.Patch("/", issuesH.Patch)
						// DELETE on /issues/{id} is intentionally NOT supported —
						// vision specifies no hard-delete in normal flow.
						r.Method(http.MethodDelete, "/", handler.Method405("GET, PATCH, POST, PUT"))
						r.Post("/transitions", issuesH.UpdateStatus)
						// sk-674.18 T034 — "release the lock" (US-16, K-28).
						r.Post("/unlock", issuesH.Unlock)
						// sk-43 — atomic re-parent. Issue-scoped mutation
						// (sibling to /transitions): replaces the issue's
						// single parent-child edge under a new parent, with
						// optimistic-concurrency + lock guards. Lives on the
						// dependencies handler because it operates on the
						// parent-child dep edge via depsStore.
						r.Post("/reparent", depsH.Reparent)
						r.Post("/pin", issuesH.Pin)
						r.Post("/unpin", issuesH.Unpin)
						// sk-303.14 (contract C1) — the reviewed mark.
						// Its own route, not a patch field: the mark shares
						// not a single field with a general patch, and it
						// moves neither the issue's version nor its
						// updatedAt. It has no agent twin on purpose — see
						// handler/issues_review.go.
						r.Post("/review", issuesH.MarkReviewed)
						r.Put("/components", issuesH.ReplaceComponents)
						// sk-62.2 — create a reminder for the caller on this
						// issue. Snooze / dismiss / list live on the top-level
						// /reminders routes (keyed by reminder id, not issue).
						r.Post("/reminders", remindersH.Create)
						r.Get("/comments", issuesH.ListComments)
						r.Post("/comments", issuesH.AddComment)
						// sk-57 — comment edit (author-only) + soft-delete
						// (author or project owner/admin). Keyed by the
						// comment uuid under the owning issue.
						r.Put("/comments/{commentID}", issuesH.UpdateComment)
						r.Delete("/comments/{commentID}", issuesH.DeleteComment)
						r.Route("/labels", func(r chi.Router) {
							r.Post("/", issuesH.AddLabel)
							r.Delete("/{label}", issuesH.RemoveLabel)
						})
						// Dependencies (R1.4) — outgoing/incoming list +
						// create/delete. CRUD lives under the source issue
						// because the (from, to, type) PK is owned by the
						// FROM side (caller asserts permission via
						// projectID + issueID in the path).
						r.Route("/dependencies", func(r chi.Router) {
							r.Get("/", depsH.List)
							r.Post("/", depsH.Create)
							r.Delete("/{toID}/{type}", depsH.Delete)
						})

						// P5 — per-issue activity feed. Replaces the F5
						// stop-gap (project-feed top-100 + client-side
						// filter) which dropped events for busy projects.
						// Same wire shape as /projects/{id}/activity.
						r.Get("/activity", activityH.ListIssueActivity)
					})
				})

				// Project-wide labels summary — sibling to /issues so the UI
				// can fetch known labels without a paginated issues scan.
				r.Get("/labels", issuesH.ListProjectLabels)

				// Ready algorithm (R1.4) — list all open issues with no open
				// blockers/waits-for, ordered by priority then last update.
				r.Get("/ready", readyH.Ready)

				// R3.4 — per-project activity feed. Visibility enforced
				// by the handler via EnsureProjectVisible.
				r.Get("/activity", activityH.ListProjectActivity)
			})
		})
	}

	// mountInternalAPI registers the whole internal API under one prefix.
	// RequireInternalSecret guards the prefix itself, so an unknown path or
	// a wrong method without the secret is refused with 401 like every route,
	// and tells a caller without the secret nothing about which routes exist.
	// sk-977.7.10: POST …/me/theme/inspect gets its concurrency slot and its
	// own body limit BEFORE RefuseNUL buffers the body. ONE gate for both
	// prefixes of the internal API, so the slots are per replica.
	inspectLimits := themes.DefaultInspectLimits()
	if inspectCache != nil {
		inspectLimits = inspectCache.Limits()
	}
	inspectGate := handler.ThemeInspectGate(inspectLimits.MaxBodyBytes, inspectLimits.MaxInFlight)
	mountInternalAPI := func(r chi.Router) {
		r.Use(handler.RequireInternalSecret(cfg.InternalSecret))
		r.Use(inspectGate)
		// U+0000 anywhere in the request is refused before any route runs:
		// the database cannot store it.
		r.Use(handler.RefuseNUL)
		// A 5xx of a request its client cancelled is answered 408
		// request_cancelled: the failure is the cancellation's, not ours.
		r.Use(handler.AnswerCancelledInternal)

		// The service routes: only skein-web's own calls reach them, never a
		// browser request it proxies. They need no user and read no user
		// headers, so they sit outside the user group.
		//
		// Placement rule: a route of the internal API that does not need a
		// user is registered here, in the service group, and nowhere else.
		// Its path lies under auth/ (except GET auth/me), hub/ or internal/ —
		// the paths skein-web refuses to proxy for a browser; a route that
		// needs another path extends that class in skein-web first.
		mountServiceGroup(r, func(r chi.Router) {
			// R5.1 — OIDC provision: the call that establishes a user, so
			// there is none yet. The handler short-circuits with 410
			// oidc_disabled when the provisioner is nil (defensive — wiring
			// always sets it).
			r.Post("/auth/oidc/provision", authH.OIDCProvision)

			// sk-622.21 T006 — batch project access check for skein-web's
			// SignalR hub (contract: projects/access_contract.go), made for
			// many users at once; whose access is checked is named in the
			// body.
			r.Post("/hub/project-access", hubAccessH.ProjectAccess)

			// sk-674.18 T012 — installation settings for skein-web
			// (contract: accounts/contract.go#InstanceConfig), read at
			// startup with no user at all.
			r.Get("/internal/instance-config", instanceConfigH.Get)

			// sk-674.18 T038 — the public account routes of a visitor
			// without a session (contract: accounts/contract.go); the client
			// address comes in X-Skein-Client-Ip.
			r.Post("/auth/signup", accountsH.Signup)
			r.Get("/auth/username-suggestions", accountsH.UsernameSuggestions)
			// T039 — password reset and email confirmation by link.
			r.Post("/auth/password-reset", accountsH.PasswordReset)
			r.Post("/auth/password-reset/{token}", accountsH.PasswordResetComplete)
			r.Post("/auth/confirm-email/{token}", accountsH.ConfirmEmail)
			// T040 — the invitation link without a session: its view and
			// signup by invitation.
			r.Get("/auth/invitations/{token}", accountsH.InvitationPreview)
			r.Post("/auth/invitations/{token}/signup", accountsH.InvitationSignup)

			// Password login is the call that establishes a user; logout is
			// a no-op placeholder until R5 token revocation lands.
			r.Post("/auth/login", authH.Login)
			r.Post("/auth/logout", authH.Logout)
		})

		r.Group(mountUserAPI)
	}

	// /ui/v1 is the prefix of the internal API. /api/v1 is accepted as well
	// for one transitional release, so the browser keeps working while
	// skein-web still calls /api/v1. Roll skein-api out before skein-web or
	// together with it: the new skein-web calls /ui/v1 at startup, which an
	// older skein-api does not serve. The next release of skein-api removes
	// /api/v1 here, and /api/v1 then belongs to the public API only.
	r.Route(internalAPIPrefix, mountInternalAPI)
	r.Route(transitionalInternalAPIPrefix, mountInternalAPI)

	return servingRouters{
		internal:        r,
		mcp:             mcpRouter,
		inflight:        inflight,
		drainMCPStreams: drainMCPStreams,
		imports:         importSvc,
	}
}

// importService is the issue-tree import of the process: the permission
// service, the intake with its pinner, checker and results, and the
// executor the intake runs accepted imports on. One per process.
type importService struct {
	Uploads  *imports.Uploads
	Intake   *imports.Intake
	Executor *imports.Executor
}

// newImportService builds the import over the pool and the storage of the
// process. Without a storage (S3 disabled) permissions and pins answer
// attachments_unavailable.
func newImportService(pool *pgxpool.Pool, cfg *config.Config, issuesStore *issues.Store,
	projectsStore *projects.Store, depsStore *dependencies.Store, s3Client *storage.S3Client) *importService {
	linkTTL := time.Duration(cfg.AttachmentURLTTLSeconds) * time.Second
	var (
		forms   attachments.S3Access
		objects attachments.ObjectIO = noObjectStorage{}
	)
	if s3Client != nil {
		adapter := &attachments.S3ClientAdapter{C: s3Client}
		forms, objects = adapter, adapter
	}
	executor := imports.NewExecutor(pool, issuesStore, apikeys.New(pool), imports.SystemClock{})
	return &importService{
		Uploads: &imports.Uploads{
			Pool: pool, S3: forms, Bucket: cfg.S3Bucket, FormTTL: linkTTL, AgentPublicURL: cfg.AgentPublicURL,
		},
		Intake: &imports.Intake{
			Pool:     pool,
			Pinner:   &imports.Pinner{Pool: pool, IO: objects, Store: attachmentsStoreWithQuotas(pool, cfg)},
			Checker:  imports.DBChecker{Pool: pool, Projects: projectsStore, Deps: depsStore},
			Quota:    imports.Quota{SpaceBytes: cfg.QuotaSpaceStorageBytes, PersonalBytes: cfg.QuotaPersonalStorageBytes},
			Clock:    imports.SystemClock{},
			Executor: executor,
			Results:  &imports.Results{Pool: pool, LinkTTL: linkTTL},
		},
		Executor: executor,
	}
}

// noObjectStorage is the object storage of a process without one: every
// read and write is attachments.ErrStorageDisabled.
type noObjectStorage struct{}

func (noObjectStorage) GetObjectExact(context.Context, string, int64) ([]byte, error) {
	return nil, attachments.ErrStorageDisabled
}

func (noObjectStorage) PutObject(context.Context, string, []byte, string) error {
	return attachments.ErrStorageDisabled
}

// mcpListenerServer is the server of the MCP listener on port: the
// listener's router behind its admission gate, with the drain of the open GET
// streams registered for its shutdown.
func mcpListenerServer(routers servingRouters, port string) *mcpentry.Server {
	s := mcpentry.NewServer(routers.mcp, routers.inflight)
	s.HTTP.Addr = ":" + port
	// sk-303.16 — cancel every open MCP standalone GET (SSE) stream's request
	// context when Shutdown starts. RegisterOnShutdown funcs run in their own
	// goroutine at the top of Shutdown(), concurrently with its own
	// closeIdleConns polling loop — without this, an open GET stream blocks
	// Shutdown until shutdownCtx's deadline every time (stdlib does not
	// cancel in-flight request contexts on its own; see mcppkg.Setup's doc
	// comment for the verified mechanism).
	s.HTTP.RegisterOnShutdown(routers.drainMCPStreams)
	return s
}

// servingRouters are the two routers one build of the process serves: the
// internal port's and the MCP listener's, built from one set of components.
type servingRouters struct {
	// internal is the router of the internal port (PORT).
	internal chi.Router
	// mcp is the router of the MCP listener (SKEIN_MCP_PORT).
	mcp http.Handler
	// inflight is the admission gate of mcp; the listener's server stops it.
	inflight *mcpentry.Inflight
	// drainMCPStreams closes the open GET streams of the MCP handler; it is
	// registered on the MCP listener's server.
	drainMCPStreams func()
	// imports is the import service /mcp runs on; main stops its executor
	// after the signal.
	imports *importService
}

// programmaticSurface are the components of the programmatic surface, each
// built once per process (one MCP handler, one monitor token store).
type programmaticSurface struct {
	mcp           http.Handler
	monitorToken  func(http.Handler) http.Handler
	monitorLoader http.Handler
	monitorScript http.Handler
	monitorPoll   http.Handler
	importUpload  http.Handler
	importResult  http.Handler
	// oauth is nil when OAuth discovery is off.
	oauth *oauthmeta.Descriptor
}

// newMCPListenerRouter builds the router of the MCP listener over the
// programmatic surface and the admission gate it shares with the listener's
// server.
func newMCPListenerRouter(pool *pgxpool.Pool, cfg *config.Config, s programmaticSurface) (http.Handler, *mcpentry.Inflight) {
	inflight := mcpentry.NewInflight()
	deps := mcpentry.Deps{
		Pool:          pool,
		BcryptCost:    cfg.BcryptCost,
		MCP:           s.mcp,
		MonitorToken:  s.monitorToken,
		MonitorLoader: s.monitorLoader,
		MonitorScript: s.monitorScript,
		MonitorPoll:   s.monitorPoll,
		ImportUpload:  s.importUpload,
		ImportResult:  s.importResult,
		OAuth:         s.oauth,
		Inflight:      inflight,
	}
	if s.oauth != nil {
		deps.OAuthDocument = handler.ProtectedResourceMetadata(s.oauth)
	}
	return mcpentry.NewRouter(deps), inflight
}

// mountServiceGroup registers the service routes of the internal API: routes
// adds them to a group of r guarded by handler.RequireServiceCall, so every
// route registered through it — including one added later — answers 403
// service_call_required to a request without the service-call marker, with
// no per-route step. r is a prefix router already behind
// RequireInternalSecret, so a caller without the secret is refused 401 first.
func mountServiceGroup(r chi.Router, routes func(chi.Router)) {
	r.Group(func(r chi.Router) {
		r.Use(handler.RequireServiceCall)
		routes(r)
	})
}

const (
	// internalAPIPrefix is the prefix of the frontend's internal API.
	internalAPIPrefix = "/ui/v1"
	// transitionalInternalAPIPrefix is the former prefix of the internal
	// API, still accepted for one transitional release.
	transitionalInternalAPIPrefix = "/api/v1"
)

// spacesOptions are the installation settings of the spaces surface
// (sk-674.18 T023), shared by REST and MCP.
func spacesOptions(cfg *config.Config) spaces.Options {
	return spaces.Options{
		Creation:                  cfg.SpaceCreation,
		OwnedLimit:                cfg.SpaceOwnedLimit,
		MemberLimit:               cfg.SpaceMemberLimit,
		CommonSpaceEnabled:        cfg.CommonSpaceEnabled,
		QuotaPersonalProjects:     cfg.QuotaPersonalProjects,
		QuotaPersonalStorageBytes: cfg.QuotaPersonalStorageBytes,
		QuotaSpaceProjects:        cfg.QuotaSpaceProjects,
		QuotaSpaceStorageBytes:    cfg.QuotaSpaceStorageBytes,
	}
}

// attachmentsStoreWithQuotas is the attachments store of the MCP tools with
// the storage quotas (sk-674.18 T026) — the same as the REST handler's.
func attachmentsStoreWithQuotas(pool *pgxpool.Pool, cfg *config.Config) *attachments.Store {
	st := attachments.NewStore(pool)
	st.SetStorageQuotas(cfg.QuotaPersonalStorageBytes, cfg.QuotaSpaceStorageBytes)
	return st
}

// runPostMigrationMaintenance runs the startup steps that need the migrated
// schema: the locale legibility warning and the removal of push
// subscriptions whose owner is deactivated or deleted. The removal is here,
// not only in the migration that introduced it, because a release deployed
// again over a schema whose migrations already ran does not repeat them:
// subscriptions an older release kept for users deactivated meanwhile would
// otherwise stay. A failed removal stops startup, like a failed migration.
func runPostMigrationMaintenance(ctx context.Context, pool *pgxpool.Pool) error {
	// sk-303.12 — warn, once, if this cluster's ctype cannot classify
	// non-ASCII letters (locale C/POSIX, or LC_CTYPE=C under any locale
	// provider). This is a Skein-open-source concern, not just ours: a
	// third-party deployment that lands on the wrong locale (easy to do —
	// Alpine-flavoured Postgres images default to C, see
	// DEPLOYMENT-NOTES.md §1) gets a service that starts, migrates, and
	// serves 200s while its duplicate-issue detection silently never
	// compares any non-ASCII title. We stayed on exactly that defect in
	// production for months (sk-228) because nothing said so out loud.
	//
	// Deliberately slog.Warn, not slog.Error+os.Exit: a C-locale cluster
	// with strictly-ASCII content works correctly today, so failing
	// startup over it would be a content-dependent crash for a condition
	// that is legal — the same mistake sk-304 made forcing a required env
	// var to gate the whole process. This check's own failure (e.g.
	// pg_trgm missing) is equally non-fatal; a diagnostic must not be able
	// to take the API down.
	localeCheckCtx, cancelLocaleCheck := context.WithTimeout(ctx, 10*time.Second)
	localeWarning, localeCheckErr := dependencies.LocaleWarning(localeCheckCtx, pool)
	cancelLocaleCheck()
	switch {
	case localeCheckErr != nil:
		slog.Warn("locale legibility check failed; continuing without it",
			"error", localeCheckErr.Error())
	case localeWarning != "":
		slog.Warn(localeWarning)
	}

	purgeCtx, cancelPurge := context.WithTimeout(ctx, 30*time.Second)
	defer cancelPurge()
	purged, err := push.NewStore(pool).PurgeInactiveOwners(purgeCtx)
	if err != nil {
		return err
	}
	slog.Info("push subscriptions of inactive users removed at startup", "removed", purged)
	return nil
}
