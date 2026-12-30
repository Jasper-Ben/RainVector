<!-- SPDX-License-Identifier: MIT -->

# A private RainVector cache on one host

One `docker compose up` runs a private cache: the cache and its ingestion
loop share one persistent store, and nginx terminates TLS and, if you want
it, Basic Auth in front of them (ADR 0003, ADR 0004). No Kubernetes, no
database. The store is a directory in a named volume or a bucket on an
S3-compatible endpoint, which is a setting in `.env` rather than a different
deployment: both workloads read the same variables, so the serving half can
never open a store the writer did not write. A traveler who knows your
address refreshes from it with no key of their own:

```sh
rainvector refresh --cache https://cache.example:8443/rainvector/ --auth-file ~/.config/rainvector/cache-auth
```

…or without an account at all, if you leave Basic Auth off. Nothing you
publish came from a traveler: the cache serves region-wide forecasts, and
no request to it names a route, a departure or a coordinate.

## What runs

| service  | what it is                                    | ports             |
| -------- | --------------------------------------------- | ----------------- |
| `cache`  | `rainvector-cache serve` — catalog, manifests, payloads | nothing published (private network) |
| `ingest` | `rainvector-cache ingest` — the KNMI loop      | nothing published |
| `proxy`  | nginx: TLS, mount `/rainvector/`, optional Basic Auth | `8443/tcp` on the host |

`cache` and `ingest` are the same image run twice with different commands:
the process that holds your KNMI key never listens on a socket, and the
process that answers strangers never reads the key (ADR 0003). They
coordinate through the store itself — a lease makes exactly one of them a
publisher, so restarting the pair is safe. In this shape the lease is a file
on the volume that the kernel holds locked for the process that took it; on a
bucket it is an object that only one writer can create, which is why the same two containers are safe to run here and
somewhere else at the same time.

## Which store

The default is the directory in the `store` volume, named by
`store-filesystem.yaml`. To keep the forecasts in a bucket instead, name the
bucket and its endpoint in `.env` and say so with the other file
(`store-s3.yaml`, which mounts no volume at all). Naming neither is not a third
option: `compose.yaml` alone carries no store arguments, and the cache refuses
to start without one rather than guessing where the forecasts should go.

```sh
# .env
RAINVECTOR_S3_BUCKET=snapshots
RAINVECTOR_S3_ENDPOINT=https://s3.eu-central-1.example
RAINVECTOR_S3_CREDENTIALS_FILE=./secrets/s3-credentials
RAINVECTOR_S3_CACHE_CREDENTIALS_FILE=./secrets/s3-credentials-read
```

```sh
docker compose -f compose.yaml -f store-s3.yaml up -d --build
```

`secrets/s3-credentials` is an AWS shared-credentials file — a `[default]`
section with `aws_access_key_id` and `aws_secret_access_key` — mounted
read-only like the others, so the key pair reaches the container as a file
rather than as two variables in a `docker inspect`. Amazon's own endpoint is
the case where you leave `RAINVECTOR_S3_ENDPOINT` empty and give
`RAINVECTOR_S3_REGION`; RustFS, MinIO and Ceph RGW are the case where you
name the address, and `RAINVECTOR_S3_PATH_STYLE` says the bucket lives in
the path, which is what a private network needs.

**The bucket has to exist already.** A cache never provisions its own
storage, its versioning or its lifecycle rules: those belong to whoever owns
the storage, and a cache that created its own bucket would be a cache whose
retention is set by accident (DESIGN.md 8.2, ADR 0005). One `aws s3api
create-bucket` against the endpoint is the whole of the missing step:

```sh
AWS_ACCESS_KEY_ID=… AWS_SECRET_ACCESS_KEY=… aws s3api create-bucket \
  --bucket snapshots --endpoint-url https://s3.eu-central-1.example
```

An `http://` endpoint is refused unless `RAINVECTOR_S3_ALLOW_INSECURE_HTTP=true`
says the network it crosses is yours. That switch changes nothing about the
credentials, which are never transmitted — a signature travels, not the key
— what it costs is that the forecast bytes would travel readable by anyone
on the path.

Both stores are the same product: the same digests, the same manifests, the
same retention rules. What differs is who is allowed to write: the volume is
writable by this host alone, so the lease is a formality; a bucket is
reachable from anywhere with the key, so the lease is the thing that keeps a
second cache from publishing over the first (`deploy/helm/README.md` runs
this same pair of shapes on Kubernetes).

## Before the first start

1. `cp .env.example .env`, give `RAINVECTOR_INGEST_CLIENT_ID` a name
   unique to this deployment — the MQTT broker keeps one session per
   name, and two deployments sharing one displace each other (ADR 0009) —
   and set `RAINVECTOR_PUBLIC_URL` to the https
   address clients will use, mount path included. The path must match the
   proxy's mount (`/rainvector/` in `nginx/nginx.conf`), and the value is
   what the cache's own documents will name.
2. Create `secrets/` (this directory) with:
   - `knmi-open-data-api-key` — your personal KNMI Open Data key, owned by
     uid 10001 (the workload's user) and `chmod 600`:
     `chown 10001:10001 secrets/knmi-open-data-api-key`. The cache refuses
     any key another reader could see, and a file its reader cannot open is
     no key at all. This is the only secret that leaves the host. With
     `RAINVECTOR_INGEST_NOTIFICATIONS=knmi` it travels twice: to the KNMI
     API host, and to KNMI's notification broker, where it is the MQTT
     session password (ADR 0009); with `off` it goes to the API host and
     nowhere else.
   - `tls-cert.pem`, `tls-key.pem` — the certificate for
     `RAINVECTOR_PUBLIC_URL`'s host. Anything you have `certbot`, `acme.sh`
     or your CA issue for you; a private cache on your own machines can use
     a private CA (the smoke checks do exactly that). Clients validate
     normally — there is no certificate-bypass flag to configure them out
     of it.
   - `htpasswd` — only if you want Basic Auth: a file nginx can read
     (`chmod 644`) holding `user:password` hashed; e.g.
     `printf 'commuter:%s\n' "$(openssl passwd -apr1)" > secrets/htpasswd`.
     To run open to anyone who can route here, delete the two `auth_basic`
     lines in `nginx/nginx.conf` and the `htpasswd` mount in `compose.yaml`.
3. Point your DNS at this host, or accept that clients will name it by
   address (`https://203.0.113.7:8443/rainvector/` — put that address in
   `RAINVECTOR_PUBLIC_URL` too, so the certificate covers it).

Secrets are host files mounted read-only at `/run/secrets/…`; none of them
is ever in an image, a manifest or a committed file.

## Start, restart, upgrade

```sh
docker compose -f compose.yaml -f store-filesystem.yaml up -d --build
docker compose -f compose.yaml -f store-filesystem.yaml restart cache ingest
```

To run a *released* cache instead of a local build — the image the Helm chart
and the release notes name, built for `linux/amd64` and `linux/arm64` from
the tag — name it and decline the build (an air-gapped host can
`podman load`/`docker load` the release's `…-oci.tar` instead of pulling;
the loaded name carries the architecture, `…:X.Y.Z-amd64`, and that is the
reference to name):

```sh
RAINVECTOR_CACHE_IMAGE=ghcr.io/jasper-ben/rainvector-cache:X.Y.Z \
    docker compose -f compose.yaml -f store-filesystem.yaml up -d --no-build
```

Both files, every time: `compose.yaml` is the topology (the two workloads, the
proxy, the network, the security settings) and `store-filesystem.yaml` is the
shelf. Compose takes a list of files and lets later ones replace a command
rather than adding to it, so the split is honest only if the store file states
the commands completely — which is also what makes it readable as the answer to
"what does this deployment actually run". `restart` needs no store file in
practice (the containers are already configured), but typing the same three
arguments is cheaper than remembering which of them matter.

Upgrading is the same two files with newer code behind them:

```sh
docker compose -f compose.yaml -f store-filesystem.yaml up -d --build
```

Published forecasts live in the store — the `store` volume, or the bucket —
and survive every restart;
the ingestion loop reconciles against KNMI's listing at startup, so what
you missed while it was down comes back on the next pass, and a stale
forecast keeps being served as stale (never as dry, never as gone) while
KNMI is unreachable. It ingests both products with the one key — the
five-minute nowcast and the hourly longer-range run, each on its own
listing cadence, each with its own page of `/metrics` and
`state/ingest.json` — and one product's trouble leaves the other
publishing. `--product nowcast` or `--product longer-range` narrows it
to one, for a key that cannot read the other dataset or a link that
cannot pay for it; that is a stated configuration rather than a fault,
and clients say so per product. `/readyz` answers 200 as long as there is something
to serve — freshness is a metric, not a readiness gate — and
`/metrics` is Prometheus text for your scraper. Both answer on the cache
container's own port 8080, never on the public listener; the image is
`scratch`, so there is no shell to `exec` into — point the probe at the
container address, or publish the port to the host with an override:

```yaml
# compose.override.yaml — host-side probes only
services:
  cache:
    ports: ["127.0.0.1:8080:8080"]
```

```sh
curl -s http://127.0.0.1:8080/readyz
curl -s http://127.0.0.1:8080/metrics
```

Objects keep accumulating: reclaim what no manifest needs any more on a
schedule of your choosing, the way you would a bucket lifecycle rule. `run`
replaces the service's command, so pass the store flags again. If your values
are only in Compose's `.env`, export those used below into your shell first
or substitute their values explicitly. Use the same values as the running
deployment, including its S3 prefix, if set.

```sh
docker compose -f compose.yaml -f store-filesystem.yaml run --rm --no-deps \
  cache prune --root "${RAINVECTOR_STORE_ROOT:-/var/lib/rainvector}"

docker compose -f compose.yaml -f store-s3.yaml run --rm --no-deps \
  ingest prune --s3-bucket "${RAINVECTOR_S3_BUCKET:?set the deployment bucket}" \
  --s3-endpoint "${RAINVECTOR_S3_ENDPOINT:-}" \
  --s3-region "${RAINVECTOR_S3_REGION:-us-east-1}" \
  --s3-prefix "${RAINVECTOR_S3_PREFIX:-}" \
  --s3-path-style="${RAINVECTOR_S3_PATH_STYLE:-true}" \
  --s3-allow-insecure-http="${RAINVECTOR_S3_ALLOW_INSECURE_HTTP:-false}"
```

The S3 command runs in `ingest` because it needs a credential that can delete
objects; `cache` has the read-only credential. Both commands print `pruned=N`.

## Smoke-testing your runtime

`bash tools/compose-smoke.sh` (from the repository root) starts this
deployment with a controlled provider instead of KNMI — a fake key, the
committed fixtures, no real credentials anywhere — and drives the whole
contract through the front door: a forecast published by the real
ingestion loop, retrieved through path-prefixed HTTPS with Basic Auth by
the real CLI; a workload restart that loses nothing and recovers
ingestion; a provider outage surfaced as stale-but-served, then healed
into a new publication. It is the same script `nix flake check` runs in a
virtual machine, and it needs a Compose-compatible runtime with permission
to reach it (`sudo podman compose …` works wherever rootless user
namespaces do not). Two things it does not claim: it always runs with
Basic Auth on (running without it means deleting the lines listed above,
which the smoke never exercises), and inside the flake check the images
are built by Nix rather than by these Dockerfiles — the host run builds
them the Dockerfile way, so run it once per deployment change.

It needs the same thing an operator's cache needs from the machine: a
**working** container runtime, not merely its command line. `nix develop
.#deploy` installs `podman`, `podman-compose`, `curl` and `openssl`, and the
Go toolchain the smoke builds its CLI with; the storage, the network and — for
a rootless run — the user namespaces come from the host, and where rootless
Podman cannot get them, `SUDO=sudo` is the script's own way of being told to
ask for privilege. That variable is needed even where rootless Podman works
without it, for one thing that has nothing to do with containers: the smoke
hands its API key to uid 10001, the uid the workload runs as, and only root can
hand a file to a uid that is not one's own. Where `sudo` would otherwise reset
`PATH`, `sudo env PATH="$PATH"` is what carries the shell's tools across, since
`env` sets the variable after `sudo` has applied its own. Building the images
also reaches the registry names in `compose.yaml`
(`golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa`, `nginx:1.29-alpine@sha256:5616878291a2eed594aee8db4dade5878cf7edcb475e59193904b198d9b830de`), which is why the offline driver in
the flake check passes `--no-build` and its own images instead.

Where this page says `docker compose` it means the Compose front end of
whatever runtime the machine has; `podman compose` is the same command with the
runtime the shell installs. `aws s3api`, used once below to create a bucket, is
the operator's own tool and is in none of these shells.

It drives the directory store, which is what this deployment runs by
default. Point the same script at the other store file and every check below
runs against a bucket instead — `SMOKE_STORE_FILE` is the same file an operator
passes to `compose -f`, which is the honest way to try a deployment: the store
is a file and a set of variables, not a code path, and not a flag the smoke
invents (the point of the orthogonality is that nothing has to be):

Before the bucket smoke, create an empty test bucket on RustFS and provision
two identities. Give the writer `s3:ListBucket` on the test bucket and
`s3:GetObject`, `s3:PutObject`, `s3:DeleteObject` and
`s3:AbortMultipartUpload` on its objects, but no IAM permissions. Give a separate
reader `s3:GetObject` on the test bucket's objects and `s3:GetBucketLocation`
and `s3:ListBucket` on the test bucket itself; see the [RustFS bucket policy
example](https://docs.rustfs.com/en/security-compliance/iam/policies#example-read-only-access-to-one-bucket).
Save the two pairs in shared-credentials files outside the image build context,
readable by uid 10001.

```sh
SMOKE_STORE_FILE=deploy/compose/store-s3.yaml \
RAINVECTOR_STORE_ROOT= RAINVECTOR_S3_BUCKET=snapshots \
RAINVECTOR_S3_ENDPOINT=http://shelf.internal:9000 \
RAINVECTOR_S3_ALLOW_INSECURE_HTTP=true \
RAINVECTOR_S3_CREDENTIALS_FILE=/path/to/writer-credentials \
RAINVECTOR_S3_CACHE_CREDENTIALS_FILE=/path/to/reader-credentials \
bash tools/compose-smoke.sh
```

The smoke checks the live credential mounts, then uses their keys on a
disposable object in the same bucket: the reader must get HTTP 200 on GET and
HEAD and HTTP 403 on PUT and DELETE. Giving both halves the same key does not
pass this check. The writer must also be able to create and delete the object
but receive HTTP 403 from the RustFS IAM `ListUsers` endpoint.

## Two credentials, and which half holds which

`store-s3.yaml` asks for two key-pair files, because DESIGN.md 8.1 keeps the
credential that can write with the publisher and gives the half that answers
strangers a credential that can only read:

- `RAINVECTOR_S3_CREDENTIALS_FILE` — the writer's, mounted in `ingest` alone.
- `RAINVECTOR_S3_CACHE_CREDENTIALS_FILE` — the reader's, mounted in `cache`
  alone.

One identity for both halves is a valid answer, and says so by pointing both
variables at the same file. Two identities need a bucket policy that makes one
of them read-only; the policy is the owner's arrangement, and what this file
guarantees is that the wrong half never sees the credential that can write. On
Kubernetes the same split is one value,
`storage.s3.servingCredentialsSecret`, because there a credential is a named
object and each workload can be shown a different one.

## Notes for the record

- The store directory belongs to uid 10001 (the image's user). A volume
  created by `compose up` gets it automatically; a directory you bind in
  instead needs `chown 10001:10001`. The bucket shape mounts no directory at
  all — `store-s3.yaml` adds credentials, not a volume — which is the reason
  the store lives in its own file rather than in `compose.yaml`.
- The same uid has to be able to read `RAINVECTOR_S3_CREDENTIALS_FILE`. A
  shared-credentials file written with `umask 077` is owned by whoever typed
  the redirect at mode 600, and the container's uid is neither the owner nor
  in its group, so the AWS SDK finds no file to read and goes looking for an
  EC2 instance role instead — an error message about IMDS for a mistake about
  a mode bit. `chmod 640` and `chgrp 10001`, or `chown 10001:10001`, is what
  the secrets in `secrets/` already have to be (above).
- A bucket-backed writer checks that the endpoint honours a conditional
  create (`If-None-Match: *`) before it trusts the shelf with a publication,
  and re-checks hourly, because an endpoint can be replaced by one that
  ignores the header without anybody editing this file. An endpoint that
  ignores the condition accepts both writers' objects, so the one-writer
  promise would be two publishers agreeing to disagree: the cache names the
  bucket it means, refuses to start, and stops writing if it discovers the
  fact later, rather than publishing twice into one shelf.
- A bucket the credentials cannot be read from is an outage, not an empty
  cache: `/readyz` goes unready so the front door stops advertising it, the
  documents that cannot be assembled answer 503, and nothing published
  earlier is lost — the objects outlive the pointer that names them
  (DESIGN.md 4.4, ADR 0005).
- What the images are made of: the workload image is built here from
  `Dockerfile` on a `golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa` builder and runs `FROM scratch`
  with nothing but the binary and the CA bundle; the proxy is nginx
  (BSD-2-Clause), pinned to a series rather than floating over the whole
  1.x line, pinned with its tag and digest. For the one image this host does not build — the proxy — the
  pin can be total: set `RAINVECTOR_PROXY_IMAGE` to an `@sha256:`-pinned
  name and compose runs exactly those bytes. The workload image is pinned
  by its source instead, since a digest cannot name what you build. The
  flake check builds both Go images from nixpkgs, pinned by the flake
  input, so a green `nix flake check` says these sources pass even where
  the tags above have moved.
- The proxy asks the runtime's own DNS about `cache` on every request
  (the nameserver is taken from the container's resolv.conf at start), so
  a cache that restarts to a new address — some runtimes hand one out
  again on restart — does not strand the front door.
- `read_only: true`, dropped capabilities and bounded memory/CPU are set
  per service; a cache is a long-running stranger-facing process and
  should fail small.
- Retention: payloads superseded more than the longest manifest validity
  ago are pruned by the command above; the payload the latest manifest
  names is never touched, whoever published what when.
