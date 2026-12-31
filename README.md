# RainVector

RainVector helps cyclists and commuters decide **when to leave on a route they already plan to take**. It compares predicted rain along the route at different departure times. The initial focus is the Netherlands, using KNMI radar forecasts.

**Status: first buildable slice.** The offline CLI works: point it at a GPX route and the weather a `rainvector refresh` installed — immutable payload files, delivered by a cache, one per forecast product — and it reports rain depth, wet duration, peak intensity, coverage, forecast age, and provenance for one departure, or compares a whole departure window — with no network access. A newer forecast arrives only when you ask for it: `rainvector refresh` fetches one from a RainVector cache, hosted or self-hosted, with no key of yours and nothing about your trip in the request ([ADR 0013](docs/adr/0013-reach-the-weather-only-through-a-cache.md)). An Android preview now builds from this repository (see [Development](#development)); the public hosted cache is live, and a cache is also something you can run yourself. The [feasibility milestones](https://github.com/Jasper-Ben/RainVector/issues/1) validated real KNMI forecast files against reference tools on desktop and a Google-free Android emulator.

```sh
go run ./cmd/rainvector trip --gpx ride.gpx --speed 28 \
  --depart 2026-12-13T06:00:00Z
```

A departure with no forecast coverage prints "no-estimate", never a dry zero; partial coverage qualifies every metric as describing only the covered stretch.

A departure does not have to be a timestamp. Every time argument takes `now` — the moment the answer is given at, the **answer time** — with an optional offset of whole minutes, hours and days: `now+5m` five minutes on, `now-2h` two hours back, `now+1d12h` a day and a half on. A `d` is exactly twenty-four hours, never a date, and every figure in an offset is whole, so half an hour is `30m` and half a day is `12h`. A relative form works wherever a timestamp does, at both ends of a window as well, and an offset measured against a named `--now` reproduces the same departure every time that answer is replayed:

```sh
go run ./cmd/rainvector trip --gpx ride.gpx --speed 28 --depart now+5m
go run ./cmd/rainvector compare --gpx ride.gpx --speed 28 \
  --earliest now+30m --latest now+2h --spacing 5m
```

Where the route goes is one question and how long the trip takes is another, so the tool asks instead of inferring. Name exactly one timing: a steady `--speed` of your own, or `--recorded-timings` to reuse the clock inside the file.

```sh
go run ./cmd/rainvector trip --gpx ride.gpx --recorded-timings \
  --depart 2026-12-13T06:00:00Z
```

`--recorded-timings` is an opt-in because a recording's timestamps belong to the day they were written: they become **elapsed time only**, so uneven legs and a half-hour stop survive into the answer, while the date of the recording is discarded and never becomes a departure. The recorded timings change only how long the trip takes and where the traveler is at each minute; the rain still comes from the forecast. Measured on one route through a rain band at one departure: 0.78 mm of rain depth and 31 minutes of wet time over 50 minutes, stop included, against 0.33 mm and 25 minutes wet over 1 h 24 min for the same path at 30 km/h. Every answer says which timing it used (`timing=recorded` or `timing=speed 30.0 km/h`). Timestamps that are missing, unreadable, or running backwards refuse the option, and the path still times out fine at a `--speed`.

A recording with a gap in it is several continuous segments, and joining them would invent the stretch that is missing, so the tool lists what the file holds and asks which segment today's journey is:

```text
$ go run ./cmd/rainvector trip --gpx fragmented.gpx --speed 15 …
fragmented.gpx holds 2 separate continuous segments, which are not one journey; select one with --segment N:
  1: 2 points, 8.27 km, recorded 11m0s
  2: 2 points, 34.52 km, no timestamps
```

`--segment 1` evaluates that segment and nothing else, which the answer reports as `segment=1/2`.

Comparing a window checks both ends of it, plus every `--spacing` interval anchored at the earliest departure, all against one snapshot:

```sh
go run ./cmd/rainvector compare --gpx ride.gpx --speed 28 \
  --earliest 2026-12-13T06:00:00Z --latest 2026-12-13T07:30:00Z --spacing 5m
```

Refreshing weather is a separate, explicit action, and the one thing it needs to know is which cache to ask (`--help` names the directory it installs into):

```sh
go run ./cmd/rainvector refresh --cache https://cache.example
```

To explicitly select RainVector's hosted cache instead, use `rainvector refresh --hosted`.
`rainvector cache test --hosted` checks it without selecting or installing anything.
`--hosted` and `--cache` are mutually exclusive.

`refresh` prints the selected cache, the cache whose record describes each snapshot, and the exact files it installed. `trip` and `compare` then read that directory's records and evaluate the whole installed set, which is what a combined answer is made of; an answer built this way names, beside each product's payload and digest, the cache whose install record it stands on (`snapshot-record-cache=`). `--snapshot <file>` names payloads directly instead — repeat it for each product, and a payload says which product it is, so nothing has to be labelled twice:

```sh
go run ./cmd/rainvector trip --gpx ride.gpx --speed 28
```

A machine that has never been pointed at a cache does not pick one for you: it says what the two choices are and contacts nothing until you name one. The directory remembers the last cache whose forecast it accepted, including a successful revalidation that installs nothing. A failed refresh or a `keeping` answer for an older forecast does not switch the remembered cache. The next bare `refresh` names that address before asking it. There is no provider key to configure anywhere in the clients — that credential belongs to whoever runs a cache's ingestion, which is what makes a self-hosted cache the way to use RainVector without RainVector. The one credential a client can hold is the user and password a private cache's front door asks for, and it goes to that address and nowhere else: in the CLI that credential is read from `--auth-file`, which the CLI accepts only beside the `--cache` it belongs to.

That fetches the whole Netherlands forecast and its full horizon as one immutable snapshot: no route, no departure time, no coordinates and no key in the request, because the request is the same for every region resident on the machine [issue #9](https://github.com/Jasper-Ben/RainVector/issues/9). Offline evaluation reads only that payload — never the provider's HDF5 pair ([ADR 0005](docs/adr/0005-publish-immutable-forecast-snapshots.md)):

```sh
go run ./cmd/rainvector trip --gpx ride.gpx --speed 28
```

A refresh that finds nothing new revalidates what is installed with one conditional request and leaves the reported age alone; a cache that is unreachable, incompatible, oversized or corrupt never replaces a usable local copy. A refresh also never installs a forecast measured *earlier* than the one already installed, whoever published it: a late arrival or a stale mirror cannot make your forecast older, and the answer says `keeping` with the reason instead. Pointing `--cache` at a different operator leaves that other operator's payload files in the directory untouched, and sends them no validator they did not issue. A failed refresh never switches sources on its own, and no client can address the provider at all: naming `https://api.dataplatform.knmi.nl` as a cache is refused, because that host speaks no RainVector protocol and a cache credential has no business travelling there.

Whether a cache is worth refreshing from is a question of its own, and asking it
installs nothing, chooses nothing and records nothing:

```sh
go run ./cmd/rainvector cache test --cache https://cache.example/rainvector/ \
  --auth-file ~/.config/rainvector/cache-credential
```

One catalog request answers it: the protocol that cache speaks and which regions it can
serve right now, with when each was last published. A cache on a port, below a path
prefix, or behind a credential is configured entirely by that URL and that file
([`docs/protocol.md`](docs/protocol.md) shows the proxy side of the same arrangement):
`--auth-file` holds one
`user:password` line readable by nobody but its owner, and the pair is offered to the
address it was named beside — never to KNMI, never to a second `--cache`. TLS is
validated as TLS always is, so a home cache with its own certificate authority needs
that authority in the machine's trust store ([ADR 0004](docs/adr/0004-terminate-cache-tls-and-authentication-at-the-proxy.md)). Every cache address is HTTPS, including one on this machine's own address: the only plaintext in this deployment is the hop from a proxy to the cache behind it, and a client on that hop has already walked past the front door it was configured to reach — so a `http://` address is refused before a request is made, rather than trusted to be the upstream. When it does not work, the answer names which thing failed — nothing answering, a name that does not resolve, a certificate this machine will not vouch for, a handshake the far end refused (a front door that wants a client certificate of its own), credentials refused, a protocol this build does not speak — and, as with `refresh`, neither a failed test nor a failed refresh touches the installed snapshot or the memory of which cache was chosen, and nothing is asked of an endpoint nobody named.

A cache is a directory and a process, and both halves are this repository ([`docs/protocol.md`](docs/protocol.md) is the contract between them). Publishing reads a provider pair from disk and writes one immutable payload plus the pointer that names it — the payload `refresh` then downloads and `trip` reads; reaching those files over the provider's API is the ingestion loop's job, and its operator's credential (ADR 0013):

```sh
go run ./cmd/rainvector-cache publish --root /var/lib/rainvector-cache \
  --forecast RAD_NL25_RAC_FM_202612130600.h5 \
  --accumulation RAD_NL25_RAC_RT_202612130600.h5 \
  --revisions testdata/knmi/domain-mask-revisions.json
# or publish a snapshot somebody else already encoded, reading no key and no provider:
go run ./cmd/rainvector-cache publish --root /var/lib/rainvector-cache --payload snapshot.bin.zz

go run ./cmd/rainvector-cache serve --root /var/lib/rainvector-cache --listen 127.0.0.1:8080
# the TLS is whoever stands in front of that listener, so that is the address to give
# the CLI:
go run ./cmd/rainvector refresh --cache https://cache.example/rainvector/

# and reclaim disk on a schedule: objects no manifest names, once the grace period that
# kept them reachable after they were replaced has run out (docs/protocol.md: retention)
go run ./cmd/rainvector-cache prune --root /var/lib/rainvector-cache
```

Serving beyond loopback requires `--base-url https://cache.example`, which is also the address the cache's own documents name; a plain HTTP cache answers only loopback requests, because that plaintext is the hop between it and its proxy, and an address given to the CLI is HTTPS wherever it points. The store deletes nothing on its own initiative: an object leaves the shelf only when `prune` runs and the store's own expiry promises say nobody can still ask for it.

It recommends a departure only when the forecast covers that candidate's whole trip, ranking the fully covered ones by rain depth, then wet duration, then earliest departure. Candidates with gaps stay listed as partial and are never ranked as dry, and if none is fully covered the answer says so instead of naming a winner. The answer also reports the snapshot's age, the span it predicts and the span it measured, so you can see which candidates ran past the end of the forecast and which rested on rain that had already fallen. Each product is judged against its own freshness limit — 15 minutes for the nowcast, 5 hours for the longer-range forecast, both provisional bounds on the provider's publication delay rather than measured skill — and an answer says which product went past its own. `--stale-after` replaces the limit for one invocation when one product answers — a nowcast and a model together are refused, because one number cannot age a five-minute nowcast and an hourly model together — which is what asking "what if I had accepted weather this old" is for; a stale product that still covers every candidate can still carry a recommendation. A window needing more than 1000 candidates is refused with the spacing to ask for instead of being shortened.

## What RainVector will do

Import a GPX route, set a speed or reuse recorded elapsed timings, and choose a departure window. RainVector will evaluate each candidate against the same forecast snapshot and report rain depth, wet duration, peak intensity, and forecast coverage. It will recommend a departure only when the forecast covers the entire trip. Missing data is not dry weather, and a recommendation is not a guarantee of staying dry.

RainVector evaluates existing routes. It does not choose roads, reroute trips, or provide turn-by-turn navigation. Android and a Go CLI are planned; OsmAnd users will be able to share or export GPX routes without installing a fork.

## Privacy and weather access

Route import, storage, and evaluation stay on the device. Refreshing weather is a separate, explicit action: clients download a fixed regional forecast, not weather queries based on the route or departure window. Cached forecasts can be evaluated offline. No RainVector account or Google Play Services is required by the design.

- **Hosted cache:** RainVector's public forecast distribution endpoint is `https://cache.rainvector.fancydomain.eu` at the host root (`/`). Choose it explicitly with `rainvector refresh --hosted` or confirm it in Android before the first request.
- **Self-hosted cache:** Use your own HTTPS endpoint. [`deploy/compose/`](deploy/compose/) runs the whole thing — the cache, its ingestion loop and a TLS-terminating proxy with optional Basic Auth — as three containers on one host; [`deploy/helm/`](deploy/helm/) runs the same two workloads as pods behind an Ingress. Either shape keeps its forecasts in either store: a directory on a volume, or a bucket on an S3-compatible endpoint (ADR 0003 keeps the two questions apart, and the single writer is a lease inside the store rather than anything the platform offers). See either README for what to fill in before the first start.

A refresh failure will not silently switch weather sources. No client holds, asks for or stores a KNMI credential: the provider key is a cache operator's, supplied to the cache's ingestion workload, which is also what keeps a personal key out of a distributed app ([ADR 0013](docs/adr/0013-reach-the-weather-only-through-a-cache.md)).

## Development

One pinned, local driver builds and tests the Go module from a clean checkout,
with no credentials, no private infrastructure and no hosted runners involved:

```sh
nix flake check
```

That builds the module with the Go toolchain the [flake](flake.nix) pins and
runs the checks in a sandbox that shares no caches with your machine, so a
failing build or test makes the command fail. An empty store first fetches the
pinned nixpkgs input and the dependencies named by `go.sum`; the checks
themselves run offline. The flake targets Linux on `x86_64` and `aarch64`, and
`nix flake check` runs its checks for the current system only — on another
system it reports nothing about this module rather than a failure.

On `x86_64` Linux the flake runs one check that boots a virtual machine: the
compose deployment of [`deploy/compose/`](deploy/compose/), started for real
in a NixOS test host and driven end to end by
[`tools/compose-smoke.sh`](tools/compose-smoke.sh) through its public HTTPS
listener; the runtime in that VM is podman, the same one the host-side
smoke drives. It is driven twice, once on each store: first on the directory
store and its volume, then on a bucket — RustFS is started inside the machine
and a bucket made in it, and the deployment comes up with `store-s3.yaml` and
mounts no volume, so a cache that runs on a bucket is checked on a bucket
rather than reasoned about. The KNMI provider there is a stand-in built from
the committed fixtures ([`cmd/rvtestprovider`](cmd/rvtestprovider/)), so the
check needs no credentials, no network and no patience with someone else's
rate limits; it does need a hypervisor, and takes some minutes for the two
deployments. The same script drives the same deployment on a developer's own
runtime, described in its header.

Also on Linux, the flake lints and renders the Helm chart in
[`deploy/helm/rainvector/`](deploy/helm/rainvector/), validates every rendered
manifest against the Kubernetes API schemas, and asserts the eight installs the
chart refuses ([`tools/helm-check.sh`](tools/helm-check.sh)). What that check
cannot do is run a cluster: the check sandbox has no network to fetch a node
image with, so the deployment with pods in it is
[`tools/helm-smoke.sh`](tools/helm-smoke.sh), which builds a `kind` cluster on
the machine running it, installs the chart twice — once on a bucket
(RustFS, with the two halves apart) and once on a volume (one pod) — and
drives publications, retrievals, restarts, a storage outage, a second writer
and a provider outage through the front door. It is described in
[`deploy/helm/README.md`](deploy/helm/README.md).

The checks themselves live in [`tools/check.sh`](tools/check.sh): build, vet,
gofmt and `go test` for every package, with the committed fixtures in
`testdata`. It ignores any inherited Go flags that would change what runs, so
a hosted runner can call the same entry point directly, with any Go 1.27 or
newer toolchain, without reimplementing the checks:

```sh
bash tools/check.sh
```

The same checks also run on a hosted runner as an advisory workflow:
[checks](.github/workflows/checks.yml) runs `nix flake check` itself, against
the flake's pinned input, under read-only repository permissions and with
only the committed fixtures. It needs no credential a maintainer must
provision and keeps no second test implementation for GitHub; its verdicts
are the local driver's, down to stating the same refusal for a check the
machine cannot run (the Compose deployment smoke asks for a kvm builder,
which hosted x86_64 runners offer through the installer's KVM support).
Advisory by construction: it belongs in no branch protection, and no merge,
deployment or release decision waits for it. The contract stays the commands
above, run where the work is done; [`internal/cipolicy/`](internal/cipolicy/)
pins the workflow's own policy — advisory triggers, read-only permissions,
the pinned lockfile, and no checks but the flake's — so it cannot drift into
a gate or a second suite.

Releases are the one thing a runner does run, because publishing is exactly
the work a clean, auditable machine is for: a maintainer starts
[the release workflow](.github/workflows/release.yml), which calculates and
creates the GitVersion tag, then runs the same cut the maintainer can run locally
(`nix develop .#deploy --command bash tools/release.sh` — it runs the
module's own checks over the source first, computes the
next version from the `+semver:` directives the commit messages already
carry, stamps that one number into the CLI binaries for both platforms, the
multi-platform cache image, the packaged chart and the signed Android APK,
surrounds them with checksums, provenance, licence records and build
attestations, and verifies the artifacts against the CLI and cache workflows
before anything is published). Everything a user installs from a release —
image, chart, binaries, APK — and how to verify each, is in
[How releases work](docs/releasing.md).

### Three shells, three toolchains

The [flake](flake.nix) offers one shell per workflow, because the toolchains
those workflows need differ in size by two orders of magnitude and in licence.
`nix develop` with no argument is the first of them, and it is the only one a Go
change needs:

| Shell | Ask for it | What it installs | What it runs |
| --- | --- | --- | --- |
| — | `nix develop` | Go 1.27.4, Git, Python with h5py, numpy and pyproj | `bash tools/check.sh`; the reference readers of the [feasibility notes](docs/feasibility/) |
| `deploy` | `nix develop .#deploy` | Helm, kubeconform, kubectl, kind, Podman, podman-compose, curl, OpenSSL, and the Go and Git above | `bash tools/helm-check.sh`, `bash tools/compose-smoke.sh`, `bash tools/helm-smoke.sh` |
| `android` | `nix develop .#android` | Go 1.27.4, Gradle 8.14.9, JDK 21, a C compiler for gomobile's host-side stubs, the Android SDK's platform 35 with build-tools 37.0.0 and platform-tools, NDK 27.2.12479018 | `bash tools/android-build.sh`, and `tools/knmi-android-verify.sh` against a device |

All three carry the command set the scripts in [`tools/`](tools/) are written
against — the flake's `shellTools` list. A Nix dev shell already brings the GNU
core set from its own stdenv, so it is the four the list adds beyond stdenv that
decide whether a run means what it says: `ps` and `watch`, `which`, and
`unshare`, the last of them how the Go tests run the offline half of a check
that silently skips without it. `nix develop` keeps the host's `PATH` behind its
own, so anything the shell does not name is whatever the machine happens to
carry.

A shell installing a tool is not the same claim as `nix flake check` running a
check. The flake's checks are the Go build and test (both Linux systems), the
chart check (both) and the compose smoke (x86_64, in a virtual machine) —
`checks.chart` really does lint, render and validate the chart, with `helm` and
`kubeconform` from its own derivation rather than from a shell. Nothing in
`nix flake check` starts a shell, builds an APK, boots a cluster or fetches the
Android SDK; entering a shell is what downloads its tools, and the flake
evaluates every shell it offers without building any of them. To see which
systems a check runs on, `nix flake show` is the answer, and `--all-systems`
builds nothing that the check itself would.

The Android app build is the one case where the two lists are joined rather than
kept apart: it *is* a check, and it is deliberately not in `nix flake check`.

```sh
nix build .#devShells.x86_64-linux.android.passthru.sourceBuildCheck
```

That builds the app from this checkout — `gomobile` generating the bindings from
[`mobile/`](mobile/), Gradle building the APK against the AAR it wrote — through
[`tools/android-build.sh`](tools/android-build.sh), the same recipe the `android`
shell runs, so check and developer command cannot drift into two builds with two
verdicts (issue #54). It is asked for by name because of what it spends and what
it needs: Google's unfree SDK and NDK, and a network the check sandbox withholds,
which is why its derivation is built outside that sandbox and a host with the
default `sandbox = true` refuses it before any task starts — unless it already
holds what the last such build left, which is the one caveat the bullet below
spells out. The refusal is the point: a check that quietly skipped would report an
Android build that never happened. [ADR 0015](docs/adr/0015-build-the-android-app-as-an-explicitly-invoked-nix-check.md)
records that decision; the `android` bullet below names the host, the network and
the sandbox setting that make the build run. The advisory workflow runs
`nix flake check` and nothing else, so it says nothing about the app build one
way or the other.

Two of the three shells still need something a shell cannot install:

- **`deploy`** needs a *working* container runtime, not only its command: the
  smokes build images, publish ports and restart containers. Where rootless
  Podman cannot (user namespaces unavailable, or the host simply wants
  privilege), the scripts take `SUDO=sudo`, and where `sudo` would reset `PATH`
  it is `sudo env PATH="$PATH"` that keeps the shell's own tools in the run —
  `env` sets the variable after `sudo` has applied its own.
  `tools/helm-smoke.sh` also pulls a `kindest/node` node image and a RustFS
  image, so that run needs network too.
  Each run makes its own cluster or compose project and takes it down again at
  the end; `CLUSTER_REUSE=1` and `KEEP_CLUSTER=1` are how
  `tools/helm-smoke.sh` is told to work on a cluster you already had, and to
  leave it standing when it finishes.
- **`android`** is offered on `x86_64-linux` only, because that is where its
  binaries run: Google publishes the pinned build-tools and platform-tools as
  x86-64 executables, and NDK r27 ships a `linux-x86_64` host toolchain and no
  other. On an aarch64 machine the alternative is an x86_64 host to build
  from — a runner, a container, a VM — and not a different pin; building the
  APK is the part that cannot move, while the `arm64-v8a` half of the device
  harness runs anywhere. The first entry downloads the SDK and NDK (well over
  a gigabyte) from Google's own server under the SDK licence, which permits
  *using* the components to build with and forbids redistributing them: taking
  the shell is the operator's own acceptance of those terms, recorded as the
  licence files beside the SDK. Gradle then resolves the AndroidX and Kotlin
  artifacts `android/app/build.gradle.kts` names, so the app build needs network
  as well — and it checks the resolved artifacts, the selected metadata, and
  the parent POMs Gradle resolves against `android/gradle/verification-metadata.xml`,
  which is why a resolved component the lock does not name stops a first build
  before any compiler runs. That review is what
  [android/DEPENDENCIES.md](android/DEPENDENCIES.md) records.
  `nix build .#devShells.x86_64-linux.android.passthru.toolchainCheck`
  asks only whether the installed toolchain is the one the build pins, without
  the NDK and without Gradle's dependency graph.
  `nix build .#devShells.x86_64-linux.android.passthru.sourceBuildCheck` goes on
  from there to the app itself: it copies this checkout's sources into a Nix
  build, runs `tools/android-build.sh debug` there with the toolchain named
  above, and fails when the build fails. Three prerequisites, all of them the
  toolchain's rather than the recipe's: an `x86_64-linux` host, because that is
  where the pinned binaries run; network, for the SDK, the NDK, the Go module
  proxy and the Maven graph — some gigabytes on a cold store, and some minutes
  each run, since the build keeps no dependency cache between runs; and a Nix
  configuration that permits an unsandboxed build, `sandbox = relaxed` (or
  `false`), which is the only way a derivation needing the network can be built
  at all — without it Nix names the refusal and stops, and a run that never
  started is never counted as a pass. Two edges of that honesty belong here. Nix
  answers a request for a result it already holds: the derivation asks no binary
  cache (`allowSubstitutes = false`), yet a build already made for these sources
  — an earlier run on this machine, or one a builder Nix was pointed at finished
  — is reported without being made again, so a green command can be another
  run's verdict for the same sources rather than this one's — and
  `nix build --rebuild`, which does build again, then *compares* the two
  results and reports the debug APK as non-deterministic, because a debug build
  signs itself with a keystore generated for the run: that command can fail on a
  build that succeeded, and it is a reproducibility question, not this check.
  What the shape cannot do is skip quietly — either something built these
  sources, or Nix says it cannot build them here. And this build uses the
  `aapt2` Gradle downloads rather than the SDK's own, so the
  `android.aapt2FromMavenOverride` workaround recommended further below — a line
  in `~/.gradle/gradle.properties` — does not reach it:
  a host that cannot execute that binary fails the resource tasks by name.
  What it proves is the build: that the tree
  it built carried no AAR for the build to read (Gradle takes every archive in
  `android/app/libs/`, and the check refuses a tree that holds one), that the
  AAR the build then used came from this checkout through the pinned `gomobile`,
  and that the debug APK's set of ABIs carrying a `libgojni.so` is exactly the
  set that AAR was built for. What it says nothing about is the signed artifact
  and the device it runs on: that is
  [#22's qualification](https://github.com/Jasper-Ben/RainVector/issues/22),
  whose halves are `tools/android-verify-apk.sh` and
  `tools/knmi-android-verify.sh`. The F-Droid route of DESIGN.md 11.1 builds
  through the same script with no Nix in the way at all.
  Two things belong to the machine rather than the shell. The Kotlin compiler
  memory-maps the jars it reads, so a checkout on a filesystem that cannot do
  that — a hypervisor's shared folder is the usual case — fails
  `:app:compileDebugKotlin` with an I/O error no Nix expression can fix; build
  from a checkout on a filesystem that can map a file. And Gradle fetches
  `aapt2` from Google's Maven repository as an ordinary glibc binary, which is
  what a normal Linux host runs. Where it cannot, set
  `android.aapt2FromMavenOverride` to the `aapt2` beside the shell's own
  build-tools — in `~/.gradle/gradle.properties`, since `tools/android-build.sh`
  hands Gradle no arguments of its own, and it is the property AGP obeys: an
  unusable path there fails the resource tasks by name rather than falling back
  to the Maven download.

### Android preview

The Android app evaluates trips with the same Go module the CLI uses: the
bindings in [`mobile/`](mobile/) are generated into an AAR by `gomobile` from
this checkout, never shipped as a prebuilt binary, and the Kotlin UI in
[`android/`](android/) is a thin adapter over twelve binding calls. The app
reaches a hosted-style cache, or — configured in the app itself, no custom
build needed — a self-hosted cache at an HTTPS address you type, and it reaches
either one only when you press Refresh or Test connection: importing a GPX,
choosing its segment and timing, evaluating a trip, comparing a departure
window, and saving, listing, reopening and deleting saved routes make no
network requests at all, and self-tests in the binding suite repeat those
claims in a process with no route to anywhere. A self-hosted cache's Basic Auth
credential is scoped to the address it was saved for, kept under the Android
Keystore in a file outside every backup set, and offered to no other host.
Weather caches stay apart per source: a snapshot one cache delivered is
never an answer another source gives, and switching sources changes the
forecast on screen only by refreshing from the cache you chose. Saved routes
are kept app-privately on the device, outside cloud backup, beside — and
independent of — the weather cache: saving a route stores its segment and
clock, never a departure, and deleting one leaves the original GPX and the
cached weather exactly where they were. Comparing departures on the phone is the ranking the CLI does over
the same one snapshot: every candidate listed with its own numbers and how
much of its trip those numbers describe, the recommended one marked, and that
trip split into the stretches where it is wet, dry, or left unanswered.
Confirming the weather source on first launch is what makes the refresh path
possible at all; before that the app contacts nothing.

```sh
nix develop .#android --command bash tools/android-build.sh debug
```

The same build, run as a check rather than as a command — same pins, same
script, no cache left behind — is
`nix build .#devShells.x86_64-linux.android.passthru.sourceBuildCheck`; what it
takes to run and what a pass proves is under
[Three shells, three toolchains](#three-shells-three-toolchains).

On a machine whose project directory is a shared filesystem (virtiofs, 9p —
typical of VMs and containers), a resource task can fail with
`AAPT: error: failed to open file`: the pinned aapt2 maps files with
`MAP_SHARED`, which such a filesystem refuses with `ENODEV`. The binary is
fine; the mount is. A build on a local disk needs nothing else; otherwise
run Gradle under a one-function `LD_PRELOAD` shim that retries the failed
read-only mapping as `MAP_PRIVATE` — it changes no artifact and none of the pins.

The screen itself can be rendered, tapped and photographed on a development
machine — no emulator, no device, no network at test time:

```sh
nix develop .#android --command bash tools/android-build.sh screenshots
```

The picture lands at
`android/app/build/reports/screenshots/trip-screen.png`
(issue #39's harness: a Robolectric test that composes the real screen, taps
the hosted-cache confirmation and the refresh button, and writes the frame;
its dependencies are test-only and recorded in
[`android/DEPENDENCIES.md`](android/DEPENDENCIES.md)).

The script names the exact toolchain it accepts — Go, Gradle, NDK, and the
`gomobile` revision are pinned in its header, and a build with any other
version says so instead of quietly producing something different. The shell
above is what satisfies that gate: it exports `ANDROID_HOME`,
`ANDROID_NDK_HOME` and `JAVA_HOME`, and puts Gradle and `adb` on `PATH`. Outside
it, the same variables have to point at an SDK with `platforms/android-35` and
build-tools 37.0.0, an NDK at revision 27.2.12479018, a JDK 17 or 21, and
Gradle 8.14.9. Nothing downloaded ever stands in for the bindings: the AAR is
`gomobile` over this checkout, and the APK carries the `libgojni.so` each of
its four ABIs was linked from. A device is not needed to build;
[`tools/knmi-android-verify.sh`](tools/knmi-android-verify.sh) is what needs
one, and it needs an authorized API 30 or newer target, whose NDK requirement
differs by ABI ([the verification note](docs/feasibility/knmi-android-verification.md)
says which). The app speaks to a cache and to nothing else: hosted or
self-hosted weather, no provider keys, by decision rather than by omission
([#18](https://github.com/Jasper-Ben/RainVector/issues/18) shipped the key path;
[ADR 0013](docs/adr/0013-reach-the-weather-only-through-a-cache.md) removed it).

## Project links

- [MVP specification and implementation tickets](https://github.com/Jasper-Ben/RainVector/issues/1)
- [Domain glossary](GLOSSARY.md) and [architecture decisions](docs/adr/)

The GitHub specification and architecture decisions describe the current design; [DESIGN.md](DESIGN.md) is the original draft.

## License

RainVector's first-party work is licensed under the [MIT License](LICENSE). Upstream dependencies and weather data retain their own licenses and attribution requirements.
