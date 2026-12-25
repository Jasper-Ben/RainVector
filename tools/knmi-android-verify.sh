#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
set -euo pipefail

usage() {
    cat <<'EOF'
Usage: ANDROID_SERIAL=<target> nix develop .#android --command bash tools/knmi-android-verify.sh [--system LABEL]

Select a booted and authorized ADB target running API 30 or newer. The .#android
shell supplies adb, the pinned Go toolchain and ANDROID_NDK_HOME. That shell is
x86_64-linux only: an x86_64 target links through the NDK host compiler under
toolchains/llvm/prebuilt, and the pinned r27 ships a linux-x86_64 one and no
other, so with this pin an x86_64 target needs an x86_64 host. An arm64-v8a
target needs no NDK at all, so it runs anywhere — on aarch64, run it from the
default shell with adb from that machine's own android-tools. Use --system to
record the operator-confirmed OS/microG setup (e.g. 'AOSP (no microG)' or
'CalyxOS with microG').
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
command -v adb >/dev/null || fail 'no adb on PATH: enter nix develop .#android, or on aarch64 install android-tools — --help shows which shell this host has'
command -v go >/dev/null || fail 'no go on PATH: run the harness through the shell --help names for this host'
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
        printf '\nPASS: reference contracts, forecast intervals, domain mask, raster and snapshot measurements\n'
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

# Everything above this line decodes the provider's HDF5 files, which is what #3
# and #25 recorded. What follows reads a published payload instead, which is the
# code offline evaluation actually runs (ADR 0005) and the measurement #26 asked
# for on mobile hardware. The two sets of numbers are never in one block, and the
# publication happens here rather than at the start of the run, so no problem in
# it can stop a provider-decoder block from being reached.
printf '\nPublishing the December pair to measure its payload\n'
GOOS=linux GOARCH=$host_arch CGO_ENABLED=0 GOAMD64=v1 GOARM64=v8.0 \
    go build -mod=readonly -trimpath -o "$host_dir/rainvector-cache" ./cmd/rainvector-cache
"$host_dir/rainvector-cache" publish --root "$host_dir/store" \
    --forecast "$fixture_dir/$forecast" --accumulation "$fixture_dir/$exact" \
    --revisions "$fixture_dir/$revisions" >"$host_dir/publish"
published=$(sed -n 's|^object=api/v1/objects/\([0-9a-f]*\)\.bin\.zz$|\1|p' "$host_dir/publish")
[[ $published =~ ^[0-9a-f]{64}$ ]] || fail "the publisher named no object to measure: $(cat "$host_dir/publish")"
# The object is found by the name the protocol gives it — its own digest — but
# under whichever directory the store filed it in, since the name is the promise
# and the layout is the store's own business (docs/protocol.md: objects).
payload=$(find "$host_dir/store" -type f -name "$published.bin.zz" -print -quit)
[[ -n $payload ]] || fail "no object named $published was found under $host_dir/store"
printf 'Payload %s (%s bytes)\n' "$published" "$(wc -c <"$payload" | tr -d ' ')"
"${adb_target[@]}" push "$payload" "$remote_dir/" >/dev/null
# The object keeps the name the store gave it, so the file on the phone is named
# by the same digest the measurement goes on to report.
remote_payload=$remote_dir/$(basename -- "$payload")

printf '\nSnapshot path: one published payload, four fresh processes per platform\n'
for platform in desktop android; do
    case $platform in
        desktop) snapshot_argument=$payload ;;
        android) snapshot_argument=$remote_payload ;;
    esac
    for run in 1 2 3 4; do
        "$platform" measure-snapshot "$snapshot_argument" >"$host_dir/$platform.snapshot.$run"
    done
done

# The evidence is everything a run printed except its last line, which is its
# timing. The first desktop run is the baseline: its payload digest has to be the
# one the publisher printed, and every other process that contributes a timing —
# the other three desktop runs and all four target runs — has to have opened the
# same bytes and read the same values out of them. A phone timing for bytes the
# desktop never measured, or for samples that drifted on either side, is not a
# measurement, and drift on both sides at once still is not one (#24).
sed '$d' "$host_dir/desktop.snapshot.1" >"$host_dir/snapshot.baseline"
grep -q " sha256=$published " "$host_dir/snapshot.baseline" ||
    fail "the payload measured is not the one published: $(head -n 1 "$host_dir/snapshot.baseline")"
for platform in desktop android; do
    for run in 1 2 3 4; do
        sed '$d' "$host_dir/$platform.snapshot.$run" >"$host_dir/$platform.snapshot.$run.evidence"
        diff -u "$host_dir/snapshot.baseline" "$host_dir/$platform.snapshot.$run.evidence" ||
            fail "$platform run $run did not measure what the first desktop run measured"
    done
done
printf '\nSnapshot payload and every step sampled (identical in all eight runs):\n'
cat "$host_dir/snapshot.baseline"

printf '\nSnapshot open and sweep timings: four fresh processes per platform\n'
for platform in desktop android; do
    for run in 1 2 3 4; do
        printf '%s run %d: ' "$platform" "$run"
        tail -n 1 "$host_dir/$platform.snapshot.$run"
    done
done
