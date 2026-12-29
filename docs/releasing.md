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
| Android APK | `versionName`, and `versionCode` — that version mapped by `tools/android-version.sh` |
| release bundle | names, `VERSION` files, `SHA256SUMS`, `PROVENANCE.md` |

An unstamped build — any development build, any smoke image — prints
`dev`. A binary that prints `dev` is not a release artifact, and an
artifact that claims a tag it was not built from fails the verification
below, because the stamp and the tag are compared, not assumed.

## Cutting the release

Run **Actions → Release → Run workflow**, selecting `develop` as the workflow
branch. Leave `commit` empty to release the `develop` commit captured when
the run was dispatched, or supply a full commit SHA on `develop`. The workflow must
first exist on the repository's default branch, and the `release` environment
must permit the run to create tags.

The workflow calculates the stable version with GitVersion, creates the
annotated `vX.Y.Z` tag on that exact commit, then builds, verifies and
publishes the artifacts (see *Publishing*). Starting the workflow is the
maintainer's decision to release; pushing a tag alone does not start it.
The workflow refuses commits outside `develop`, inconsistent or multiple
release tags on the selected commit, and version collisions with a tag on a
different commit. It never moves a tag. An existing tag is reused only when
it names the selected commit and agrees with GitVersion.

The same cut can be run locally — as a rehearsal, or to cut from a machine
without the hosted pipeline:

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
| `rainvector-cache_X.Y.Z_linux_amd64-oci.tar`, `…_linux_arm64-oci.tar` | the cache image per platform as an OCI archive (`podman load`/`docker load`), tagged `<RELEASE_IMAGE>:X.Y.Z-<arch>`; the hosted cut builds both, a local one builds its machine's |
| `rainvector-X.Y.Z.tgz` | the packaged Helm chart, `version` and `appVersion` both X.Y.Z |
| `LICENSES/` | the MIT licence, the licence texts of every Go module that reaches a binary (`LICENSES/go`), and the weather-data record (`LICENSES/weather-data.md`) |
| `SHA256SUMS`, `PROVENANCE.md` | every file's hash; the commit, the toolchain, and the commands that rebuild each artifact |

The bundle ships as `dist/rainvector-X.Y.Z-bundle.tar.gz`, holding exactly
the files `SHA256SUMS` names — publish one file, and `sha256sum -c` stays
true for whoever downloads the release.

The hosted cut sets `RELEASE_IMAGE_ARCHES="amd64 arm64"`, which builds the
cache image for both platforms (the foreign half under qemu binfmt inside
the runner — `qemu-user-static` on a local machine) and joins the two into
one image index at `<RELEASE_IMAGE>:X.Y.Z`. A local cut names the archives
of `RELEASE_IMAGE_ARCHES` it can actually run and verify; it never ships an
image it could not start.

The bundle carries no credentials of any kind: images and binaries embed
no keys, the chart takes provider and storage credentials as operator
Secrets, and the finished bundle is scanned for private-key and
cloud-credential shapes before the checksums are written (the scan failing
fails the cut).

## What is verified before distribution

The cut does not ship on a build alone. Before anything is built from the
source, the source itself is proved: `bash tools/check.sh` — the entry
point `nix flake check` and the advisory workflow run — builds, vets,
format-checks and tests every package, and a failing test fails the cut
wherever it was started from; the advisory verdict on a commit is advice,
never a premise of the release. Then, with the release binary and the
release image in hand, the cut runs the workflows those artifacts support:

1. **The module** — build, vet, gofmt and `go test` for every package,
   recorded on the sheet as `tools/check.sh`.
2. **CLI workflows** — the release binary answers `--version` with the tag
   and commit, and then evaluates a trip and compares a departure window from
   a payload the release cache built by ingesting the controlled provider (the
   committed fixtures, a fictional key). The key is the cache's in that run and
   the client never holds one, which is the whole arrangement of ADR 0013;
   offline evaluation needs no network, so this half also proves it stays that
   way. Refreshing a client's own directory from a served cache over TLS is
   requirement 3's release-image smoke, with the same release binary.
3. **The Compose cache workflow** — `tools/compose-smoke.sh` drives the
   deployment of `deploy/compose/` with `RAINVECTOR_CACHE_IMAGE` pointed at
   the release image, on the same runtime that built it: retrieval through
   the TLS front door, publication through the controlled provider, an
   outage served stale, and restarts that keep the store. That run covers
   the filesystem store; the bucket pairing of the same deployment is what
   `nix flake check` drives inside a virtual machine. There the sandbox has
   no registry, so the cache image is a Nix-built substitute standing in
   for the Dockerfile build — the same compose file, proxy configuration,
   store volumes and binaries, not the same image bytes.
4. **The chart** — `tools/helm-check.sh` lints it, renders the deployment
   shapes, and asserts the refusals. Where a `kind` cluster can be
   driven, the full Kubernetes smoke (`tools/helm-smoke.sh`) runs against
   the release image and the packaged `.tgz` — the package, not the chart
   directory, is what gets installed. The cut runs this automatically
   when `kind` is reachable; `RELEASE_VERIFY_K8S=0` declines it and the
   final sheet says so.
5. **The APK** (hosted cuts) — the built APK is re-read, not trusted:
   `tools/android-verify-apk.sh` confirms it carries a valid signature,
   that the signing certificate's SHA-256 is the fingerprint configured
   independently of the keystore, that the package identity is
   `dev.rainvector.app`, and that both version fields match the release
   (the `versionCode` being the one `tools/android-version.sh` maps the
   release version to). A valid signature from a different key fails.

To assemble without any verification (a rehearsal, not a distribution cut):
`RELEASE_SKIP_VERIFY=1`.

## Publishing

Publishing is the workflow's job, not the maintainer's: the manually started
[`.github/workflows/release.yml`](../.github/workflows/release.yml) prepares
the tag, builds and verifies in two jobs, and publishes in a third:

| Step | What it does, and refuses |
| --- | --- |
| `prove` | Calculates the version, creates an annotated tag without overwriting an existing tag, and proves it names the selected commit on `develop`. |
| `release` | `tools/release.sh` with `RELEASE_IMAGE_ARCHES="amd64 arm64"`: the module's own checks first, then the CLI for both platforms, the cache image for both platforms (the foreign half under qemu), the chart, the records — verified by the CLI workflows and the Compose smoke before any artifact leaves the job. |
| `android` | `tools/android-build.sh release` from the tagged source: the APK signed with the one release key, then verified — signature, certificate fingerprint, package identity and both version fields — before its bytes leave the job. Missing signing secrets fail the job; the release is never downgraded to a debug or unsigned APK. |
| `publish` | registries first — the image index and the chart to GHCR, each decided by digest: identical bytes already published are skipped, different bytes abort the job — then build attestations for every asset and the image (a missing attestation therefore fails a rerun *before* publication, not after), and only then the GitHub Release, created last because creation is what marks the version published. Nothing is downloadable until what the chart renders is already in place. |

What lands, under the names users will type:

| Artifact | Where it lives |
| --- | --- |
| CLI tarballs, the OCI archives, the chart `.tgz`, the bundle, `PROVENANCE.md`, `SHA256SUMS`, `rainvector-X.Y.Z-ASSETS-SHA256SUMS`, `rainvector-X.Y.Z-android.apk` | the GitHub Release for `vX.Y.Z` |
| the cache image, a `linux/amd64` + `linux/arm64` index | `ghcr.io/jasper-ben/rainvector-cache:X.Y.Z` |
| the Helm chart | `oci://ghcr.io/jasper-ben/charts/rainvector` at version `X.Y.Z` (`version` and `appVersion` both) |

Version `0.4.1`'s chart was removed from its former OCI URL; its packaged chart
remains attached to the GitHub Release. Its image tag is amd64-only; ARM64
can use the release's OCI archive. Later chart releases use the `charts`
namespace, and later image tags are verified as multi-platform indexes.

The first push creates each GHCR package **private**; set both to public
(packages → settings) before publishing the URLs below. Note that the
container registry offers no tag-immutability setting — a repush of the
same tag always succeeds at GHCR itself — so "different bytes never
retag a published version" is enforced by the workflow's digest
comparison on every rerun, not by registry configuration. GitHub's
*immutable releases* setting (repository → settings → general → advanced)
does exist, and is worth enabling: it locks the GitHub Release's assets
and tag once published.
Also add a **tag ruleset** for `v*` (repository → settings → rules →
rulesets → new tag ruleset, targeting tag names matching `v*`, with
*restrict updates* and *restrict deletions* enforced, no bypass): the
workflow proves the tag names its commit before it pushes anything and
again before it attaches assets, but the ruleset is what makes a mid-run
retag impossible in the first place. (The legacy *Tags to protect*
setting was retired in favour of rulesets.)

The two checksum records do different jobs: `SHA256SUMS` inside the bundle
verifies every file the bundle holds (`sha256sum -c` after extraction, as
always), while `…-ASSETS-SHA256SUMS` covers every top-level asset of the
GitHub Release — including the bundle tarball and the APK — so a downloader
who took one file can ask what the whole release hashed to.

Each file asset, and the image at its digest, also carries a signed build
attestation made by the workflow run that built it. Its provenance records
both the dispatched workflow commit and the selected source tag and commit,
which may differ. Verify:

```sh
gh attestation verify rainvector_X.Y.Z_linux_amd64.tar.gz --owner Jasper-Ben
gh attestation verify "oci://ghcr.io/jasper-ben/rainvector-cache@sha256:<image digest>" \
    --owner Jasper-Ben
```

Installing a release follows the two deployment guides with the artifact
named instead of built:

```sh
# Single host, one runtime (see deploy/compose/README.md):
RAINVECTOR_CACHE_IMAGE=ghcr.io/jasper-ben/rainvector-cache:X.Y.Z \
    podman compose -f compose.yaml -f store-filesystem.yaml up -d --no-build
# (With a Docker runtime: docker compose, the same line.)
# Air-gapped: load the archive instead of pulling; it arrives named with
# its architecture, so that is the reference to run:
podman load -i rainvector-cache_X.Y.Z_linux_amd64-oci.tar
RAINVECTOR_CACHE_IMAGE=ghcr.io/jasper-ben/rainvector-cache:X.Y.Z-amd64 \
    podman compose -f compose.yaml -f store-filesystem.yaml up -d --no-build
# Kubernetes (deploy/helm/README.md; the released chart already names the
# published image, its appVersion supplying the tag):
helm install rainvector oci://ghcr.io/jasper-ben/charts/rainvector \
    --version X.Y.Z -f values-production.yaml
# The commuter's app: download rainvector-X.Y.Z-android.apk from the
# GitHub Release, and verify it before installing (see *Android release
# signing* for the fingerprint to expect).
```

## Re-running a failed release

A failed run is retried from the Actions UI — *Run again* re-runs the failed
jobs against the original selected commit, and re-running just `publish`
reuses the artifacts the successful jobs uploaded. A new manual run can
select the same commit: it reuses its tag only after verifying the tag and
version. To include a fix committed after the tag, start a new release from
the newer commit; never move the old tag. Each destination decides what a
pre-existing publication means, and none silently replaces bytes users may
already hold:

- **GitHub Release** — an existing release stays; the rerun downloads
  what is already published and compares bytes, skipping what matches and
  failing on anything that differs. A half-finished run may leave an
  unpublished *draft*; a rerun completes it — byte-identical assets are
  kept, zero-byte upload placeholders are replaced, missing assets are
  added, and the draft is published. Should a maintainer publish the
  draft while a rerun is mid-flight, the rerun notices and stops.
- **The registry (image and chart)** — a pre-existing `X.Y.Z` is compared
  by digest, not by absence: the rerun's own manifest digest (image) or
  tarball hash (chart) against what the tag holds. Identical bytes mean the
  step reports "already published" and moves on — that is what makes a
  rerun after a *partial* failure resumable instead of stuck. Different
  bytes stop the run before anything is pushed; a registry that will not
  answer the question at all is treated as a failure, never as absence. If
  a bad artifact genuinely must go: delete that package version in the
  package's settings — confirming its digest against `PROVENANCE.md` and
  the checksums first — then rerun, recording what was replaced in the
  release discussion. The container registry has no tag-immutability
  setting to lean on, so this digest comparison *is* the guard there;
  GitHub's immutable-releases setting plays that role for the release
  assets once published.
- **The GitHub Release is never half-published; registries can be.**
  Publishing is its own final job and the release is its last step, so a
  build failure, or a verification failure after a registry push, leaves
  an image or chart in GHCR that no release references yet. Nothing
  users install from is inconsistent — the release, whose URLs are the
  install path, only exists once every check upstream of it passed — and
  a rerun reconciles the registries through the digest comparison above.

## Android release signing

One key signs every release, and that identity is public knowledge before
it is ever used: its SHA-256 certificate fingerprint is published, and
every release workflow compares the APK's actual signer against that
fingerprint before publishing. Android refuses to upgrade an installed app
whose signature differs, so the key is the upgrade path — losing it strands
users on old versions, and leaking it lets anyone impersonate the app.

**Creating the identity** happens once, by a maintainer, on a machine they
trust, via `tools/android-signing-provision.sh provision` — which runs
`keytool -genkeypair` itself (RSA 4096, 10000 days, alias
`rainvector-release`), generates the passwords, encrypts the keystore and
its passwords together into `.keystore/rainvector-release-signing-backup.tar.gz.gpg`
under the PGP public key in `.keystore/public-key.asc`, and configures the
GitHub secrets below. The manual shape of the same key generation, should a
maintainer ever need it:

```sh
keytool -genkeypair -keystore rainvector-release.jks -alias rainvector-release \
    -keyalg RSA -keysize 4096 -validity 10000 \
    -dname 'CN=RainVector Release, O=RainVector, C=NL'
```

**The GitHub secrets** (all on the `release` *environment*, which should
carry branch protection and, if the team wants a human gate before any
publish, a required reviewer):

| Secret name | Contents | Encoding |
| --- | --- | --- |
| `RAINVECTOR_ANDROID_KEYSTORE` | the keystore file, as the build receives it | base64 of the file bytes |
| `RAINVECTOR_ANDROID_KEYSTORE_PASSWORD` | keystore password | plain string |
| `RAINVECTOR_ANDROID_KEY_ALIAS` | `rainvector-release` | plain string |
| `RAINVECTOR_ANDROID_KEY_PASSWORD` | key password | plain string |
| `RAINVECTOR_ANDROID_CERT_FINGERPRINT` | the expected signing-certificate SHA-256 | lowercase hex, 64 digits |

The fingerprint is what the pipeline trusts; it is configured *separately*
from the keystore so that publishing validates the key against the record
rather than trusting the key to describe itself. Nothing credential-shaped
is ever an argument: passwords reach the build tools through environment
variables and stdin, the keystore exists as a file only inside the ephemeral
runner, and a missing secret fails the release — never a fallback to a debug
key.

The fingerprint itself, and its verification:

```sh
keytool -exportcert -keystore rainvector-release.jks -alias rainvector-release \
    | sha256sum                                       # the identity to publish
apksigner verify --print-certs rainvector-X.Y.Z-android.apk   # expect the same digest
```

**Versions, and the upgrade rule.** `versionName` is the release version
(`X.Y.Z`), so the app states the same number as every other artifact.
`versionCode` — the integer Android uses to allow or refuse an upgrade —
is *derived*, never typed: `tools/android-version.sh` maps
`((major·1000+minor)·1000+patch)·100 + stage`, with `stage` 0..24 for
`alpha.N`, 25..49 for `beta.N`, 50..74 for `rc.N` (candidate numbers
1..25) and 99 for a stable release. The mapping is injective and strictly
increasing across published versions — a prerelease sits below its target
release and above everything before it — while staying inside Android's
32-bit ceiling (versions up to `21.474.835` fit). Every build runs
`android-version.sh check`, which refuses anything that cannot satisfy
that invariant against the published tags. The limits: minor and patch
must stay below 1000, and a 26th candidate of one stage means the series
must move to the next patch version.

**Backup, recovery and rotation.** `provision` refuses to overwrite an
existing backup, keystore, or set of secrets; GitHub secrets are write-only,
so nothing infers that what is there matches a new key.

```sh
bash tools/android-signing-provision.sh provision
bash tools/android-signing-provision.sh verify-backup \
    --fingerprint <published fingerprint>          # before the first release: proves the
                                                   # backup recovers the identity on record
bash tools/android-signing-provision.sh restore-secrets \
    --fingerprint <published fingerprint> --confirm-recover   # secrets lost: re-set from the backup
bash tools/android-signing-provision.sh rotate --confirm-rotation  # key compromised: new identity
```

`verify-backup` needs the PGP private key matching
`.keystore/public-key.asc`; it recovers the credentials, recomputes the
certificate fingerprint from the recovered keystore, and reports only the
fingerprint — never a secret. `rotate` is break-glass: it archives the old
backup rather than discarding it, and every installed user must reinstall
through other means, because Android will not upgrade across keys. If
Google Play distribution is ever added, it introduces its own
*vocabulary*: Play's app-signing key is what users see as the identity, and
a separate upload key merely proves the upload came from the developer —
neither is this keystore, and the mapping between them belongs in the Play
section of these docs when that day comes.

`.keystore/` is gitignored: it is **not** restored by cloning. Keep a copy
of the encrypted backup — and the keystore itself if you value the local
convenience — in durable storage outside the workstation (the same file,
it is already encrypted; a second recipient can be added to the
provisioned keyring if more than one holder must recover it). The first
release should only be published after `verify-backup` has proven the
recovery path end to end.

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
- Image: `podman build --platform linux/<arch> --timestamp <commit-time>
  --build-arg GO_BASE=<recorded base digest for that arch> --build-arg
  VERSION=X.Y.Z --build-arg REVISION=<commit> -f
  deploy/compose/Dockerfile .` on the same source tag, then `podman save
  --format=oci-archive`; the release reference without an architecture
  suffix is `podman manifest create`/`manifest add` over the two. The
  timestamp keeps the image config (and digest) stable across rebuilds of
  unchanged bytes, and `GO_BASE` is why the Dockerfile takes its builder
  as an argument: `golang:1.27-alpine` is pinned by digest, and `PROVENANCE.md`
  names the digest this cut actually built from, per architecture.
- Android: `tools/android-build.sh release` (under `nix develop
  .#android`) from the same source tag with the signing environment set;
  the rebuilt bytes should match except for the signature, which is what
  the published fingerprint attests.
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
| Cache image | any OCI runtime, `linux/amd64` and `linux/arm64` (the release reference is an image index; each archive is one platform, named in its filename), run as uid 10001 with a writable store directory (the image declares the layout); no shell inside, so readiness is `/readyz` |
| Compose deployment | a Compose-compatible runtime (Docker Compose or podman-compose are what the smokes drive); the nginx front image pinned to `1.29-alpine@sha256:5616878291a2eed594aee8db4dade5878cf7edcb475e59193904b198d9b830de` |
| Helm chart | Helm 3.13 or newer (4.x is what the flake shell carries and tests); charts install without cluster-admin: no chart asks for cluster-scoped rights |
| Kubernetes | validated against the v1.37 API schemas (`tools/helm-check.sh`); the cluster smoke runs `kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5`; nothing newer is assumed and nothing older is promised |
| Android app | `minSdk` 30; the Go bindings are cross-compiled from this source by the pinned toolchain (NDK r27), and the APK is signed by the one release key — installed from the GitHub Release, upgradable only under that key (see *Android release signing*) |
| Weather | one fixed region (the Netherlands), obtained by a RainVector cache from the KNMI Data Platform: the hosted cache or a self-hosted one. A cache user needs only the cache's HTTPS address; the provider credential belongs to whoever runs the cache (ADR 0013) |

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
  toolchain versions that ran, and the rebuild commands above. Hosted
  publishing now exists, and with it the attestations it promises: every
  release asset and the published image carry a build attestation signed
  by the workflow run that built them (*Publishing* shows the `gh
  attestation verify` commands), and the APK's non-repudiable statement is
  its release-key signature checked against the published fingerprint. The
  checksums and the rebuildable tag remain the statement that needs no
  trust in any build farm at all.
