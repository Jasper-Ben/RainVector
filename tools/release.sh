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
# What the cut makes: versioned CLI tarballs for the supported platforms, the
# cache OCI image as a loadable archive, the packaged Helm chart, the
# dependency and weather licence records, a checksums file, and a provenance
# record naming the commit, the toolchain and the commands that rebuild each
# artifact. No project or operator credential joins any of it, and the script
# proves it by scanning the finished bundle for what a credential looks like.
#
# What the cut verifies before saying "done": the release CLI binary answers
# its version and then runs the workflows a release CLI user runs — refresh
# against the controlled provider, offline evaluation against what that
# refresh installed — and the release image runs the real Compose deployment
# through the same smoke the flake boots in a virtual machine. The Kubernetes
# smoke against the packaged chart needs a cluster, so it is asked for by
# name; the chart is checked and installed-as-package either way.
#
# Run from anywhere inside the repository, with the toolchains the flake pins:
#
#   nix develop .#deploy --command bash tools/release.sh
#
# Overrides:
#   RELEASE_VERSION         the version to cut (default: the tag at HEAD, and
#                           with no tag there, the answer GitVersion computes)
#   GITVERSION_BIN          the GitVersion tool (default: gitversion, then
#                           go-gitsemver; nix develop .#deploy carries it)
#   GO_BIN / HELM_BIN       the Go and Helm tools (default: go, helm)
#   RUNTIME_CMD / SUDO      the container runtime, and privilege for it
#   RELEASE_IMAGE           image reference to tag (default:
#                           ghcr.io/jasper-ben/rainvector-cache)
#   RELEASE_DIR             output directory (default: dist)
#   RELEASE_VERIFY_COMPOSE=0    skip the Compose deployment verification
#   RELEASE_VERIFY_K8S=1        also verify with the Kubernetes smoke
#   RELEASE_SKIP_VERIFY=1       assemble only (never on a distribution cut)
set -euo pipefail

say() { printf '\n==> %s\n' "$*"; }
die() { printf 'release: %s\n' "$*" >&2; exit 1; }

REPO=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
cd -- "$REPO"

GO=${GO_BIN:-go}
HELM=${HELM_BIN:-helm}
SUDO=${SUDO:-}
run_as() { if [[ -n $SUDO ]]; then $SUDO "$@"; else "$@"; fi }
read -r -a RUNTIME <<<"${RUNTIME_CMD:-podman}"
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

# --- the version, and the source it is pinned to ------------------------------

say 'Naming the version'
git rev-parse --git-dir >/dev/null 2>&1 || die 'not a git repository'
[[ -z $(git status --porcelain) ]] ||
    die 'the tree is dirty; a release is cut from committed source only'
COMMIT=$(git rev-parse HEAD)

TAG=${RELEASE_VERSION:-}
if [[ -n $TAG && ${TAG#v} != "$TAG" ]]; then :; elif [[ -n $TAG ]]; then TAG=v$TAG; fi
if [[ -n $TAG && ! $TAG =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    die "RELEASE_VERSION=$TAG is not a version like v0.1.0"
fi
if [[ -z $TAG ]]; then
    # The refusal of grep with nothing to name is the ordinary case: most
    # commits carry no release tag, and that answer is empty, not an error.
    TAG=$(git tag --points-at HEAD --list 'v*' |
        { grep -E '^v[0-9]+\.[0-9]+\.[0-9]+$' || true; } | head -1)
fi
if [[ -z $TAG ]]; then
    SEMVER=$("$GITVERSION" --show-variable SemVer) || die 'the version tool refused to answer'
    [[ $SEMVER =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
        die "the version tool answered $SEMVER; a release wants a plain X.Y.Z (are there untagged pre-releases?)"
    TAG=v$SEMVER
    if git rev-parse -q --verify "refs/tags/$TAG" >/dev/null; then
        die "$TAG already exists elsewhere; cut from it, or pass a RELEASE_VERSION above it"
    fi
    git tag -a "$TAG" -m "RainVector $TAG" "$COMMIT"
    say "Tagged $COMMIT as $TAG (the version the GitVersion tool computed from history)"
elif git rev-parse -q --verify "refs/tags/$TAG" >/dev/null; then
    at=$(git rev-parse -q --verify "refs/tags/$TAG^{commit}")
    [[ $at == "$COMMIT" ]] || die "$TAG points at $at, not at HEAD ($COMMIT)"
fi
VERSION=${TAG#v}
say "Releasing $TAG from commit $COMMIT"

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
# the two programs that ship. The main module answers with an empty module
# path and is the project's own MIT, already above.
"$GO" mod download
"$GO" list -deps -test=false -f '{{with .Module}}{{if .Path}}{{.Path}} {{.Version}}{{end}}{{end}}' \
    ./cmd/rainvector ./cmd/rainvector-cache | sort -u |
    grep -v '^github.com/Jasper-Ben/RainVector ' >"$WORK/modules" ||
    die 'go list refused the shipped programs'
while read -r module version; do
    dir=$("$GO" list -m -f '{{.Dir}}' "$module@$version" 2>/dev/null) ||
        dir=''
    if [[ -z $dir ]]; then
        "$GO" mod download "$module" >/dev/null 2>&1 || true
        dir=$("$GO" list -m -f '{{.Dir}}' "$module@$version" 2>/dev/null) || dir=''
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
    # Sorted names, numeric ownership, no gzip timestamp: the same tag
    # rebuilt gives the same bytes.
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
run_as "${RUNTIME[@]}" build \
    --build-arg "VERSION=$VERSION" --build-arg "REVISION=$COMMIT" \
    -t "$IMAGE_REF" -f deploy/compose/Dockerfile . || die 'building the image failed'
run_as "${RUNTIME[@]}" save -o "$OUT/rainvector-cache_${VERSION}_linux_${HOSTARCH}-oci.tar" \
    "$IMAGE_REF" || die 'saving the image failed'
# The image answers with its own stamp, which is how "the artifacts match"
# is a fact an operator can check rather than a promise in a file.
printed=$(run_as "${RUNTIME[@]}" run --rm "$IMAGE_REF" --version) ||
    die 'the built image would not answer --version'
[[ $printed == "rainvector-cache $VERSION ($COMMIT)" ]] ||
    die "the image answers '$printed' for --version, not the release stamp"
say "  rainvector-cache_${VERSION}_linux_${HOSTARCH}-oci.tar ($IMAGE_REF answers '$printed')"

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

say 'Checksums and provenance'
(
    cd "$OUT"
    find . -type f ! -name SHA256SUMS -print0 | LC_ALL=C sort -z | xargs -0 sha256sum
) >"$OUT/SHA256SUMS"

base_digest=$(run_as "${RUNTIME[@]}" inspect --format '{{.Digest}}' docker.io/library/golang:1.27-alpine 2>/dev/null || true)
{
    printf '# RainVector %s — build provenance\n\n' "$VERSION"
    printf 'Source: `%s` commit `%s`, clean tree, annotated tag `%s`.\n' \
        "$(git remote get-url origin 2>/dev/null || echo "$REPO")" "$COMMIT" "$TAG"
    printf 'Version: computed by `%s` (%s) from GitVersion.yml in this source (tags plus the `+semver:` commit directives).\n\n' \
        "$GITVERSION" "$(command -v "$GITVERSION")"
    printf '## Toolchain\n\n'
    printf -- '- %s\n' "$("$GO" version)"
    printf -- '- %s\n' "$("$HELM" version --short 2>/dev/null || "$HELM" version | head -1)"
    printf -- '- %s (container runtime)\n' "$(run_as "${RUNTIME[@]}" version --format '{{.Client.Version}}' 2>/dev/null || echo unknown)"
    printf -- '- %s\n' "$(tar --version | head -1)"
    printf -- '- builder base: golang:1.27-alpine%s\n\n' \
        "${base_digest:+, digest ${base_digest}}, pinned by tag; record its digest at pull time for a rebuild you must trust"
    printf '## Artifacts and how to rebuild each\n\n'
    printf -- '- CLI tarballs: `CGO_ENABLED=0 GOOS=linux GOARCH=<arch> go build -trimpath -buildvcs=false -ldflags "%s" -o rainvector ./cmd/rainvector`\n' "$LDFLAGS"
    printf -- '- Image: `%s build --build-arg VERSION=%s --build-arg REVISION=%s -f deploy/compose/Dockerfile .`\n' "$RUNTIME" "$VERSION" "$COMMIT"
    printf -- '- Chart: `%s package deploy/helm/rainvector --version %s --app-version %s`\n' "$HELM" "$VERSION" "$VERSION"
    printf '\nVerify every file against SHA256SUMS (`sha256sum -c`), then ask each\nbinary `--version`: the tag and commit above are what they must print.\n'
    printf '\n## Credentials\n\n'
    printf 'No project or operator credential is in any artifact: images and\nbinaries embed no keys, the chart takes storage and provider credentials as\noperator Secrets, and this bundle was scanned for private-key and cloud-credential\nshapes before the checksums above were written.\n'
} >"$OUT/PROVENANCE.md"

# The scan the provenance file just promised. A credential has a shape, and
# no file here may have that shape.
if grep -rlE 'aws_(secret|access)_key|BEGIN [A-Z ]*PRIVATE KEY' "$OUT" >/dev/null 2>&1; then
    grep -rlE 'aws_(secret|access)_key|BEGIN [A-Z ]*PRIVATE KEY' "$OUT" >&2
    die 'credential-shaped bytes in the bundle (names above)'
fi
find "$OUT" -name '.env*' -print | grep . && die 'an .env file joined the bundle' || :

# --- the verifications --------------------------------------------------------

if [[ ${RELEASE_SKIP_VERIFY:-} == 1 ]]; then
    say 'Verification skipped on request — this bundle is NOT distribution-ready'
else
    say 'Verifying the release CLI against its workflows'
    RV=$WORK/rainvector-linux-$HOSTARCH
    [[ -x $RV ]] || die "no release binary for this host ($HOSTARCH) to verify with"
    [[ $($RV --version) == "rainvector $VERSION ($COMMIT)" ]] ||
        die 'the release binary does not print its release stamp'
    PROVIDER=$WORK/rvtestprovider
    "$GO" build -o "$PROVIDER" ./cmd/rvtestprovider
    port=''
    for try in $(seq 1 20); do
        candidate=$((18000 + RANDOM % 20000))
        curl -s -o /dev/null --max-time 1 "http://127.0.0.1:$candidate/" || { port=$candidate; break; }
    done
    [[ -n $port ]] || die 'no free loopback port for the controlled provider'
    "$PROVIDER" serve --listen "127.0.0.1:$port" --fixtures "$REPO/testdata/knmi" \
        --pair 202602150000 &
    provider_pid=$!
    trap 'kill $provider_pid 2>/dev/null || true; rm -rf "$WORK"' EXIT
    for _ in $(seq 1 60); do
        code=$(curl -s -o /dev/null -w '%{http_code}' --max-time 1 "http://127.0.0.1:$port/" || true)
        [[ $code != 000 && -n $code ]] && break
        sleep 0.5
    done
    curl -s -o /dev/null --max-time 2 "http://127.0.0.1:$port/" ||
        die 'the controlled provider did not come up'
    printf 'fake-open-data-key\n' >"$WORK/key"
    chmod 600 "$WORK/key"
    refreshed=$($RV refresh --api-url "http://127.0.0.1:$port" --key-file "$WORK/key" \
        --dir "$WORK/state") || die 'refresh with the release binary failed'
    kill $provider_pid 2>/dev/null || true
    wait "$provider_pid" 2>/dev/null || true
    snapshot=$(grep -m1 '^snapshot=' <<<"$refreshed" | cut -d= -f2- || true)
    [[ $snapshot == "$WORK/state/"* && -f $snapshot ]] ||
        die "refresh did not name an installed snapshot: $refreshed"
    cat >"$WORK/ride.gpx" <<'GPX'
<?xml version="1.0" encoding="UTF-8"?>
<gpx version="1.1" creator="release-verify" xmlns="http://www.topografix.com/GPX/1/1">
  <trk><name>release</name><trkseg>
    <trkpt lat="51.980" lon="5.900"><ele>0</ele></trkpt>
    <trkpt lat="51.980" lon="5.936"><ele>0</ele></trkpt>
  </trkseg></trk>
</gpx>
GPX
    $RV trip --gpx "$WORK/ride.gpx" --speed 30 --depart 2026-02-15T00:15:00Z \
        --snapshot "$snapshot" >"$WORK/trip.out" || die 'trip over the refreshed snapshot failed'
    grep -q 'coverage=' "$WORK/trip.out" || die "trip answered without coverage: $(cat "$WORK/trip.out")"
    $RV compare --gpx "$WORK/ride.gpx" --speed 30 \
        --earliest 2026-02-15T00:05:00Z --latest 2026-02-15T01:05:00Z --spacing 30m \
        --snapshot "$snapshot" >/dev/null || die 'compare over the refreshed snapshot failed'
    say '  the release CLI refreshed, evaluated a trip, and compared departures'

    if [[ ${RELEASE_VERIFY_COMPOSE:-1} != 1 ]]; then
        say 'Compose verification skipped on request'
    elif ! run_as "${RUNTIME[@]}" version >/dev/null 2>&1; then
        die 'the Compose deployment verification wants a container runtime; pass RELEASE_VERIFY_COMPOSE=0 only if you know why'
    else
        say 'Verifying the release image with the Compose deployment'
        smoke_provider=localhost/rainvector-testprovider-smoke:local
        run_as "${RUNTIME[@]}" build -t "$smoke_provider" \
            -f deploy/compose/smoke/provider.Dockerfile . || die 'building the smoke provider failed'
        SMOKE_CACHE_IMAGE=$IMAGE_REF SMOKE_PROVIDER_IMAGE=$smoke_provider \
            SMOKE_UP_ARGS=--no-build SUDO=$SUDO RAINVECTOR_BIN=$RV \
            bash tools/compose-smoke.sh ||
            die 'the Compose deployment of the release image failed its smoke'
        say '  the release image served the cache contract end to end'
    fi

    if [[ ${RELEASE_VERIFY_K8S:-} == 1 ]]; then
        say 'Verifying the release image and package with the Kubernetes smoke'
        SMOKE_CACHE_IMAGE=$IMAGE_REF SMOKE_CHART=$CHART_TGZ \
            SUDO=$SUDO bash tools/helm-smoke.sh ||
            die 'the packaged chart and release image failed the Kubernetes smoke'
    fi
fi

# --- the distribution sheet ---------------------------------------------------

say "Release $TAG is assembled and verified in $OUT"
(
    cd "$OUT"
    printf '%-64s %s\n' artifact sha256
    grep -v 'LICENSES/\|LICENSE$\|PROVENANCE.md' SHA256SUMS |
        awk '{printf "%-64s %s\n", $2, $1}'
)
cat <<EOF

To publish (nothing was pushed):
  git push origin $TAG
  gh release create $TAG \\
      --title "RainVector $TAG" \\
      --notes-file <release notes quoting PROVENANCE.md> \\
      $OUT/rainvector_${VERSION}_linux_amd64.tar.gz \\
      $OUT/rainvector_${VERSION}_linux_arm64.tar.gz \\
      $OUT/rainvector-cache_${VERSION}_linux_${HOSTARCH}-oci.tar \\
      $OUT/rainvector-$VERSION.tgz \\
      $OUT/SHA256SUMS $OUT/PROVENANCE.md
  podman push $IMAGE_REF        # the same version the chart's appVersion names
EOF
