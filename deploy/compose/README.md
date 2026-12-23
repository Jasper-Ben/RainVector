<!-- SPDX-License-Identifier: MIT -->

# A private RainVector cache on one host

One `docker compose up` runs a private cache: the cache and its ingestion
loop share one persistent filesystem volume, and nginx terminates TLS and,
if you want it, Basic Auth in front of them (ADR 0003, ADR 0004). No
Kubernetes, no object storage, no database. A traveler who knows your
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
publisher, so restarting the pair is safe.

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
docker compose up -d --build     # first run
docker compose restart cache ingest   # a restart loses nothing
docker compose up -d --build     # upgrade to new code
```

Published forecasts live in the `store` volume and survive every restart;
the ingestion loop reconciles against KNMI's listing at startup, so what
you missed while it was down comes back on the next pass, and a stale
forecast keeps being served as stale (never as dry, never as gone) while
KNMI is unreachable. `/readyz` answers 200 as long as there is something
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
schedule of your choosing, the way you would a bucket lifecycle rule:

```sh
docker compose run --rm cache prune --root /var/lib/rainvector
```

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

## Notes for the record

- The store directory belongs to uid 10001 (the image's user). A volume
  created by `compose up` gets it automatically; a directory you bind in
  instead needs `chown 10001:10001`.
- What the images are made of: the workload image is built here from
  `Dockerfile` on a `golang:1.27-alpine` builder and runs `FROM scratch`
  with nothing but the binary and the CA bundle; the proxy is nginx
  (BSD-2-Clause), pinned to a series rather than floating over the whole
  1.x line. For the one image this host does not build — the proxy — the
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
