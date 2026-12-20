#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
set -euo pipefail

usage() {
    cat <<'EOF'
Usage: ANDROID_SERIAL=<target> nix develop --command bash tools/knmi-android-verify.sh [--system LABEL]

Select a booted and authorized ADB target. Set ANDROID_NDK_HOME to the NDK root
for an x86_64 target. Use --system to record the operator-confirmed OS/microG
setup (e.g. 'AOSP (no microG)' or 'CalyxOS with microG').
EOF
}

fail() {
    printf 'knmi-android-verify: %s\n' "$*" >&2
    exit 1
}

system='not specified'
case $# in
    0) ;;
    1) if [[ $1 == --help || $1 == -h ]]; then usage; exit 0; else usage >&2; exit 2; fi ;;
    2) [[ $1 == --system && -n $2 ]] || { usage >&2; exit 2; }; system=$2 ;;
    *) usage >&2; exit 2 ;;
esac

: "${ANDROID_SERIAL:?select an authorized ADB target using ANDROID_SERIAL}"
command -v adb >/dev/null || fail 'put Android SDK Platform-Tools adb on PATH'
command -v go >/dev/null || fail 'run the harness via nix develop --command as shown in --help'
export LC_ALL=C GOTOOLCHAIN=local GOFLAGS= GOENV=off GOWORK=off

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
fixture_dir=$PWD/testdata/knmi
forecast=RAD_NL25_RAC_FM_202612130600.h5
exact=RAD_NL25_RAC_RT_202612130600.h5
later=RAD_NL25_RAC_RT_202612130605.h5
revisions=domain-mask-revisions.json
references=("${forecast%.h5}.reference.json" "${exact%.h5}.reference.json")
fixtures=("$forecast" "$exact" "$later" "$revisions" "${references[@]}")

adb_target=(adb -s "$ANDROID_SERIAL")
android_shell() {
    "${adb_target[@]}" shell -n -T "$@"
}

[[ $(android_shell getprop sys.boot_completed) == 1 ]] || fail 'selected target has not completed boot or is not accessible'
android_api=$(android_shell getprop ro.build.version.sdk)
android_abi=$(android_shell getprop ro.product.cpu.abi)
min_api=30
[[ $android_api =~ ^[0-9]+$ && $android_api -ge $min_api ]] || fail "Android API $min_api or newer required (target reported: $android_api)"

host_os=$(go env GOHOSTOS)
host_arch=$(go env GOHOSTARCH)
[[ $host_os == linux ]] || fail 'use the repository Nix shell on a Linux host'
case $android_abi in
    arm64-v8a)
        android_arch=arm64
        link_description='Go internal PIE (cgo disabled)'
        android_build=(CGO_ENABLED=0 GOARM64=v8.0)
        ;;
    x86_64)
        android_arch=amd64
        : "${ANDROID_NDK_HOME:?set ANDROID_NDK_HOME to the Android NDK installation root for x86_64}"
        case $host_arch in
            amd64) ndk_host=linux-x86_64 ;;
            arm64) ndk_host=linux-arm64 ;;
            *) fail "no NDK host tag for $host_os/$host_arch" ;;
        esac
        ndk_root=$(cd -- "$ANDROID_NDK_HOME" && pwd -P)
        cc=$ndk_root/toolchains/llvm/prebuilt/$ndk_host/bin/x86_64-linux-android${min_api}-clang
        [[ -x $cc ]] || fail "Android NDK compiler not found: $cc"
        ndk_rev=$(awk -F ' *= *' '$1 == "Pkg.Revision" {print $2}' "$ndk_root/source.properties")
        link_description="NDK $ndk_rev x86_64-linux-android$min_api (cgo enabled for external Go linking)"
        # cmd/go splits CC as a quoted command line, not as a shell expression.
        android_build=(CGO_ENABLED=1 GOAMD64=v1 "CC=\"$cc\"")
        ;;
    *) fail "unsupported primary Android ABI: $android_abi (want x86_64 or arm64-v8a)" ;;
esac

source_commit=$(git rev-parse HEAD)
worktree=$(git status --porcelain)
printf 'Source commit: %s (%s worktree)\n' "$source_commit" "$([[ -n $worktree ]] && printf dirty || printf clean)"
printf 'Host kernel/architecture: '; uname -srmo
printf 'Host logical CPUs available: '; nproc
awk '/^MemTotal:/ {print "Host " $0}' /proc/meminfo
go version
adb version | sed -n '1,2p'
printf 'Target: Android API %s; primary ABI %s\n' "$android_api" "$android_abi"
printf 'Target system (operator-reported): %s\n' "$system"
android_shell 'set -e; for p in ro.build.version.release ro.build.id ro.build.type ro.product.model ro.kernel.qemu; do v=$(getprop "$p"); printf "%s=%s\n" "$p" "$v"; done; uname -r'
printf 'Android build: android/%s; %s\n' "$android_arch" "$link_description"

host_dir=
remote_dir=
cleanup() {
    local status=$?
    trap - EXIT
    if [[ -n $remote_dir ]] && ! android_shell "rm -rf -- '$remote_dir'"; then
        printf 'knmi-android-verify: could not clean target scratch directory %s\n' "$remote_dir" >&2
        status=1
    fi
    if [[ -n $host_dir ]] && ! rm -rf -- "$host_dir"; then
        printf 'knmi-android-verify: could not clean host scratch directory %s\n' "$host_dir" >&2
        status=1
    fi
    if (( status == 0 )); then
        printf '\nPASS: reference contracts, forecast intervals, domain mask and raster measurements\n'
    fi
    exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

host_dir=$(mktemp -d "${TMPDIR:-/tmp}/rainvector-knmi.XXXXXXXX")
printf '\nBuilding rvfeas for desktop and Android\n'
GOOS=linux GOARCH=$host_arch CGO_ENABLED=0 GOAMD64=v1 GOARM64=v8.0 \
    go build -mod=readonly -trimpath -o "$host_dir/rvfeas-host" ./cmd/rvfeas
env "${android_build[@]}" GOOS=android GOARCH="$android_arch" \
    go build -mod=readonly -trimpath -buildmode=pie -o "$host_dir/rvfeas" ./cmd/rvfeas

scratch=$(android_shell 'mktemp -d /data/local/tmp/rainvector-knmi.XXXXXXXX')
[[ $scratch =~ ^/data/local/tmp/rainvector-knmi\.[[:alnum:]]{8}$ ]] || fail 'unexpected target scratch path returned by mktemp'
remote_dir=$scratch
(
    cd -- "$fixture_dir"
    "${adb_target[@]}" push "$host_dir/rvfeas" "${fixtures[@]}" "$remote_dir/" >/dev/null
)
android_shell "chmod 700 '$remote_dir/rvfeas'"

desktop() {
    (cd -- "$fixture_dir" && "$host_dir/rvfeas-host" "$@")
}

android() {
    # adb joins its arguments into a shell command. The directory was validated
    # above, and all rvfeas arguments below are fixed, shell-safe fixture names.
    android_shell "cd '$remote_dir' && exec ./rvfeas" "$@"
}

for platform in desktop android; do
    printf '\n%s: comparison with independent h5py/PROJ references\n' "$platform"
    for reference in "${references[@]}"; do
        "$platform" compare --reference "$reference"
    done
done

desktop intervals "$forecast" "$exact" "$later" >"$host_dir/desktop.intervals"
android intervals "$forecast" "$exact" "$later" >"$host_dir/android.intervals"
diff -u "$host_dir/desktop.intervals" "$host_dir/android.intervals"
printf '\nForecast intervals (desktop and Android identical):\n'
cat "$host_dir/android.intervals"

desktop domain-mask "$forecast" "$exact" --revisions "$revisions" >"$host_dir/desktop.mask"
android domain-mask "$forecast" "$exact" --revisions "$revisions" >"$host_dir/android.mask"
diff -u "$host_dir/desktop.mask" "$host_dir/android.mask"
printf '\nDomain mask (desktop and Android identical):\n'
cat "$host_dir/android.mask"

printf '\nWet forecast raster decoding: four fresh processes per platform\n'
for platform in desktop android; do
    for run in 1 2 3 4; do
        printf '%s run %d: ' "$platform" "$run"
        "$platform" measure-rasters "$forecast"
    done
done
