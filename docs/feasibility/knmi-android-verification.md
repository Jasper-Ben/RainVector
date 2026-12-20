<!-- SPDX-License-Identifier: MIT -->

# KNMI decoder verification on Android

Use the same ADB harness for an AOSP emulator or a phone. An emulator result is
not evidence for the separate CalyxOS/arm64 hardware check. This exercises the
Go feasibility CLI from the ADB shell, not app packaging, Android permissions
in an app, provider downloads or a release performance target.

## Run

From the repository root on Linux, with Nix and Android SDK Platform-Tools
(`adb` on `PATH`), select an already booted, authorized target. Give the harness
the target selector from `adb devices` privately and label the OS and microG
setup you actually confirmed. With `target_selector` set to that selector and
`ndk_root` set to the installed NDK directory for an x86_64 target, run:

```sh
ANDROID_SERIAL="$target_selector" ANDROID_NDK_HOME="$ndk_root" \
  nix develop --command bash tools/knmi-android-verify.sh --system 'AOSP (no microG)'
```

For a phone, use USB ADB, select that phone and change the label (for example
`CalyxOS with microG` if confirmed). The label is not auto-detected. Neither
the device network nor a KNMI key is needed. The first host build may need to
populate the Nix and Go caches; all verification inputs are
[committed fixtures](../../testdata/knmi/PROVENANCE.md).
The harness never installs an app, changes device settings or requests root.
It removes its own temporary files on the host and under `/data/local/tmp` on
the selected device; a failed check or failed cleanup exits nonzero.

The Nix shell supplies the pinned Go toolchain; both binaries are built from
this checkout. The harness requires Android API **30 or newer** and targets
the device's primary 64-bit ABI:

| Android ABI | Go target | Linker |
| --- | --- | --- |
| `x86_64` | `android/amd64` | Go requires external linking. Use the Android NDK (r27/r28 on x86_64 Linux), `$ANDROID_NDK_HOME/toolchains/llvm/prebuilt/linux-x86_64/bin/x86_64-linux-android30-clang`. API 30 is the compiler target for the probe, not the API of the running image. An arm64 Linux host needs an NDK with the `linux-arm64` host toolchain (r31+). |
| `arm64-v8a` | `android/arm64` | Go's internal PIE linker with cgo disabled; `ANDROID_NDK_HOME` is not needed. The equivalent NDK triple is `aarch64-linux-android`. |

NDK linking on `x86_64` is a Go toolchain requirement, not a native HDF5
dependency. The Android linker setup follows the [Go platform policy](https://go.dev/src/internal/platform/supported.go?m=text)
and [NDK toolchain conventions](https://developer.android.com/ndk/guides/other_build_systems).

## Read and record the evidence

1. `rvfeas compare` checks both builds against the committed, independent
   h5py/PROJ contracts for the wet `_FM_202612130600` forecast and its exact-time
   `_RT_202612130600` accumulation. It checks metadata and geography, whole-raster
   checksums and statistics, and sampled values and calibrated rates. The
   [desktop investigation](knmi-desktop-verification.md) describes the oracle.
2. The harness diffs actual desktop and Android `intervals` output, including
   all 25 step windows. The two accumulations ending 06:00Z and 06:05Z also
   supply cell-agreement checks for the first two intervals. It diffs the
   `domain-mask` output for the exact-time pair using the committed revision
   records. The digest hashes the whole row-major coverage grid, one byte per
   cell; see the [mask investigation](knmi-domain-mask.md) for what pairing
   and coverage mean.
3. Four fresh `rvfeas measure-rasters` processes per platform decode all 25
   precipitation rasters (13,387,500 cells per process). `decode-ms` is elapsed
   monotonic time **inside** `rvfeas`, after opening the file and reading its
   metadata. It covers raster reads, decompression and conversion to raw samples,
   not contract generation, reference comparison, interval or mask checks, or
   ADB setup, transfer or process startup. `peak-rss-kib` is the kernel-reported
   process RSS high-water mark (`VmHWM` in `/proc/self/status`), read immediately
   after decoding; it includes startup and metadata memory, not just raster
   storage or Go heap. The page cache is not cleared, so this is not a cold-I/O
   measurement.

Save the PASS/failure and raw samples for each platform, then report their
median and range separately for time and RSS. Keep the printed source and
toolchain info and target API/ABI, build ID, model and operator label. For an
emulator, also record the system image revision, vCPU/RAM setup and whether
hardware acceleration was active; for a phone, record the OS build and
confirmed microG state. Do not publish ADB selectors, serials or other private
identifiers; redact any that appear in diagnostics. Report timing as a
feasibility observation under the recorded conditions, not an emulator-to-phone
performance prediction.
