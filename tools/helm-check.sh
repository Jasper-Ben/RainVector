#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# The chart's own check: it lints, it renders the shapes a deployment can
# actually take, and every rendered manifest is held against the Kubernetes
# API schemas. The fourth case is the interesting one — the refusals. A chart
# that installs a second writer onto a one-node volume, or that names a
# bucket it was never given, has to fail at install time rather than deploy a
# cache that will crash-loop a pod and call it an operator's problem
# (ADR 0003: the store's single writer is the promise; the chart's job is to
# not contradict it).
#
# Run from the repository root:
#
#   nix develop .#deploy --command bash tools/helm-check.sh
#
# Overrides:
#   HELM_BIN                    helm to use (default: helm)
#   KUBECONFORM_BIN              kubeconform to use (default: kubeconform)
#   HELM_CHECK_SCHEMA_LOCATION   kubeconform schema template (default: upstream)
#   HELM_CHECK_ALLOW_OFFLINE=1   report missing schemas instead of failing
set -euo pipefail

say() { printf '%-46s %s\n' "$1" "$2"; }
die() { printf 'helm-check: %s\n' "$*" >&2; exit 1; }

REPO=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
CHART=$REPO/deploy/helm/rainvector
HELM=${HELM_BIN:-helm}
KUBECONFORM=${KUBECONFORM_BIN:-kubeconform}

command -v "$HELM" >/dev/null || die 'no helm: pass HELM_BIN or use nix develop .#deploy'
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

# Kubeconform checks the native resources; the ServiceMonitor's wiring is
# checked separately below. A run without the upstream schemas fails unless
# offline mode was requested, in which case it reports what was not checked.
: "${HELM_CHECK_ALLOW_OFFLINE:=}"

schemas() {
    local report status=0 offline
    local args=(-strict -skip ServiceMonitor)
    if [[ -n ${HELM_CHECK_SCHEMA_LOCATION:-} ]]; then
        args+=(-schema-location "$HELM_CHECK_SCHEMA_LOCATION")
    fi
    if ! command -v "$KUBECONFORM" >/dev/null; then
        offline='kubeconform is not on PATH'
    else
        # No -ignore-missing-schemas: a schema that could not be fetched is a
        # verdict this run does not have, and the branch below is where that
        # admission belongs rather than inside a silent pass.
        # A ServiceMonitor's schema is a custom resource definition belonging to
        # whoever installs a Prometheus operator, and it is not in the schema tree
        # above this machine: asking kubeconform to skip it is the honest answer,
        # and the fields we depend on are asserted by name below instead.
        report=$("$KUBECONFORM" "${args[@]}" - 2>&1) || status=$?
        if [[ $status -eq 0 && -z $report ]]; then
            return 0
        fi
        if [[ -n $report ]] && grep -vq 'failed downloading schema' <<<"$report"; then
            # A line that is not about downloading is kubeconform having read a
            # schema and not liked what it found — including a line about a schema
            # it could not parse. That is a disagreement, and it fails wherever it
            # happens, whatever the exit status is said to mean.
            sed 's/^/      /' <<<"$report" >&2
            return 1
        fi
        if [[ -z $report ]]; then
            # A validator that gives up without saying anything is the most
            # dangerous kind of pass: the run looks like a check and carries no
            # verdict. A download failure says why it gave up; silence does not.
            printf 'helm-check: kubeconform exited %d without a finding\n' "$status" >&2
            return 1
        fi
        # Every line was about fetching: the schemas are the thing that could not
        # be reached, which is the one case allowed to pass, and only by name.
        offline='the schema tree was unreachable'
    fi
    if [[ ${HELM_CHECK_ALLOW_OFFLINE:-} != 1 ]]; then
        printf 'helm-check: %s, so nothing was checked against a schema; say so by name (HELM_CHECK_ALLOW_OFFLINE=1) if this machine truly has no network\n' "$offline" >&2
        return 1
    fi
    printf 'helm-check: %s; rendering checked, schemas not\n' "$offline"
}

# Lint first, and lint's own verdict: `helm lint` exits non-zero on a chart it
# does not like while still printing a line about it, and a line that is printed
# by a command whose status was thrown away is a report, not a check.
lint=$("$HELM" lint "$CHART" 2>&1) || {
    say 'helm lint' 'FAILED'
    sed 's/^/      /' <<<"$lint" >&2
    exit 1
}
say 'helm lint' "$(tail -1 <<<"$lint")"

# Each case renders to a file before it is examined, so that a failure says
# which shape broke rather than printing a wall of YAML.
render() { # render CASE VALUES_FILE
    local name=$1; shift
    if ! "$HELM" template rv "$CHART" "$@" >"$WORK/$name.yaml" 2>"$WORK/$name.err"; then
        say "$name" 'RENDER FAILED'
        sed 's/^/      /' "$WORK/$name.err" >&2
        exit 1
    fi
    schemas <"$WORK/$name.yaml" || {
        say "$name" 'SCHEMA FAILED'
        exit 1
    }
    say "$name" "ok ($(grep -c '^kind:' "$WORK/$name.yaml") resources)"
}

# The four shapes the chart exists to deploy: a volume on one pod, a volume
# shared by two, a bucket split into the two workloads, and a bucket behind a
# proxy at a path prefix — every combination of ADR 0003's two placement
# shapes and DESIGN.md 8.1's two stores.
# Every case names the https address the cache is published at, because the
# chart will not render without one: see the refusal below, and the binary's
# own rule that a process answering beyond its machine has to know where it is
# answering (cmd/rainvector-cache/main.go, checkTransport).
render filesystem-one-pod --set baseUrl=https://cache.example
render filesystem-shared --set baseUrl=https://cache.example \
    --set workload.combined=false \
    --set 'storage.filesystem.accessModes[0]=ReadWriteMany'
render bucket-split --set baseUrl=https://cache.example \
    --set storage.backend=s3 \
    --set storage.s3.bucket=weather-cache \
    --set storage.s3.endpoint=https://storage.example:9000 \
    --set storage.s3.credentialsSecret=weather-cache-credentials \
    --set ingest.apiKeySecret=knmi-open-data \
    --set workload.combined=false
# The writer's fair-use floor and its session name: whatever shape the chart
# is rendered into, the ingest container carries the five-minute fallback
# default and a client id that belongs to the release, never to a pod and
# never absent (issue #51).
cadence_check() { # cadence_check CASE
    local name=$1
    grep -q -- '--poll-interval' "$WORK/$name.yaml" \
        && grep -A1 -- '--poll-interval' "$WORK/$name.yaml" | grep -q '"5m"' \
        || { say "ingest cadence ($name)" 'NO FIVE-MINUTE FALLBACK DEFAULT'; exit 1; }
    local id
    id=$(grep -A1 -- '--client-id' "$WORK/$name.yaml" | tail -1 | tr -d ' "') \
        && [ -n "$id" ] \
        || { say "ingest session ($name)" 'NO CLIENT ID'; exit 1; }
    [ ${#id} -le 23 ] \
        || { say "ingest session ($name)" "CLIENT ID $id IS OVER THE PROTOCOL'S 23 CHARACTERS"; exit 1; }
}

# The one broker, two installs: the session name belongs to a deployment,
# and a name two installs share is one session displacing the other at
# every reconnect — which is the failure the stable name was chosen to
# end, reappearing as a collision instead of a rollout (#51).
collision_check() {
    local id_a id_b
    id_a=$("$HELM" template weather "$CHART" --namespace alpha \
        --set baseUrl=https://cache.example | grep -A1 -- '--client-id' | tail -1 | tr -d ' "')
    id_b=$("$HELM" template weather "$CHART" --namespace beta \
        --set baseUrl=https://cache.example | grep -A1 -- '--client-id' | tail -1 | tr -d ' "')
    [ "$id_a" != "$id_b" ] \
        || { say 'ingest session collision (two namespaces)' "BOTH INSTALLS SAY $id_a"; exit 1; }
    [ ${#id_a} -le 23 ] && [ ${#id_b} -le 23 ] \
        || { say 'ingest session collision (two namespaces)' "A NAME IS OVER 23: $id_a / $id_b"; exit 1; }
    say 'ingest session collision (two namespaces)' ok
}

render bucket-behind-a-proxy --set storage.backend=s3 \
    --set storage.s3.bucket=weather-cache \
    --set storage.s3.endpoint=http://storage:9000 \
    --set storage.s3.allowInsecureHTTP=true \
    --set workload.combined=false \
    --set cache.replicas=2 \
    --set ingress.enabled=true --set ingress.host=cache.example \
    --set baseUrl=https://cache.example/knmi \
    --set metrics.serviceMonitor=true --set networkPolicy=true

for shape in filesystem-one-pod filesystem-shared bucket-split bucket-behind-a-proxy; do
    cadence_check "$shape"
done
say 'ingest cadence and session (all shapes)' ok
collision_check

# Prometheus resolves the scrape port by name on the selected Service. Only
# the monitor's endpoint list and the Service's port list supply those names;
# the NetworkPolicy also has a port field but is not a scrape target.
monitor_check=$(awk '
    function fail(message) { print message; exit 1 }
    /^---$/ { api = kind = section = "" }
    /^apiVersion: / { api = $2 }
    /^kind: / {
        kind = $2
        if (kind == "ServiceMonitor" && api == "monitoring.coreos.com/v1") monitor = 1
    }
    /^spec:$/ { section = "" }
    /^  [[:alpha:]][[:alnum:]]*:/ { section = $1 }
    kind == "Service" && section == "ports:" && $1 == "-" && $2 == "name:" {
        service_ports[$3] = 1
    }
    kind == "ServiceMonitor" && section == "selector:" &&
        $1 == "app.kubernetes.io/component:" && $2 == "cache" { selects_cache = 1 }
    kind == "ServiceMonitor" && section == "endpoints:" {
        if ($1 == "-" && $2 == "port:" && NF == 3) endpoints[$3] = has_port = 1
        if ($1 == "path:" && $2 == "/metrics") metrics_path = 1
    }
    END {
        if (!monitor) fail("NOT THE PROMETHEUS VOCABULARY")
        if (!selects_cache) fail("DOES NOT SELECT THE CACHE SERVICE")
        if (!metrics_path) fail("DOES NOT ASK FOR THE METRICS THE CACHE SERVES")
        if (!has_port) fail("NAMES NO ENDPOINT PORT")
        for (port in endpoints)
            if (!(port in service_ports)) fail("ENDPOINT PORT " port " IS NOT NAMED BY THE SERVICE")
    }
' "$WORK/bucket-behind-a-proxy.yaml") || {
    say ServiceMonitor "$monitor_check"
    exit 1
}
say ServiceMonitor 'ok (vocabulary, path, and the port it names)'


# The refusals, each one stated the way an operator will meet it.
# Every case is a message as well as a failure: an `execution error` is what any
# broken template says, and a check that accepted one as the refusal it was
# looking for would report a chart that cannot render as a chart with principles.
refuse() { # refuse CASE SAYS ARGS…
    local name=$1 says=$2; shift 2
    local out
    if out=$("$HELM" template rv "$CHART" "$@" 2>&1); then
        say "refuses $name" 'NOT REFUSED'
        exit 1
    fi
    if ! grep -qF "$says" <<<"$out"; then
        say "refuses $name" 'REFUSED FOR THE WRONG REASON'
        sed 's/^/      /' <<<"$out" >&2
        exit 1
    fi
    say "refuses $name" ok
}
refuse an-install-without-an-address "has to name the https address"
refuse unknown-store "the stores are filesystem and s3" --set storage.backend=glacier
refuse bucketless-store "bucket" --set baseUrl=https://cache.example --set storage.backend=s3
refuse two-writers-on-one-volume "has to be mounted by both" --set workload.combined=false
refuse writers-in-every-replica "has to be 1" \
    --set baseUrl=https://cache.example --set cache.replicas=3
refuse ingress-without-a-host "a rule matching nothing" \
    --set baseUrl=https://cache.example --set ingress.enabled=true
refuse ingress-at-the-root "cannot be /" \
    --set baseUrl=https://cache.example --set ingress.enabled=true \
    --set ingress.host=cache.example --set ingress.path=/
refuse split-mounts-and-paths "have to agree" \
    --set ingress.enabled=true --set ingress.host=cache.example \
    --set baseUrl=https://cache.example/weather

say 'helm-check' 'ok'
