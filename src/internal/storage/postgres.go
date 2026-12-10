// Package storage owns Postgres connectivity for skein-api.
//
// The package exposes NewPool, returning a configured pgxpool.Pool, and
// NewCounterLockPool for the pool of counter-lock connections beside it.
// Repository types added in later slices (R1.x) will accept *pgxpool.Pool
// and execute queries through it; sqlc-generated query code lives under
// storage/generated.
package storage

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Pool tuning — derived from the project's deployment shape (Kubernetes,
// CloudNativePG Postgres, NAT'd networking).
//
//   - keepAlive (TCP-level) catches dead peers fast: pgx itself has no
//     application-level keepalive (unlike Npgsql's Keepalive=30), so without
//     this the pool can hand out broken connections after a NAT timeout or
//     pod-level Postgres failover. 10s matches the value used by other
//     services in the org.
//   - maxConnLifetime + jitter spreads pool churn across replicas instead of
//     reconnecting all at once on the same minute boundary.
//   - pingTimeout caps Acquire() on a half-open connection. The pgx default
//     is 0 (no timeout), which can hang readiness probes indefinitely.
const (
	dialKeepAlive         = 10 * time.Second
	dialTimeout           = 5 * time.Second
	minPoolConns          = 2
	maxConnLifetime       = 30 * time.Minute
	maxConnLifetimeJitter = 5 * time.Minute
	maxConnIdleTime       = 5 * time.Minute
	healthCheckPeriod     = 30 * time.Second
	pingTimeout           = 3 * time.Second
)

// NewPool builds and verifies a Postgres connection pool from a libpq URL
// (e.g. "postgres://user:pass@host:5432/db?sslmode=disable"). The returned
// pool has been Ping()'d; the caller must defer pool.Close().
//
// maxConns caps the pool size PER PROCESS and MUST be sized against the
// Postgres server's max_connections (shared across every replica), NOT the
// pod's CPU count — see config.DatabaseMaxConns for the full rationale. A
// value below minPoolConns is clamped up to minPoolConns so the pool always
// satisfies pgx's MaxConns >= MinConns invariant.
func NewPool(ctx context.Context, databaseURL string, maxConns int32) (*pgxpool.Pool, error) {
	return newPool(ctx, databaseURL, PoolSize(maxConns), minPoolConns, maxConnIdleTime)
}

// PoolSize is the size of each pool of the process (NewPool,
// NewCounterLockPool) for DATABASE_MAX_CONNS maxConns: maxConns, raised to
// minPoolConns.
func PoolSize(maxConns int32) int32 { return max(maxConns, minPoolConns) }

// ImportPassConnections is how many executions of the imports work in the
// database at the same time on a main pool of maxConns connections: a
// quarter, at least one. Each holds at most one connection of the pool,
// the one its reservation of ids waits for the advisory locks of a counter
// on; the bound of the overflow of the counter locks (issues) relies on it.
func ImportPassConnections(maxConns int32) int {
	return max(1, int(maxConns)/4)
}

// counterLockIdleTime closes an idle counter-lock connection. A counted
// create opens one when none is idle, which costs a connect on the path of
// the create; a minute keeps the connections of a burst of creates for the
// next one and closes them within a minute and a health-check period of
// quiet, so the pool holds no connection while no create runs.
const counterLockIdleTime = time.Minute

// NewCounterLockPool builds the pool of counter-lock connections: the
// connections on which ordinary creates hold the shared advisory lock of an
// id counter while their attempts run on the main pool (issues.Store). It
// has the size of the main pool (PoolSize of maxConns, DATABASE_MAX_CONNS),
// outside its budget, so that as many counted creates hold a lock as the
// main pool runs attempts. It opens connections lazily and keeps none: no
// minimum of open or idle connections (pool_min_idle_conns of the URL is
// not applied), the connection of the startup ping is closed after it, and
// an idle connection is closed after counterLockIdleTime.
func NewCounterLockPool(ctx context.Context, databaseURL string, maxConns int32) (*pgxpool.Pool, error) {
	pool, err := newPool(ctx, databaseURL, PoolSize(maxConns), 0, counterLockIdleTime)
	if err != nil {
		return nil, err
	}
	pool.Reset()
	return pool, nil
}

// newPool opens a pool of maxConns connections that keeps minConns open and
// closes one idle for idle. A pool with minConns 0 is lazy: it also keeps
// no minimum of idle connections, whatever pool_min_idle_conns the URL
// sets, so it holds no connection it was not asked for.
func newPool(ctx context.Context, databaseURL string, maxConns, minConns int32, idle time.Duration) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parsing database URL: %w", err)
	}

	// Custom DialFunc enables TCP keepalive on every new connection. Without
	// it, half-open connections (NAT timeout, broken Postgres pod) only
	// surface on the next query, which can take minutes.
	cfg.ConnConfig.DialFunc = (&net.Dialer{
		KeepAlive: dialKeepAlive,
		Timeout:   dialTimeout,
	}).DialContext

	cfg.MaxConns = maxConns
	cfg.MinConns = minConns
	if minConns == 0 {
		cfg.MinIdleConns = 0
	}
	cfg.MaxConnLifetime = maxConnLifetime
	cfg.MaxConnLifetimeJitter = maxConnLifetimeJitter
	cfg.MaxConnIdleTime = idle
	cfg.HealthCheckPeriod = healthCheckPeriod
	// PingTimeout caps the in-pool health-check ping; without it Acquire()
	// can block indefinitely on a half-open backend.
	cfg.PingTimeout = pingTimeout
	cfg.ConnConfig.ConnectTimeout = dialTimeout

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("creating connection pool: %w", err)
	}

	// Ping() proves the pool can actually reach the database. Without this a
	// misconfigured DATABASE_URL would only fail later, on the first request.
	pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("pinging database: %w", err)
	}

	return pool, nil
}
