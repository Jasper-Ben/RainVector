<!-- SPDX-License-Identifier: MIT -->

# KNMI decoder verification on Android

Use the same ADB harness for an AOSP emulator or a phone. An emulator result is
not evidence for the separate CalyxOS/arm64 hardware check. This exercises the
Go feasibility CLI from the ADB shell, not app packaging, Android permissions
in an app, provider downloads or a release performance target.

## Run

From the repository root on Linux, with Nix, select an already booted and
authorized target running **API 30 or newer** — `adb devices` lists what is
connected, and the harness refuses anything older. `nix develop .#android`
supplies `adb`, the pinned Go toolchain and `ANDROID_NDK_HOME`, so no SDK
installation of your own is involved. Give the harness the target selector from
`adb devices` privately and label the OS and microG setup you actually
confirmed. With `target_selector` set to that selector, run:

```sh
ANDROID_SERIAL="$target_selector" \
  nix develop .#android --command bash tools/knmi-android-verify.sh --system 'AOSP (no microG)'
```

The one variable that shell cannot choose for you is the device: nothing here
enters a shell to plug one in, and an unauthorized or API 29 target fails the
run's first check rather than its last.

For a phone, use USB ADB, select that phone and change the label (for example
`CalyxOS with microG` if confirmed). The label is not auto-detected. Neither
the device network nor a KNMI key is needed. The first host build may need to
populate the Nix and Go caches; all verification inputs are
[committed fixtures](../../testdata/knmi/PROVENANCE.md).
The harness never installs an app, changes device settings or requests root.
It removes its own temporary files on the host and under `/data/local/tmp` on
the selected device; a failed check or failed cleanup exits nonzero.

The Nix shell supplies the pinned Go toolchain; both binaries are built from
this checkout. After the provider-decoder blocks it also builds
`rainvector-cache` for the host alone, publishes the committed wet December pair
into a throwaway store, and pushes the object that comes out — the same bytes a
phone would install, with no key and no network beyond the ADB session. The
harness requires Android API **30 or newer** and targets the device's primary
64-bit ABI:

| Android ABI | Go target | Linker |
| --- | --- | --- |
| `x86_64` | `android/amd64` | Go requires external linking. Use the Android NDK (r27/r28 on x86_64 Linux), `$ANDROID_NDK_HOME/toolchains/llvm/prebuilt/linux-x86_64/bin/x86_64-linux-android30-clang`. API 30 is the compiler target for the probe, not the API of the running image. An arm64 Linux host needs an NDK with the `linux-arm64` host toolchain (r31+). |
| `arm64-v8a` | `android/arm64` | Go's internal PIE linker with cgo disabled; `ANDROID_NDK_HOME` is not needed. The equivalent NDK triple is `aarch64-linux-android`. |

NDK linking on `x86_64` is a Go toolchain requirement, not a native HDF5
dependency. The Android linker setup follows the [Go platform policy](https://go.dev/src/internal/platform/supported.go?m=text)
and [NDK toolchain conventions](https://developer.android.com/ndk/guides/other_build_systems).
The pinned NDK r27 carries a `linux-x86_64` host toolchain and no
`linux-arm64` one, so an x86_64 target needs an x86_64 host — the harness looks
for `toolchains/llvm/prebuilt/linux-arm64` too and would use one, but r27 ships
no such directory. `nix develop .#android` is offered on x86_64-linux only. On
an aarch64 machine there are two ways to run this: the `arm64-v8a` row needs no
NDK at all, so `nix develop` (the Go shell) with the machine's own `adb` —
nixpkgs' `android-tools`, which builds for aarch64 — verifies it, and the x86_64
row is run from an x86_64 host, in a container or a VM if the machine is not one.
The harness reads `ANDROID_NDK_HOME` from the environment either way and refuses
an x86_64 target whose compiler it cannot find.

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
4. The last blocks belong to a different code path: they open a published
   **payload** rather than the provider's HDF5 files, which is what offline
   evaluation now reads on both direct and cached access
   ([ADR 0005](../../docs/adr/0005-publish-immutable-forecast-snapshots.md#direct-access-retention)).
   `rvfeas measure-snapshot` prints the payload's size and both digests, then one
   line per step of the payload: how many positions the sweep asked about and how
   many answered, followed by every rate it read, in the order it read them. The
   positions are a 3×3 lattice of the grid — the first, middle and last row and
   column — so the corners the domain mask excludes are sampled as surely as the
   middle it covers, and the values that stayed unknown are printed as `-`. The
   last line is `open-ms`, `sweep-ms`, `peak-rss-kib` and `gomaxprocs`, in the
   vocabulary of item 3. `open-ms` covers `snapshot.Open`: parsing the header,
   inflating the body and proving its digest. `sweep-ms` covers the nine samples
   of every step, which is where every step's samples get decoded, so it is the
   cost an evaluation pays when it walks the whole span rather than one trip; the
   nine positions are projected before the sweep is timed, and their digits are
   written out after it. Everything before that last line of the **first desktop
   run** is the baseline: the payload digest it names is checked against the one
   the harness's own publisher printed, and the other seven runs — three more on
   the desktop, four on the target — are each diffed against it before a single
   timing is reported. A phone timing for bytes the host never measured, or for
   samples that traded places, is not a measurement, and neither is drift that
   happens to look the same on both machines. A truncated transfer therefore
   cannot pass for a fast phone, and the payload is named by digest throughout.

   These are the numbers [issue #26](https://github.com/Jasper-Ben/RainVector/issues/26)
   asks for before the encoding is locked, and they are recorded beside the rest
   of the phone's results in
   [#25](https://github.com/Jasper-Ben/RainVector/issues/25). Report them
   separately from the `measure-rasters` medians above: one describes the
   snapshot reader, the other the provider decoder, and the decoder blocks of
   this run are unchanged so the older records stay comparable.

   `rvfeas measure-snapshot --memory` adds one thing the harness never asks for: a
   live-heap curve — what the process still holds after a collection, once at
   `Open` and once per assembled step. It answers a question these timings cannot,
   because `Open` inflates the whole body and every step is then assembled out of
   it, so a sweep that walks the horizon holds the same weather twice and peaks at
   about twice the provider decoder's RSS
   ([#26](https://github.com/Jasper-Ben/RainVector/issues/26)). The flag stays out
   of this harness for two reasons: the readings cost a collection inside the very
   span `sweep-ms` times, and no two machines agree on a heap, so a curve belongs
   to an investigation and not to a diff. It is printed after the timings line,
   where nothing this harness compares can see it.

Save the PASS/failure and raw samples for each platform, then report their
median and range separately for time and RSS. Keep the printed source and
toolchain info and target API/ABI, build ID, model and operator label. For an
emulator, also record the system image revision, vCPU/RAM setup and whether
hardware acceleration was active; for a phone, record the OS build and
confirmed microG state. Do not publish ADB selectors, serials or other private
identifiers; redact any that appear in diagnostics. Report timing as a
feasibility observation under the recorded conditions, not an emulator-to-phone
performance prediction.
