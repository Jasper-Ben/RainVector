#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# Build the RainVector Android app from source: the Go bindings first (gomobile
# against this checkout, never a downloaded or checked-in binary), then the
# Gradle build against them. Every tool is pinned or reported, and the
# dependency graph carries no proprietary SDK (DESIGN.md 9, issue #14
# criterion 1, #62's F-Droid rule).
#
# Environment:
#   ANDROID_HOME (or ANDROID_SDK_ROOT)  SDK with platforms/android-35 and a build-tools version
#   ANDROID_NDK_HOME (or $ANDROID_HOME/ndk)  NDK used by gomobile's cgo link
#   JAVA_HOME                          JDK 17 or 21
#   GRADLE_BIN                         gradle launcher (default: gradle on PATH)
#
# `nix develop .#android --command bash tools/android-build.sh debug` sets the
# first three, puts `gradle` and `adb` on PATH, and needs nothing else; outside
# that shell the variables above are the whole contract, with the same pins.
set -euo pipefail

fail() { printf 'android-build: %s\n' "$*" >&2; exit 1; }

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
checkout=$PWD

# The pinned x/mobile whose gomobile generates the binding. Changing it is a
# reviewed change, like any dependency: F-Droid builds the same commit.
gomobile_version=v0.0.0-20261210021432-8278c22f72ca

# The pinned toolchain (DESIGN.md 9 and 11.1): this exact set builds the
# artifacts, and a build with any other version says so instead of silently
# producing something different. Change these together with go.mod, the Gradle
# configuration, and android/DEPENDENCIES.md, in one reviewed commit.
go_pin=1.27.4
gradle_pin=8.14.9
ndk_pin=27.2.12479018

: "${GOPATH:=$HOME/go}"
export LC_ALL=C GOTOOLCHAIN=local GOFLAGS= GOENV=off GOWORK=off
command -v go >/dev/null || fail 'a go toolchain must be on PATH (pinned below)'
go version
[[ $(go env GOVERSION) == "go${go_pin}" ]] \
    || fail "the build pins go ${go_pin} (found $(go env GOVERSION); see flake.nix)"

sdk=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-}}
[[ -n $sdk && -d $sdk ]] || fail 'set ANDROID_HOME to an Android SDK with platforms/android-35'
ndk=${ANDROID_NDK_HOME:-}
if [[ -z $ndk && -d $sdk/ndk ]]; then ndk=$sdk/ndk/$ndk_pin; fi
[[ -n $ndk && -d $ndk ]] || fail "the build pins NDK ${ndk_pin}; set ANDROID_NDK_HOME to it"
ndk_revision=$(sed -nE 's/^(NDK_REVISION|Pkg\.Revision)[[:space:]]*=[[:space:]]*([0-9.]+).*/\2/p' "$ndk/source.properties" 2>/dev/null | head -n1)
[[ ${ndk_revision:-} == "$ndk_pin" ]] \
    || fail "the build pins NDK ${ndk_pin} (found revision ${ndk_revision:-unknown})"
export ANDROID_HOME=$sdk ANDROID_SDK_ROOT=$sdk ANDROID_NDK_HOME=$ndk
# Everything this build touches is pinned or reported (DESIGN.md 11.1): the
# gomobile revision above is pinned by version, the app's compileSdk and
# build-tools are pinned by the Gradle configuration, and the remaining
# floors are checked and reported here.
[[ -d $sdk/platforms/android-35 ]] \
    || fail 'the SDK needs platforms/android-35, the version compileSdk is pinned to'
# The host compiler is named too — the one Go's cgo will actually invoke, not
# whichever `cc` a PATH happens hold — because gomobile's own setup builds cgo
# stubs with it, and a build whose host compiler is whatever the machine carries
# has one tool unreported.
cc_used=$(go env CC)
printf 'toolchain: sdk=%s ndk=%s go=%s gradle=%s cc=%s (%s) (pins: go=%s gradle=%s ndk=%s gomobile=%s)\n' \
    "$sdk" "$ndk_revision" "$(go env GOVERSION)" "${GRADLE_BIN:-gradle on PATH}" \
    "$cc_used" \
    "$(command -v "${cc_used%%[[:space:]]*}" 2>/dev/null || printf 'not resolved')" \
    "$go_pin" "$gradle_pin" "$ndk_pin" "$gomobile_version"

target=${1:-debug}
case $target in
    debug|release|aar|screenshots) ;;
    *) fail "unknown target '$target' (want debug, release, aar, or screenshots)" ;;
esac

if [[ $target == release ]]; then
    # One release version, four artifacts (docs/releasing.md): the version
    # comes from the pipeline that cut the tag, or from the tag this checkout
    # sits on — never from a version field in this repository. The code is
    # that version mapped (tools/android-version.sh) and proved greater than
    # every published code, so an installed app can always be upgraded.
    if [[ -z ${RAINVECTOR_VERSION:-} ]]; then
        tag=$(git describe --tags --match 'v[0-9]*.[0-9]*.[0-9]*' --exact-match 2>/dev/null) ||
            fail 'a release build is cut from a release tag; check it out or export RAINVECTOR_VERSION'
        RAINVECTOR_VERSION=${tag#v}
    fi
    RAINVECTOR_VERSION=$("$checkout/tools/android-version.sh" name "$RAINVECTOR_VERSION")
    RAINVECTOR_VERSION_CODE=$("$checkout/tools/android-version.sh" code "$RAINVECTOR_VERSION")
    "$checkout/tools/android-version.sh" check "$RAINVECTOR_VERSION"
    export RAINVECTOR_VERSION RAINVECTOR_VERSION_CODE
    # Report the signing environment by presence, never by value; Gradle
    # refuses the release itself if a piece is missing (or opt out of signing
    # explicitly with RAINVECTOR_UNSIGNED_RELEASE=1).
    for var in RAINVECTOR_KEYSTORE_FILE RAINVECTOR_KEYSTORE_PASSWORD \
        RAINVECTOR_KEY_ALIAS RAINVECTOR_KEY_PASSWORD; do
        [[ -n ${!var:-} ]] || printf 'note: %s is not set (Gradle will refuse a signed build)\n' "$var"
    done
    printf 'release build: version %s (versionCode %s)\n' "$RAINVECTOR_VERSION" "$RAINVECTOR_VERSION_CODE"
fi

printf '\n== Go bindings: gomobile %s against this checkout ==\n' "$gomobile_version"
gomobile_bin=$checkout/android/.gomobile/gomobile
mkdir -p "$checkout/android/.gomobile"
# gomobile and the gobind it builds stay beside each other, on PATH for the
# whole run, so the pair a build used is one pinned pair.
export PATH="$checkout/android/.gomobile:$PATH"
GOBIN=$checkout/android/.gomobile go install "golang.org/x/mobile/cmd/gomobile@$gomobile_version"
# gomobile finds its gobind on PATH; keep the whole pair in one pinned place.
GOBIN=$checkout/android/.gomobile "$gomobile_bin" init
rm -f "$checkout/android/app/libs/rainvector.aar"
mkdir -p "$checkout/android/app/libs"
"$gomobile_bin" bind -target=android -androidapi=30 \
    -o "$checkout/android/app/libs/rainvector.aar" ./mobile
# What the bindings answer for: the commit, in a checkout with version control.
# A Nix source tree carries no git metadata, so the source-build check of
# issue #54 names the source tree it built instead; either way the line says
# what the AAR was generated from.
if commit=$(git rev-parse --short HEAD 2>/dev/null); then
    provenance="commit $commit"
else
    provenance="source tree ${RAINVECTOR_SOURCE_TREE:-unknown}"
fi
printf 'built android/app/libs/rainvector.aar from %s\n' "$provenance"

if [[ $target == aar ]]; then exit 0; fi

gradle_bin=${GRADLE_BIN:-gradle}
command -v "$gradle_bin" >/dev/null || fail 'gradle must be available (or set GRADLE_BIN)'
# A Gradle that cannot even start has to say which pin it missed rather than
# exit quietly under `set -e`, and a launcher that fails has no version to
# report however much it printed on its way out.
if gradle_report=$("$gradle_bin" --version 2>/dev/null); then
    gradle_version=$(printf '%s\n' "$gradle_report" | sed -nE 's/^Gradle ([0-9.]+).*/\1/p' | head -n1)
else
    gradle_version=''
fi
[[ $gradle_version == "$gradle_pin" ]] \
    || fail "the build pins Gradle ${gradle_pin} (found ${gradle_version:-none})"
printf '\n== Android app: %s (gradle %s) ==\n' "$target" "$gradle_version"
# The screenshot harness of issue #39: compose the app's real screen in a
# JVM, tap through it, and write a picture of the resulting frame. No
# emulator, no device, and no network at test time — the platform jar
# Robolectric runs against arrives through the Gradle hash lock, and the
# test JVM refuses to fetch anything (android/app/build.gradle.kts).
if [[ $target == screenshots ]]; then
    gradle_task=( :app:testDebugUnitTest --tests dev.rainvector.app.TripScreenScreenshotTest )
else
    gradle_task=( ":app:assemble${target^}" )
fi
(
    cd "$checkout/android"
    "${GRADLE_BIN:-gradle}" --no-daemon --console=plain "${gradle_task[@]}"
)
if [[ $target == screenshots ]]; then
    printf '\npicture: android/app/build/reports/screenshots/trip-screen.png\n'
    exit 0
fi
printf '\nAPK: android/app/build/outputs/apk/%s/app-%s.apk\n' "$target" "$target"
