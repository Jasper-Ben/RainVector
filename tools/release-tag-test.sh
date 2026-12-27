#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Exercise release tag creation and retries against an isolated Git remote.
# Run with: nix develop .#deploy --command bash tools/release-tag-test.sh
set -euo pipefail

real_gitversion=$(command -v gitversion) || {
    echo 'release-tag-test: gitversion is required; use nix develop .#deploy' >&2
    exit 1
}
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
remote=$tmp/remote.git
repo=$tmp/repo
mkdir -p "$tmp/bin"
git init -q --bare --initial-branch=develop "$remote"
git init -q --initial-branch=develop "$repo"
git -C "$repo" config user.name Tester
git -C "$repo" config user.email test@example.invalid
printf 'first\n' >"$repo/file"
git -C "$repo" add file
git -C "$repo" commit -qm first
first=$(git -C "$repo" rev-parse HEAD)
git -C "$repo" remote add origin "$remote"
git -C "$repo" push -q -u origin develop

cat >"$tmp/bin/gitversion" <<'EOF'
#!/usr/bin/env bash
[[ $# == 6 && $1 == --branch && $2 == develop && $3 == --commit &&
   $4 == "$(git rev-parse HEAD)" && $5 == --show-variable && $6 == SemVer ]] || exit 1
printf '%s\n' "$TEST_SEMVER"
EOF
# The GitHub API double writes actual annotated tag objects and refs to the
# bare remote. A failed create-ref never overwrites an existing tag.
cat >"$tmp/bin/gh" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >>"$GH_LOG"
endpoint=$4
tag='' object='' ref='' sha=''
for arg in "$@"; do
    case $arg in
        tag=*) tag=${arg#tag=} ;;
        object=*) object=${arg#object=} ;;
        ref=*) ref=${arg#ref=} ;;
        sha=*) sha=${arg#sha=} ;;
    esac
done
case $endpoint in
    */git/tags)
        printf 'object %s\ntype commit\ntag %s\ntagger Tester <test@example.invalid> 1700000000 +0000\n\nRainVector %s\n' \
            "$object" "$tag" "$tag" | git --git-dir="$FAKE_REMOTE" mktag
        ;;
    */git/refs)
        git --git-dir="$FAKE_REMOTE" update-ref "$ref" "$sha" 0000000000000000000000000000000000000000
        ;;
    *) exit 1 ;;
esac
EOF
chmod +x "$tmp/bin/gitversion" "$tmp/bin/gh"
export PATH="$tmp/bin:$PATH" GITVERSION_BIN="$tmp/bin/gitversion"
export GH_LOG="$tmp/gh.log" FAKE_REMOTE="$remote" GITHUB_REPOSITORY=test/repo
export GITHUB_OUTPUT="$tmp/output" TEST_SEMVER=0.3.0-HEAD.2
: >"$GH_LOG"

run() {
    : >"$GITHUB_OUTPUT"
    (cd "$repo" && bash "$root/tools/release-tag.sh") >"$tmp/result" 2>&1
}
expect_failure() {
    local text=$1
    if run; then
        echo "FAIL: expected $text" >&2; exit 1
    fi
    grep -Fq "$text" "$tmp/result" || { cat "$tmp/result" >&2; exit 1; }
    echo "ok: $text"
}

run || { cat "$tmp/result" >&2; exit 1; }
[[ $(git --git-dir="$remote" cat-file -t refs/tags/v0.3.0) == tag ]]
[[ $(git --git-dir="$remote" rev-parse 'refs/tags/v0.3.0^{commit}') == "$first" ]]
grep -qx 'version=0.3.0' "$GITHUB_OUTPUT"
grep -qx "commit=$first" "$GITHUB_OUTPUT"
echo 'ok: creates annotated tag and outputs its commit and version'

# A fresh checkout fetches the tag as the hosted retry does.
git -C "$repo" fetch -q origin --tags
before=$(git -C "$repo" rev-parse refs/tags/v0.3.0)
: >"$GH_LOG"
run || { cat "$tmp/result" >&2; exit 1; }
[[ ! -s $GH_LOG && $(git -C "$repo" rev-parse refs/tags/v0.3.0) == "$before" ]]
echo 'ok: retries the same commit without changing its tag'

TEST_SEMVER=0.4.0
expect_failure 'disagrees with GitVersion'
[[ $(git -C "$repo" rev-parse refs/tags/v0.3.0) == "$before" ]]
echo 'ok: restores the original tag after version disagreement'

# A selected commit outside develop is refused before writing a tag.
git -C "$repo" checkout -q --orphan outside
git -C "$repo" commit -qm outside --allow-empty
TEST_SEMVER=0.3.1
expect_failure 'is not on develop'
git -C "$repo" checkout -q develop

printf 'second\n' >>"$repo/file"
git -C "$repo" commit -qam second
git -C "$repo" push -q origin develop
second=$(git -C "$repo" rev-parse HEAD)
TEST_SEMVER=0.3.0
expect_failure 'not selected commit'
[[ $(git --git-dir="$remote" rev-parse 'refs/tags/v0.3.0^{commit}') == "$first" ]]
echo 'ok: a collision never moves the existing remote tag'

# An older source cannot be released after a higher version has been claimed.
git --git-dir="$remote" update-ref refs/tags/v0.4.0 "$second"
git -C "$repo" checkout -q "$first"
TEST_SEMVER=0.3.0
expect_failure 'already claims'

# Ambiguous release tags on the same commit and prerelease answers fail closed.
git --git-dir="$remote" update-ref refs/tags/v0.3.1 "$first"
expect_failure 'multiple release tags'
git -C "$repo" checkout -q develop
printf 'third\n' >>"$repo/file"
git -C "$repo" commit -qam third
git -C "$repo" push -q origin develop
TEST_SEMVER=0.5.0-rc.1
expect_failure 'expected a stable version'

# A real Actions checkout is detached and has no local develop branch. Use
# real GitVersion on an older selected commit to prove it is not replaced
# with the branch tip when the branch context is established.
real_remote=$tmp/real-remote.git
real_source=$tmp/real-source
ci=$tmp/ci
git init -q --bare --initial-branch=develop "$real_remote"
git init -q --initial-branch=develop "$real_source"
git -C "$real_source" config user.name Tester
git -C "$real_source" config user.email test@example.invalid
cp "$root/GitVersion.yml" "$real_source/GitVersion.yml"
git -C "$real_source" add GitVersion.yml
git -C "$real_source" commit -qm initial
git -C "$real_source" tag -a v0.2.0 -m v0.2.0
git -C "$real_source" commit -q --allow-empty -m fix -m '+semver: patch'
selected=$(git -C "$real_source" rev-parse HEAD)
git -C "$real_source" commit -q --allow-empty -m feature -m '+semver: feature'
git -C "$real_source" remote add origin "$real_remote"
git -C "$real_source" push -q -u origin develop --tags
git clone -q --no-checkout "$real_remote" "$ci"
git -C "$ci" checkout -q --detach "$selected"
git -C "$ci" branch -D develop >/dev/null
export GITVERSION_BIN=$real_gitversion FAKE_REMOTE=$real_remote
: >"$GITHUB_OUTPUT"
(cd "$ci" && bash "$root/tools/release-tag.sh") >"$tmp/result" 2>&1 || {
    cat "$tmp/result" >&2; exit 1;
}
grep -qx 'version=0.2.1' "$GITHUB_OUTPUT"
grep -qx "commit=$selected" "$GITHUB_OUTPUT"
[[ $(git --git-dir="$real_remote" rev-parse 'refs/tags/v0.2.1^{commit}') == "$selected" ]]
if git -C "$ci" show-ref --verify --quiet refs/heads/develop; then
    echo 'FAIL: temporary develop branch was left behind' >&2; exit 1
fi
echo 'ok: detached historical checkout uses real GitVersion and leaves no local branch'

# Retry with the real annotated tag already fetched.
git -C "$ci" fetch -q origin --tags
tag_before=$(git -C "$ci" rev-parse refs/tags/v0.2.1)
: >"$GH_LOG"
(cd "$ci" && bash "$root/tools/release-tag.sh") >"$tmp/result" 2>&1 || {
    cat "$tmp/result" >&2; exit 1;
}
[[ ! -s $GH_LOG && $(git -C "$ci" rev-parse refs/tags/v0.2.1) == "$tag_before" ]]
if git -C "$ci" show-ref --verify --quiet refs/heads/develop; then
    echo 'FAIL: temporary develop branch was left behind on retry' >&2; exit 1
fi
echo 'ok: real GitVersion retries the same detached commit and restores its tag'

# A calculator failure must restore both the annotated tag and temporary branch.
if (cd "$ci" && GITVERSION_BIN=/bin/false bash "$root/tools/release-tag.sh") >"$tmp/result" 2>&1; then
    echo 'FAIL: a GitVersion failure was accepted' >&2; exit 1
fi
grep -Fq 'GitVersion failed' "$tmp/result"
[[ $(git -C "$ci" rev-parse refs/tags/v0.2.1) == "$tag_before" ]]
if git -C "$ci" show-ref --verify --quiet refs/heads/develop; then
    echo 'FAIL: temporary develop branch was left behind after failure' >&2; exit 1
fi
echo 'ok: GitVersion failure restores the tag and removes the temporary branch'
echo 'release-tag checks passed'
