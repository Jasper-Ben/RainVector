<!-- SPDX-License-Identifier: MIT -->

# A RainVector cache on Kubernetes

The same cache as `deploy/compose`, deployed as pods: one program that
publishes and serves a region's forecast, a writer that talks to the
provider and a server that answers readers, coordinated by a lease inside
the store rather than by anything the cluster offers (ADR 0003). No CRD, no
operator, no RBAC, no ServiceAccount token the cache reads — a cache has no
use for the Kubernetes API. What Kubernetes adds is the front door (an
Ingress instead of the compose proxy container), replicas for the serving
half, and rollouts.

Two questions are configured separately, because the product keeps them
separate: **where the workloads run** and **where the forecasts live**.

|                     | store: `filesystem` (a volume)      | store: `s3` (a bucket)                       |
| ------------------- | ----------------------------------- | -------------------------------------------- |
| one pod, both halves | `workload.combined: true` — avoids a `ReadWriteMany` driver | permitted, and worth nothing here: no volume is involved either way, and the pod rolls as `Recreate`, so an ingest restart interrupts serving |
| two Deployments      | needs `ReadWriteMany` in `storage.filesystem.accessModes` | `workload.combined: false` — the shape a bucket cache runs |

## What the installation asks for

Least privilege here is a short list, because a cache needs almost nothing from
Kubernetes and a little from the shelf:

- **Nothing from the API server.** The chart creates no Role and no
  RoleBinding, and its ServiceAccount sets `automountServiceAccountToken: false`
  — no process in these pods holds a credential for this cluster, so there is no
  token in them to leak and nothing this deployment can do to the cluster beyond
  what `kubectl` does on your side.
- **The Secrets it is pointed at, which it never creates**: the provider key
  (writing half only), and the storage credentials. Values carry their names,
  never their contents. The serving half can be pointed at a *different*
  credentials Secret — `storage.s3.servingCredentialsSecret` — because
  DESIGN.md 8.1 keeps the write credential with the publisher and asks that what
  answers strangers can only read; what makes that identity read-only is the
  bucket policy, which is why the calls it needs are listed below. Left empty,
  both halves use the one Secret, which is correct for a policy written on a
  single identity and unavoidable for `workload.combined: true`, where the
  serving half is the writing half.
- **A pinned image, by tag or by digest**: `image.digest` names
  `repository@digest` and wins over `image.tag`, so a rollout can be re-run and
  mean the same image twice.
- **Bounded scratch**: `workload.scratch.sizeLimit`, because a payload lands as a
  temporary file and an unbounded temporary is a disk the cache fills.
- **A bucket policy that covers these calls**: `s3:GetObject` and
  `s3:PutObject` on the objects and documents, `s3:DeleteObject` for the lease
  and for pruning, `s3:ListBucket` (the `list-type=2` listing `prune` walks),
  `s3:HeadBucket`/`s3:GetBucketLocation` for the check at startup, and
  conditional writes — `If-None-Match` on a PUT for the single-writer claim, and
  `If-Match` on a DELETE for taking one over and releasing it. An endpoint that
  honours the first but not the second is refused at the lease rather than run
  on, because a delete that ignores a version tag is how a slow writer deletes
  the lease the fast one just won.
- **No cluster-wide anything**: no clusterroles, no `hostPath`, no privileged
  containers; the volumes are a claim the chart creates or an emptyDir.

The smoke uses RustFS's IAM admin API to create bucket-scoped reader and writer
identities. Each workload takes a different existing Secret; neither receives
the administrative key. The smoke checks the live Secret references and uses
their keys against the test bucket: the reader can GET and HEAD an object but
cannot PUT or DELETE it; the writer can create and delete it but cannot list
IAM users. These checks cover the fixture bucket and its policies, not policies
on an operator's own endpoint.

## The four installs

Create the two Secrets first; the chart names them and never creates them,
exactly as compose mounts files you created. `knmi-open-data-key` is this
cache's own provider credential — what the ingestion workload reads KNMI with —
and nothing a client of this deployment needs: the app and the CLI speak to the
cache address alone, with no key of their own (ADR 0013). That one key covers
both products the ingestion workload fetches — the five-minute nowcast and the
hourly longer-range run; `ingest`'s `--product` flag narrows it to one, which a
client reports as a product its cache does not offer rather than as an outage.

```sh
kubectl -n rainvector create secret generic knmi-open-data-key \
  --from-literal=KNMI_OPEN_DATA_API_KEY="$KEY"
kubectl -n rainvector create secret generic shelf-credentials \
  --from-literal=access_key_id="$AWS_ACCESS_KEY_ID" \
  --from-literal=secret_access_key="$AWS_SECRET_ACCESS_KEY"
```

Then, for whatever combination you meant. To install a chart released after
`0.4.1` — `version` and `appVersion` both the release, naming the published
image — say `oci://ghcr.io/jasper-ben/charts/rainvector --version X.Y.Z` where
the four lines below say `./rainvector`. The `0.4.1` chart remains available
as a GitHub Release asset. Each names `baseUrl`: the chart will
not render without an https address, because the containers bind `0.0.0.0` and
the cache itself refuses to publish documents whose addresses it does not know
(`cmd/rainvector-cache/main.go`, `checkTransport`). Where an Ingress exists, the
address and `ingress.path` have to say the same path.

```sh
# 1. volume, one pod: a cache on one node, inside Kubernetes. A default
#    StorageClass and these two values are enough.
helm install rv ./rainvector -n rainvector \
  --set ingest.apiKeySecret=knmi-open-data-key \
  --set baseUrl=https://cache.example

# 2. volume, two Deployments: the serving half scales, the writer does not,
#    so the volume has to be one both pods may mount.
helm install rv ./rainvector -n rainvector \
  --set ingest.apiKeySecret=knmi-open-data-key \
  --set baseUrl=https://cache.example \
  --set workload.combined=false \
  --set storage.filesystem.accessModes[0]=ReadWriteMany \
  --set storage.filesystem.size=50Gi

# 3. bucket, two Deployments: what a bucket cache runs. The bucket exists
#    already — created by whoever owns storage, with whatever versioning
#    and lifecycle rules they want; the cache never provisions it
#    (DESIGN.md 8.2, ADR 0005).
helm install rv ./rainvector -n rainvector \
  --set ingest.apiKeySecret=knmi-open-data-key \
  --set storage.backend=s3 \
  --set storage.s3.bucket=snapshots \
  --set storage.s3.endpoint=https://s3.eu-central-1.example \
  --set storage.s3.credentialsSecret=shelf-credentials \
  --set workload.combined=false \
  --set baseUrl=https://cache.example/knmi \
  --set ingress.enabled=true --set ingress.className=ingress-nginx \
  --set ingress.host=cache.example --set ingress.path=/knmi

# 4. bucket behind a plain-http endpoint on the cluster network (RustFS,
#    MinIO, Ceph RGW in a namespace of their own):
helm install rv ./rainvector -n rainvector \
  --set ingest.apiKeySecret=knmi-open-data-key \
  --set storage.backend=s3 --set storage.s3.bucket=snapshots \
  --set storage.s3.endpoint=http://rustfs.storage.svc:9000 \
  --set storage.s3.allowInsecureHTTP=true \
  --set storage.s3.credentialsSecret=shelf-credentials \
  --set workload.combined=false \
  --set baseUrl=https://cache.example
```

Amazon's own endpoint is the case where `storage.s3.endpoint` stays empty
and `storage.s3.region` does the work; the credential chain is the SDK's, so
a bucket a node role may write needs no `credentialsSecret` at all.
`storage.s3.pathStyle` is on because a private-network provider addresses
buckets in the path; a hyperscaler's public endpoint usually wants it off.

## What the chart refuses at install

Rendering is where these are caught, not the rollout — a misconfiguration
that reaches the cluster comes back as a crash-looping pod, and a
crash-looping pod is read as a broken product rather than a values file:

- `storage.backend` that is neither `filesystem` nor `s3`.
- `storage.backend: s3` with no `storage.s3.bucket`: nothing else in the
  chart decides where the forecasts are.
- `storage.backend: filesystem` with `workload.combined: false` and no
  `ReadWriteMany` in `storage.filesystem.accessModes`: two pods that need
  one volume, on a volume one node may mount, is a writer that cannot start.
- `workload.combined: true` with `cache.replicas` above 1: the writer is in
  every replica, and the store would spend its time refusing them.
- `ingress.enabled` with no `ingress.host`: a rule matching nothing.
- `ingress.path` of `/`: a cache answers its protocol beneath the prefix it
  was mounted at, and answers `/metrics` and `/readyz` at the root of its own
  listener, so a rule matching `/` publishes a cache's traffic counters to
  whoever finds the host name. Mount it at a path, which is what `baseUrl`
  already says it is served at.
- no `baseUrl` at all, or one that is not https: the containers answer beyond
  their own pod, so the cache has to be told where it answers (see above);
- a `baseUrl` whose path differs from `ingress.path`: the documents a cache
  publishes and the doors it answers at have to state the same fact
  (docs/protocol.md).

`bash tools/helm-check.sh` renders the four shapes above, validates the native
resources with `kubeconform`, and asserts each refusal. Missing schemas fail
the check. In `nix flake check`, `checks.chart` receives a pinned set of strict
Kubernetes schemas as Nix inputs, so it validates offline without a waiver.
An operator who explicitly sets `HELM_CHECK_ALLOW_OFFLINE=1` gets a visible
notice when schemas are unavailable and only rendering and refusals were
checked. The repository's checks never set that waiver.

## The writing half is one pod, always

`workload.combined: false` renders the writer with `replicas: 1` and
`strategy: Recreate`, and no `--scale` changes that intent: a second writer
would find the store's lease held and say so in its log and exit. That
refusal, in a log line, is the store working — the sequence a rolling update
depends on is the old pod releasing the lease and the new one taking it,
which is why a rollout is seconds rather than the lease's 90 seconds. A
writer that refuses because its predecessor was killed rather than stopped
waits out the remaining TTL and then proceeds: an expired claim is taken
over, because a pod that is never coming back must not lock its replacement
out of the store forever (ADR 0003).

Readiness for the serving half means *there is something to serve*: a cold
cache answers `/readyz` with 503 and stays out of the Ingress's rotation
until its first publication, and `/metrics` — Prometheus text, including
`rainvector_ingest_last_success_seconds`, the freshness gauge an operator
wants — is read from the pod, not from the public listener (docs/protocol.md
keeps the public listener to the protocol). `metrics.serviceMonitor: true`
renders a ServiceMonitor for a cluster running the Prometheus Operator.

## Checked against a real cluster

`bash tools/helm-smoke.sh` (from the repository root) installs this chart
into a `kind` cluster and drives the contract end to end: a bucket (RustFS)
with the two halves apart behind an nginx front door with TLS, a publication
by the real ingestion loop, retrieval through the prefix by the real client,
a restart of each half that loses nothing, credentials that do not work
named rather than swallowed, the bucket stopped and started again, a second
writer tried and refused, a provider outage served as stale-but-served, and
finally the *same chart* installed with `storage.backend=filesystem` and
`workload.combined=true` so that the volume shape is not a rendering
exercise. It needs `kind`, `helm`, `kubectl` and a container runtime it may
drive (`sudo env KIND_EXPERIMENTAL_PROVIDER=podman kind …` where rootless
user namespaces are unavailable); it builds its own images, creates its own
cluster, and deletes what it created unless `KEEP_CLUSTER=1`.

It is not in `nix flake check`: the check sandbox has no network to pull a
node image with, and nesting a Kubernetes inside a virtual machine to fetch
one is a different project's problem. `checks.chart` is the automated half —
it really does run, linting and rendering the chart and validating the rendered
manifests with `kubeconform`, from a derivation that carries those tools. It is
`tools/helm-check.sh` that runs there, so the one exception below — the
`ServiceMonitor`, which kubeconform has no upstream schema for and which is
therefore checked structurally instead — is the automated half's own rule, not a
gap in it. This is the half that runs where a cluster can be built.

`nix develop .#deploy` is the shell for it: `kind`, `kubectl`, `helm` and
Podman, plus the Go toolchain that builds the two workload binaries. The script
drives the container CLI `RUNTIME_CMD` names and tells kind to use Podman
specifically, because that is the one it can hand a `sudo` prefix to; a rootless
Podman that cannot create user namespaces is the `SUDO=sudo` case above, and
where `sudo` resets `PATH`, the run wants `env PATH="$PATH"` in front of it.
What no shell can install is the images. Kind fetches its node image
(`docker.io/kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5`), the run loads the pinned RustFS and nginx images,
and it builds the three workload images from this checkout. Where no registry is
reachable, every one of them has to be there already and under the name the run
will ask for: `KIND_NODE_IMAGE`, `SHELF_IMAGE` and `FRONT_IMAGE` (with
`TOOL_IMAGE`, which follows `FRONT_IMAGE` unless set apart), and the workload
trio, whose three names are independent of one another — `SMOKE_CACHE_IMAGE`,
`SMOKE_PROVIDER_IMAGE` and `SMOKE_CLIENT_IMAGE`, defaulting to
`localhost/rainvector-helm-smoke:local`, `localhost/rainvector-testprovider-helm-smoke:local`
and `localhost/rainvector-helm-smoke-client:local`. Setting `SMOKE_CACHE_IMAGE`
is what stops the builds, and it renames only the cache, so the other two have to
be preloaded under their own names or named apart as well. A run with no network
is those six images already in the machine's store and nothing else asked for.

## Notes for the record

- There is deliberately no `values.schema.json`. Every rule above is a
  `fail` or `required` in `templates/_helpers.tpl`, which is where a chart
  states what it will not render; a second declaration in a schema is a
  second place for the rules to disagree, and the messages above are written
  to be the answer rather than a pointer.
- The pods run as uid 10001 with a read-only root filesystem and no
  capabilities, as in compose. A provisioned volume needs to be writable by
  that uid, which `podSecurityContext.fsGroup` is there to arrange; an
  existing `claimName` is your job, as the compose README says of a bind
  mount.
- `provider`, `dataset`, `datasetVersion` and `region` in `values.yaml` are
  labels and documentation, not configuration: one release is one cache, and
  a second provider is a second release with its own store underneath.
- Retention runs where the store is, with the same command:
  `kubectl exec deploy/rv-rainvector-ingest -- /usr/local/bin/rainvector-cache prune`
  plus the store flags, on whatever schedule you keep.
