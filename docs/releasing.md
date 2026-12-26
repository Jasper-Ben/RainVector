<!-- SPDX-License-Identifier: MIT -->

# Releasing RainVector

A release is a commit, named by a tag, from which every artifact can be
rebuilt and verified. Nothing is typed into a version field: the number is
computed from history, stamped into what ships, and printed back by what
ships when asked. This page is the contract for one release cut — who says
the number, what gets made, what gets proved before distribution, and what
an operator or user can check afterwards.

## The version, and how it is calculated

The next version number is calculated by GitVersion from the repository
itself: the tags that exist, and the `+semver: breaking|feature|patch`
directives that every commit message of this repository already carries
(GitVersion.yml states the rules; `nix develop .#deploy` carries the tool
that reads it). No file in the tree needs a version edited by hand, and
nobody chooses a number at cut time that the history disagrees with.

```sh
nix develop .#deploy --command gitversion --show-variable SemVer   # the next number
```

The tag `vX.Y.Z` is the pin: it is what artifacts are built from, what
provenance names, and what a rebuild must check out. One number reaches
every artifact:

| Artifact | Where the version lives |
| --- | --- |
| `rainvector` CLI binary | link-time stamp; printed by `rainvector --version` |
| cache OCI image | same stamp in the embedded binary; `docker run <image> --version` |
| Helm chart | `version` and `appVersion` of the packaged `Chart.yaml` |
| release bundle | names, `VERSION` files, `SHA256SUMS`, `PROVENANCE.md` |

An unstamped build — any development build, any smoke image — prints
`dev`. A binary that prints `dev` is not a release artifact, and an
artifact that claims a tag it was not built from fails the verification
below, because the stamp and the tag are compared, not assumed.

## Cutting the release

From a clean checkout of the commit you intend to release:

```sh
nix develop .#deploy --command bash tools/release.sh
```

The cut refuses a dirty tree. With the commit already tagged it builds that
tag; otherwise it asks the version tool for the next number and records the
tag at that commit — creation of the tag is part of the cut,
pushing it is the maintainer's decision. The output lands in
`dist/rainvector-X.Y.Z/`:

| Artifact | What it is |
| --- | --- |
| `rainvector_X.Y.Z_linux_amd64.tar.gz`, `…_linux_arm64.tar.gz` | the commuter's CLI: a static binary, `LICENSE`, the licence records, a `VERSION` file |
| `rainvector-cache_X.Y.Z_linux_<arch>-oci.tar` | the cache image as an OCI archive (`podman load`/`docker load`), tagged `<RELEASE_IMAGE>:X.Y.Z` |
| `rainvector-X.Y.Z.tgz` | the packaged Helm chart, `version` and `appVersion` both X.Y.Z |
| `LICENSES/` | the MIT licence, the licence texts of every Go module that reaches a binary (`LICENSES/go`), and the weather-data record (`LICENSES/weather-data.md`) |
| `SHA256SUMS`, `PROVENANCE.md` | every file's hash; the commit, the toolchain, and the commands that rebuild each artifact |

The bundle ships as `dist/rainvector-X.Y.Z-bundle.tar.gz`, holding exactly
the files `SHA256SUMS` names — publish one file, and `sha256sum -c` stays
true for whoever downloads the release.

The bundle carries no credentials of any kind: images and binaries embed
no keys, the chart takes provider and storage credentials as operator
Secrets, and the finished bundle is scanned for private-key and
cloud-credential shapes before the checksums are written (the scan failing
fails the cut).

## What is verified before distribution

The cut does not ship on a build alone. With the release binary and the
release image in hand it runs the workflows those artifacts support:

1. **CLI workflows** — the release binary answers `--version` with the tag
   and commit, refreshes a forecast from the controlled provider (the
   committed fixtures, a fictional key), and then evaluates a trip and
   compares a departure window from what that refresh installed. Offline
   evaluation needs no network, so this half also proves it stays that way.
2. **The Compose cache workflow** — `tools/compose-smoke.sh` drives the
   deployment of `deploy/compose/` with `RAINVECTOR_CACHE_IMAGE` pointed at
   the release image, on the same runtime that built it: retrieval through
   the TLS front door, publication through the controlled provider, an
   outage served stale, and restarts that keep the store. That run covers
   the filesystem store; the bucket pairing of the same deployment is what
   `nix flake check` drives inside a virtual machine. There the sandbox has
   no registry, so the cache image is a Nix-built substitute standing in
   for the Dockerfile build — the same compose file, proxy configuration,
   store volumes and binaries, not the same image bytes.
3. **The chart** — `tools/helm-check.sh` lints it, renders the deployment
   shapes, and asserts the refusals. Where a `kind` cluster can be
   driven, the full Kubernetes smoke (`tools/helm-smoke.sh`) runs against
   the release image and the packaged `.tgz` — the package, not the chart
   directory, is what gets installed. The cut runs this automatically
   when `kind` is reachable; `RELEASE_VERIFY_K8S=0` declines it and the
   final sheet says so.

To assemble without any verification (a rehearsal, not a distribution cut):
`RELEASE_SKIP_VERIFY=1`.

## Publishing

```sh
git push origin vX.Y.Z
gh release create vX.Y.Z --title "RainVector vX.Y.Z" \
    --notes '<release notes quoting PROVENANCE.md>' \
    dist/rainvector-X.Y.Z-bundle.tar.gz
podman push ghcr.io/jasper-ben/rainvector-cache:X.Y.Z
```

The GitHub Release, the pushed image, and the chart package must carry the
same X.Y.Z the tag names; the release notes quote the provenance record
rather than restating it. The bundle is one file whose extracted
`SHA256SUMS` verifies every artifact inside it — publish that file, or the
directory's files one by one, and `sha256sum -c` stays true.

Installing a release follows the two deployment guides with the artifact
named instead of built:

```sh
# Single host, one runtime (see deploy/compose/README.md):
podman load -i rainvector-cache_X.Y.Z_linux_amd64-oci.tar
RAINVECTOR_CACHE_IMAGE=ghcr.io/jasper-ben/rainvector-cache:X.Y.Z \
    podman compose -f compose.yaml -f store-filesystem.yaml up -d --no-build
# (With a Docker runtime: docker load, then the same docker compose line.)
# Kubernetes (deploy/helm/README.md; the released chart already names this
# image, its appVersion supplying the tag):
helm install rainvector ./rainvector-X.Y.Z.tgz -f values-production.yaml
```

## Rebuilding from source

Every user can rebuild an artifact from the tag and check the bytes against
`SHA256SUMS`. The exact commands are printed in `PROVENANCE.md`; the shape
is:

- CLI: `CGO_ENABLED=0 GOOS=linux GOARCH=<arch> go build -trimpath
  -buildvcs=false -ldflags "-s -w -X
  github.com/Jasper-Ben/RainVector/internal/version.Version=X.Y.Z -X
  github.com/Jasper-Ben/RainVector/internal/version.Revision=<commit>"
  -o rainvector ./cmd/rainvector` — from the source tag, with `go mod
  verify` honest about `go.sum` — then packed with
  `tar --sort=name --owner=0 --group=0 --numeric-owner --mtime=@0` and
  `gzip -n` alongside the licence records.
- Image: `podman build --timestamp <commit-time> --build-arg
  GO_BASE=<recorded base digest> --build-arg VERSION=X.Y.Z --build-arg
  REVISION=<commit> -f deploy/compose/Dockerfile .` on the same source
  tag, then `podman save --format=oci-archive`. The timestamp keeps the
  image config (and digest) stable across rebuilds of unchanged bytes,
  and `GO_BASE` is why the Dockerfile takes its builder as an argument:
  the tag `golang:1.27-alpine` drifts, and `PROVENANCE.md` names the
  digest this cut actually built from.
- Chart: `helm package deploy/helm/rainvector --version X.Y.Z
  --app-version X.Y.Z`. Helm records the chart's own file times, so a
  rebuilt chart package can differ in tar metadata while its contents
  match; `Chart.yaml` and the templates are the parts that must agree.

## Supported runtimes and platform assumptions

What a release is built and checked against, and therefore what it claims:

| Surface | Assumed |
| --- | --- |
| CLI binaries | Linux on x86_64 or arm64; fully static (`CGO_ENABLED=0`), so no libc, no glibc version, no auxiliary files |
| Building from source | Go 1.27 or newer; the module is pure Go |
| Cache image | any OCI runtime; built for the cutting machine's architecture (`linux/amd64` or `linux/arm64`, named in the archive's filename), run as uid 10001 with a writable store directory (the image declares the layout); no shell inside, so readiness is `/readyz` |
| Compose deployment | a Compose-compatible runtime (Docker Compose or podman-compose are what the smokes drive); the nginx front image pinned to `1.29-alpine` |
| Helm chart | Helm 3.13 or newer (4.x is what the flake shell carries and tests); charts install without cluster-admin: no chart asks for cluster-scoped rights |
| Kubernetes | validated against the v1.37 API schemas (`tools/helm-check.sh`); the cluster smoke runs `kindest/node:v1.37.0`; nothing newer is assumed and nothing older is promised |
| Weather | one fixed region (the Netherlands) from the KNMI Data Platform; direct access wants a personal key, cache mode needs only the cache's HTTPS address |

Android artifacts are cut by [`tools/android-build.sh`](../tools/android-build.sh)
under `.#android` and keep their own verification notes
([feasibility docs](feasibility/)); the pins that matter for the Go parts
of an APK are the same Go and the same module.

## Licences and provenance records

- Code licence: MIT (`LICENSE`, shipped in every bundle).
- Dependency licences: texts shipped under `LICENSES/go`, one directory
  per module; the reason each is acceptable under MIT is the table in
  [`DEPENDENCIES.md`](../DEPENDENCIES.md), re-derived from `go.mod`'s
  direct block.
- Weather data: `LICENSES/weather-data.md` states the source products,
  CC BY 4.0, the attribution a redistribution owes KNMI, and the
  transformations a snapshot applies. The provider files carry no licence
  of their own, which is why the snapshot's own provenance record — not a
  README — is what must keep travelling with the data
  ([`testdata/knmi/PROVENANCE.md`](../testdata/knmi/PROVENANCE.md) records
  the evidence for that fact).
- Build provenance: `PROVENANCE.md`, naming the tag, the commit, the
  toolchain versions that ran, and the rebuild commands above. The release
  pipeline adds signatures and registry attestation when hosted publishing
  exists; until then the checksums and the rebuildable tag are the
  verifiable statement, and nothing asks a user to trust a build farm
  they cannot inspect.
