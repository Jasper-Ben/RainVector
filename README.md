# RainVector

RainVector helps cyclists and commuters decide **when to leave on a route they already plan to take**. It compares predicted rain along the route at different departure times. The initial focus is the Netherlands, using KNMI radar forecasts.

**Status: first buildable slice.** The offline CLI works: point it at a GPX route and two local KNMI radar files and it reports rain depth, wet duration, peak intensity, coverage, forecast age, and provenance for one departure, or compares a whole departure window — with no network access. A newer forecast arrives only when you ask for it: `rainvector refresh` downloads one from KNMI with your own personal key, with no RainVector service involved. There is no app or hosted cache yet. The [feasibility milestones](https://github.com/Jasper-Ben/RainVector/issues/1) validated real KNMI forecast files against reference tools on desktop and a Google-free Android emulator.

```sh
go run ./cmd/rainvector trip --gpx ride.gpx --speed 28 \
  --depart 2026-12-13T06:00:00Z RAD_NL25_RAC_FM_202612130600.h5 \
  --accumulation RAD_NL25_RAC_RT_202612130600.h5 \
  --revisions testdata/knmi/domain-mask-revisions.json
```

A departure with no forecast coverage prints "no-estimate", never a dry zero; partial coverage qualifies every metric as describing only the covered stretch.

Comparing a window checks both ends of it, plus every `--spacing` interval anchored at the earliest departure, all against one snapshot:

```sh
go run ./cmd/rainvector compare --gpx ride.gpx --speed 28 \
  --earliest 2026-12-13T06:00:00Z --latest 2026-12-13T07:30:00Z --spacing 5m \
  RAD_NL25_RAC_FM_202612130600.h5 \
  --accumulation RAD_NL25_RAC_RT_202612130600.h5 \
  --revisions testdata/knmi/domain-mask-revisions.json
```

Refreshing weather is a separate, explicit action with your own key (see `--help` for the key file and cache directory options):

```sh
export KNMI_OPEN_DATA_API_KEY=...   # your personal KNMI Open Data key
go run ./cmd/rainvector refresh     # installs the newest forecast + domain mask
```

`refresh` prints the exact files it installed — the same paths then feed any offline evaluation:

```sh
go run ./cmd/rainvector trip --gpx ride.gpx --speed 28 \
  ~/.cache/rainvector/knmi/RAD_NL25_RAC_FM_202612211050.h5 \
  --accumulation ~/.cache/rainvector/knmi/RAD_NL25_RAC_RT_202612211050.h5 \
  --revisions ~/.cache/rainvector/knmi/revisions.json
```

An unchanged listing downloads nothing, a provider-corrected file is never installed, and any failure keeps the last usable forecast in place.

It recommends a departure only when the forecast covers that candidate's whole trip, ranking the fully covered ones by rain depth, then wet duration, then earliest departure. Candidates with gaps stay listed as partial and are never ranked as dry, and if none is fully covered the answer says so instead of naming a winner. The answer also reports the snapshot's age, the span it predicts and the span it measured, so you can see which candidates ran past the end of the forecast and which rested on rain that had already fallen. `--stale-after` (15 minutes by default, provisional) marks an old snapshot; a stale one that still covers every candidate can still carry a recommendation. A window needing more than 1000 candidates is refused with the spacing to ask for instead of being shortened.

## What RainVector will do

Import a GPX route, set a speed or reuse recorded elapsed timings, and choose a departure window. RainVector will evaluate each candidate against the same forecast snapshot and report rain depth, wet duration, peak intensity, and forecast coverage. It will recommend a departure only when the forecast covers the entire trip. Missing data is not dry weather, and a recommendation is not a guarantee of staying dry.

RainVector evaluates existing routes. It does not choose roads, reroute trips, or provide turn-by-turn navigation. Android and a Go CLI are planned; OsmAnd users will be able to share or export GPX routes without installing a fork.

## Privacy and weather access

Route import, storage, and evaluation stay on the device. Refreshing weather is a separate, explicit action: clients download a fixed regional forecast, not weather queries based on the route or departure window. Cached forecasts can be evaluated offline. No RainVector account or Google Play Services is required by the design.

- **Hosted cache:** Use RainVector's public forecast distribution endpoint.
- **Self-hosted cache:** Use your own HTTPS endpoint. Planned deployments are Docker Compose with persistent local storage or Helm with external S3-compatible storage.
- **Direct access:** Use a personal KNMI API key without contacting RainVector infrastructure. Public availability depends on KNMI confirming this use and viable on-device decoding.

A refresh failure will not silently switch weather sources.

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

The checks themselves live in [`tools/check.sh`](tools/check.sh): build, vet,
gofmt and `go test` for every package, with the committed fixtures in
`testdata`. It ignores any inherited Go flags that would change what runs, so
a hosted runner can call the same entry point directly, with any Go 1.27 or
newer toolchain, without reimplementing the checks:

```sh
bash tools/check.sh
```

There is deliberately no CI workflow in the repository: both commands above are
the whole contract, and `nix develop` adds the Python reference readers the
[feasibility notes](docs/feasibility/) use on top of the same Go toolchain.

## Project links

- [MVP specification and implementation tickets](https://github.com/Jasper-Ben/RainVector/issues/1)
- [Domain glossary](GLOSSARY.md) and [architecture decisions](docs/adr/)

The GitHub specification and architecture decisions describe the current design; [DESIGN.md](DESIGN.md) is the original draft.

## License

RainVector's first-party work is licensed under the [MIT License](LICENSE). Upstream dependencies and weather data retain their own licenses and attribution requirements.
