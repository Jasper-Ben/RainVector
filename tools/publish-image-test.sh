#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Exercise publication against a disposable local OCI registry. Requires root,
# unshare, ip, podman, skopeo, registry (distribution), helm, jq and Go on PATH.
# Example: sudo env PATH="$PATH" nix shell nixpkgs#podman nixpkgs#skopeo \
#   nixpkgs#distribution nixpkgs#kubernetes-helm nixpkgs#jq nixpkgs#go nixpkgs#iproute2 \
#   --command bash tools/publish-image-test.sh
set -euo pipefail

if [[ $(id -u) != 0 ]]; then
    echo 'publish-image-test: run as root with the documented tools' >&2; exit 1
fi
if [[ ${RV_IMAGE_TEST_NETNS:-} != 1 ]]; then
    # The registry and its fixed port are unreachable outside this namespace.
    export RV_IMAGE_TEST_NETNS=1
    exec unshare -n -m --propagation private bash "$0"
fi
ip link set lo up
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
work=$(mktemp -d /var/tmp/rv-publish-image-test.XXXXXX)
server=''
cleanup() {
    if [[ -n $server ]]; then
        kill "$server" 2>/dev/null || true
        wait "$server" 2>/dev/null || true
    fi
    rm -rf "$work"
}
trap cleanup EXIT

# Hosted runners may deny Skopeo's user-namespace attempt for local Podman
# storage, while Podman itself and Skopeo's OCI/registry transports work.
# Exercise every case with that exact restriction, including retry.
real_skopeo=$(command -v skopeo)
mkdir "$work/bin"
cat >"$work/bin/skopeo" <<'EOF'
#!/usr/bin/env bash
for arg in "$@"; do
    case "$arg" in
        containers-storage:*)
            echo 'Error during unshare(...): Operation not permitted' >&2
            exit 125 ;;
    esac
done
exec "$RV_TEST_REAL_SKOPEO" "$@"
EOF
chmod +x "$work/bin/skopeo"
export RV_TEST_REAL_SKOPEO="$real_skopeo" PATH="$work/bin:$PATH"

export VERSION=1.2.3 COMMIT=fixture-commit
export CONTAINERS_REGISTRIES_CONF="$work/registries.conf"
cat >"$CONTAINERS_REGISTRIES_CONF" <<'EOF'
unqualified-search-registries = []
[[registry]]
location = "127.0.0.1:15077"
insecure = true
EOF
cat >"$work/registry.yml" <<EOF
version: 0.1
log:
  level: error
storage:
  filesystem:
    rootdirectory: $work/registry
http:
  addr: 127.0.0.1:15077
EOF
registry serve "$work/registry.yml" >"$work/registry.log" 2>&1 &
server=$!

# These tiny binaries have the same version interface as the actual cache.
# Compile both platforms; no third-party dependency or external registry is used.
cat >"$work/main.go" <<'EOF'
package main
import "fmt"
func main() { fmt.Println("rainvector-cache 1.2.3 (fixture-commit)") }
EOF
mkdir -p "$work/amd64" "$work/arm64"
for arch in amd64 arm64; do
    CGO_ENABLED=0 GOOS=linux GOARCH=$arch GOTOOLCHAIN=local GOFLAGS='' GOWORK=off \
        go build -o "$work/$arch/app" "$work/main.go"
    printf 'FROM scratch\nCOPY app /app\nENTRYPOINT ["/app"]\n' >"$work/$arch/Dockerfile"
done

set_store() {
    local name=$1
    export CONTAINERS_STORAGE_CONF="$work/$name-storage.conf"
    cat >"$CONTAINERS_STORAGE_CONF" <<EOF
[storage]
driver = "vfs"
runroot = "$work/$name-run"
graphroot = "$work/$name-store"
EOF
}
set_store prepare
base=127.0.0.1:15077/test
for arch in amd64 arm64; do
    podman build --network=none --platform "linux/$arch" \
        -t "$base/seed:$VERSION-$arch" "$work/$arch" >/dev/null
done

make_archives() {
    local image=$1 dir=$2 arch
    mkdir -p "$dir/assets" "$dir/runner"
    printf '{"auths":{}}\n' >"$dir/runner/auth.json"
    for arch in amd64 arm64; do
        podman tag "$base/seed:$VERSION-$arch" "$image:$VERSION-$arch"
        podman save --format oci-archive -o "$dir/assets/rainvector-cache_${VERSION}_linux_${arch}-oci.tar" \
            "$image:$VERSION-$arch" >/dev/null
    done
}
run_publish() {
    local image=$1 dir=$2
    (cd "$dir" && IMAGE=$image RUNNER_TEMP="$dir/runner" GITHUB_OUTPUT="$dir/output" \
        bash "$root/tools/publish-image.sh")
}

image=$base/correct
make_archives "$image" "$work/correct"
run_publish "$image" "$work/correct" >"$work/first.log" 2>&1 || {
    cat "$work/first.log" >&2; exit 1;
}
skopeo inspect --raw "docker://$image:$VERSION" >"$work/published.json"
jq -e '([.manifests[].platform | "\(.os)/\(.architecture)"] | sort) == ["linux/amd64", "linux/arm64"]' \
    "$work/published.json" >/dev/null
expected="sha256:$(sha256sum "$work/published.json" | cut -d' ' -f1)"
grep -qx "digest=$expected" "$work/correct/output"
for arch in amd64 arm64; do
    skopeo --override-os linux --override-arch "$arch" inspect --config "docker://$image:$VERSION" |
        jq -e --arg arch "$arch" '.os == "linux" and .architecture == $arch' >/dev/null
done
echo 'ok: registry index and child images support both platforms'

# A fresh publisher must reuse identical bytes, never overwrite the tag.
set_store retry
: >"$work/correct/output"
run_publish "$image" "$work/correct" >"$work/retry.log" 2>&1 || {
    cat "$work/retry.log" >&2; exit 1;
}
grep -Fq 'already holds exactly this index' "$work/retry.log"
grep -qx "digest=$expected" "$work/correct/output"
skopeo inspect --raw "docker://$image:$VERSION" >"$work/retried.json"
cmp "$work/published.json" "$work/retried.json"
echo 'ok: a fresh retry keeps the identical index'

# A single-platform tag at the desired version must never be replaced.
set_store prepare
occupied=$base/occupied
make_archives "$occupied" "$work/occupied"
podman push "$occupied:$VERSION-amd64" "docker://$occupied:$VERSION" >/dev/null
skopeo inspect --raw "docker://$occupied:$VERSION" >"$work/occupied-before.json"
set_store conflict
if run_publish "$occupied" "$work/occupied" >"$work/conflict.log" 2>&1; then
    echo 'FAIL: overwrote an existing single-platform tag' >&2; exit 1
fi
grep -Fq 'refusing to replace it' "$work/conflict.log"
skopeo inspect --raw "docker://$occupied:$VERSION" >"$work/occupied-after.json"
cmp "$work/occupied-before.json" "$work/occupied-after.json"
echo 'ok: an existing different tag is not overwritten'

# An archive labelled arm64 but holding an amd64 image must fail before push.
set_store prepare
wrong=$base/wrongarch
make_archives "$wrong" "$work/wrongarch"
podman tag "$base/seed:$VERSION-amd64" "$wrong:$VERSION-arm64"
podman save --format oci-archive -o "$work/wrongarch/assets/rainvector-cache_${VERSION}_linux_arm64-oci.tar" \
    "$wrong:$VERSION-arm64" >/dev/null
set_store wrongarch
if run_publish "$wrong" "$work/wrongarch" >"$work/wrongarch.log" 2>&1; then
    echo 'FAIL: accepted an amd64 image as arm64' >&2; exit 1
fi
grep -Fq 'does not contain a linux/arm64 image' "$work/wrongarch.log"
if skopeo inspect --raw "docker://$wrong:$VERSION" >/dev/null 2>&1; then
    echo 'FAIL: published the mislabelled image' >&2; exit 1
fi
echo 'ok: a mislabelled archive is rejected before publication'

# Helm appends the chart name to the OCI namespace; verify the selected
# charts/rainvector path with an actual push and pull against the test registry.
export HELM_REGISTRY_CONFIG="$work/helm-registry.json" DOCKER_CONFIG="$work/docker"
helm package "$root/deploy/helm/rainvector" --version "$VERSION" --app-version "$VERSION" \
    --destination "$work" >/dev/null
helm push "$work/rainvector-$VERSION.tgz" "oci://$base/charts" --plain-http >/dev/null
mkdir "$work/chart-pull"
helm pull "oci://$base/charts/rainvector" --version "$VERSION" \
    --destination "$work/chart-pull" --plain-http >/dev/null
cmp "$work/rainvector-$VERSION.tgz" "$work/chart-pull/rainvector-$VERSION.tgz"
echo 'ok: Helm publishes and pulls the chart under charts/rainvector'
echo 'publish-image checks passed'
