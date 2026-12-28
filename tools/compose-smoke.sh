#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# The Compose smoke check: the deployment of deploy/compose/ started for
# real, with a controlled provider instead of KNMI (the committed fixtures,
# a fake key, no real credentials anywhere), and its contract read back
# through the doors a client and an operator actually use — path-prefixed
# HTTPS with Basic Auth for one, the compose project's own restarts and
# metrics for the other. It is the check issue #12 asks for, and it is the
# same script `nix flake check` runs inside a virtual machine: everything
# environment-specific arrives as an override below.
#
# Run from anywhere with a Compose-compatible runtime reachable:
#
#   nix develop .#deploy --command bash tools/compose-smoke.sh   # go builds the CLI
#   sudo podman compose ...                             # where rootless fails:
#   SUDO=sudo bash tools/compose-smoke.sh
#
# Overrides:
#   COMPOSE_CMD   compose command (default: docker compose, then podman compose)
#   RUNTIME_CMD   the container CLI behind inspect (default: docker, then podman)
#   SUDO          prefix for both when the runtime needs privilege
#   RAINVECTOR_BIN  the rainvector CLI to drive (default: go build it)
#   PUBLIC_PORT / CACHE_PORT / PROVIDER_PORT  host ports (default 8443/8080/8071)
#   RAINVECTOR_SMOKE_BIND  host interface for published ports (default 127.0.0.1)
#   SMOKE_UP_ARGS extra args for `up -d` (an offline driver passes --no-build)
#   SMOKE_STORE_FILE  which store file to deploy (default store-filesystem.yaml)
#   SMOKE_PROXY_IMAGE  proxy image (must include curl for the S3 permission probe)
set -euo pipefail

say() { printf '\n==> %s\n' "$*"; }
die() { printf 'compose-smoke: %s\n' "$*" >&2; exit 1; }

REPO=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
WORK=$(mktemp -d)
SUDO=${SUDO:-}
run_as() { if [[ -n $SUDO ]]; then $SUDO "$@"; else "$@"; fi }
PUBLIC_PORT=${PUBLIC_PORT:-8443}
CACHE_PORT=${CACHE_PORT:-8080}
PROVIDER_PORT=${PROVIDER_PORT:-8071}
export RAINVECTOR_SMOKE_BIND=${RAINVECTOR_SMOKE_BIND:-127.0.0.1}
export RAINVECTOR_PUBLIC_PORT=$PUBLIC_PORT
# What the compose file demands and the CLI must agree on, one spelling:
# the certificate below is issued for exactly this address.
export RAINVECTOR_PUBLIC_URL=https://$RAINVECTOR_SMOKE_BIND:$PUBLIC_PORT/rainvector/
export RAINVECTOR_CACHE_PORT=$CACHE_PORT
export RAINVECTOR_PROVIDER_PORT=$PROVIDER_PORT
export RAINVECTOR_SECRETS_DIR=$WORK/secrets
export RAINVECTOR_REPO_ROOT=$REPO
export RAINVECTOR_FIXTURES_DIR=$REPO/testdata/knmi

# The pairs, oldest first: what a fresh deployment starts holding, what
# heals it out of an outage, and what proves ingestion woke up after a
# restart. All three are committed fixtures with committed provider records.
START_PAIR=202602150000
HEAL_PAIR=202610151200
NEXT_PAIR=202612130600
export RAINVECTOR_PROVIDER_PAIR=$START_PAIR

# The one credential in this world, and the file form the CLI expects of an
# operator's cache auth. Neither is a real secret; both are shaped like one.
FAKE_KEY=fake-open-data-key
AUTH_USER=commuter
AUTH_PASS=smoke-rain-check

COMPOSE_FILE=$REPO/deploy/compose/compose.yaml
SMOKE_FILE=$REPO/deploy/compose/smoke/compose.smoke.yaml
# Which store this deployment runs on, which is a file of this deployment
# rather than a secret of this script: the smoke drives the same pair of store
# files an operator names on the command line, so a store change that breaks
# the deployment breaks the smoke (SMOKE_STORE_FILE is how a run says which,
# and the bucket shape needs RAINVECTOR_S3_* in the environment too).
STORE_FILE=${SMOKE_STORE_FILE:-$REPO/deploy/compose/store-filesystem.yaml}

# An env file, not just the process environment: when the runtime needs
# privilege (sudo podman …), sudo's env_reset would otherwise strip every
# variable compose interpolates.
env_file() {
    cat >"$WORK/env" <<-EOF
		RAINVECTOR_PUBLIC_URL=$RAINVECTOR_PUBLIC_URL
		RAINVECTOR_PUBLIC_PORT=$RAINVECTOR_PUBLIC_PORT
		RAINVECTOR_CACHE_PORT=$RAINVECTOR_CACHE_PORT
		RAINVECTOR_PROVIDER_PORT=$RAINVECTOR_PROVIDER_PORT
		RAINVECTOR_SMOKE_BIND=$RAINVECTOR_SMOKE_BIND
		RAINVECTOR_SECRETS_DIR=$RAINVECTOR_SECRETS_DIR
		RAINVECTOR_REPO_ROOT=$RAINVECTOR_REPO_ROOT
		RAINVECTOR_FIXTURES_DIR=$RAINVECTOR_FIXTURES_DIR
		RAINVECTOR_PROVIDER_PAIR=$RAINVECTOR_PROVIDER_PAIR
		RAINVECTOR_INGEST_CLIENT_ID=rainvector-cache-smoke
		RAINVECTOR_STORE_ROOT=${RAINVECTOR_STORE_ROOT-/var/lib/rainvector}
		RAINVECTOR_S3_BUCKET=${RAINVECTOR_S3_BUCKET:-}
		RAINVECTOR_S3_ENDPOINT=${RAINVECTOR_S3_ENDPOINT:-}
		RAINVECTOR_S3_REGION=${RAINVECTOR_S3_REGION:-us-east-1}
		RAINVECTOR_S3_PREFIX=${RAINVECTOR_S3_PREFIX:-}
		RAINVECTOR_S3_PATH_STYLE=${RAINVECTOR_S3_PATH_STYLE:-true}
		RAINVECTOR_S3_ALLOW_INSECURE_HTTP=${RAINVECTOR_S3_ALLOW_INSECURE_HTTP:-false}
		RAINVECTOR_S3_CREDENTIALS_FILE=${RAINVECTOR_S3_CREDENTIALS_FILE:-}
		RAINVECTOR_S3_CACHE_CREDENTIALS_FILE=${RAINVECTOR_S3_CACHE_CREDENTIALS_FILE:-}
		RAINVECTOR_CACHE_IMAGE=$SMOKE_CACHE_IMAGE
		RAINVECTOR_PROVIDER_IMAGE=$SMOKE_PROVIDER_IMAGE
		RAINVECTOR_PROXY_IMAGE=$SMOKE_PROXY_IMAGE
	EOF
}

# The tags this run builds and runs. They ride twice: on the command
# line, where they outrank an operator's exported production variables,
# and in the env file, where they survive a sudo that resets the
# environment before compose reads it.
SMOKE_CACHE_IMAGE=${SMOKE_CACHE_IMAGE:-localhost/rainvector-cache-smoke:local}
SMOKE_PROVIDER_IMAGE=${SMOKE_PROVIDER_IMAGE:-localhost/rainvector-testprovider-smoke:local}
SMOKE_PROXY_IMAGE=${SMOKE_PROXY_IMAGE:-docker.io/library/nginx:1.29-alpine@sha256:5616878291a2eed594aee8db4dade5878cf7edcb475e59193904b198d9b830de}

compose() {
    env_file
    RAINVECTOR_CACHE_IMAGE=$SMOKE_CACHE_IMAGE \
    RAINVECTOR_PROVIDER_IMAGE=$SMOKE_PROVIDER_IMAGE \
    RAINVECTOR_PROXY_IMAGE=$SMOKE_PROXY_IMAGE \
        "${COMPOSE[@]}" --env-file "$WORK/env" -p "$SMOKE_PROJECT" \
        -f "$COMPOSE_FILE" -f "$STORE_FILE" -f "$SMOKE_FILE" "$@"
}

# The smoke runs under its own project name, never the compose file's:
# teardown deletes volumes, and an operator's deployment answering on
# another port must not be the one torn down (ADR 0003's store survives
# everything this script does).
SMOKE_PROJECT=rainvector-cache-smoke

# A compose command that takes no service name (podman-compose's ps) is
# not a way to ask about one service; the project name is, through the
# container names the runtimes all derive — and the name filter they all
# take is a regex, which is how one pattern covers both the underscore
# and the hyphen spelling of those names.
service_id() { "${RUNTIME[@]}" ps -aqf "name=${SMOKE_PROJECT}[-_]${1}[-_]1$"; }

wait_for() {
    local what=$1; shift
    local deadline=$((SECONDS + 180))
    until "$@" >/dev/null 2>&1; do
        if ((SECONDS > deadline)); then
            compose logs || true
            die "timed out waiting for $what"
        fi
        sleep 2
    done
    say "ready: $what"
}

front_status() { # front_status METHOD PATH — the status code, nothing else
    curl -s -o /dev/null -w '%{http_code}' -X "$1" \
        --cacert "$WORK/ca.pem" -u "$AUTH_USER:$AUTH_PASS" \
        "https://$RAINVECTOR_SMOKE_BIND:$PUBLIC_PORT/rainvector/$2"
}

front() { # front METHOD PATH [AUTH] — a request through the proxy
    local method=$1 path=$2 auth=${3-$AUTH_USER:$AUTH_PASS}
    curl -sS -X "$method" --cacert "$WORK/ca.pem" ${auth:+-u "$auth"} \
        "https://$RAINVECTOR_SMOKE_BIND:$PUBLIC_PORT/rainvector/$path"
}

manifest_field() { # digest or publishedAt of what the front door offers
    front GET "api/v1/forecasts/knmi/nl/latest.json" |
        grep -oE "\"$1\":\"[^\"]+\"" | head -1 | cut -d'"' -f4
}

metrics_field() { # a gauge or counter straight from the cache's own port
    curl -sS "http://$RAINVECTOR_SMOKE_BIND:$CACHE_PORT/metrics" |
        grep -oE "^rainvector_$1 [0-9.e+-]+" | head -1 | cut -d' ' -f2
}
# wait_for runs its probe in a child shell: the helpers and the world they
# read have to be declared to it.
export -f front manifest_field metrics_field compose
export WORK AUTH_USER AUTH_PASS PUBLIC_PORT CACHE_PORT PROVIDER_PORT


cli_refresh() {
    SSL_CERT_FILE=$WORK/ca.pem "$RAINVECTOR" refresh \
        --cache "https://$RAINVECTOR_SMOKE_BIND:$PUBLIC_PORT/rainvector/" \
        --auth-file "$WORK/auth" --dir "$WORK/client"
}

published_is_stale() { # the CLI's own verdict on the installed snapshot
    local file=$1 stamp=$2
    # A 3 km straight line well inside the domain, timed at a steady speed;
    # the departures sit inside the pair's declared horizon.
    local earliest latest
    earliest=$(date -u -d "$stamp + 5 minutes" +%FT%TZ)
    latest=$(date -u -d "$stamp + 35 minutes" +%FT%TZ)
    local out
    out=$(SSL_CERT_FILE=$WORK/ca.pem "$RAINVECTOR" compare \
        --gpx "$WORK/ride.gpx" --speed 30 \
        --earliest "$earliest" --latest "$latest" --spacing 30m \
        --snapshot "$file")
    grep -q stale <<<"$out" || { printf '%s\n' "$out" >&2; return 1; }
}

outage() {
    curl -sS -X POST "http://$RAINVECTOR_SMOKE_BIND:$PROVIDER_PORT/control/outage" \
        --data-urlencode "body={\"message\":\"gone: $FAKE_KEY must not travel\"}" -o /dev/null
}
heal() { curl -fsS -X POST "http://$RAINVECTOR_SMOKE_BIND:$PROVIDER_PORT/control/heal" -o /dev/null; }
publish() {
    curl -fsS -o /dev/null -X POST \
        "http://$RAINVECTOR_SMOKE_BIND:$PROVIDER_PORT/control/publish?pair=$1"
}

# --- the world, on disk -----------------------------------------------------

say 'Building the CLI and the fixtures of this run'
if [[ -n ${RAINVECTOR_BIN:-} ]]; then
    RAINVECTOR=$RAINVECTOR_BIN
else
    command -v go >/dev/null || die 'pass RAINVECTOR_BIN or put go on PATH'
    go build -o "$WORK/rainvector" "$REPO/cmd/rainvector"
    RAINVECTOR=$WORK/rainvector
fi

mkdir -p "$WORK/secrets"
printf '%s\n' "$FAKE_KEY" >"$WORK/secrets/knmi-open-data-api-key"
# The key is read by the uid that runs the workload — 10001 — and by nobody
# else, exactly as an operator's key on their host must be.
# A caller with a runtime it can drive without sudo is not a caller who
# can chown; whoever cannot do either has the wrong privileges for this
# script at all, and hears so in so many words.
chown 10001:10001 "$WORK/secrets/knmi-open-data-api-key" 2>/dev/null ||
    ${SUDO:+$SUDO} chown 10001:10001 "$WORK/secrets/knmi-open-data-api-key" 2>/dev/null ||
    die 'cannot hand the key to uid 10001: run this as root or with SUDO=sudo'
run_as chmod 600 "$WORK/secrets/knmi-open-data-api-key"
printf '%s:%s\n' "$AUTH_USER" "$(openssl passwd -apr1 "$AUTH_PASS")" >"$WORK/secrets/htpasswd"
chmod 644 "$WORK/secrets/htpasswd"

# A private CA and a server certificate for the address clients will name —
# the same shape a private deployment gets from its own CA, and the reason
# there is no trust-bypass flag anywhere in this product.
openssl req -x509 -newkey rsa:2048 -nodes -days 2 \
    -keyout "$WORK/secrets/ca-key.pem" -out "$WORK/ca.pem" \
    -subj '/CN=RainVector smoke CA' \
    -addext 'basicConstraints=critical,CA:TRUE' 2>/dev/null
openssl req -newkey rsa:2048 -nodes \
    -keyout "$WORK/secrets/tls-key.pem" -out "$WORK/csr.pem" \
    -subj '/CN=127.0.0.1' 2>/dev/null
openssl x509 -req -in "$WORK/csr.pem" -CA "$WORK/ca.pem" \
    -CAkey "$WORK/secrets/ca-key.pem" -CAcreateserial \
    -out "$WORK/secrets/tls-cert.pem" -days 2 \
    -extfile <(printf 'subjectAltName=IP:127.0.0.1,DNS:localhost\nextendedKeyUsage=serverAuth\n') \
    2>/dev/null
chmod 600 "$WORK/secrets/tls-key.pem" "$WORK/secrets/ca-key.pem"
chmod 644 "$WORK/secrets/tls-cert.pem"

printf '%s:%s\n' "$AUTH_USER" "$AUTH_PASS" >"$WORK/auth"
chmod 600 "$WORK/auth"

cat >"$WORK/ride.gpx" <<'GPX'
<?xml version="1.0" encoding="UTF-8"?>
<gpx version="1.1" creator="compose-smoke" xmlns="http://www.topografix.com/GPX/1/1">
  <trk><name>smoke</name><trkseg>
    <trkpt lat="51.980" lon="5.900"><ele>0</ele></trkpt>
    <trkpt lat="51.980" lon="5.936"><ele>0</ele></trkpt>
  </trkseg></trk>
</gpx>
GPX

# A credential that is inside the deployment's reach must never be inside
# what gets built or committed: the key lives in $WORK and nowhere else.
if grep -rq "$FAKE_KEY" "$REPO/deploy" 2>/dev/null; then
    die 'the fake key leaked into deploy/: images could carry it'
fi

# --- the runtime, chosen once ------------------------------------------------

read -r -a RUNTIME <<<"${RUNTIME_CMD:-${SUDO:+$SUDO }docker}"
if ! "${RUNTIME[@]}" version >/dev/null 2>&1; then
    read -r -a RUNTIME <<<"${SUDO:+$SUDO }podman"
fi
if [[ -n ${COMPOSE_CMD:-} ]]; then
    read -r -a COMPOSE <<<"$COMPOSE_CMD"
elif "${RUNTIME[@]}" compose version >/dev/null 2>&1; then
    COMPOSE=("${RUNTIME[@]}" compose)
else
    read -r -a COMPOSE <<<"${SUDO:+$SUDO }podman compose"
fi
say "Using ${COMPOSE[*]}"

# --- up ----------------------------------------------------------------------

cleanup() {
    say 'Tearing the project down'
    compose down -v --remove-orphans >/dev/null 2>&1 || true
    rmdir "$lock_dir" 2>/dev/null || true
}

# One smoke at a time, proved twice: a lock no two simultaneous starts
# can both take, and a check that no containers of this project outlive
# the last run. mkdir is the lock itself — atomic, one path, and immune
# to a caller's TMPDIR or to sticky-directory file rules; a crash that
# skips the trap leaves the directory, and an operator removes it.
lock_dir=/tmp/rainvector-cache-smoke.lock.d
if ! mkdir "$lock_dir" 2>/dev/null; then
    # Named, because the two readings of a held lock need different actions and
    # only one of them is "wait": if a run of this script died without its trap,
    # the directory is an artefact, and the way past it is to remove it.
    die "another compose smoke run holds the lock, or one died without cleaning up: remove $lock_dir once you are sure no ${SMOKE_PROJECT} containers are running"
fi
if [[ -n $("${RUNTIME[@]}" ps -aqf "name=${SMOKE_PROJECT}" 2>/dev/null) ]]; then
    rmdir "$lock_dir" 2>/dev/null || true
    die "a ${SMOKE_PROJECT} deployment is already running; bring it down first"
fi
trap cleanup EXIT
for port in "$PUBLIC_PORT" "$CACHE_PORT" "$PROVIDER_PORT"; do
    if curl -sS --max-time 1 "http://$RAINVECTOR_SMOKE_BIND:$port/" >/dev/null 2>&1 ||
        curl -sk --max-time 1 "https://$RAINVECTOR_SMOKE_BIND:$port/" >/dev/null 2>&1; then
        die "port $port already answers; the smoke needs it to itself"
    fi
done

# Build first, always: an up alone would happily run whatever the local
# runtime still calls rainvector-cache:local, and last week's cache would
# then be reported as this checkout's. An offline driver that loads images
# instead (SMOKE_UP_ARGS=--no-build) is already saying so.
if [[ ${SMOKE_UP_ARGS:-} != *--no-build* ]]; then
    say 'Building the deployment images'
    compose build cache provider
fi

say 'Starting the deployment'
# Twice if the first attempt lands in a tearing-down network: podman's own
# teardown of the previous project's namespace can race a start, and crun then
# reports a /proc/<pid>/ns/net that has just stopped existing. Nothing about the
# deployment is wrong in that moment, and a smoke that failed on it would be
# reporting the runtime's race rather than this repository's behaviour.
# shellcheck disable=SC2086
if ! started=$(compose up -d ${SMOKE_UP_ARGS:+$SMOKE_UP_ARGS} 2>&1); then
    # A start can land while the runtime is still tearing down the previous
    # project's network namespace, and crun then reports a /proc/<pid>/ns/net
    # that has just stopped existing. Nothing about the deployment is wrong in
    # that moment, so it is answered by asking again rather than by failing —
    # and by asking again with the volumes where they are, because the store a
    # run deliberately prepared and chowned is not something a retry may eat.
    if ! grep -Eq 'ns/net|setns|network namespace' <<<"$started"; then
        printf '%s\n' "$started" >&2
        die 'the deployment would not start'
    fi
    say 'The runtime was mid-teardown; asking the deployment to start once more'
    compose down --remove-orphans >/dev/null 2>&1 || true
    compose up -d ${SMOKE_UP_ARGS:+$SMOKE_UP_ARGS} || die 'the deployment would not start'
fi

say 'Waiting for ingestion to publish the first pair'
wait_for 'a published manifest through the front door' \
    bash -c "front GET api/v1/catalog.json | grep -q latest.json"
wait_for 'the first pair to be published' \
    bash -c "manifest_field publishedAt | grep -q ."
DIGEST=$(manifest_field sha256)
[[ ${#DIGEST} == 64 ]] || die "the manifest names $DIGEST, not a digest"

# --- AC: the documented front door, through the CLI --------------------------

say 'Checking the front door: TLS, the mount, and Basic Auth'
wrong=$(curl -s -o /dev/null -w '%{http_code}' --cacert "$WORK/ca.pem" \
    -u "$AUTH_USER:wrong" \
    "https://$RAINVECTOR_SMOKE_BIND:$PUBLIC_PORT/rainvector/api/v1/catalog.json")
[[ $wrong == 401 ]] || die "a wrong password answered $wrong, want 401"
if out=$(curl -s -o /dev/null -w '%{http_code}' --cacert "$WORK/ca.pem" \
    "https://$RAINVECTOR_SMOKE_BIND:$PUBLIC_PORT/rainvector/api/v1/catalog.json"); [[ $out == 200 ]]; then
    die 'the front door answers without a credential'
fi
[[ $out == 401 ]] || die "an anonymous request answered $out, want 401"

out=$(SSL_CERT_FILE=$WORK/ca.pem "$RAINVECTOR" cache test \
    --cache "https://$RAINVECTOR_SMOKE_BIND:$PUBLIC_PORT/rainvector/" --auth-file "$WORK/auth")
grep -q 'reachable cache=https://' <<<"$out" || die "cache test: $out"
grep -q 'protocol=rainvector-snapshot-v1' <<<"$out" || die "cache test: $out"

# The mount strips its prefix before forwarding, which would also forward
# the cache's operator endpoints at the origin root; docs/protocol.md says
# those stay off the public listener, so they must answer 404 up here.
for ops in healthz readyz metrics; do
    code=$(curl -s -o /dev/null -w '%{http_code}' --cacert "$WORK/ca.pem" \
        -u "$AUTH_USER:$AUTH_PASS" \
        "https://$RAINVECTOR_SMOKE_BIND:$PUBLIC_PORT/rainvector/$ops")
    [[ $code == 404 ]] || die "/rainvector/$ops answers $code; operator endpoints leaked into the mount"
done

# --- AC: a forecast retrieved through the real HTTPS CLI connection ----------

say 'Fetching a forecast through the path-prefixed HTTPS connection'
out=$(cli_refresh)
grep -q refreshed <<<"$out" || die "refresh: $out"
grep -q "reference=2026-02-15T00:00:00Z" <<<"$out" || die "refresh: $out"
INSTALLED=$WORK/client/snapshot-$DIGEST.bin.zz
[[ -f $INSTALLED ]] || die "refresh installed no snapshot-$DIGEST.bin.zz: $(ls "$WORK/client")"

# --- AC: stale stays served during an upstream outage -------------------------

say 'Breaking the provider behind the cache'
# The counter before breaking, so that "it moved" is the proof that this
# outage — not some earlier startup stumble — is what was noticed.
failures_before=$(metrics_field ingest_failures_total)
outage
wait_for 'the ingest loop to notice this outage' \
    bash -c "[[ \$(metrics_field ingest_failures_total) -gt $failures_before ]]"
# The outage message deliberately carries the fictional key, because an
# upstream error body is where a real one reappears. None of it may echo
# into the workload's own logs.
workload_logs=$(compose logs cache ingest 2>/dev/null || true)
[[ -n $workload_logs ]] || die 'the workload logs cannot be read for this check'
if grep -q "$FAKE_KEY" <<<"$workload_logs"; then
    die 'a provider message carrying the key reached the workload logs'
fi
ready=$(curl -s -o /dev/null -w '%{http_code}' "http://$RAINVECTOR_SMOKE_BIND:$CACHE_PORT/readyz")
[[ $ready == 200 ]] || die "readiness folded for an upstream outage ($ready)"
if [[ $(manifest_field sha256) != "$DIGEST" ]]; then
    die 'the outage moved the store'
fi
[[ $(front_status GET "api/v1/objects/$DIGEST.bin.zz") == 200 ]] ||
    die 'the payload is not downloadable through the front door during the outage'
# The staleness itself comes from the clock — these committed fixtures age
# against any run date — but that is what the criterion asks of an outage:
# the published data stops refreshing and keeps being served *as stale*.
# The outage half is proved by the counters above and the digest holding;
# this line proves the client-facing half, that stale is what it says.
published_is_stale "$INSTALLED" 2026-02-15T00:00:00Z || die 'stale data not surfaced as stale'

say 'Healing the provider and publishing the recovery pair'
heal
wait_for 'the recovery pair to be published by the provider' publish "$HEAL_PAIR"
wait_for 'recovery to publish a new snapshot' \
    bash -c "[[ \$(manifest_field sha256) != $DIGEST ]]"
DIGEST=$(manifest_field sha256)
out=$(cli_refresh)
grep -q refreshed <<<"$out" || die "refresh after recovery: $out"
[[ -f $WORK/client/snapshot-$DIGEST.bin.zz ]] || die 'the recovery payload did not install'

# --- AC: the workload restarts; nothing is lost; ingestion recovers ----------

say 'Restarting the workload'
# Some compose translators discard the restart command's exit status, so
# what proves the restart is the containers' own start stamps, not the
# command's word.
started_cache=$("${RUNTIME[@]}" inspect -f '{{.State.StartedAt}}' "$(service_id cache)")
started_ingest=$("${RUNTIME[@]}" inspect -f '{{.State.StartedAt}}' "$(service_id ingest)")
compose restart cache ingest
wait_for 'the front door to answer again' \
    bash -c "front GET api/v1/catalog.json | grep -q latest.json"
[[ $("${RUNTIME[@]}" inspect -f '{{.State.StartedAt}}' "$(service_id cache)") != "$started_cache" ]] ||
    die 'the cache container never restarted'
[[ $("${RUNTIME[@]}" inspect -f '{{.State.StartedAt}}' "$(service_id ingest)") != "$started_ingest" ]] ||
    die 'the ingest container never restarted'
# The provider shares the ingest container's network namespace by design,
# and that namespace is newly made: recreate the tenant so it joins the
# current one, not the one it was created against.
compose up -d --force-recreate provider
wait_for 'the provider to answer on the recreated loopback' \
    curl -fsS -o /dev/null "http://$RAINVECTOR_SMOKE_BIND:$PROVIDER_PORT/status"
if [[ $(manifest_field sha256) != "$DIGEST" ]]; then
    die 'a restart moved the published forecast'
fi
# A client that never saw this store must still be able to buy the
# surviving forecast back: agreement on the manifest is not the same
# claim as a downloadable payload (ADR 0003's store, proved again).
out=$(SSL_CERT_FILE=$WORK/ca.pem "$RAINVECTOR" refresh \
    --cache "https://$RAINVECTOR_SMOKE_BIND:$PUBLIC_PORT/rainvector/" \
    --auth-file "$WORK/auth" --dir "$WORK/client-fresh")
grep -q refreshed <<<"$out" ||
    die "a fresh client could not fetch the surviving forecast: $out"
grep -q "reference=2026-10-15T12:00:00Z" <<<"$out" ||
    die "the re-fetched forecast is not the one published before the restart: $out"
out=$(cli_refresh)
grep -Eq 'current|keeping' <<<"$out" ||
    die "after a restart the CLI re-installed instead of keeping: $out"

say 'Waiting for ingestion to recover after the restart'
# The provider shares ingest's network namespace, so it is coming up again
# right now: publishing is a retry, not a command.
wait_for 'the recovery pair to be published by the provider' publish "$NEXT_PAIR"
wait_for 'ingestion to publish after a restart' \
    bash -c "[[ \$(manifest_field sha256) != $DIGEST ]]"
DIGEST=$(manifest_field sha256)
out=$(cli_refresh)
grep -q refreshed <<<"$out" || die "refresh of the new pair: $out"
grep -q "reference=2026-12-13T06:00:00Z" <<<"$out" || die "refresh: $out"
published_is_stale "$WORK/client/snapshot-$DIGEST.bin.zz" 2026-12-13T06:00:00Z ||
    die 'stale data not surfaced as stale after recovery'

# --- AC: what the workload runs as, and what it cannot do --------------------

say 'Checking the shape of the workload'
for service in cache ingest; do
    container=$(service_id "$service")
    user=$("${RUNTIME[@]}" inspect -f '{{.Config.User}}' "$container")
    [[ $user == 10001:10001 ]] || die "$service runs as '$user', want 10001:10001"
    ro=$("${RUNTIME[@]}" inspect -f '{{.HostConfig.ReadonlyRootfs}}' "$container")
    [[ $ro == true ]] || die "$service has a writable root filesystem"
    mem=$("${RUNTIME[@]}" inspect -f '{{.HostConfig.Memory}}' "$container")
    [[ ${mem:-0} -gt 0 ]] || die "$service has no memory bound"
    cpu=$("${RUNTIME[@]}" inspect -f '{{.HostConfig.NanoCpus}}' "$container")
    [[ ${cpu:-0} -gt 0 ]] || die "$service has no CPU bound"
    pids=$("${RUNTIME[@]}" inspect -f '{{.HostConfig.PidsLimit}}' "$container")
    [[ ${pids:-0} -gt 0 ]] || die "$service has no process bound"
done
# The mount table, not a directory listing: a scratch image has no shell
# to ls with, and the claim is that the key was never mounted here at all.
if "${RUNTIME[@]}" inspect -f '{{json .Mounts}}' "$(service_id cache)" | grep -q knmi; then
    die 'the serving process can read the provider secret'
fi
# Probe with the keys in the live mounts, from the deployment's own network.
# The writer creates a disposable object so a 403 on a missing object or from
# an invalid key cannot be mistaken for a read-only policy.
if [[ -n ${RAINVECTOR_S3_BUCKET:-} ]]; then
    mounted() { # mounted SERVICE SECRET — the host file behind that mount
        local dest=/run/secrets/$2
        "${RUNTIME[@]}" inspect -f \
            "{{ range .Mounts }}{{ if eq .Destination \"$dest\" }}{{ .Source }}{{ end }}{{ end }}" \
            "$(service_id "$1")"
    }
    reader_file=$(mounted cache s3_cache_credentials)
    writer_file=$(mounted ingest s3_credentials)
    [[ -n $reader_file && -n $writer_file && $reader_file != "$writer_file" ]] ||
        die 'the serving and ingest containers need separate storage credential mounts'
    [[ -z $(mounted cache s3_credentials) ]] ||
        die "the serving half is mounting the writer's storage credential"

    credential_pair() { # read the documented AWS shared-credentials profile
        run_as cat -- "$1" | awk '
            /^[[:space:]]*\[/ { active = ($0 ~ /^[[:space:]]*\[default\][[:space:]]*$/) }
            active && /^[[:space:]]*aws_access_key_id[[:space:]]*=/ { id = value() }
            active && /^[[:space:]]*aws_secret_access_key[[:space:]]*=/ { key = value() }
            function value() {
                sub(/^[^=]*=[[:space:]]*/, "")
                sub(/[[:space:]]+$/, "")
                return $0
            }
            END { if (id == "" || key == "") exit 1; print id ":" key }
        '
    }
    reader=$(credential_pair "$reader_file") || die 'cannot read the mounted S3 reader credential'
    writer=$(credential_pair "$writer_file") || die 'cannot read the mounted S3 writer credential'
    [[ ${reader%%:*} != "${writer%%:*}" ]] ||
        die 'the S3 reader and writer must have distinct access key IDs'

    proxy=$(service_id proxy)
    shelf=${RAINVECTOR_S3_ENDPOINT%/}
    prefix=${RAINVECTOR_S3_PREFIX:-}
    object=$shelf/$RAINVECTOR_S3_BUCKET/${prefix:+${prefix%/}/}smoke-reader-${WORK##*/}
    assert_status() {
        local principal=$1 credential=$2 expected=$3 method=$4 status
        shift 4
        status=$("${RUNTIME[@]}" exec "$proxy" curl -sS --max-time 10 \
            --aws-sigv4 "aws:amz:${RAINVECTOR_S3_REGION:-us-east-1}:s3" \
            --user "$credential" -o /dev/null -w '%{http_code}' "$@") ||
            die "the S3 $principal's $method request failed"
        [[ $status == "$expected" ]] ||
            die "the S3 $principal's $method returned HTTP $status, want $expected"
    }
    assert_status writer "$writer" 200 PutObject -X PUT --data-binary 'reader probe' "$object"
    assert_status reader "$reader" 200 GetObject "$object"
    assert_status reader "$reader" 200 HeadObject --head "$object"
    assert_status reader "$reader" 403 PutObject -X PUT --data-binary 'forbidden write' "$object"
    assert_status reader "$reader" 403 DeleteObject -X DELETE "$object"
    assert_status writer "$writer" 204 DeleteObject -X DELETE "$object"
    assert_status writer "$writer" 403 ListUsers "$shelf/rustfs/admin/v3/list-users"
    say 'S3 reader GetObject/HeadObject: HTTP 200; PutObject/DeleteObject: HTTP 403'
    say 'S3 writer PutObject: HTTP 200; DeleteObject: HTTP 204; IAM ListUsers: HTTP 403'
fi
# The serving half answers no stranger on the host: only the proxy publishes.
if curl -sk --max-time 1 "https://127.0.0.1:443/" >/dev/null 2>&1; then
    say 'note: something already answers on 443 (not this deployment)'
fi

printf '\nPASS: compose deployment served, survived, healed and restarted a real forecast\n'
