#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Publish the release's two OCI archives as one verified registry index.
# IMAGE, VERSION, COMMIT, RUNNER_TEMP and GITHUB_OUTPUT come from release.yml;
# assets/ holds the archives and RUNNER_TEMP/auth.json the registry credentials.
set -euo pipefail

die() { printf 'publish-image: %s\n' "$*" >&2; exit 1; }
: "${IMAGE:?}" "${VERSION:?}" "${COMMIT:?}" "${RUNNER_TEMP:?}" "${GITHUB_OUTPUT:?}"
ref="$IMAGE:$VERSION"
auth="$RUNNER_TEMP/auth.json"
local_index="$RUNNER_TEMP/local-image-index.json"
remote_index="$RUNNER_TEMP/remote-image-index.json"

for arch in amd64 arm64; do
    podman load -i "assets/rainvector-cache_${VERSION}_linux_${arch}-oci.tar"
    # Podman already has access to its own rootless storage. Skopeo's
    # containers-storage transport attempts an additional user namespace,
    # which hosted runners can deny even when Podman itself works.
    platform=$(podman image inspect --format '{{.Os}}/{{.Architecture}}' "$IMAGE:$VERSION-$arch")
    [[ $platform == "linux/$arch" ]] ||
        die "the $arch archive does not contain a linux/$arch image"
done
podman manifest create "$ref" >/dev/null
for arch in amd64 arm64; do
    podman manifest add "$ref" "$IMAGE:$VERSION-$arch" >/dev/null
done

# Stage the index in an OCI layout to obtain the exact bytes that Podman will
# publish. Podman manifest inspect rewrites JSON field order, so hashing its
# output cannot safely establish an existing tag's byte-for-byte identity.
# Skopeo's OCI transport reads the layout without entering a user namespace.
local_layout=$(mktemp -d "$RUNNER_TEMP/image-index.XXXXXX")
trap 'rm -rf "$local_layout"' EXIT
podman manifest push --all "$ref" "oci:$local_layout:$VERSION" >/dev/null
skopeo inspect --raw "oci:$local_layout:$VERSION" >"$local_index"
verify_index() {
    jq -e '
      .schemaVersion == 2 and
      (.mediaType == "application/vnd.oci.image.index.v1+json" or
       .mediaType == "application/vnd.docker.distribution.manifest.list.v2+json") and
      ([.manifests[] | "\(.platform.os)/\(.platform.architecture)"] | sort) ==
        ["linux/amd64", "linux/arm64"] and
      all(.manifests[]; .digest | test("^sha256:[0-9a-f]{64}$"))
    ' "$1" >/dev/null || die "$2 is not an index with exactly linux/amd64 and linux/arm64"
}
verify_index "$local_index" 'the local image'
want=$(sha256sum "$local_index" | cut -d' ' -f1)

# Only a definitive missing-manifest response permits a push. An existing
# tag is immutable to this workflow: a different digest is always a failure.
if skopeo inspect --raw --authfile "$auth" "docker://$ref" >"$remote_index" \
    2>"$RUNNER_TEMP/image-preflight.err"; then
    got=$(sha256sum "$remote_index" | cut -d' ' -f1)
    [[ $got == "$want" ]] ||
        die "$ref already exists with different bytes (sha256:$got != sha256:$want); refusing to replace it"
    echo "$ref already holds exactly this index; nothing to push"
else
    grep -qiE 'manifest unknown|manifest not found|name unknown' \
        "$RUNNER_TEMP/image-preflight.err" || {
        cat "$RUNNER_TEMP/image-preflight.err" >&2
        die "the registry did not definitively say $ref is absent"
    }
    # `podman push` selects the host image; `manifest push` retains the index.
    podman manifest push --all --authfile "$auth" "$ref" "docker://$ref"
fi

# Re-read the registry's top-level bytes and each platform's actual config,
# including on the existing-tag path; a single host image is never enough.
skopeo inspect --raw --authfile "$auth" "docker://$ref" >"$remote_index"
verify_index "$remote_index" 'the published image'
got=$(sha256sum "$remote_index" | cut -d' ' -f1)
[[ $got == "$want" ]] || die "the registry returned a different index (sha256:$got != sha256:$want)"
for arch in amd64 arm64; do
    skopeo --override-os linux --override-arch "$arch" inspect --config --authfile "$auth" \
        "docker://$ref" |
        jq -e --arg arch "$arch" '.os == "linux" and .architecture == $arch' >/dev/null ||
        die "the registry cannot supply a linux/$arch image"
done

# The hosted publisher is amd64. Both architectures were executed before
# packaging; check the registry's host image still answers with the stamp.
podman pull --authfile "$auth" --platform linux/amd64 "$ref" >/dev/null
[[ $(podman run --rm --network=none "$ref" --version) == "rainvector-cache $VERSION ($COMMIT)" ]] ||
    die 'the published image does not print the release stamp'
printf 'digest=sha256:%s\n' "$got" >>"$GITHUB_OUTPUT"
