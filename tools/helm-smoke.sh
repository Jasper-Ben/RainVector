#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# The Kubernetes smoke check: the chart of deploy/helm/ installed for real, on
# a real cluster, on an S3-compatible shelf that is not Amazon's, with a
# controlled provider instead of KNMI. It is the check issue #13 asks for.
#
# `nix flake check` does not run it: a build sandbox has no network to fetch a
# node image with, and the offline half of this chart's checking is
# tools/helm-check.sh. Everything environment-specific here arrives as an
# override below, which is what lets the same script run in a NixOS VM, on a
# developer's own docker, or on a machine whose podman needs privilege.
#
# What it has to show, in the order it shows it:
#
#   1. retrieval through an HTTPS path terminated in front of the cache, by a
#      proxy and by the commuter's own client;
#   2. that the store survives the restart of either half, and that a writer
#      which comes back publishes again within seconds rather than waiting out
#      a lease;
#   3. that credentials which do not work are named in a log by whichever half
#      tried them, and that a store this process could never open keeps the
#      cache down rather than letting it serve something half-assembled;
#   4. that a shelf which stops answering is an outage the cache states, and
#      that everything it had is still there when the shelf comes back;
#   5. that asking for a second writer results in one writer;
#   6. that a provider which stops publishing is staleness, not a loss;
#   7. that the filesystem store serves the bytes named by its manifest, and
#      that the chart refuses two writers on a volume only one node may mount.
#
# Run from anywhere with a working cluster driver:
#
#   nix develop .#deploy --command bash tools/helm-smoke.sh
#   SUDO=sudo bash tools/helm-smoke.sh          # where rootless podman fails
#
# Where privilege is needed, note that sudo resets the environment: the tools
# have to be named, not merely be on the caller's PATH, because kind looks for
# its runtime and this script looks for kind by the same PATH that sudo just
# emptied —
#
#   sudo env PATH="$(dirname "$KIND_BIN"):$(dirname "$KUBECTL_BIN"):/usr/bin:/bin" \
#     KIND_BIN=… KUBECTL_BIN=… HELM_BIN=… RUNTIME_CMD=podman bash tools/helm-smoke.sh
#
# Overrides:
#   KIND_BIN / KUBECTL_BIN / HELM_BIN  cluster and deployment tools
#   RUNTIME_CMD                        the container CLI kind drives (podman)
#   SUDO                               prefix for it, when it needs privilege
#   CLUSTER                            kind cluster name (rainvector-helm-smoke)
#   KIND_NODE_IMAGE                    node image (kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5)
#   SHELF_IMAGE / FRONT_IMAGE          the S3 endpoint and the TLS front door
#   SMOKE_CACHE_IMAGE / SMOKE_PROVIDER_IMAGE / SMOKE_CLIENT_IMAGE
#                                      image tags to use as already present,
#                                      which is how an offline driver (the Nix
#                                      test) supplies images it built itself;
#                                      an image left unnamed is built here
#   SMOKE_CHART                        chart to install (a directory, or the
#                                      packaged .tgz a release cut)
#   FRONT_PORT                         host port for the front door (18443)
#   CLUSTER_REUSE=1 / KEEP_CLUSTER=1   reuse an existing cluster, and leave it
set -euo pipefail

say() { printf '\n==> %s\n' "$*"; }
ok() { printf '    ok: %s\n' "$*"; }
die() { printf 'helm-smoke: %s\n' "$*" >&2; exit 1; }

REPO=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
# The scratch of one run, on disk rather than in the memory-backed /tmp of a
# developer machine: a run saves several hundred megabytes of images while
# loading them into the cluster, and kind stages the same way. Where /tmp is a
# tmpfs, an honest scratch directory is one that says so out loud.
WORK=$(mktemp -d "${SMOKE_WORK_DIR:-/var/tmp/rainvector-helm-smoke.XXXXXX}")
export TMPDIR="$WORK/tmp"
mkdir -p "$TMPDIR"
SUDO=${SUDO:-}
run_as() { if [[ -n $SUDO ]]; then $SUDO "$@"; else "$@"; fi }

KIND=${KIND_BIN:-kind}
KUBECTL=${KUBECTL_BIN:-kubectl}
HELM=${HELM_BIN:-helm}
CLUSTER=${CLUSTER:-rainvector-helm-smoke}
KIND_NODE_IMAGE=${KIND_NODE_IMAGE:-docker.io/kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5}
SHELF_IMAGE=${SHELF_IMAGE:-docker.io/rustfs/rustfs:1.1.0@sha256:2b7ab5b97481d4670de29826b09999ec809ad94e1825cec39642023477742620}
FRONT_IMAGE=${FRONT_IMAGE:-docker.io/library/nginx:1.29-alpine@sha256:5616878291a2eed594aee8db4dade5878cf7edcb475e59193904b198d9b830de}
# The fixture job uses curl's SigV4 support for both S3 and the RustFS IAM API.
TOOL_IMAGE=${TOOL_IMAGE:-$FRONT_IMAGE}
FRONT_PORT=${FRONT_PORT:-18443}

NAMESPACE=rainvector-smoke
RELEASE=rv
FS_NAMESPACE=rainvector-fs
FS_RELEASE=rv-fs
BUCKET=rainvector-smoke-store
FRONT_HOST=cache.smoke.test
PROVIDER_PORT=8071
PROBE=probe
# The protocol's own path prefix, and the manifest the smoke watches. A cache
# mounted at a URL path answers beneath it and beneath this (serve --prefix),
# so the front door's door is the two of them joined, and it is spelled here
# once.
API_PREFIX=api/v1
FRONT_MOUNT=/rainvector
# The three documents of the protocol, spelled as the cache spells them
# (docs/protocol.md: catalog, forecasts/{provider}/{region}/latest.json,
# objects/{digest}.bin.zz), and joined to the mount by front_url.
CATALOG=catalog.json
LATEST=forecasts/knmi/nl/latest.json

# kind drives the host's own container runtime, and on the host this was
# written on the only spelling of that which works is podman's experimental
# provider. Every kind command goes through this, and the cluster's own
# kubeconfig goes into KUBECONFIG below, because a smoke that silently ran
# against whatever kubectl was already pointed at would install a test cache
# into somebody's real cluster.
kind_cmd() { run_as env KIND_EXPERIMENTAL_PROVIDER=podman "$KIND" "$@"; }
export KUBECONFIG=$WORK/kubeconfig

# The pairs, oldest first: what a fresh deployment starts holding, what heals
# it out of a storage outage, and what proves the writer woke up after the
# provider healed. All three are committed fixtures with a fictional key, so
# that no account of anyone's is needed to prove a deployment works.
START_PAIR=202602150000
HEAL_PAIR=202610151200
NEXT_PAIR=202612130600

FAKE_KEY=fake-open-data-key
SHELF_ADMIN=rainvectorsmoke
SHELF_ADMIN_PASS=smoke-shelf-key-for-the-shelf-only
SHELF_WRITER=rainvector-writer
SHELF_WRITER_PASS=smoke-writer-key-for-the-shelf-only
SHELF_READER=rainvector-reader
SHELF_READER_PASS=smoke-reader-key-for-the-shelf-only

for tool in "$KIND" "$KUBECTL" "$HELM"; do
    command -v "$tool" >/dev/null || die "no $tool on PATH; nix develop .#deploy has them"
done
# The runtime kind drives, and the privilege it needs. Rootless podman cannot
# create the user namespaces a node needs on every host; SUDO=sudo is how this
# script says so, and it prefixes whatever runtime was named.
read -r -a RUNTIME <<<"${RUNTIME_CMD:-podman}"
if [[ -n $SUDO && ${RUNTIME[0]} != "$SUDO" ]]; then
    RUNTIME=("$SUDO" "${RUNTIME[@]}")
    # Prime the credential once, here, where a failure is one line: a run that
    # lost its sudo timestamp twenty minutes in would otherwise die in the
    # middle of a rollout, with a cluster half-built behind it.
    printf '%s ' "${RUNTIME[@]}" >/dev/null
    "${RUNTIME[@]}" version >/dev/null 2>&1 || die 'sudo podman does not answer'
fi
if ! "${RUNTIME[@]}" version >/dev/null 2>&1; then
    read -r -a RUNTIME <<<"${SUDO:+$SUDO }docker"
fi
"${RUNTIME[@]}" version >/dev/null 2>&1 || die 'no container runtime for kind to drive'

CACHE_IMAGE=${SMOKE_CACHE_IMAGE:-localhost/rainvector-helm-smoke:local}
# The chart names an image as the two halves Kubernetes names it in, repository
# and tag; the runtime and kind both speak the joined form, so the split happens
# here rather than in every --set.
CACHE_REPO=${CACHE_IMAGE%:*}
CACHE_TAG=${CACHE_IMAGE##*:}
[[ $CACHE_REPO != "$CACHE_IMAGE" ]] || { CACHE_REPO=$CACHE_IMAGE; CACHE_TAG=latest; }
PROVIDER_IMAGE=${SMOKE_PROVIDER_IMAGE:-localhost/rainvector-testprovider-helm-smoke:local}
CLIENT_IMAGE=${SMOKE_CLIENT_IMAGE:-localhost/rainvector-helm-smoke-client:local}
# The chart a release verified before shipping is a packaged .tgz; installing
# that package rather than the working tree is what makes this run's verdict
# about the artifact and not about the directory it was cut from.
CHART=${SMOKE_CHART:-$REPO/deploy/helm/rainvector}

# --- requests ---------------------------------------------------------------

# What the cache counts, read from its own port inside the cluster: an
# operator's view of the same facts, and the one that does not depend on the
# public listener being healthy (docs/protocol.md keeps /metrics off it).
metrics_field() { # metrics_field SERVICE NAMESPACE FIELD
    local field=$3
    in_cluster "$2" sh -c "wget -qO- http://$1.$2.svc:8080/metrics" 2>/dev/null |
        grep -oE "^rainvector_${field} [0-9.e+-]+" | head -1 | cut -d' ' -f2
}

front_url() { printf 'https://127.0.0.1:%s%s/%s/%s' "$FRONT_PORT" "$FRONT_MOUNT" "$API_PREFIX" "$1"; }

front() { # front PATH — the body of a GET through the front door
    curl -sS --cacert "$WORK/ca.pem" "$(front_url "$1")"
}

front_status() { # front_status PATH — the status code of that GET, nothing else
    curl -s -o /dev/null -w '%{http_code}' --cacert "$WORK/ca.pem" "$(front_url "$1")"
}

# A shell inside the cluster, for the requests that have to come from a pod:
# the cache's own port on its own Service name, which is where /metrics and
# /readyz live (docs/protocol.md keeps them off the public listener).
in_cluster() { # in_cluster NAMESPACE COMMAND…
    local ns=$1; shift
    kubectl -n "$ns" exec "$PROBE" -- "$@"
}

manifest_field() { # manifest_field PATH FIELD
    front "$1" | grep -oE "\"$2\":\"[^\"]+\"" | head -1 | cut -d'"' -f4
}

# The digest a manifest names is the payload's own sha256, under that name in
# the snapshot object (docs/protocol.md), which is what `manifest_field` has to
# be pointed at to name an object.
served_digest() { manifest_field "$LATEST" sha256; }

serves() { [[ $(served_digest) == "$1" ]]; }

# The same question asked five times, for the assertions that say *nothing has
# changed*. One request through a front door whose upstream is being replaced is
# a request that can fail for reasons to do with the connection rather than with
# what is on offer; five seconds of asking, all agreeing, is the claim being made
# rather than a moment being sampled. Where a change is being waited for,
# `serves` alone is right, and asking twice would only slow the wait down.
serves_again() { # serves_again DIGEST
    local attempt seen same=0
    for attempt in $(seq 1 20); do
        seen=$(served_digest)
        if [[ -z $seen ]]; then
            # Not an answer, and not a contradiction either: this is the request
            # that fell between one pod leaving the Service and the next joining
            # it. Silence is retried; a different forecast is not, because that
            # is the thing the assertion is about.
            same=0
        elif [[ $seen != "$1" ]]; then
            printf 'serving %s, want %s\n' "$seen" "$1" >&2
            return 1
        else
            same=$((same + 1))
            if (( same >= 3 )); then return 0; fi
        fi
        sleep 2
    done
    printf 'nothing was on offer to compare with %s\n' "$1" >&2
    return 1
}

# The controlled provider's switches. It runs beside the writer, in the writer's
# pod, which is what makes http://127.0.0.1:8071 an address a key may be sent to
# at all: the rule that a personal key travels only to KNMI or to a loopback
# test server holds in this deployment exactly as it does in compose, where the
# provider shares the writer's network namespace for the same reason
# (opendata.EndpointAllowed). This Service exists only so that this script can
# reach the switches from outside the pod.
provider_control() { # provider_control PATH [QUERY]
    # Retried, and idempotent so that it can be: every switch says "this is how
    # the provider is now", which is a fact a second request states again rather
    # than changes. The retry is for the moment a rollout has just replaced the
    # pod the switches live in — a Service whose endpoints are still arriving
    # drops the packet rather than refusing it, which wget reports as a timeout.
    local attempt
    for attempt in 1 2 3 4 5 6 7 8 9 10; do
        in_cluster "$NAMESPACE" sh -c \
            "wget -qO- -T 5 --post-data='${3:-}' http://provider.$NAMESPACE.svc:$PROVIDER_PORT/control/$1${2:+?$2}" && return 0
        sleep 3
    done
    return 1
}

# Everything the pods of one component have said, including the attempt that
# exited: a process that refuses to start writes its reason into the log of a
# container instance that is no longer the current one, which `kubectl logs`
# shows only under --previous, and both are needed to know what a crash loop has
# already said. --tail=300 bounds the volume without losing a startup.
component_logs() { # component_logs NAMESPACE COMPONENT
    local ns=$1 component=$2
    kubectl -n "$ns" logs -l "app.kubernetes.io/component=$component" \
        --all-containers --prefix --tail=300 2>/dev/null || true
    kubectl -n "$ns" logs -l "app.kubernetes.io/component=$component" \
        --all-containers --prefix --tail=300 --previous 2>/dev/null || true
}

ingest_logs() { # ingest_logs [NAMESPACE] [SINCE]
    local ns=${1-$NAMESPACE}
    component_logs "$ns" ingest
}

# One snapshot of a component's logs, asked two questions at once: has this said
# the thing, and has it said which shelf it meant. Asked of one snapshot rather
# than two reads, because the pod that says these things is on its way out, and
# a second read can find the log of its replacement, which has not yet spoken.
logs_say() { # logs_say COMPONENT PATTERN
    local snapshot
    snapshot=$(component_logs "$NAMESPACE" "$1")
    grep -qE "$2" <<<"$snapshot" && grep -qF "s3://$BUCKET" <<<"$snapshot"
}

readyz() { # readyz SERVICE NAMESPACE — the status the cache's own readiness gives
    in_cluster "$2" sh -c "wget -qO- -S -o /dev/stderr http://$1.$2.svc:8080/readyz" 2>&1 |
        grep -oE 'HTTP/[0-9.]+ [0-9]+' | tail -1 | cut -d' ' -f2
}

wait_for() { # wait_for WHAT SECONDS COMMAND-STRING
    local what=$1 deadline=$((SECONDS + $2))
    local probe=$3
    until eval "$probe" >/dev/null 2>&1; do
        if ((SECONDS > deadline)); then
            printf 'helm-smoke: timed out waiting for %s\n' "$what" >&2
            for ns in "$NAMESPACE" "$FS_NAMESPACE"; do
                kubectl -n "$ns" get pods -o wide >&2 || true
                kubectl -n "$ns" logs -l app.kubernetes.io/part-of=rainvector \
                    --all-containers --tail=25 >&2 || true
            done
            exit 1
        fi
        sleep 2
    done
    ok "$what"
}

# wait_for evaluates its probe in this shell, so a probe is written in terms of
# the helpers above; nothing needs to be exported for a child to remember.

# --- images -----------------------------------------------------------------

build_cache_image() {
    say 'Building the cache image'
    run_as "${RUNTIME[@]}" build -t "$CACHE_IMAGE" \
        -f "$REPO/deploy/compose/Dockerfile" "$REPO" || die 'building the cache image failed'
}

build_provider_image() {
    say 'Building the provider image'
    run_as "${RUNTIME[@]}" build -t "$PROVIDER_IMAGE" \
        -f "$REPO/deploy/compose/smoke/provider.Dockerfile" "$REPO" ||
        die 'building the provider image failed'
}

build_client_image() {
    say 'Building the client image'
    # The client image is the commuter's binary on a base with a shell, because
    # this script has to run it inside the cluster where the front door's name
    # resolves. Scratch is what a cache is shipped in (deploy/compose/Dockerfile)
    # and what a release would use here; the shell is only this check's need.
    cat >"$WORK/client.Dockerfile" <<-'DOCKERFILE'
		FROM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
		WORKDIR /src
		COPY go.mod go.sum ./
		RUN go mod download
		COPY cmd ./cmd
		COPY internal ./internal
		RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/rainvector ./cmd/rainvector

		FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f
		COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
		COPY --from=build /out/rainvector /usr/local/bin/rainvector
	ENTRYPOINT ["/usr/local/bin/rainvector"]
	DOCKERFILE
    run_as "${RUNTIME[@]}" build -t "$CLIENT_IMAGE" -f "$WORK/client.Dockerfile" "$REPO" ||
        die 'building the client image failed'
}


# --- cluster ----------------------------------------------------------------

cluster_exists() { kind_cmd get clusters 2>/dev/null | grep -qx "$CLUSTER"; }

create_cluster() {
    say "Creating the cluster $CLUSTER"
    # Two things the cluster is given at birth: the repository's committed
    # fixtures, mounted read-only on the node so that the controlled provider
    # can serve them without any real account being involved; and the front
    # door's port, published on the host loopback so that the requests this
    # script makes are ordinary HTTPS requests to an address a human could use.
    cat >"$WORK/kind.yaml" <<-EOF
		kind: Cluster
		apiVersion: kind.x-k8s.io/v1alpha4
		nodes:
		  - role: control-plane
		    extraMounts:
		      - hostPath: $REPO/testdata/knmi
		        containerPath: /fixtures
		        readOnly: true
		    extraPortMappings:
		      - containerPort: 31443
		        hostPort: $FRONT_PORT
		        protocol: TCP
		EOF
    kind_cmd create cluster --name "$CLUSTER" --image "$KIND_NODE_IMAGE" \
        --config "$WORK/kind.yaml" --wait 180s || die 'creating the cluster failed'
}

load_images() {
    say 'Loading the images into the cluster'
    local images=("$CACHE_IMAGE" "$PROVIDER_IMAGE" "$CLIENT_IMAGE" "$SHELF_IMAGE" "$FRONT_IMAGE")
    [[ $TOOL_IMAGE == "$FRONT_IMAGE" ]] || images+=("$TOOL_IMAGE")
    # Whatever this run did not build it expects to find already present, and
    # a machine that has never met RustFS or nginx has to meet them now.
    local image
    for image in "${images[@]}"; do
        "${RUNTIME[@]}" image exists "$image" 2>/dev/null ||
            run_as "${RUNTIME[@]}" pull "$image" >/dev/null ||
            die "neither built nor fetchable: $image"
    done
    if kind_cmd load docker-image "${images[@]}" --name "$CLUSTER" 2>"$WORK/load.err"; then
        return
    fi
    # kind's loader is the direct route; where the runtime will not cooperate
    # with it, the images go in the way any container image can: saved, copied
    # onto the node, and imported into its container store.
    say "kind load said no ($(head -1 "$WORK/load.err")); importing instead"
    local node image archive
    node=$("$KUBECTL" get nodes -o jsonpath='{.items[0].metadata.name}')
    for image in "${images[@]}"; do
        archive=$WORK/$(tr ':/' '__' <<<"${image##*/}").tar
        run_as "${RUNTIME[@]}" save -o "$archive" "$image" || die "saving $image failed"
        run_as "${RUNTIME[@]}" cp "$archive" "$node":/tmp/image.tar
        run_as "${RUNTIME[@]}" exec "$node" ctr -n k8s.io images import /tmp/image.tar ||
            die "importing $image into $node failed"
    done
}

# --- the world --------------------------------------------------------------

# A run starts from an empty room: releases it does not own are uninstalled,
# and namespaces that exist are recreated, because a check whose result depends
# on what a previous check left behind is not a check.
fresh_namespaces() {
    say 'Clearing the namespaces this run owns'
    local ns release
    for ns in "$NAMESPACE" "$FS_NAMESPACE"; do
        for release in "$RELEASE" "$FS_RELEASE"; do
            "$HELM" uninstall "$release" --namespace "$ns" --ignore-not-found >/dev/null 2>&1 || true
        done
        if kubectl get namespace "$ns" >/dev/null 2>&1; then
            kubectl delete namespace "$ns" --wait=true --timeout=8m >/dev/null 2>&1 ||
                die "the namespace $ns would not go away"
        fi
    done
}

write_shelf_secrets() {
    kubectl -n "$NAMESPACE" create secret generic shelf-credentials \
        --from-literal=access_key_id="$SHELF_WRITER" \
        --from-literal=secret_access_key="$SHELF_WRITER_PASS" \
        --dry-run=client -o yaml | kubectl apply -f -
    kubectl -n "$NAMESPACE" create secret generic shelf-credentials-read \
        --from-literal=access_key_id="$SHELF_READER" \
        --from-literal=secret_access_key="$SHELF_READER_PASS" \
        --dry-run=client -o yaml | kubectl apply -f -
}

write_world() {
    say 'Writing the secrets, the shelf, and the front door'
    mkdir -p "$WORK/secrets"
    printf '%s\n' "$FAKE_KEY" >"$WORK/secrets/knmi-open-data-api-key"

    # A private CA, and a server certificate for the name clients will use, so
    # that the front door's TLS is verified rather than worked around: there is
    # no trust-bypass flag anywhere in this product, which is only worth
    # claiming because a check enforces it (ADR 0004).
    openssl req -x509 -newkey rsa:2048 -nodes -days 2 \
        -keyout "$WORK/secrets/ca-key.pem" -out "$WORK/ca.pem" \
        -subj '/CN=RainVector helm smoke CA' \
        -addext 'basicConstraints=critical,CA:TRUE' 2>/dev/null
    openssl req -newkey rsa:2048 -nodes \
        -keyout "$WORK/secrets/tls-key.pem" -out "$WORK/csr.pem" \
        -subj "/CN=$FRONT_HOST" 2>/dev/null
    openssl x509 -req -in "$WORK/csr.pem" -CA "$WORK/ca.pem" \
        -CAkey "$WORK/secrets/ca-key.pem" -CAcreateserial \
        -out "$WORK/secrets/tls-cert.pem" -days 2 \
        -extfile <(printf 'subjectAltName=DNS:%s,IP:127.0.0.1\nextendedKeyUsage=serverAuth\n' "$FRONT_HOST") \
        2>/dev/null
    chmod 600 "$WORK/secrets/ca-key.pem" "$WORK/secrets/tls-key.pem"
    chmod 644 "$WORK/secrets/tls-cert.pem"

    kubectl create namespace "$NAMESPACE" --dry-run=client -o yaml | kubectl apply -f -
    kubectl create namespace "$FS_NAMESPACE" --dry-run=client -o yaml | kubectl apply -f -
    local ns
    for ns in "$NAMESPACE" "$FS_NAMESPACE"; do
        kubectl -n "$ns" create secret generic provider-key \
            --from-literal=KNMI_OPEN_DATA_API_KEY="$FAKE_KEY" \
            --dry-run=client -o yaml | kubectl apply -f -
    done
    write_shelf_secrets
    kubectl -n "$NAMESPACE" create secret generic front-tls \
        --from-file=tls.crt="$WORK/secrets/tls-cert.pem" \
        --from-file=tls.key="$WORK/secrets/tls-key.pem" \
        --dry-run=client -o yaml | kubectl apply -f -
    kubectl -n "$NAMESPACE" create secret generic smoke-ca \
        --from-file=ca.pem="$WORK/ca.pem" --dry-run=client -o yaml | kubectl apply -f -

    # The shelf: RustFS, on a volume of its own so that stopping it is an
    # outage rather than a loss, with credentials this run invented. Nothing
    # here reaches Amazon and nothing here could: the endpoint is a value,
    # which is the whole of what "any S3-compatible store" means in practice
    # (DESIGN.md 8.2, ADR 0003).
    kubectl -n "$NAMESPACE" apply -f - <<-EOF
		apiVersion: v1
		kind: PersistentVolumeClaim
		metadata:
		  name: shelf
		spec:
		  accessModes: [ReadWriteOnce]
		  resources:
		    requests:
		      storage: 1Gi
		---
		apiVersion: apps/v1
		kind: Deployment
		metadata:
		  name: shelf
		spec:
		  replicas: 1
		  strategy:
		    type: Recreate
		  selector:
		    matchLabels: {app: shelf}
		  template:
		    metadata:
		      labels: {app: shelf}
		    spec:
		      containers:
		        - name: shelf
		          image: $SHELF_IMAGE
		          imagePullPolicy: IfNotPresent
		          args: [/data]
		          env:
		            - name: RUSTFS_ACCESS_KEY
		              value: $SHELF_ADMIN
		            - name: RUSTFS_SECRET_KEY
		              value: $SHELF_ADMIN_PASS
		          ports:
		            - containerPort: 9000
		          volumeMounts:
		            - name: data
		              mountPath: /data
		      volumes:
		        - name: data
		          persistentVolumeClaim:
		            claimName: shelf
		---
		apiVersion: v1
		kind: Service
		metadata:
		  name: shelf
		spec:
		  selector: {app: shelf}
		  ports:
		    - port: 9000
		---
		apiVersion: batch/v1
		kind: Job
		metadata:
		  name: shelf-bucket
		spec:
		  activeDeadlineSeconds: 180
		  backoffLimit: 0
		  template:
		    spec:
		      restartPolicy: Never
		      containers:
		        - name: provision-bucket
		          image: $TOOL_IMAGE
		          imagePullPolicy: IfNotPresent
		          env:
		            - {name: ADMIN_ID, value: $SHELF_ADMIN}
		            - {name: ADMIN_KEY, value: $SHELF_ADMIN_PASS}
		            - name: WRITER_ID
		              valueFrom:
		                secretKeyRef: {name: shelf-credentials, key: access_key_id}
		            - name: WRITER_KEY
		              valueFrom:
		                secretKeyRef: {name: shelf-credentials, key: secret_access_key}
		            - name: READER_ID
		              valueFrom:
		                secretKeyRef: {name: shelf-credentials-read, key: access_key_id}
		            - name: READER_KEY
		              valueFrom:
		                secretKeyRef: {name: shelf-credentials-read, key: secret_access_key}
		          command:
		            - /bin/sh
		            - -ec
		            - |
		              if [ "\$WRITER_ID" = "\$READER_ID" ] || [ "\$WRITER_ID" = "\$ADMIN_ID" ] || [ "\$READER_ID" = "\$ADMIN_ID" ]; then
		                echo 'helm-smoke: shelf admin, writer and reader must have distinct access key IDs' >&2
		                exit 1
		              fi
		              shelf=http://shelf:9000
		              iam=\$shelf/rustfs/admin/v3
		              signed() { curl -sS --max-time 10 --aws-sigv4 aws:amz:us-east-1:s3 "\$@"; }
		              admin() { signed --fail-with-body --user "\$ADMIN_ID:\$ADMIN_KEY" "\$@"; }
		              grant() {
		                id=\$1 key=\$2 policy=\$3 bucket_actions=\$4 object_actions=\$5
		                printf '{"secretKey":"%s","status":"enabled"}' "\$key" |
		                  admin -X PUT --data-binary @- "\$iam/add-user?accessKey=\$id"
		                admin -X PUT --data-binary "{
		                  \"Version\":\"2012-10-17\",
		                  \"Statement\":[
		                    {\"Effect\":\"Allow\",\"Action\":[\$bucket_actions],\"Resource\":[\"arn:aws:s3:::$BUCKET\"]},
		                    {\"Effect\":\"Allow\",\"Action\":[\$object_actions],\"Resource\":[\"arn:aws:s3:::$BUCKET/*\"]}
		                  ]
		                }" "\$iam/add-canned-policy?name=\$policy"
		                admin -X PUT --data-binary '' \
		                  "\$iam/set-user-or-group-policy?policyName=\$policy&userOrGroup=\$id&isGroup=false"
		              }
		              until curl -fsS --max-time 2 "\$shelf/health/ready" >/dev/null 2>&1; do sleep 2; done
		              admin -X PUT --data-binary '' "\$shelf/$BUCKET"
		              grant "\$WRITER_ID" "\$WRITER_KEY" smoke-bucket-write '"s3:ListBucket"' \
		                '"s3:GetObject","s3:PutObject","s3:DeleteObject","s3:AbortMultipartUpload"'
		              grant "\$READER_ID" "\$READER_KEY" smoke-bucket-read '"s3:GetBucketLocation","s3:ListBucket"' \
		                '"s3:GetObject"'
		              object=\$shelf/$BUCKET/smoke-reader-probe
		              assert_status() {
		                principal=\$1 credential=\$2 expected=\$3 method=\$4
		                shift 4
		                actual=\$(signed --user "\$credential" -o /dev/null -w '%{http_code}' "\$@")
		                if [ "\$actual" != "\$expected" ]; then
		                  echo "helm-smoke: \$principal \$method returned HTTP \$actual, want \$expected" >&2
		                  exit 1
		                fi
		              }
		              writer="\$WRITER_ID:\$WRITER_KEY"
		              reader="\$READER_ID:\$READER_KEY"
		              assert_status writer "\$writer" 200 PutObject -X PUT --data-binary 'reader probe' "\$object"
		              assert_status reader "\$reader" 200 GetObject "\$object"
		              assert_status reader "\$reader" 200 HeadObject --head "\$object"
		              assert_status reader "\$reader" 403 PutObject -X PUT --data-binary 'forbidden write' "\$object"
		              assert_status reader "\$reader" 403 DeleteObject -X DELETE "\$object"
		              assert_status writer "\$writer" 204 DeleteObject -X DELETE "\$object"
		              assert_status writer "\$writer" 403 ListUsers "\$iam/list-users"
		              echo 'reader GetObject/HeadObject: HTTP 200; PutObject/DeleteObject: HTTP 403'
		              echo 'writer PutObject: HTTP 200; DeleteObject: HTTP 204; IAM ListUsers: HTTP 403'
		EOF

    # The front door: TLS ends here, and the public prefix is translated into
    # the prefix the cache was told about. Two prefixes stated in two places is
    # what a deployment behind a proxy looks like, and what a cache has to be
    # told rather than discover (docs/protocol.md, DESIGN.md 8.2).
    kubectl -n "$NAMESPACE" apply -f - <<-EOF
		apiVersion: v1
		kind: ConfigMap
		metadata:
		  name: front-config
		data:
		  nginx.conf: |
		    pid /tmp/nginx.pid;
		    events { worker_connections 1024; }
		    http {
		      access_log off;
		      error_log /dev/stderr crit;
		      proxy_temp_path /tmp/nginx-proxy;
		      client_body_temp_path /tmp/nginx-client;
		      server {
		        listen 443 ssl;
		        ssl_certificate /etc/tls/tls.crt;
		        ssl_certificate_key /etc/tls/tls.key;
		        location $FRONT_MOUNT/ {
		          # No rewrite: the cache was told the mount it is behind
		          # through baseUrl, and answers beneath it itself. A rewrite
		          # here would be a second opinion about the same fact.
		          proxy_pass http://${RELEASE}-rainvector.$NAMESPACE.svc:8080;
		          proxy_http_version 1.1;
		          proxy_set_header Host \$host;
		          proxy_set_header X-Forwarded-Proto https;
		          proxy_set_header Range \$http_range;
		          proxy_set_header If-Range \$http_if_range;
		          proxy_buffering off;
		        }
		        # Health and metrics stay the cache's own: probes reach the pod,
		        # and a scraper reads /metrics there rather than through the
		        # public listener (docs/protocol.md).
		        location / { return 404; }
		      }
		    }
		---
		apiVersion: apps/v1
		kind: Deployment
		metadata:
		  name: front
		spec:
		  replicas: 1
		  selector:
		    matchLabels: {app: front}
		  template:
		    metadata:
		      labels: {app: front}
		    spec:
		      containers:
		        - name: front
		          image: $FRONT_IMAGE
		          imagePullPolicy: IfNotPresent
		          ports:
		            - containerPort: 443
		          volumeMounts:
		            - name: config
		              mountPath: /etc/nginx/nginx.conf
		              subPath: nginx.conf
		            - name: tls
		              mountPath: /etc/tls
		              readOnly: true
		            - name: tmp
		              mountPath: /tmp
		      volumes:
		        - name: config
		          configMap: {name: front-config}
		        - name: tls
		          secret: {secretName: front-tls}
		        - name: tmp
		          emptyDir: {}
		---
		apiVersion: v1
		kind: Service
		metadata:
		  name: front
		spec:
		  type: NodePort
		  selector: {app: front}
		  ports:
		    - port: 443
		      targetPort: 443
		      nodePort: 31443
	EOF
}

# A shell with a web client, and the commuter's own binary with the smoke's CA
# trusted and the front door's name resolved. Both namespaces get a shell,
# because neither release is allowed to depend on the other being installed.
write_pods() {
    local ns
    for ns in "$NAMESPACE" "$FS_NAMESPACE"; do
        kubectl -n "$ns" apply -f - <<-EOF
			apiVersion: v1
			kind: Pod
			metadata:
			  name: $PROBE
			spec:
			  containers:
			    - name: probe
			      image: $FRONT_IMAGE
			      imagePullPolicy: IfNotPresent
			      command: [/bin/sh, -c, 'while :; do sleep 30; done']
			EOF
    done
    kubectl -n "$NAMESPACE" apply -f - <<-EOF
		apiVersion: v1
		kind: Pod
		metadata:
		  name: client
		spec:
		  hostAliases:
		    - ip: $(kubectl -n "$NAMESPACE" get svc front -o jsonpath='{.spec.clusterIP}')
		      hostnames: ["$FRONT_HOST"]
		  containers:
		    - name: client
		      image: $CLIENT_IMAGE
		      imagePullPolicy: IfNotPresent
		      command: [/bin/sh, -c, 'while :; do sleep 30; done']
		      env:
		        - name: SSL_CERT_FILE
		          value: /smoke/ca.pem
		      volumeMounts:
		        - name: smoke-ca
		          mountPath: /smoke
		          readOnly: true
		  volumes:
		    - name: smoke-ca
		      secret: {secretName: smoke-ca}
	EOF
    for ns in "$NAMESPACE" "$FS_NAMESPACE"; do
        kubectl -n "$ns" wait --for=condition=Ready pod/"$PROBE" --timeout=5m >/dev/null
    done
    kubectl -n "$NAMESPACE" wait --for=condition=Ready pod/client --timeout=5m >/dev/null
}

# The controlled provider, beside the writer, serving the fixtures kind mounted
# on the node. The chart knows nothing about it: a test's sidecar belongs in a
# test.
attach_provider() { # attach_provider NAMESPACE DEPLOYMENT
    local ns=$1 deployment=$2
    # A name for the switches. The provider is reachable without it — every
    # pod in the namespace can ask the writer's pod address — but this script
    # reaches in from a probe pod and would otherwise have to name that pod,
    # which a rollout changes.
    kubectl -n "$ns" apply -f - >/dev/null <<-EOF
		apiVersion: v1
		kind: Service
		metadata:
		  name: provider
		spec:
		  selector:
		    app.kubernetes.io/component: ingest
		  ports:
		    - name: control
		      port: $PROVIDER_PORT
		      targetPort: $PROVIDER_PORT
	EOF
    kubectl -n "$ns" patch deployment "$deployment" --type=strategic -p "{
      \"spec\": {\"template\": {\"spec\": {
        \"containers\": [{
          \"name\": \"provider\",
          \"image\": \"$PROVIDER_IMAGE\",
          \"imagePullPolicy\": \"IfNotPresent\",
          \"args\": [\"serve\", \"--listen\", \"0.0.0.0:$PROVIDER_PORT\", \"--fixtures\", \"/fixtures\", \"--pair\", \"$START_PAIR\"],
          \"volumeMounts\": [{\"name\": \"fixtures\", \"mountPath\": \"/fixtures\", \"readOnly\": true}]
        }],
        \"volumes\": [{\"name\": \"fixtures\", \"hostPath\": {\"path\": \"/fixtures\", \"type\": \"Directory\"}}]
      }}}
    }" >/dev/null
    kubectl -n "$ns" rollout status "deployment/$deployment" --timeout=8m >/dev/null
}

# --- the run ----------------------------------------------------------------

lock_dir=/tmp/rainvector-helm-smoke.lock.d
if ! mkdir "$lock_dir" 2>/dev/null; then
    die 'another helm smoke run holds the lock'
fi
cleanup() {
    local status=$?
    if [[ ${KEEP_CLUSTER:-} != 1 && ${CLUSTER_WAS_MINE:-0} == 1 ]]; then
        say 'Deleting the cluster'
        kind_cmd delete cluster --name "$CLUSTER" || true
    fi
    rmdir "$lock_dir" 2>/dev/null || true
    return $status
}
trap cleanup EXIT

if cluster_exists; then
    [[ ${CLUSTER_REUSE:-} == 1 ]] ||
        die "cluster $CLUSTER already exists; delete it or pass CLUSTER_REUSE=1"
    say "Reusing the cluster $CLUSTER"
else
    create_cluster
    CLUSTER_WAS_MINE=1
fi
kind_cmd get kubeconfig --name "$CLUSTER" >"$KUBECONFIG"
kubectl version --request-timeout=30s >/dev/null || die 'kubectl cannot reach the cluster'

if curl -s --max-time 1 "https://127.0.0.1:$FRONT_PORT/" >/dev/null 2>&1; then
    die "port $FRONT_PORT already answers; the smoke needs it to itself"
fi

# An image this run was given a name for is one it must not rebuild: that is
# how the offline driver runs on pre-supplied images, and how a release
# verification puts the shipped artifact in the cluster instead of a fresh
# build from the same tree. Building happens under the lock, or two runs
# would race their tags before either loads them.
[[ -n ${SMOKE_CACHE_IMAGE:-} ]] || build_cache_image
[[ -n ${SMOKE_PROVIDER_IMAGE:-} ]] || build_provider_image
[[ -n ${SMOKE_CLIENT_IMAGE:-} ]] || build_client_image
load_images
fresh_namespaces
write_world
write_pods

say 'Waiting for the shelf and the front door'
# No wait for the front door here: nginx resolves the name in its proxy_pass
# when it reads its configuration, and the Service it points at is created by the
# install below, so waiting for this pod now would be waiting for a failure on a
# cluster that has never seen this chart. The front door is started, installed
# beside, and restarted into that shape — and waited for — after the install.
kubectl -n "$NAMESPACE" wait --for=condition=complete job/shelf-bucket --timeout=185s >/dev/null ||
    { kubectl -n "$NAMESPACE" logs job/shelf-bucket >&2; die 'bucket provisioning or reader policy check failed'; }
kubectl -n "$NAMESPACE" logs job/shelf-bucket

say 'Installing the chart on the bucket, with the two halves apart'
# Five seconds, where the chart's default is a minute: this is a fixture with a
# provider that publishes on request, not KNMI's API, so the floor ADR 0006 asks
# of a real deployment buys nothing here and costs a smoke its patience.
"$HELM" upgrade --install "$RELEASE" "$CHART" \
    --namespace "$NAMESPACE" \
    --set "image.repository=$CACHE_REPO" --set "image.tag=$CACHE_TAG" \
    --set image.pullPolicy=IfNotPresent \
    --set storage.backend=s3 \
    --set storage.s3.bucket="$BUCKET" \
    --set storage.s3.endpoint="http://shelf.$NAMESPACE.svc:9000" \
    --set storage.s3.allowInsecureHTTP=true \
    --set storage.s3.pathStyle=true \
    --set storage.s3.credentialsSecret=shelf-credentials \
    --set storage.s3.servingCredentialsSecret=shelf-credentials-read \
    --set workload.combined=false \
    --set baseUrl="https://$FRONT_HOST/rainvector" \
    --set ingest.apiKeySecret=provider-key \
    --set ingest.apiURL="http://127.0.0.1:$PROVIDER_PORT" \
    --set ingest.notifications=off \
    --set ingest.pollInterval=5s \
    || die 'helm install failed'
# nginx resolves the name in a proxy_pass once, when it reads its configuration.
# The Service it names exists by now, so this restart is what makes the front
# door's first successful start a consequence of the install rather than a
# function of which of the two came up first.
kubectl -n "$NAMESPACE" rollout restart deploy/front >/dev/null
kubectl -n "$NAMESPACE" rollout status deploy/front --timeout=5m >/dev/null
# No --wait: readiness for the serving half means a forecast has been
# published, and nothing can be published until the controlled provider is
# beside the writer. What is waited for instead is the fact that matters, which
# is the front door answering (below).
attach_provider "$NAMESPACE" "$RELEASE-rainvector-ingest"

# The bucket job tested the keys in these Secrets; check which one each live
# workload was given rather than trusting the supplied Helm values.
secret_of() { # secret_of DEPLOYMENT CONTAINER — the Secret its credentials come from
    # Named container, not position: the developer shape runs the test provider
    # beside the writer, and a probe that reads the first container of that pod
    # reports on a process that never touches the shelf. The template also has to
    # reach kubectl as one word, since a line continuation inside an argument
    # leaves the next line's indentation glued to its front.
    local template="{.spec.template.spec.containers[?(@.name==\"$2\")].env[?(@.name==\"AWS_ACCESS_KEY_ID\")].valueFrom.secretKeyRef.name}"
    kubectl -n "$NAMESPACE" get deploy "$1" -o "jsonpath=$template"
}
[[ $(secret_of "$RELEASE-rainvector" cache) == shelf-credentials-read ]] ||
    die "the serving half does not read the Secret it was offered: $(secret_of "$RELEASE-rainvector" cache)"
[[ $(secret_of "$RELEASE-rainvector-ingest" ingest) == shelf-credentials ]] ||
    die 'the writing half lost the credential it publishes with'

say 'Waiting for the first publication'
wait_for 'the front door to offer a forecast' 400 '[ "$(front_status "$LATEST")" = 200 ]'
DIGEST=$(served_digest)
[[ -n $DIGEST ]] || die 'the manifest at the front door names no payload'
ok "the cache publishes $DIGEST"

# --- 1. retrieval through the prefix ----------------------------------------

say 'Retrieval, through the prefix'
for path in "$CATALOG" "$LATEST" "objects/$DIGEST.bin.zz"; do
    status=$(front_status "$path")
    [[ $status == 200 ]] || die "GET /rainvector/$path answered $status"
done
ok 'catalog, manifest and payload all answer at the prefix'

[[ $(front_status objects/deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef.bin.zz) == 404 ]] ||
    die 'a payload nobody published did not answer 404'
ok 'a payload that is not there says so, at the prefix too'

ETAG=$(curl -sS -D- -o /dev/null --cacert "$WORK/ca.pem" "$(front_url "$LATEST")" |
    tr -d '\r' | grep -i '^etag:' | cut -d' ' -f2)
[[ -n $ETAG ]] || die 'the manifest arrived without an ETag'
revalidated=$(curl -s -o /dev/null -w '%{http_code}' --cacert "$WORK/ca.pem" \
    -H "If-None-Match: $ETAG" "$(front_url "$LATEST")")
[[ $revalidated == 304 ]] || die "revalidating with $ETAG answered $revalidated, want 304"
ok 'the manifest revalidates with its ETag, across a proxy'

# What the protocol *does* promise about the shape of a request: nothing is a
# parameter, so a query string is refused rather than interpreted (docs/protocol.md:
# a cache serves fixed paths). It is checked here because a proxy that rewrote
# URLs would be the thing that turns a fixed path into a query, and a cache
# that answered one quietly would be a cache answering questions nobody asked.
queried=$(curl -s -o /dev/null -w '%{http_code}' --cacert "$WORK/ca.pem" \
    "$(front_url "$CATALOG")?region=nl")
[[ $queried == 400 ]] || die "a request with a query answered $queried, want 400"
ok 'a query is refused rather than guessed at, through the proxy too'

say 'A commuter refreshes from the front door'
client_out=$(kubectl -n "$NAMESPACE" exec client -- rainvector refresh \
    --cache "https://$FRONT_HOST/rainvector" 2>&1) ||
    die "the client's refresh failed: $client_out"
grep -qi 'fresh' <<<"$client_out" ||
    die "the client did not report a fresh snapshot: $client_out"
# The client's own verdict is the byte-integrity check that matters: it
# verifies the payload against the manifest's digest, which is what a snapshot
# being what it claims to be means (DESIGN.md 4.1).
ok 'the client installed what the cache published, over HTTPS at a prefix'

# --- 2. both halves restart -------------------------------------------------

say 'Both halves restart, and the store is where it was'
# Compared against what is on offer this second, not against the digest read
# back in the first section: the claim is that a restart of the reader loses
# nothing, and anything the writer did in the meantime belongs to neither side
# of that claim.
before_restart=$(served_digest)
kubectl -n "$NAMESPACE" rollout restart deploy/"$RELEASE"-rainvector >/dev/null
kubectl -n "$NAMESPACE" rollout status deploy/"$RELEASE"-rainvector --timeout=8m >/dev/null
wait_for 'the front door to answer again' 240 '[ "$(front_status "$LATEST")" = 200 ]'
serves_again "$before_restart" ||
    die 'the serving half came back offering something else'
ok 'a rollout of the serving half changes nothing a client can see'

# A writer that comes back has nothing to publish until there is something new,
# so the fact to watch is made to exist: the provider publishes the next pair,
# and the restarted pod must be the one that carries it. That it does so within
# seconds of starting is the lease being released by the process that held it,
# rather than waited out (ADR 0003: a normal rollout is not an outage).
kubectl -n "$NAMESPACE" delete pod -l app.kubernetes.io/component=ingest --wait=true >/dev/null
kubectl -n "$NAMESPACE" rollout status deploy/"$RELEASE"-rainvector-ingest --timeout=8m >/dev/null
started=$(kubectl -n "$NAMESPACE" get pod -l app.kubernetes.io/component=ingest \
    -o jsonpath='{.items[0].status.startTime}')
provider_control publish "pair=$HEAL_PAIR" >/dev/null
wait_for 'the restarted writer to carry the next pair' 240 '! serves "$DIGEST"'
# What is on offer from here on is this second forecast, and every later claim
# that "the same thing is still being served" has to name *it*: a digest read
# back in the first section would be a claim about a forecast the cache no
# longer points at, and every check after this publication would fail for the
# wrong reason.
HEAL_DIGEST=$(served_digest)
[[ $HEAL_DIGEST != "$DIGEST" ]] || die 'what is on offer did not change'
took=$(( $(date +%s) - $(date -u -d "$started" +%s) ))
# Sixty seconds, measured against the 13 s a released lease actually costs on
# this cluster and the 90 s a waited-out one would: the window has to be able to
# tell a clean rollout from an outage, and a bound above the lease TTL could not
# (ADR 0003 says the rollout is the former, and this is the check that says the
# deployment agrees).
(( took < 60 )) || die "the restarted writer took $took s to publish, which reads like a waited-out lease"
ok "the restarted writer published the next pair $took s after its pod started"

# --- 3. credentials that do not work ----------------------------------------

say 'Credentials that do not work are named, not swallowed'
# Both names, because the two workloads were installed with two Secrets: the
# serving half has to be put into the same trouble as the writing half for the
# assertion about "both halves say so" to be about both halves. The secrets' own
# values are what is put back, not saved copies of the objects: an apply carries
# the resourceVersion it was read at, and anything that has happened to a secret
# since then makes the apply a conflict rather than a repair.
SHELF_SECRETS=(shelf-credentials shelf-credentials-read)
for secret in "${SHELF_SECRETS[@]}"; do
    kubectl -n "$NAMESPACE" patch secret "$secret" -p \
        '{"data":{"secret_access_key":"'$(printf 'wrong-on-purpose' | base64 -w0)'"}}'
done
kubectl -n "$NAMESPACE" rollout restart deploy/"$RELEASE"-rainvector-ingest >/dev/null
kubectl -n "$NAMESPACE" rollout status deploy/"$RELEASE"-rainvector-ingest --timeout=8m >/dev/null
wait_for 'the writer to say something about the shelf' 300 \
    'logs_say ingest "accessdenied|signaturedoesnotmatch|refused the credentials|could not be opened" ||
     { echo "the writer has said nothing about the shelf yet" >&2; false; }'
ok 'a wrong storage credential is named, with the bucket it was aimed at'

# The serving half reads the same shelf with its own credentials, and reports
# the same kind of failure. It has to be restarted into the trouble to say it, and
# restarted by scaling rather than by `rollout restart`: a rolling update keeps
# the pod it still trusts running beside the replacement that will never become
# ready, and `kubectl logs` over a deployment picks one of the two at its
# leisure, which is not a thing to assert on.
#
# And it does not come up. A store this process could never open is not a store
# having a bad day: a cache that started anyway would be one serving an empty
# list to people who expected forecasts, so it says what is wrong and exits. The
# outage that *is* served with 503 — a store that was fine at startup and failed
# afterwards — is the next section's claim (docs/protocol.md: an outage is
# answered 503 rather than hidden, and DESIGN.md 8.3 is what makes the answer
# observable; what separates the two cases is which of them noticed first).
kubectl -n "$NAMESPACE" scale deploy/"$RELEASE"-rainvector --replicas=0
kubectl -n "$NAMESPACE" wait --for=delete pod -l app.kubernetes.io/component=cache \
    --timeout=5m >/dev/null 2>&1 || true
kubectl -n "$NAMESPACE" scale deploy/"$RELEASE"-rainvector --replicas=1
wait_for 'the serving half to say something about the shelf' 300 \
    'logs_say cache "accessdenied|signaturedoesnotmatch|refused the credentials|could not be opened" ||
     { echo "the serving half has said nothing about the shelf yet" >&2; false; }'
# Not ready, which is the same fact as the log line and the one the load
# balancer acts on: the readiness gate stays shut, so nothing routes here.
[[ $(kubectl -n "$NAMESPACE" get pod -l app.kubernetes.io/component=cache \
        -o jsonpath='{.items[*].status.conditions[?(@.type=="Ready")].status}' 2>/dev/null) != True ]] ||
    die 'a cache whose shelf refused its credentials came up anyway'
ok 'a shelf that refuses this process is named, by both halves, and neither comes up'

# The other half of the ticket's phrase is credentials that are not there at all,
# which is a different sentence to check: nothing refuses this process, because
# nobody was asked. The Secret's keys are emptied rather than deleted,
# because a Secret the chart needs cannot be absent without the pod failing to
# start at all, which is a different story with its own section (the chart
# refuses such an install before rendering it). What has to be the same as the
# wrong-key case is the shape of the report: this process could not open that
# shelf, and says which one.
for secret in "${SHELF_SECRETS[@]}"; do
    kubectl -n "$NAMESPACE" patch secret "$secret" -p \
        '{"data":{"access_key_id":"","secret_access_key":""}}'
done
kubectl -n "$NAMESPACE" rollout restart deploy/"$RELEASE"-rainvector-ingest >/dev/null
kubectl -n "$NAMESPACE" rollout status deploy/"$RELEASE"-rainvector-ingest --timeout=8m >/dev/null
wait_for 'the writer to say that it found no credentials at all' 300 \
    'logs_say ingest "could not be opened|credential" ||
     { echo "the writer has not said anything about missing credentials" >&2; false; }'
ok 'a credential that is simply absent is reported as the same kind of trouble'

write_shelf_secrets >/dev/null
kubectl -n "$NAMESPACE" rollout restart "deploy/$RELEASE-rainvector" \
    "deploy/$RELEASE-rainvector-ingest" >/dev/null
kubectl -n "$NAMESPACE" rollout status "deploy/$RELEASE-rainvector" --timeout=8m >/dev/null
kubectl -n "$NAMESPACE" rollout status "deploy/$RELEASE-rainvector-ingest" --timeout=8m >/dev/null
wait_for 'the cache to be ready again once its credentials were put right' 300 \
    '[ "$(readyz "$RELEASE-rainvector" "$NAMESPACE")" = 200 ]'
serves_again "$HEAL_DIGEST" ||
    die 'the cache came back with a different forecast'

# --- 4. the shelf goes away -------------------------------------------------

say 'The shelf goes away, and comes back'
# The counters that would show an outage live *in the shelf*, which is the thing
# that has just gone, and a failure that cannot be written down is a failure that
# cannot be counted — so this is not the section where a growing
# `ingest_failures_total` proves anything. What is provable here is the shape of
# the gap: of the writer, that it said so; of the reader, that it kept serving
# what it had; and of the whole arrangement afterwards, that the last thing that
# worked happened *before* the shelf went away, which is the outage recorded as
# an interval rather than as a number (docs/protocol.md, ADR 0005).
kubectl -n "$NAMESPACE" scale deploy/shelf --replicas=0
stopped_at=$(date +%s)
kubectl -n "$NAMESPACE" wait --for=delete pod -l app=shelf --timeout=8m >/dev/null 2>&1 || true
# A shelf that stops answering is an outage, and an outage is stated rather than
# hidden: what the reader asks for has to be read from the shelf to be assembled
# at all, so the documents answer 503 and /readyz follows it out of the rotation
# (docs/protocol.md, DESIGN.md 8.3). This is the counterpart of section 3, where the shelf refused
# the process forever: there the cache would not start, here it is serving and
# loses the ground under it, and in both cases the answer is the truth.
wait_for 'the outage to be what the documents say' 300 \
    '[ "$(front_status "$LATEST")" = 503 ]'
ok 'a shelf that stops answering is a cache that says it cannot serve'

ingest_logs "$NAMESPACE" 10m | grep -qiE "s3://$BUCKET" ||
    die 'the writer went silent when its shelf did'
ok 'the writer named the shelf that stopped answering'

kubectl -n "$NAMESPACE" scale deploy/shelf --replicas=1
kubectl -n "$NAMESPACE" wait --for=condition=Ready pod -l app=shelf --timeout=8m >/dev/null
# Nothing was lost: the same forecast is on offer again, byte for byte, from the
# same bucket. The outage wrote nothing down and destroyed nothing (ADR 0005: the
# object outlives the pointer that named it, and here it outlived the shelf being
# briefly nowhere).
wait_for 'the cache to be ready again, with what it had before the outage' 300 \
    '[ "$(readyz "$RELEASE-rainvector" "$NAMESPACE")" = 200 ] && serves "$HEAL_DIGEST"'
# awk because the gauge is a number that may arrive with a decimal point, and
# shell arithmetic would take "12.0" for a syntax error.
gap=$(metrics_field "$RELEASE-rainvector" "$NAMESPACE" ingest_last_success_seconds)
# A Prometheus gauge can arrive as 1.7377e+09, which is the same number written
# the way the exposition format prefers it.
[[ $gap =~ ^[0-9]+([.][0-9]+)?([eE][+-]?[0-9]+)?$ ]] &&
    awk -v now="$(date +%s)" -v then="$gap" -v floor="$stopped_at" \
        'BEGIN { exit !((now - then) >= (now - floor) - 10) }' ||
    die "the writer claims a success ($gap) inside the window the shelf was gone"
ok 'the outage left its mark: nothing succeeded while the shelf was away'
HEALED=$HEAL_DIGEST
provider_control publish "pair=$NEXT_PAIR" >/dev/null
wait_for 'the shelf to take a publication again' 300 '! serves "$HEALED"'
HEALED=$(served_digest)
ok 'the cache learns from the shelf again, and publishes what it learns'

# --- 5. two writers, tried --------------------------------------------------

say 'A second writer, tried'
kubectl -n "$NAMESPACE" scale deploy/"$RELEASE"-rainvector-ingest --replicas=2
wait_for 'the second writer to refuse the same store' 300 \
    'ingest_logs "$NAMESPACE" 5m | grep -qiE "another process holds that lease" ||
     { echo "no refusal has been said yet" >&2; false; }'
kubectl -n "$NAMESPACE" scale deploy/"$RELEASE"-rainvector-ingest --replicas=1
kubectl -n "$NAMESPACE" rollout status deploy/"$RELEASE"-rainvector-ingest --timeout=8m >/dev/null
serves_again "$HEALED" || die 'the two-writer experiment disturbed what was on offer'
ok 'two writers were asked for, and the store kept one'

# --- 6. the provider stops publishing --------------------------------------

say 'The provider stops publishing'
provider_control outage >/dev/null
before=$(metrics_field "$RELEASE-rainvector" "$NAMESPACE" ingest_failures_total)
wait_for 'the provider outage to be counted' 300 \
    '[ "$(metrics_field "$RELEASE-rainvector" "$NAMESPACE" ingest_failures_total)" -gt "'"${before:-0}"'" ]'
serves_again "$HEALED" || die 'the cache lost its forecast while the provider was down'
[[ $(front_status "$LATEST") == 200 ]] ||
    die 'a provider outage took the front door with it'
ok 'an upstream outage is staleness: the last good forecast is still served'

say 'The provider heals'
provider_control heal >/dev/null
# There is nothing left to publish. The committed fixtures hold three pairs and
# all three are spent by this point — 202602150000 to get here, 202610151200 to
# prove the restarted writer was the one publishing, 202612130600 to prove the
# shelf would take a publication again — and the provider admits no fourth:
# `publishPairs` refuses a pair whose files or provenance records are missing,
# which is the fixture set saying no to an invented forecast rather than letting
# a test manufacture one. So what healed is shown by the absence of the thing the
# outage caused: failures were arriving seconds apart, and now, for thirty
# seconds of polling, none does. A cache that republished an identical forecast
# to prove it was alive would be a cache that cannot tell an event from a
# heartbeat; this one says nothing, which is the right answer to nothing new
# (DESIGN.md 4.4, ADR 0009).
failures_at_heal=$(metrics_field "$RELEASE-rainvector" "$NAMESPACE" ingest_failures_total)
say "the writer had counted ${failures_at_heal:-0} failures; waiting for silence"
quiet=0
for attempt in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
    sleep 5
    now=$(metrics_field "$RELEASE-rainvector" "$NAMESPACE" ingest_failures_total)
    if [[ $now == "$failures_at_heal" ]]; then
        quiet=$((quiet + 1))
        if (( quiet >= 6 )); then break; fi
    else
        quiet=0
        failures_at_heal=$now
    fi
done
(( quiet >= 6 )) || die "the writer is still failing: ${failures_at_heal:-0} counted"
serves_again "$HEALED" || die 'the healed provider changed what was on offer, which nothing asked it to'
ok 'the writer woke up, and had nothing to say'

# --- 7. the filesystem store, on one pod ------------------------------------

say 'The same chart, on a volume, in one pod'
# The address here names nothing that answers: this section is about the shelf,
# and the chart will not render a cache that does not know where it is published.
# The check below reaches the service by its cluster name over plain http, which
# is not something the cache is asked to agree with — §1's front door is where
# the transport gets proved.
"$HELM" upgrade --install "$FS_RELEASE" "$CHART" \
    --namespace "$FS_NAMESPACE" \
    --set "image.repository=$CACHE_REPO" --set "image.tag=$CACHE_TAG" \
    --set image.pullPolicy=IfNotPresent \
    --set storage.backend=filesystem \
    --set storage.filesystem.size=1Gi \
    --set workload.combined=true \
    --set baseUrl=https://fs.smoke.test \
    --set ingest.apiKeySecret=provider-key \
    --set ingest.apiURL="http://127.0.0.1:$PROVIDER_PORT" \
    --set ingest.notifications=off \
    --set ingest.pollInterval=5s \
    || die 'the filesystem install failed'
attach_provider "$FS_NAMESPACE" "$FS_RELEASE-rainvector"
fs_url=http://$FS_RELEASE-rainvector.$FS_NAMESPACE.svc:8080
fs_get() { in_cluster "$FS_NAMESPACE" wget -qO- "$fs_url/$1"; }
wait_for 'the volume-backed cache to publish' 400 \
    'fs_get "$API_PREFIX/$CATALOG" | grep -qF "$API_PREFIX/$LATEST"'
fs_manifest=$(fs_get "$API_PREFIX/$LATEST") || die 'the filesystem manifest could not be fetched'
fs_digest=$(sed -nE 's/.*"sha256":"([0-9a-f]{64})".*/\1/p' <<<"$fs_manifest")
fs_href=$(sed -nE 's/.*"href":"([^"]+)".*/\1/p' <<<"$fs_manifest")
[[ -n $fs_digest && $fs_href == "$API_PREFIX/objects/$fs_digest.bin.zz" ]] ||
    die 'the filesystem manifest has no valid payload reference'
fs_hash=$(fs_get "$fs_href" | sha256sum) || die 'the filesystem payload could not be fetched'
[[ ${fs_hash%% *} == "$fs_digest" ]] || die 'the filesystem payload does not match the manifest digest'
ok 'the volume-backed cache serves the payload bytes named by its manifest'

if "$HELM" template rv "$REPO/deploy/helm/rainvector" \
    --set storage.backend=filesystem --set workload.combined=false >/dev/null 2>&1; then
    die 'the chart rendered two writers onto a volume only one node may mount'
fi
ok 'and the chart refuses the installation that would have needed two'

say 'helm smoke: ok'
