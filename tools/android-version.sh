#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# The Android half of the version contract (issue #35). The release version is
# one GitVersion number (GitVersion.yml, docs/releasing.md); an APK additionally
# needs a versionCode, an integer Android uses to decide whether an installed
# app may be upgraded. This script is that mapping — deterministic, so the same
# release version always names the same code, and monotonic, so a published
# code is never reissued or gone backwards.
#
#   code  <semver>        print the versionCode for a release version
#   name  <semver>        print the versionName (the plain version, build
#                         metadata stripped)
#   check <semver> [tag…] assert the code exceeds every code already
#                         published by a version tag (all repo tags, when no
#                         tags are named)
#
# The mapping, and its limits:
#
#   code = ((major·1000 + minor)·1000 + patch)·100 + stage
#
# with stage 0..24 for alpha.N, 25..49 for beta.N, 50..74 for rc.N (N counting
# candidate builds 1..25) and 99 for a stable release. A prerelease therefore
# ranks below its target release and above everything released before it; a
# candidate beyond rc.25 says so rather than colliding — bump the patch and
# start a new candidate series. minor and patch must stay below 1000 (the
# band width), and the whole code must fit Android's 32-bit ceiling of
# 2,147,483,647 — versions up to 21.474.836 fit; anything beyond is refused,
# not silently wrapped. The repository's GitVersion rules (tags plus the
# `+semver:` directives on develop) keep releases increasing, which is what makes
# the mapping safe to publish; `check` is the belt.
set -euo pipefail

die() { printf 'android-version: %s\n' "$*" >&2; exit 1; }

# code_of <semver> — echo the versionCode, or fail explaining why not.
code_of() {
    local v=$1 major minor stage
    [[ $v =~ ^([0-9]+)\.([0-9]+)\.([0-9]+)(-([a-zA-Z0-9]+)\.([0-9]+))?(\+[a-zA-Z0-9.-]+)?$ ]] ||
        die "'$v' is not X.Y.Z (optionally -alpha.N|-beta.N|-rc.N, optionally +build)"
    major=${BASH_REMATCH[1]} minor=${BASH_REMATCH[2]}
    local patch=${BASH_REMATCH[3]} prename=${BASH_REMATCH[5]} pren=${BASH_REMATCH[6]}
    # SemVer numbers carry no leading zeros, and the band widths are part of
    # the injective mapping: a field outside it aliases another version.
    local field
    for field in "$major" "$minor" "$patch"; do
        [[ ${#field} -le 1 || ${field:0:1} != 0 ]] ||
            die "'$v': numeric version fields must not carry leading zeros"
    done
    # Every field is length-bounded and value-bounded before any
    # arithmetic runs — a 25-digit field must die on its shape, not on a
    # modular comparison that a wrapped integer can win.
    [[ ${#major} -le 2 && $((10#$major)) -le 21 ]] ||
        die "'$v': major must stay at or below 21 (the 32-bit ceiling)"
    [[ ${#minor} -le 3 && $((10#$minor)) -lt 1000 ]] ||
        die "'$v': minor must stay below 1000 (the code's band width)"
    [[ ${#patch} -le 3 && $((10#$patch)) -lt 1000 ]] ||
        die "'$v': patch must stay below 1000 (the code's band width)"
    if [[ -n $prename ]]; then
        case $prename in
            alpha) stage=0 ;;
            beta) stage=25 ;;
            rc) stage=50 ;;
            *) die "'$v': prerelease '$prename' is not alpha, beta or rc" ;;
        esac
        [[ ${#pren} -le 2 && ${pren:0:1} != 0 && $((10#$pren)) -ge 1 &&
            $((10#$pren)) -le 25 ]] ||
            die "'$v': candidate number must be 1..25; publish $prename.26 as the next patch version instead"
        stage=$((stage + pren - 1))
    else
        stage=99
    fi
    local code
    code=$(( ((10#$major * 1000 + 10#$minor) * 1000 + 10#$patch) * 100 + stage ))
    [[ $code -gt 0 ]] ||
        die "'$v' maps to versionCode 0, which cannot name an installed release"
    [[ $code -le 2147483647 ]] ||
        die "'$v' maps to $code, above Android's ceiling of 2147483647"
    printf '%s\n' "$code"
}

case ${1:-} in
    code)
        [[ $# -eq 2 ]] || die 'usage: android-version.sh code <semver>'
        code_of "$2"
        ;;
    name)
        [[ $# -eq 2 ]] || die 'usage: android-version.sh name <semver>'
        # Validate through the same parser, then answer the version without
        # build metadata: the identifier users see, not the rebuild counter.
        code_of "$2" >/dev/null
        printf '%s\n' "${2%%+*}"
        ;;
    check)
        [[ $# -ge 2 ]] || die 'usage: android-version.sh check <semver> [tag…]'
        wanted=${2%%+*}
        new=$(code_of "$2")
        shift 2
        if [[ $# -eq 0 ]]; then
            git rev-parse --git-dir >/dev/null 2>&1 ||
                die 'no tags named and this is not a git repository to list them from'
            mapfile -t tags < <(git tag --list 'v[0-9]*')
        else
            tags=("$@")
        fi
        worst_tag='' worst_code=-1
        for tag in ${tags[@]+"${tags[@]}"}; do
            [[ $tag =~ ^v(.+)$ ]] || continue
            # The version being published is excluded by name: a tag push
            # has already recorded it, and a retry of the same release is
            # legitimate — reusing this version's own code is not a step
            # backwards. Any *other* tag at an equal-or-higher code is.
            [[ ${BASH_REMATCH[1]%%+*} == "$wanted" ]] && continue
            code=0
            if code=$(code_of "${BASH_REMATCH[1]}" 2>/dev/null); then
                if ((code > worst_code)); then worst_code=$code; worst_tag=$tag; fi
            fi
        done
        if ((worst_code >= new)); then
            # Tags count as claims even before their artifacts publish: a
            # tag is the intent to release, and shipping an older code
            # after that intent exists is the downgrade this guard refuses.
            printf 'android-version: %s would get versionCode %s, but tag %s already claims %s\n' \
                "$wanted" "$new" "$worst_tag" "$worst_code" >&2
            printf 'android-version: Android cannot downgrade an installed app; publish a higher version\n' >&2
            exit 1
        fi
        printf 'versionCode %s exceeds every claimed code%s\n' "$new" \
            "${worst_tag:+ (highest claimed: $worst_code at tag $worst_tag)}"
        ;;
    *)
        die 'usage: android-version.sh {code <semver>|name <semver>|check <semver> [tag…]}'
        ;;
esac
