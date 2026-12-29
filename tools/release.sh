#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# The release cut: one command that turns a tagged commit into the artifacts
# a release user can verify (issue #20, DESIGN.md 11.1). Every artifact
# carries the same version — the CLI binaries, the cache image, the packaged
# chart — and each of them can prove it: the binaries print it at
# `--version`, the image prints it the same way, and the chart states it
# twice. The version itself is not typed by anyone: the tool that reads
# GitVersion.yml computes it from the tags and the `+semver:` directives the
# commit messages already carry, and the tag is what pins the source.
#
# What the cut makes: a bundle whose file list and hashes are final —
# versioned CLI tarballs for the supported platforms, the cache image as an
# OCI archive, the packaged Helm chart, the dependency and weather licence
# records, a `PROVENANCE.md` naming the commit, the toolchain and the exact
# rebuild commands, and a `SHA256SUMS` covering every file published. The
# bundle carries no project or operator credential, and the script proves it
# by scanning the finished bundle — archive members included — for what a
# credential looks like before the checksums are written.
#
# What the cut verifies before calling the bundle ready: the release CLI
# binary answers its version and then runs the workflows a release CLI user
# runs — offline evaluation against a payload the release cache published from
# the controlled provider, which is where a provider credential now lives
# (ADR 0013) — and the release image runs the real Compose
# deployment through the same smoke the flake boots in a virtual machine,
# on the same runtime that built the image. The chart is linted and rendered
# by tools/helm-check.sh, and where a cluster driver exists the packaged
# chart and image additionally run the Kubernetes smoke. Skipped checks are
# reported as skipped, never as passed.
#
# Run from anywhere inside the repository, with the toolchains the flake
# pins — a runtime that needs privilege wants this shell to run under that
# privilege, because a sandboxed `nix develop --command` child cannot sudo:
#
#   nix develop .#deploy --command bash tools/release.sh
#   # or, host tools absent, with their store paths:
#   GO_BIN=... HELM_BIN=... GITVERSION_BIN=... SUDO=sudo \
#     bash tools/release.sh
#
# Overrides:
#   GITVERSION_BIN        the GitVersion tool (default: gitversion, then
#                         go-gitsemver; nix develop .#deploy carries it)
#   RELEASE_VERSION       an existing tag at HEAD to rebuild from
#                         (default: that tag if HEAD carries one, otherwise
#                         the number the version tool computes and the cut
#                         then tags)
#   GO_BIN / HELM_BIN     the Go and Helm tools (default: go, helm)
#   KUBECONFORM_BIN       passed through to tools/helm-check.sh, which wants
#                         it when PATH has no kubeconform
#   RUNTIME_CMD / SUDO    the runtime, and privilege for it; the runtime
#                         must be podman-compatible (save
#                         --format=oci-archive; docker save has no --format).
#                         A COMPOSE_CMD handed to the smoke wants the same
#                         privilege prefix when SUDO is set.
#   RELEASE_IMAGE         image reference to tag (default:
#                         ghcr.io/jasper-ben/rainvector-cache)
#   RELEASE_DIR           output directory (default: dist)
#   RELEASE_VERIFY_COMPOSE=0   skip the Compose deployment verification
#   RELEASE_VERIFY_K8S=1|0     run/skip the Kubernetes smoke even when a
#                         cluster driver is found (default: run if `kind`
#                         is on PATH; it needs a runtime the cluster can
#                         pull through)
#   RELEASE_SKIP_VERIFY=1      assemble only — the bundle is then marked
#                         unverified and must not be distributed
set -euo pipefail

# The same honesty tools/check.sh demands of its environment: a flag inherited
# from the operator's shell or Go env must not change what a release build
# contains while the release output still names this commit.
export LC_ALL=C GOTOOLCHAIN=local GOENV=off GOWORK=off GOFLAGS=
# The cut's one timestamp for image bytes is the commit's own time, passed as
# `--timestamp`; an inherited SOURCE_DATE_EPOCH — which `nix develop` exports
# for its own reproducibility — would compete with it, and a runtime that
# sees two claims to the fixpoint refuses the build. One timestamp, named.
unset SOURCE_DATE_EPOCH

say() { printf '\n==> %s\n' "$*"; }
die() { printf 'release: %s\n' "$*" >&2; exit 1; }

REPO=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
cd -- "$REPO"

GO=${GO_BIN:-go}
HELM=${HELM_BIN:-helm}
SUDO=${SUDO:-}
run_as() { if [[ -n $SUDO ]]; then $SUDO "$@"; else "$@"; fi }
read -r -a RUNTIME <<<"${RUNTIME_CMD:-podman}"
# Children that re-detect the runtime (compose-smoke) prefer an explicit
# RUNTIME_CMD over their sudo-prefixed default, so the exported value must
# carry the privilege this script was handed — or their runtime answers a
# different store than the one the image was built into.
if [[ -n $SUDO ]]; then
    export RUNTIME_CMD="$SUDO ${RUNTIME[*]}"
else
    export RUNTIME_CMD="${RUNTIME[*]}"
fi
IMAGE=${RELEASE_IMAGE:-ghcr.io/jasper-ben/rainvector-cache}
DIST=${RELEASE_DIR:-$REPO/dist}

command -v "$GO" >/dev/null || die 'no go: pass GO_BIN or use nix develop .#deploy'
command -v "$HELM" >/dev/null || die 'no helm: pass HELM_BIN or use nix develop .#deploy'

# The version tool: whichever name is present. What is required of it is the
# GitVersion interface — GitVersion.yml in the repository root, and a
# `--show-variable SemVer` that answers the next version — which is why this
# script names the tool but trusts only that contract.
GITVERSION=${GITVERSION_BIN:-}
if [[ -z $GITVERSION ]]; then
    for name in gitversion go-gitsemver; do
        if command -v "$name" >/dev/null; then
            GITVERSION=$name
            break
        fi
    done
fi
[[ -n $GITVERSION ]] ||
    die 'no gitversion (or go-gitsemver) on PATH: use nix develop .#deploy'

# The cut's own verdicts, so the final sheet can tell a skipped check from a
# passed one, and rehearsal from release.
declare -a verified=() skipped=()
# An optional machine-dependent skip (the cluster smoke) does not make a
# bundle unproven; a skipped required workflow does.
requirement_met=1

# --- the version, and the source it is pinned to ------------------------------

say 'Naming the version'
git rev-parse --git-dir >/dev/null 2>&1 || die 'not a git repository'
[[ -z $(git status --porcelain) ]] ||
    die 'the tree is dirty; a release is cut from committed source only'
COMMIT=$(git rev-parse HEAD)

head_tags=()
tags_at_head=$(git tag --points-at HEAD) || die 'cannot list the tags at HEAD'
while IFS= read -r t; do
    if [[ $t =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then head_tags+=("$t"); fi
done <<<"$tags_at_head"

if [[ -n ${RELEASE_VERSION:-} ]]; then
    TAG=$RELEASE_VERSION
    [[ $TAG == v* ]] || TAG=v$TAG
    [[ $TAG =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "RELEASE_VERSION=$TAG is not a version like v0.1.0"
    # An explicit version names a tag; if it does not exist here, the tree
    # being built is not the source that tag pins, and stamping it would be
    # provenance fiction.
    [[ " ${head_tags[*]-} " == *" $TAG "* ]] ||
        die "RELEASE_VERSION=$TAG is not a tag at HEAD; cut from a tag, or leave RELEASE_VERSION unset for the computed one"
elif [[ ${#head_tags[@]} -gt 0 ]]; then
    # One commit can carry several version tags (a republish, a mis-push);
    # the release is the highest of them, the one GitVersion would name —
    # taking an arbitrary first would cut one version and publish a name
    # the artifacts do not carry.
    TAG=$(printf '%s\n' "${head_tags[@]}" | sort -V | tail -n1)
else
    SEMVER=$("$GITVERSION" --show-variable SemVer) || die 'the version tool refused to answer'
    [[ $SEMVER =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
        die "the version tool answered $SEMVER; a release wants a plain X.Y.Z"
    TAG=v$SEMVER
    if git rev-parse -q --verify "refs/tags/$TAG" >/dev/null; then
        die "$TAG already exists elsewhere; cut from it, or from its successor"
    fi
    git tag -a "$TAG" -m "RainVector $TAG" "$COMMIT"
    say "Tagged $COMMIT as $TAG (the version the GitVersion tool computed from history)"
fi
VERSION=${TAG#v}
say "Releasing $TAG from commit $COMMIT"

say 'Checking the module'
# The source earns its stamp here, before anything is built from it: the
# same entry point `nix flake check` and the advisory workflow run, called
# as the script it is, not re-implemented here. The advisory verdict on
# develop is advice — a release must never lean on it, and equally must
# never cut a commit whose own tests it has not watched pass.
bash tools/check.sh
verified+=('build, vet, formatting and tests of every package in the module (tools/check.sh)')

# --- the artifacts ------------------------------------------------------------

OUT=$DIST/rainvector-$VERSION
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT
rm -rf "$OUT"
mkdir -p "$OUT"

# The stamps every artifact carries, and the flags that carry them.
STAMP="github.com/Jasper-Ben/RainVector/internal/version"
LDFLAGS="-s -w -X $STAMP.Version=$VERSION -X $STAMP.Revision=$COMMIT"
# -trimpath and -buildvcs=false keep the bytes reproducible from the tag; the
# commit belongs in the stamp and the provenance, not hidden in a build stamp
# a user cannot re-derive from the source.
GOBUILD=(-trimpath -buildvcs=false -ldflags "$LDFLAGS")

say 'Licence records'
mkdir -p "$OUT/LICENSES/go"
cp LICENSE "$OUT/LICENSE"
cp LICENSE "$OUT/LICENSES/MIT-rainvector"
{
    echo '# Dependency licence record'
    echo
    echo 'One directory per Go module that reaches a shipped binary,'
    echo '`<module path>@<version>`, holding the licence and notice texts that'
    echo 'module carries at its root; `go.sum` pins the exact bytes of each.'
    echo 'Why those licences are acceptable to redistribute under MIT is'
    echo 'recorded in DEPENDENCIES.md, and the weather data of a snapshot'
    echo 'is licensed separately: see weather-data.md beside this file.'
    echo
    echo '## Modules that reach a binary'
    echo
} >"$OUT/LICENSES/index.md"
# Every module whose code a shipped binary carries, by `go list -deps` over
# the two programs that ship. The main module is the project's own MIT,
# already above.
"$GO" mod download
"$GO" list -deps -test=false -f '{{with .Module}}{{if .Path}}{{.Path}} {{.Version}}{{end}}{{end}}' \
    ./cmd/rainvector ./cmd/rainvector-cache | sort -u |
    grep -v '^github.com/Jasper-Ben/RainVector ' >"$WORK/modules" ||
    die 'go list refused the shipped programs'
while read -r module version; do
    dir=$("$GO" list -m -f '{{.Dir}}' "$module@$version" 2>/dev/null || true)
    if [[ -z $dir ]]; then
        "$GO" mod download "$module" >/dev/null 2>&1 || true
        dir=$("$GO" list -m -f '{{.Dir}}' "$module@$version" 2>/dev/null || true)
    fi
    [[ -n $dir ]] || die "$module@$version is not in the module cache to be read"
    here=$OUT/LICENSES/go/$(tr '/' '+' <<<"$module")@$version
    mkdir -p "$here"
    names=''
    for pattern in LICENSE LICENCE COPYING COPYRIGHT NOTICE Patents; do
        for file in "$dir"/$pattern* "$dir"/${pattern,}*; do
            [[ -f $file ]] || continue
            cp "$file" "$here/" && names+=" $(basename "$file")"
        done
    done
    if [[ -z $names ]]; then
        rmdir "$here"
        printf -- '- `%s@%s`: no licence text at the module root — check its repository before redistributing\n' \
            "$module" "$version" >>"$OUT/LICENSES/index.md"
    else
        printf -- '- `%s@%s`:%s\n' "$module" "$version" "$names" >>"$OUT/LICENSES/index.md"
    fi
done <"$WORK/modules"
cat >"$OUT/LICENSES/weather-data.md" <<'EOF'
# Weather data record

The forecast a RainVector snapshot holds is redistributed weather data, and
it is not RainVector's to license: RainVector's MIT licence covers the code,
not the weather. What travels with every snapshot (in its provenance record,
readable offline) is restated here for whoever installs an artifact:

- Source: KNMI radar nowcast `radar_forecast` version 2.0, and the radar
  composite accumulation `nl_rdr_data_rtcor_5m` version 1.0 from which the
  domain mask is derived (docs/protocol.md names the pair every payload
  must state).
- Licence: Creative Commons Attribution 4.0 International (CC BY 4.0),
  https://creativecommons.org/licenses/by/4.0/ — as recorded for the KNMI
  Data Platform products.
- Attribution: credit "KNMI" as the source of the data, and state the
  forecast reference time of the snapshot being shown. The provider files
  themselves carry no attribution or licence string of any kind, so the
  snapshot record is what keeps the credit attached; the method and the
  attributed fixtures behind that fact are recorded in
  testdata/knmi/PROVENANCE.md.
- Transformations: unit-preserving rate normalisation, the fixed-domain
  mask, quantisation to the published snapshot encoding, and DEFLATE
  (docs/protocol.md, docs/feasibility/knmi-snapshot-encoding.md). KNMI
  accepts no liability for the redistribution; a deterministic nowcast is
  not a probability of staying dry (DESIGN.md 1.2).

Verify the current terms with the KNMI Data Platform before redistributing
at scale; the provider-policy gate of DESIGN.md 4.3 applies to direct
access, not to what this record licenses.
EOF

say 'CLI binaries'
# The platforms a release user is promised: Linux on the two architectures,
# the same pair the flake builds and checks. Everything else builds from
# source with the commands in docs/releasing.md.
HOSTARCH=$("$GO" env GOARCH)
for pair in linux-amd64 linux-arm64; do
    os=${pair%-*} arch=${pair#*-}
    stage=$WORK/stage-$pair
    mkdir -p "$stage/rainvector-$VERSION"
    (
        export CGO_ENABLED=0 GOOS=$os GOARCH=$arch
        "$GO" build "${GOBUILD[@]}" -o "$stage/rainvector-$VERSION/rainvector" ./cmd/rainvector
    ) || die "building $pair failed"
    cp LICENSE "$stage/rainvector-$VERSION/"
    cp -R "$OUT/LICENSES" "$stage/rainvector-$VERSION/LICENSES"
    printf 'version=%s\ncommit=%s\n' "$VERSION" "$COMMIT" >"$stage/rainvector-$VERSION/VERSION"
    # Sorted names, numeric ownership, a fixed mtime: the same tag rebuilt
    # gives the same tar, and the bytes inside come from -trimpath without
    # a VCS stamp (see the rebuild commands in PROVENANCE.md).
    tar -C "$stage" --sort=name --owner=0 --group=0 --numeric-owner \
        --mtime=@0 -cf "$WORK/blob-$pair.tar" "rainvector-$VERSION"
    gzip -n -c "$WORK/blob-$pair.tar" >"$OUT/rainvector_${VERSION}_${os}_${arch}.tar.gz"
    cp "$stage/rainvector-$VERSION/rainvector" "$WORK/rainvector-$pair"
    say "  rainvector_${VERSION}_${os}_${arch}.tar.gz"
done

say 'Cache image'
run_as "${RUNTIME[@]}" version >/dev/null 2>&1 ||
    die 'no container runtime: pass RUNTIME_CMD (and SUDO for a runtime that wants privilege)'
IMAGE_REF=$IMAGE:$VERSION
# The architectures the release promises. The default is the cutting
# machine's own — what every cut has always made — and a hosted cut names
# both supported platforms. Building for a foreign architecture runs its
# compile steps under the runtime's binfmt (qemu); a cut that cannot *run*
# what it built stops there rather than shipping an unverified image.
read -r -a IMAGE_ARCHES <<<"${RELEASE_IMAGE_ARCHES:-$HOSTARCH}"
for want in ${IMAGE_ARCHES[@]+"${IMAGE_ARCHES[@]}"}; do
    [[ $want == amd64 || $want == arm64 ]] ||
        die "RELEASE_IMAGE_ARCHES names '$want'; the release supports amd64 and arm64"
done
# One timestamp for the whole image, the commit's own: podman stamps builds
# with the wall clock otherwise, and every rebuild would carry a different
# config — and a different digest — from bytes that did not change.
build_epoch=$(git log -1 --format=%ct HEAD)
declare -a arch_refs=() arch_bases=()
host_ref=$IMAGE_REF
for arch in ${IMAGE_ARCHES[@]+"${IMAGE_ARCHES[@]}"}; do
    # With one architecture the image answers to the release reference
    # itself; with several, each gets a staging reference and the release
    # reference becomes the index that stands over them.
    ref=$IMAGE_REF
    ((${#IMAGE_ARCHES[@]} > 1)) && ref=$IMAGE:$VERSION-$arch
    [[ $arch == "$HOSTARCH" ]] && host_ref=$ref
    # The tag-plus-index digest pins the builder across platforms. Pulling it
    # for each architecture yields the platform-specific digest below, which
    # the build and provenance consume; tag movement cannot change the bytes.
    run_as "${RUNTIME[@]}" pull --platform "linux/$arch" \
        docker.io/library/golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa >/dev/null ||
        die "could not pull the builder base for linux/$arch (foreign builds need qemu binfmt: apt install qemu-user-static)"
    base_digest=$(run_as "${RUNTIME[@]}" inspect --format '{{index .RepoDigests 0}}' \
        docker.io/library/golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa 2>/dev/null || true)
    [[ -n $base_digest ]] ||
        die 'the runtime reported no digest for the pinned builder base; refusing a release without its platform digest'
    run_as "${RUNTIME[@]}" build --platform "linux/$arch" --timestamp "$build_epoch" \
        --build-arg "GO_BASE=$base_digest" \
        --build-arg "VERSION=$VERSION" --build-arg "REVISION=$COMMIT" \
        -t "$ref" -f deploy/compose/Dockerfile . ||
        die "building the linux/$arch image failed"
    # An OCI archive is what ships: `podman load` and `docker load` both
    # read it, and the name says what is inside and for what, rather than
    # leaving the runtime's default to decide.
    # The archive is staged where the runtime can write it: some workspace
    # filesystems answer a streaming tar writer with I/O errors, and a
    # release artifact does not live where a runtime stumbles.
    image_archive=$WORK/rainvector-cache_${VERSION}_linux_${arch}-oci.tar
    run_as "${RUNTIME[@]}" save --format=oci-archive -o "$image_archive" \
        "$ref" || die "saving the linux/$arch image failed"
    # Opened to the world inside the scratch directory, carried in by the
    # unprivileged user: some shared workspace filesystems refuse writes by
    # the runtime's privileged user outright, while the ordinary user who
    # owns the checkout writes them fine.
    run_as chmod 644 "$image_archive" || die 'the image archive was left unreadable'
    mv "$image_archive" \
        "$OUT/rainvector-cache_${VERSION}_linux_${arch}-oci.tar" || die 'staging the image failed'
    # The image answers with its own stamp, which is how "the artifacts
    # match" is a fact an operator can check rather than a promise in a
    # file — and every architecture answers before the cut continues, under
    # emulation where the machine is not of that architecture itself.
    printed=$(run_as "${RUNTIME[@]}" run --rm "$ref" --version) ||
        die "the linux/$arch image would not answer --version (foreign architectures need qemu binfmt)"
    [[ $printed == "rainvector-cache $VERSION ($COMMIT)" ]] ||
        die "the linux/$arch image answers '$printed' for --version, not the release stamp"
    arch_refs+=("$ref") arch_bases+=("$base_digest")
    say "  rainvector-cache_${VERSION}_linux_${arch}-oci.tar ($ref answers '$printed')"
done
if ((${#IMAGE_ARCHES[@]} > 1)); then
    # One reference, both platforms: an OCI image index so a pull from any
    # supported host resolves to the image built for it (issue #35).
    run_as "${RUNTIME[@]}" manifest create "$IMAGE_REF" >/dev/null ||
        die 'creating the multi-platform index failed'
    for ref in "${arch_refs[@]}"; do
        run_as "${RUNTIME[@]}" manifest add "$IMAGE_REF" "$ref" >/dev/null ||
            die 'adding an image to the index failed'
    done
    say "  $IMAGE_REF is now the ${IMAGE_ARCHES[*]} index (each image verified on its own first)"
fi

say 'Helm chart'
# The tag's version replaces what Chart.yaml says, in both of its fields:
# one release number, four artifacts, no hand-editing.
"$HELM" package deploy/helm/rainvector --version "$VERSION" --app-version "$VERSION" \
    --destination "$OUT" >/dev/null || die 'packaging the chart failed'
CHART_TGZ=$OUT/rainvector-$VERSION.tgz
"$HELM" show chart "$CHART_TGZ" | grep -qE "^version: $VERSION\$" ||
    die 'the packaged chart does not state its version'
"$HELM" show chart "$CHART_TGZ" | grep -qE "^appVersion: \"?$VERSION\"?\$" ||
    die 'the packaged chart does not name the release it deploys'
say "  $(basename "$CHART_TGZ") (version and appVersion $VERSION)"

# --- checksums and provenance -------------------------------------------------
# The provenance file is written before the checksums, because it is itself
# published and hashed; the checksums are the last bytes written, and then
# nothing else may join the bundle.

say 'Provenance'
{
    printf '# RainVector %s — build provenance\n\n' "$VERSION"
    printf 'Source: `%s` commit `%s`, clean tree, tag `%s`.\n' \
        "$(git remote get-url origin 2>/dev/null | sed -E 's#://[^@/]*@#://#')" "$COMMIT" "$TAG"
    printf 'Version: computed by `%s` (%s) from GitVersion.yml in this source (tags plus the `+semver:` commit directives).\n\n' \
        "$GITVERSION" "$(command -v "$GITVERSION" || echo "$GITVERSION")"
    printf '## Toolchain\n\n'
    printf -- '- %s\n' "$("$GO" version)"
    printf -- '- %s\n' "$("$HELM" version --short 2>/dev/null || "$HELM" version | head -1)"
    printf -- '- %s (%s)\n' "$(run_as "${RUNTIME[@]}" version --format '{{.Client.Version}}' 2>/dev/null || echo unknown)" "container runtime"
    printf -- '- %s\n' "$(tar --version | head -1)"
    for i in "${!arch_refs[@]}"; do
        printf -- '- builder base (linux/%s): %s\n' "${IMAGE_ARCHES[i]}" "${arch_bases[i]}"
    done
    printf -- '- image build timestamp: @%s (the commit time, `--timestamp`)\n\n' "$build_epoch"
    printf '## Artifacts and how to rebuild each\n\n'
    printf -- '- CLI tarballs: `CGO_ENABLED=0 GOOS=linux GOARCH=<arch> go build %s -o rainvector ./cmd/rainvector`,\n' \
        "${GOBUILD[*]@Q}"
    printf '  packed with `tar --sort=name --owner=0 --group=0 --numeric-owner --mtime=@0` and `gzip -n`\n  alongside `LICENSE`, `LICENSES/` and a `VERSION` file naming this tag and commit.\n'
    for i in "${!arch_refs[@]}"; do
        printf -- '- Image (linux/%s): `%s build --platform linux/%s --timestamp %s --build-arg GO_BASE=%s --build-arg VERSION=%s --build-arg REVISION=%s -f deploy/compose/Dockerfile .`,\n' \
            "${IMAGE_ARCHES[i]}" "${RUNTIME[*]}" "${IMAGE_ARCHES[i]}" "$build_epoch" "${arch_bases[i]}" "$VERSION" "$COMMIT"
        printf '  then `%s save --format=oci-archive`. The image carries no credentials: the Dockerfile\n  copies the built binary, the CA bundle, and nothing else.\n' "${RUNTIME[*]}"
    done
    if ((${#IMAGE_ARCHES[@]} > 1)); then
        printf '  A reference to the release version without an architecture suffix is the image index\n  naming both: `%s manifest create` and `manifest add` of the two builds above.\n' "${RUNTIME[*]}"
    fi
    printf -- '- Chart: `%s package deploy/helm/rainvector --version %s --app-version %s`.\n\n' "$HELM" "$VERSION" "$VERSION"
    printf 'A rebuild from the same tag should produce byte-identical CLI tarballs and, from the same\nbuilder base digest, the same image. Helm records file times from the checkout, so a\nchart package can differ in tar metadata while its contents hash the same; compare\n`Chart.yaml` and the templates before trusting a mismatch.\n\n'
    printf 'Verify every file of the bundle against SHA256SUMS (`sha256sum -c`), then ask each\nbinary `--version`: the tag and commit above are what they must print.\n'
    printf '\n## Credentials\n\n'
    printf 'No project or operator credential is in any artifact: images and\nbinaries embed no keys, the chart takes storage and provider credentials as\noperator Secrets, and every file — every archive member and every file\ninside a layer archive, this record included — is scanned for private-key\nand cloud-credential shapes before SHA256SUMS is written.\n'
} >"$OUT/PROVENANCE.md"

# --- the credential scan, before the checksums --------------------------------

# Nothing leaves unscanned: loose files, chart and tarball members, the
# files inside the image's layer archives, and this provenance record
# itself. No pattern names a value from this repository's own world: what
# is sought is credential *shape*, so that an accidentally packaged .env
# or key fails the cut rather than the audit.
secret_pattern='(?i)aws_(secret|access)_key=[^[:space:]]|AKIA[A-Z0-9]{16}|-----BEGIN [A-Z ]*PRIVATE KEY-----|(?i)(api[_-]?key|access[_-]?key|secret[_-]?key|password|token)[[:space:]]*[:=][[:space:]]*"?[A-Za-z0-9+/-]{16,}'
scan_out=$WORK/scan-hit
: >"$scan_out"
# grep answers 1 for no match and more than 1 for trouble; only the first
# is a clean result, and trouble stops the cut rather than passing silently.
scan_file() { # scan_file <label> <file>
    local rc=0
    grep -qiP "$secret_pattern" "$2" || rc=$?
    if [[ $rc == 0 ]]; then
        echo "$1" >>"$scan_out"
    elif [[ $rc != 1 ]]; then
        die "the credential scan could not read $1"
    fi
}
while IFS= read -r -d '' file; do
    scan_file "$file" "$file"
done < <(find "$OUT" -type f ! -name '*.tar' ! -name '*.tar.gz' ! -name '*.tgz' -print0)
# Archives hide inside archives: an OCI layer is a tarball among blobs, and
# the files that constitute an image live inside those. One level is the
# shape of the problem (archive, member archive, plain files), so the walk
# goes to it and no deeper; a member that is not an archive was already
# scanned as the bytes it is.
scan_inside() { # scan_inside <label> <file> <depth>
    local label=$1 file=$2 depth=$3 tree member
    [[ $depth -le 3 ]] || return 0
    tree=$WORK/scan-tree-$depth-$RANDOM
    rm -rf "$tree"
    mkdir -p "$tree"
    # A member that does not even list is not an archive; its bytes were
    # already scanned. A member that lists but will not unpack — a full
    # scratch disk, a truncated stream — is an archive this scan cannot
    # see inside, and an unseen inside is not a clean inside: the cut ends.
    local listed=
    if tar -tzf "$file" >/dev/null 2>&1; then
        listed=gzipped
    elif tar -tf "$file" >/dev/null 2>&1; then
        listed=plain
    else
        rm -rf "$tree"
        return 0
    fi
    if [[ $listed == gzipped ]]; then
        tar -xzf "$file" -C "$tree" 2>/dev/null ||
            die "a nested archive lists but will not unpack: $label"
    else
        tar -xf "$file" -C "$tree" 2>/dev/null ||
            die "a nested archive lists but will not unpack: $label"
    fi
    while IFS= read -r -d '' member; do
        scan_file "$label/${member#"$tree"/}" "$member"
        scan_inside "$label/${member#"$tree"/}" "$member" $((depth + 1))
    done < <(find "$tree" -type f -print0)
    if find "$tree" -name '.env*' -print -quit | grep -q .; then
        echo "$label (member name)" >>"$scan_out"
    fi
    rm -rf "$tree"
}
# An OCI archive declares its contents: every blob an index or manifest
# names must be present, and a named blob must be openable — JSON or a
# listing tar — because "referenced but unreadable" is exactly how a
# layer hides from a scan that shrugs at extraction errors.
scan_oci() { # scan_oci <archive> <extracted-root>
    local root=$2 mf blob d d2
    [[ -f $root/index.json ]] || die "$1 carries no OCI index"
    while IFS= read -r d; do
        mf=$root/blobs/sha256/$d
        [[ -f $mf ]] || die "$1 references blob sha256:$d but does not carry it"
        while IFS= read -r d2; do
            blob=$root/blobs/sha256/$d2
            [[ -f $blob ]] || die "$1 references blob sha256:$d2 but does not carry it"
            if ! { tar -tzf "$blob" >/dev/null 2>&1 || tar -tf "$blob" >/dev/null 2>&1 ||
                grep -qE '^[{[]' <(head -c 1024 "$blob"); }; then
                die "$1 hides a manifest member (blob sha256:$d2) that is neither readable content nor an archive"
            fi
        done < <(grep -oE 'sha256:[a-f0-9]{64}' "$mf" | sed 's/^sha256://' | sort -u)
    done < <(grep -oE 'sha256:[a-f0-9]{64}' "$root/index.json" | sed 's/^sha256://' | sort -u)
}
scan_tree=$WORK/scan-tree
while IFS= read -r -d '' archive; do
    rm -rf "$scan_tree"
    mkdir -p "$scan_tree"
    case $archive in
        *.gz | *.tgz) tar -xzf "$archive" -C "$scan_tree" || die "cannot read the members of $archive" ;;
        *) tar -xf "$archive" -C "$scan_tree" || die "cannot read the members of $archive" ;;
    esac
    if [[ $archive == *-oci.tar ]]; then
        scan_oci "$archive" "$scan_tree"
    fi
    while IFS= read -r -d '' member; do
        scan_file "$archive (member ${member#"$scan_tree"/})" "$member"
        scan_inside "$archive (member ${member#"$scan_tree"/})" "$member" 2
    done < <(find "$scan_tree" -type f -print0)
    if find "$scan_tree" -name '.env*' -print -quit | grep -q .; then
        echo "$archive (member name)" >>"$scan_out"
    fi
done < <(find "$OUT" -type f \( -name '*.tar' -o -name '*.tar.gz' -o -name '*.tgz' \) -print0)
if loose=$(find "$OUT" -name '.env*' -print -quit) && [[ -n $loose ]]; then
    echo "$loose (loose)" >>"$scan_out"
fi
if [[ -s $scan_out ]]; then
    cat "$scan_out" >&2
    die 'credential-shaped bytes in the bundle (names above)'
fi
say 'Credential scan: no key shapes in any file or archive member'

say 'Checksums'
(
    cd "$OUT"
    find . -type f ! -name SHA256SUMS -print0 | LC_ALL=C sort -z | xargs -0 sha256sum
) >"$OUT/SHA256SUMS"
tar -C "$DIST" -czf "$DIST/rainvector-$VERSION-bundle.tar.gz" --sort=name \
    --owner=0 --group=0 --numeric-owner --mtime=@0 -h "rainvector-$VERSION"

# Tools that shell out to a bare `podman` (podman-compose, kind) inherit
# PATH, not anyone's privilege prefix: where the runtime needs sudo, the
# children's PATH gets a podman that carries it.
shimmed_path=$PATH
if [[ -n $SUDO ]]; then
    # sudo inside sudo is refused (the first sudo leaves no_new_privs on the
    # child), so the shim asks who is calling: a child that already runs
    # privileged execs the runtime directly; an unprivileged one pays for
    # the privilege. The absolute path is what the shim resolves to, so it
    # cannot recurse into itself.
    real_runtime=$(command -v "${RUNTIME[0]}" 2>/dev/null) ||
        die 'the runtime is not on PATH to be shimmed for privileged children'
    mkdir -p "$WORK/bin"
    {
        # bash, not /bin/sh: this Debian's dash marks script executions
        # no-new-privs, which would make the sudo branch refuse.
        printf '#!/usr/bin/env bash\n'
        printf 'if [ "$(id -u)" = 0 ]; then\n'
        printf '    exec %s "$@"\n' "$real_runtime"
        printf 'fi\n'
        printf 'exec %s %s "$@"\n' "$SUDO" "$real_runtime"
    } >"$WORK/bin/podman"
    chmod +x "$WORK/bin/podman"
    shimmed_path=$WORK/bin:$PATH
fi

if [[ ${RELEASE_SKIP_VERIFY:-} == 1 ]]; then
    skipped+=('every workflow verification (RELEASE_SKIP_VERIFY=1): this bundle is NOT distribution-ready')
    requirement_met=0
else
    say 'Verifying the release CLI against its workflows'
    RV=("$WORK/rainvector-linux-$HOSTARCH")
    [[ -x "${RV[0]}" ]] || die "no release binary for this host ($HOSTARCH) to verify with"
    stamp=$("${RV[@]}" --version)
    [[ $stamp == "rainvector $VERSION ($COMMIT)" ]] ||
        die 'the release binary does not print its release stamp'
    # The other binary is *run*, not just listed: where qemu user-mode
    # emulation is installed (the hosted cut installs it), the foreign
    # architecture's release binary answers for itself. Where it is not,
    # the tarball is at least proven readable, and the rebuild commands in
    # PROVENANCE.md remain the trust model for that platform.
    other=$([[ $HOSTARCH == amd64 ]] && echo arm64 || echo amd64)
    qemu_name=$([[ $other == arm64 ]] && echo qemu-aarch64 || echo qemu-x86_64)
    tar -tzf "$OUT/rainvector_${VERSION}_linux_${other}.tar.gz" >/dev/null ||
        die "the other architecture's tarball is unreadable"
    # The emulator is spelled two ways depending on how qemu was
    # installed; the hosted cut (RELEASE_REQUIRE_QEMU=1) has no excuse for
    # missing either, and says so instead of quietly shipping unrun bytes.
    qemu=$(command -v "$qemu_name" || command -v "$qemu_name-static" || true)
    if [[ -n $qemu ]]; then
        ostamp=$("$qemu" "$WORK/rainvector-linux-$other" --version) ||
            die "the $other binary did not run under $qemu"
        [[ $ostamp == "rainvector $VERSION ($COMMIT)" ]] ||
            die "the $other binary does not print its release stamp under emulation"
        say "  the $HOSTARCH binary answers '$stamp'; the $other binary answered '$ostamp' under $(basename "$qemu")"
    elif [[ ${RELEASE_REQUIRE_QEMU:-} == 1 ]]; then
        die "RELEASE_REQUIRE_QEMU=1 but neither $qemu_name nor ${qemu_name}-static exists; the $other binary cannot be verified here"
    else
        say "  the $HOSTARCH binary answers '$stamp'; $other ships from the same stamps ($qemu_name not installed here)"
    fi
    PROVIDER=$WORK/rvtestprovider
    CACHE=$WORK/rainvector-cache
    "$GO" build -o "$PROVIDER" ./cmd/rvtestprovider
    "$GO" build -o "$CACHE" ./cmd/rainvector-cache
    port=''
    for _ in $(seq 1 20); do
        candidate=$((18000 + RANDOM % 20000))
        curl -s -o /dev/null --max-time 1 "http://127.0.0.1:$candidate/" || { port=$candidate; break; }
    done
    [[ -n $port ]] || die 'no free loopback port for the controlled provider'
    "$PROVIDER" serve --listen "127.0.0.1:$port" --fixtures "$REPO/testdata/knmi" \
        --pair 202602150000 &
    provider_pid=$!
    ingest_pid=''
    trap 'kill $provider_pid $ingest_pid 2>/dev/null || true; rm -rf "$WORK"' EXIT
    for _ in $(seq 1 60); do
        code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 1 "http://127.0.0.1:$port/" || true)
        [[ $code != 000 && -n $code ]] && break
        sleep 0.5
    done
    curl -s -o /dev/null --max-time 2 "http://127.0.0.1:$port/" ||
        die 'the controlled provider did not come up'
    printf 'fake-open-data-key\n' >"$WORK/key"
    chmod 600 "$WORK/key"
    # The key belongs to the cache's ingestion here and to no client (ADR 0013),
    # so this is the half of the release that holds a provider credential: it
    # turns the committed fixtures into the one payload the release CLI then
    # reads offline. Refreshing from a served cache over TLS is what the Compose
    # smoke below proves with the same release binary.
    "$CACHE" ingest --root "$WORK/cache" --api-url "http://127.0.0.1:$port" \
        --key-file "$WORK/key" --notifications off --poll-interval 1s \
        >"$WORK/ingest.log" 2>&1 &
    ingest_pid=$!
    # The pointer is what a publication is: an object already in the shelf but
    # not yet named by a manifest is nobody's forecast, and reading it would be
    # the release reading a half-finished publication (ADR 0005). So wait for
    # the manifest, and take the bytes that one pointer names.
    published=''
    for _ in $(seq 1 120); do
        published=$(find "$WORK/cache/state/latest" -name '*.json' -print -quit 2>/dev/null || true)
        [[ -n $published ]] && break
        sleep 0.5
    done
    kill $ingest_pid 2>/dev/null || true
    wait "$ingest_pid" 2>/dev/null || true
    kill $provider_pid 2>/dev/null || true
    wait "$provider_pid" 2>/dev/null || true
    [[ -n $published ]] ||
        die "the release cache committed no manifest: $(tail -5 "$WORK/ingest.log")"
    # The manifest's own reference is the payload, not merely some payload: an
    # object on the shelf that no pointer names is a half-finished publication,
    # and one that is missing while named is the failure ADR 0005 forbids.
    digest=$(grep -o 'api/v1/objects/[0-9a-f]\{64\}\.bin\.zz' "$published" | head -1 |
        grep -o '[0-9a-f]\{64\}')
    snapshot=$WORK/cache/objects/$digest.bin.zz
    [[ -n $digest && -f $snapshot ]] ||
        die "the manifest $published names no payload the shelf holds"
    cat >"$WORK/ride.gpx" <<'GPX'
<?xml version="1.0" encoding="UTF-8"?>
<gpx version="1.1" creator="release-verify" xmlns="http://www.topografix.com/GPX/1/1">
  <trk><name>release</name><trkseg>
    <trkpt lat="51.980" lon="5.900"><ele>0</ele></trkpt>
    <trkpt lat="51.980" lon="5.936"><ele>0</ele></trkpt>
  </trkseg></trk>
</gpx>
GPX
    "${RV[@]}" trip --gpx "$WORK/ride.gpx" --speed 30 --depart 2026-02-15T00:15:00Z \
        --snapshot "$snapshot" >"$WORK/trip.out" || die 'trip over the published snapshot failed'
    grep -q 'coverage=' "$WORK/trip.out" || die "trip answered without coverage: $(cat "$WORK/trip.out")"
    "${RV[@]}" compare --gpx "$WORK/ride.gpx" --speed 30 \
        --earliest 2026-02-15T00:05:00Z --latest 2026-02-15T01:05:00Z --spacing 30m \
        --snapshot "$snapshot" >/dev/null || die 'compare over the published snapshot failed'
    verified+=('the release cache ingested the controlled provider behind a key no client holds, and the release CLI evaluated a trip and compared a window from the payload that published')

    if [[ ${RELEASE_VERIFY_COMPOSE:-1} != 1 ]]; then
        skipped+=('the Compose deployment verification (RELEASE_VERIFY_COMPOSE=0)')
        requirement_met=0
    elif ! run_as "${RUNTIME[@]}" version >/dev/null 2>&1; then
        die 'the Compose deployment verification wants a container runtime; pass RELEASE_VERIFY_COMPOSE=0 only if you know why'
    else
        say 'Verifying the release image with the Compose deployment'
        smoke_provider=localhost/rainvector-testprovider-smoke:local
        run_as "${RUNTIME[@]}" build -t "$smoke_provider" \
            -f deploy/compose/smoke/provider.Dockerfile . || die 'building the smoke provider failed'
        # A compose tool that shells out to `podman` cannot do it through a
        # nested sudo — the exec boundary of its own launcher leaves
        # no_new_privs — so it is handed up already privileged, and its
        # child podman calls then need no privilege of their own.
        if [[ -n $SUDO && -z ${COMPOSE_CMD:-} && ${RUNTIME[0]} == podman ]] &&
            command -v podman-compose >/dev/null; then
            export COMPOSE_CMD="$SUDO $(command -v podman-compose)"
        fi
        SMOKE_CACHE_IMAGE=$host_ref SMOKE_PROVIDER_IMAGE=$smoke_provider \
            SMOKE_UP_ARGS=--no-build SUDO=$SUDO RAINVECTOR_BIN=${RV[0]} \
            PATH=$shimmed_path \
            bash tools/compose-smoke.sh ||
            die 'the Compose deployment of the release image failed its smoke'
        verified+=('the release image served the Compose cache contract end to end (filesystem store; the bucket pairing is what nix flake check drives in its virtual machine)')
    fi

    k8s_want=${RELEASE_VERIFY_K8S:-auto}
    if [[ $k8s_want == auto ]] && command -v kind >/dev/null; then k8s_want=1; fi
    if [[ $k8s_want == 1 ]]; then
        say 'Verifying the release image and package with the Kubernetes smoke'
        SMOKE_CACHE_IMAGE=$host_ref SMOKE_CHART=$CHART_TGZ PATH=$shimmed_path \
            SUDO=$SUDO bash tools/helm-smoke.sh ||
            die 'the packaged chart and release image failed the Kubernetes smoke'
        verified+=('the packaged chart and release image passed the Kubernetes smoke')
    else
        skipped+=('the Kubernetes smoke (needs a cluster driver; RELEASE_VERIFY_K8S=1 on a machine with one)')
    fi

    say 'Verifying the chart itself'
    bash tools/helm-check.sh >/dev/null || die 'the chart failed its own check'
    if [[ ${HELM_CHECK_ALLOW_OFFLINE:-} == 1 ]]; then
        verified+=('the chart passed helm-check (lint, render shapes, refusals; schemas unchecked, HELM_CHECK_ALLOW_OFFLINE=1)')
        requirement_met=0
    else
        verified+=('the chart passed helm-check (lint, render shapes, schema, refusals)')
    fi
fi

# --- the distribution sheet ---------------------------------------------------

say "Release $TAG assembled in $OUT"
(
    cd "$OUT"
    printf '%-58s %s\n' artifact sha256
    grep -v 'LICENSES/' SHA256SUMS | awk '{printf "%-58s %s\n", $2, $1}'
)
for note in ${verified[@]+"${verified[@]}"}; do printf 'verified: %s\n' "$note"; done
for note in ${skipped[@]+"${skipped[@]}"}; do printf 'skipped:  %s\n' "$note"; done
if [[ $requirement_met != 1 ]]; then
    printf '\nThe cut skipped a workflow a distribution needs; this bundle is assembled, not proven.\n'
fi

cat <<EOF

To publish (nothing was pushed). The bundle tarball holds exactly the files
SHA256SUMS names; publishing it (or the directory's files one by one) keeps
\`sha256sum -c\` true for whoever downloads the release:
  git push origin $TAG
  gh release create $TAG \\
      --title "RainVector $TAG" \\
      --notes '<release notes quoting PROVENANCE.md>' \\
      $DIST/rainvector-$VERSION-bundle.tar.gz
  ${SUDO:+$SUDO }${RUNTIME[*]} push $IMAGE_REF     # the same version the chart's appVersion names
EOF
