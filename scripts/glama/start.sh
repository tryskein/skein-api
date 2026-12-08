#!/usr/bin/env bash
# Runs skein-api as a stdio MCP server inside one container, for MCP catalogues
# that check a server by starting it with no services beside it (Glama).
#
# It creates an empty Postgres cluster, starts skein-api against it with a first
# administrator and an API key made up for this run, waits until the MCP
# listener accepts connections, then bridges stdin/stdout to the Streamable HTTP
# endpoint /mcp with that key. stdout is the MCP channel: everything else
# (this script, Postgres, skein-api, the bridge's log) writes to stderr.
# Every value is made up at start and lives only as long as the container:
# this is not a deployment. A deployment uses the image ghcr.io/tryskein/skein-api.
#
# The image this script expects is the one Glama generates around a clone of
# this repository from the settings under Admin -> Dockerfile:
#   Base image   debian:trixie-slim (Node.js and Python versions left at their defaults)
#   Build steps  ["apt-get update && apt-get install -y --no-install-recommends postgresql-17 postgresql-17-pgvector && rm -rf /var/lib/apt/lists/*","curl -fsSL \"https://go.dev/dl/go$(sed -n 's/^go //p' src/go.mod).linux-$(dpkg --print-architecture).tar.gz\" | tar -xz -C /usr/local","cd src && GOTOOLCHAIN=local CGO_ENABLED=0 /usr/local/go/bin/go build -trimpath -ldflags=-w -o /usr/local/bin/skein-api ./cmd/api","rm -rf /usr/local/go /root/go /root/.cache/go-build","uv venv /opt/mcp-bridge && uv pip install --python /opt/mcp-bridge/bin/python --exclude-newer 2026-12-08T00:00:00Z mcp-proxy==0.15.2"]
#   CMD          ["scripts/glama/start.sh"]
# The environment schema and the placeholder parameters stay empty.
#
# The bridge is the Python mcp-proxy (github.com/sparfenyuk/mcp-proxy) in a
# virtual environment of its own: Glama's own wrapper, which runs this script,
# is a different program with the same name on PATH.
set -euo pipefail

# fd 3 keeps the MCP stdout and fd 4 the MCP stdin for the bridge; until then
# stdout goes to stderr, and no other process gets either channel.
exec 3>&1 4<&0 1>&2 0</dev/null

readonly api_bin=/usr/local/bin/skein-api
readonly bridge_bin=/opt/mcp-bridge/bin/mcp-proxy
readonly pg_port=5432
readonly mcp_port=5104
readonly ready_timeout_seconds=180

log() {
    printf 'glama: %s\n' "$*" >&2
}

# The repository root holds the migrations skein-api applies at start.
if ! repo="$(CDPATH='' cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../.." && pwd -P)"; then
    log "cannot resolve the repository root from ${BASH_SOURCE[0]}"
    exit 1
fi
readonly repo
if [ ! -d "$repo/src/migrations" ]; then
    log "no migrations directory at $repo/src/migrations"
    exit 1
fi

# A random value of the shape Skein issues for keys: base64url without
# padding, 16 random bytes giving 22 characters.
random_token() {
    head -c 16 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n'
}

pg_bins=(/usr/lib/postgresql/*/bin)
if [ "${#pg_bins[@]}" -ne 1 ] || [ ! -x "${pg_bins[0]}/initdb" ]; then
    log "expected exactly one Postgres installation under /usr/lib/postgresql, found: ${pg_bins[*]}"
    exit 1
fi
readonly pg_bin="${pg_bins[0]}"
for required in "$api_bin" "$bridge_bin"; do
    if [ ! -x "$required" ]; then
        log "$required is missing: build the image with the build steps at the top of this script"
        exit 1
    fi
done

# Postgres refuses to run as root, so under root (as in Glama's image) its
# commands run as the postgres user the package created.
as_postgres=()
if [ "$(id -u)" -eq 0 ]; then
    as_postgres=(runuser -u postgres --)
fi

work="$(mktemp -d /tmp/skein-glama.XXXXXX)"
readonly work
readonly pgdata="$work/pgdata"
readonly pgsock="$work/pgsock"
mkdir "$pgdata" "$pgsock"
if [ "$(id -u)" -eq 0 ]; then
    # mktemp makes the directory 0700: the postgres user must be able to
    # pass through it to reach its own directories.
    chmod 0711 "$work"
    chown postgres:postgres "$pgdata" "$pgsock"
fi

api_pid=""
bridge_pid=""

# Stops whatever has started, in reverse order. Postgres is judged by its own
# lock file rather than by a flag of this script: a signal can arrive while
# pg_ctl is starting it, and bash runs the trap only after pg_ctl returns.
stop_all() {
    local status=$?
    trap - EXIT INT TERM HUP
    if [ -n "$bridge_pid" ]; then
        kill -TERM "$bridge_pid" 2>/dev/null || true
        wait "$bridge_pid" 2>/dev/null || true
    fi
    if [ -n "$api_pid" ]; then
        kill -TERM "$api_pid" 2>/dev/null || true
        wait "$api_pid" 2>/dev/null || true
    fi
    if [ -e "$pgdata/postmaster.pid" ] &&
        ! "${as_postgres[@]}" "$pg_bin/pg_ctl" -D "$pgdata" -m fast -w -t 60 stop >&2; then
        log "Postgres did not stop; $work is left in place"
        if [ "$status" -eq 0 ]; then
            status=1
        fi
        exit "$status"
    fi
    rm -rf "$work"
    exit "$status"
}

# A signal ends the run through stop_all. While a child is being started in
# the background, a signal is only recorded: until its PID is in api_pid or
# bridge_pid, stop_all could not stop that child.
deferred_status=0
stop_on_signals() {
    trap 'exit 143' TERM
    trap 'exit 130' INT
    trap 'exit 129' HUP
    if [ "$deferred_status" -ne 0 ]; then
        exit "$deferred_status"
    fi
}
defer_signals() {
    trap 'deferred_status=143' TERM
    trap 'deferred_status=130' INT
    trap 'deferred_status=129' HUP
}
trap stop_all EXIT
stop_on_signals

log "creating an empty Postgres cluster"
"${as_postgres[@]}" "$pg_bin/initdb" -D "$pgdata" --username=postgres --auth=trust \
    --encoding=UTF8 --locale-provider=builtin --builtin-locale=C.UTF-8 --locale=C.UTF-8 >&2

# The cluster lives only as long as the container, so durability is traded
# for start-up time.
"${as_postgres[@]}" "$pg_bin/pg_ctl" -D "$pgdata" -w -t 60 \
    -o "-c listen_addresses=127.0.0.1 -c port=$pg_port -c unix_socket_directories=$pgsock -c fsync=off -c synchronous_commit=off -c full_page_writes=off" \
    start >&2 3>&- 4<&-

"$pg_bin/psql" -X -q -v ON_ERROR_STOP=1 -h 127.0.0.1 -p "$pg_port" -U postgres -d postgres \
    -c "CREATE DATABASE skein TEMPLATE template0 ENCODING UTF8 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LC_COLLATE 'C.UTF-8' LC_CTYPE 'C.UTF-8'" >&2
"$pg_bin/psql" -X -q -v ON_ERROR_STOP=1 -h 127.0.0.1 -p "$pg_port" -U postgres -d skein \
    -c 'CREATE EXTENSION pg_trgm' -c 'CREATE EXTENSION vector' >&2

api_key="ska_$(random_token)"
readonly api_key

log "starting skein-api"
# SKEIN_AGENT_PUBLIC_URL is a placeholder: the server only writes it into the
# commands it hands to agents and never connects to it. The password check
# against Have I Been Pwned is off so that nothing leaves the container.
defer_signals
env \
    DATABASE_URL="postgres://postgres@127.0.0.1:$pg_port/skein?sslmode=disable" \
    MIGRATIONS_PATH="$repo/src/migrations" \
    SKEIN_INTERNAL_SECRET="$(random_token)" \
    SKEIN_AGENT_PUBLIC_URL="https://localhost:$mcp_port" \
    SKEIN_MCP_PORT="$mcp_port" \
    SKEIN_INITIAL_ADMIN_EMAIL=admin@example.com \
    SKEIN_INITIAL_ADMIN_USERNAME=admin \
    SKEIN_INITIAL_ADMIN_PASSWORD="$(random_token)" \
    SKEIN_INITIAL_API_KEY="$api_key" \
    SKEIN_PWNED_PASSWORDS_ENABLED=false \
    "$api_bin" >&2 3>&- 4<&- &
api_pid=$!
stop_on_signals

# The MCP listener opens only after migrations and the first-administrator
# bootstrap, so an accepted connection means the key exists.
waited=0
until (exec 5<>"/dev/tcp/127.0.0.1/$mcp_port") 2>/dev/null; do
    if ! kill -0 "$api_pid" 2>/dev/null; then
        log "skein-api exited before its MCP listener opened"
        exit 1
    fi
    if [ "$waited" -ge $((ready_timeout_seconds * 4)) ]; then
        log "the MCP listener did not open within $ready_timeout_seconds seconds"
        exit 1
    fi
    sleep 0.25
    waited=$((waited + 1))
done
log "skein-api is ready, starting the stdio bridge"

defer_signals
API_ACCESS_TOKEN="$api_key" "$bridge_bin" --transport streamablehttp \
    "http://127.0.0.1:$mcp_port/mcp" <&4 >&3 3>&- 4<&- &
bridge_pid=$!
exec 3>&- 4<&-
stop_on_signals

# Whichever ends first, the bridge (stdin closed) or skein-api, ends the run;
# the EXIT trap stops the rest. Both are polled rather than awaited with
# `wait -n`, which can miss a child that ended before the wait began. A signal
# is handled within one poll interval.
while kill -0 "$bridge_pid" 2>/dev/null && kill -0 "$api_pid" 2>/dev/null; do
    sleep 0.5
done
if kill -0 "$bridge_pid" 2>/dev/null; then
    log "skein-api exited while the bridge was running"
    exit 1
fi
status=0
wait "$bridge_pid" || status=$?
bridge_pid=""
exit "$status"
