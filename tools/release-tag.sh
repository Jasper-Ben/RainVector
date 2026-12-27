#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# Prepare a hosted release from the checked-out source. The workflow supplies
# GH_TOKEN and GITHUB_REPOSITORY; GitVersion and the remote tags decide the
# version. Existing tags are never moved.
set -euo pipefail

die() { printf 'release-tag: %s\n' "$*" >&2; exit 1; }

script_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
: "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
: "${GITHUB_OUTPUT:?GITHUB_OUTPUT is required}"
commit=$(git rev-parse --verify 'HEAD^{commit}')
git fetch -q origin +refs/heads/develop:refs/remotes/origin/develop --tags
git merge-base --is-ancestor "$commit" refs/remotes/origin/develop ||
    die "$commit is not on develop"

# A retry can reuse a release tag on this commit, but it must still be the
# version GitVersion computes when that tag is absent. Ambiguous identities
# on one commit are not resolved by guessing which tag the operator intended.
head_tags=()
while IFS= read -r tag; do
    [[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] && head_tags+=("$tag")
done < <(git tag --points-at "$commit" --list 'v[0-9]*')
((${#head_tags[@]} <= 1)) || die "$commit has multiple release tags"
tag=${head_tags[0]:-}
if [[ -n $tag ]]; then
    tag_object=$(git rev-parse "refs/tags/$tag")
    # This checkout is disposable. Restore the exact annotated tag object even
    # if version calculation fails; do not let the tag itself bias GitVersion.
    restore_tag() { git update-ref "refs/tags/$tag" "$tag_object"; }
    trap restore_tag EXIT
    git update-ref -d "refs/tags/$tag" "$tag_object"
fi
computed=$("${GITVERSION_BIN:-gitversion}" --show-variable SemVer) ||
    die 'GitVersion failed'
if [[ -n $tag ]]; then
    restore_tag
    trap - EXIT
fi
# HEAD.N is GitVersion's detached-HEAD label, not a release prerelease.
[[ $computed =~ ^([0-9]+\.[0-9]+\.[0-9]+)(-HEAD\.[0-9]+)?$ ]] ||
    die "GitVersion answered '$computed'; expected a stable version"
version=${BASH_REMATCH[1]}
if [[ -n $tag && $tag != "v$version" ]]; then
    die "$tag at $commit disagrees with GitVersion's $version"
fi
tag=v$version
"$script_dir/android-version.sh" check "$version"

# An authenticated API call creates an annotated tag object and then its ref.
# GitHub rejects a conflicting ref atomically. Never update or force a ref.
if git ls-remote --exit-code origin "refs/tags/$tag" >/dev/null; then
    :
else
    status=$?
    [[ $status == 2 ]] || die "cannot check the remote tag $tag"
    object=$(gh api --method POST "repos/$GITHUB_REPOSITORY/git/tags" \
        -f tag="$tag" -f message="RainVector $tag" -f object="$commit" \
        -f type=commit --jq .sha)
    [[ $object =~ ^[0-9a-f]{40}$ ]] || die 'GitHub returned an invalid annotated tag object'
    gh api --method POST "repos/$GITHUB_REPOSITORY/git/refs" \
        -f ref="refs/tags/$tag" -f sha="$object" >/dev/null
fi
# Resolve the remote tag afresh, including an annotated tag's target; a
# collision with another commit or a tag moved during this run is fatal.
git fetch -q --no-tags origin "refs/tags/$tag"
remote_commit=$(git rev-parse --verify 'FETCH_HEAD^{commit}')
[[ $remote_commit == "$commit" ]] ||
    die "remote tag $tag names $remote_commit, not selected commit $commit"
{
    printf 'version=%s\n' "$version"
    printf 'commit=%s\n' "$commit"
} >>"$GITHUB_OUTPUT"
if [[ -n ${GITHUB_STEP_SUMMARY:-} ]]; then
    # shellcheck disable=SC2016 # Markdown backticks are literal.
    printf '## Release\n\n- Commit: `%s`\n- Tag: `%s`\n' "$commit" "$tag" >>"$GITHUB_STEP_SUMMARY"
fi
printf 'Release %s from %s\n' "$tag" "$commit"
