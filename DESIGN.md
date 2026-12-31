# RainVector — Technical Design

| | |
| --- | --- |
| Status | Draft / proposed architecture |
| Revision | 0.5 |
| Superseded by | ADR 0002 (MIT everywhere) and ADR 0006 (one Go module) wherever this document still describes the earlier Apache-2.0/AGPL split or a multi-module repository; `GLOSSARY.md` defines the domain vocabulary |
| Date | 2026-12-20 |
| Initial market | Netherlands; extensible to other regions |
| Primary clients | Android, OsmAnd companion integration, CLI |
| Languages | Go (core and backend), Kotlin (Android) |
| Licensing | MIT |
| Backend deployment | Kubernetes via Helm or Docker Compose on one host; filesystem or S3-compatible object storage (ADR 0003) |
| Planned distribution | GitHub Releases; Android inclusion in the main F-Droid repository (later) |

## 1. Overview

RainVector is an open-source, privacy-first weather-aware routing system. It estimates the precipitation a traveler will encounter at different locations and times along a planned journey, then recommends departure times that minimize rain exposure. Cycling and regular commuting are the initial use cases; the forecasting engine is deliberately independent of transport mode, navigation application and weather provider.

Unlike a destination forecast or an animated radar map, RainVector evaluates a **timed route** against a spatial and temporal weather forecast. The initial product evaluates an existing route, rather than calculating a route from a road network.

> Weather data travels to the user. The user's journey never travels to the server.

The optional Go backend holds the only relationship this product has with KNMI: it downloads, normalizes, caches and distributes public weather data, and its operator supplies the provider credentials. Clients — the CLI, the Android app, a third-party Go user — read forecasts from a cache and never from KNMI, so no distributed client needs or can carry a provider credential (issue #52). Running RainVector without RainVector's service means running a cache of one's own, which section 4.3.1 makes a first-class choice rather than a fork. The same MIT-licensed Go core can run in a CLI, on Android via gomobile, or in third-party applications. Route calculations take place on the device by default; the public server does not expose a route evaluation endpoint.

## 2. Goals and scope

### Functional requirements

- Import GPX tracks and routes, including optional timing information; accept timed route geometry through the library API.
- Estimate travel time from an explicit speed or a supplied segment timing model.
- Compute precipitation intensity along the route, accumulated precipitation exposure, wet travel time and peak sampled intensity.
- Compare candidate departure times within a user-defined window and recommend a suitable departure.
- Display forecast coverage, age, source and uncertainty limitations; distinguish missing data from dry conditions.
- Cache weather locally and recalculate routes offline while downloaded forecasts remain valid.
- Offer an explicit choice of hosted cache or self-hosted cache. Self-hosted mode must accept a user-configured cache server base URL in the app, without requiring a custom build. A self-hosted cache is how RainVector is used without RainVector's own service, and choosing it must not cause any request to a RainVector server, including for configuration or fallback (issue #52).
- Support saved commuting routes on Android and integrate with OsmAnd without requiring a fork.
- Provide a documented, reusable Go library and self-hostable weather distribution service.

### Non-functional requirements

- No mandatory accounts, telemetry, Google Play Services or remote route uploads.
- Support Android distributions such as CalyxOS; design for eventual GitHub Releases and main-repository F-Droid distribution from the first dependency selection.
- Deterministic calculations for a given route, forecast snapshot and configuration.
- Versioned weather data formats, provider-independent domain models and bounded resource usage.
- Reproducible builds, test fixtures, observability and clear software/data licensing.

### Non-goals for the MVP

- Turn-by-turn navigation, road network routing or automatic rain-aware rerouting.
- Real-time GPS tracking, persistent background navigation or push notifications.
- Generating proprietary radar forecasts or training a meteorological model.
- Guaranteed dry journeys, emergency weather warnings or safety-critical navigation.
- Global coverage, mandatory Kubernetes, databases, user profiles or cloud synchronization.

## 3. Architecture

```mermaid
flowchart TD
    KNMI[KNMI radar forecast] --> ING
    OTHER[Other weather providers - future] --> ING
    subgraph SERVER[Go weather backend - MIT]
        ING[Provider ingestion] --> NORM[Decode and normalize]
        NORM --> PUB[Validate and publish immutable snapshots]
    end
    PUB --> STORE[Filesystem or S3-compatible object storage]
    STORE --> HTTP[HTTPS distribution / optional CDN]
    HTTP --> CACHE
    subgraph DEVICE[User device - MIT]
        CACHE[Local weather cache] --> CORE[Go forecasting engine]
        GPX[GPX / timed route] --> CORE
        OSM[OsmAnd integration] --> CORE
        CORE --> UI[Android UI / CLI / widgets]
    end
```

### Component responsibilities

| Component | Responsibility | Must not do |
| --- | --- | --- |
| Core | Grid decoding, coordinate transforms, interpolation, route timing, exposure and departure optimization | Depend on network services, Android, or server implementation packages |
| Provider adapters (MIT) | Fetch provider datasets, decode and normalize raw weather data, share logic between server and clients | Depend on server implementation packages or receive route information |
| Server | Scheduled ingestion, operator credentials, publication, health and metrics | Receive GPX, routes, GPS coordinates, departure preferences or client API keys |
| CLI | Download/cache forecasts, import GPX, run the core and display results | Require an account or a hosted RainVector instance |
| Mobile bindings | Small Go-to-Java interface; marshal inputs and outputs | Duplicate forecasting algorithms |
| Android | Local storage, downloads, UI, permissions and scheduling | Upload routes or add mandatory analytics |
| OsmAnd adapter | Exchange locally available route information and display results | Assume undocumented navigation APIs are stable |

The public server is a distribution service, not a routing service. A third party may independently embed the core in a server-side application, but that is not the first-party client architecture.

## 4. Weather sources and ingestion

### 4.1 Primary provider: KNMI

The initial dataset is `radar_forecast`, version `2.0` [1].

The properties below were read from real files and cross-checked against an independent reader; the measurements and the reproduction commands are in `docs/feasibility/knmi-desktop-verification.md`.

| Property | Value |
| --- | --- |
| Coverage | Netherlands and surrounding radar domain |
| Spatial resolution | 1 km x 1 km |
| Grid | 765 rows x 700 columns; upper-left corner at (0.0, 3650.0) km, rows increasing southward |
| Forecast steps | 25 covering +0 to +120 minutes, where step 1 is the analysis of the five minutes before the forecast reference time |
| Temporal spacing | 5 minutes |
| Forecast interval | A step label names the **end** of its interval: a step describes `[label - 5 min, label)` |
| Quantity | Precipitation depth accumulated over that interval, in mm |
| Encoding | `uint16` with `GEO = 0.01 x PV` mm, calibrated per raster; declared missing 65534 and out-of-image 65535 are never emitted by this product |
| Format | HDF5 (HDFAG 3.6), one deflate chunk per raster, so reading any cell decodes the whole step |
| File size | 0.34 MB on a dry day, 1.15 MB on a wet day, for the whole 25-step product |
| Projection | Polar stereographic; use the exact dataset CRS below |
| Forecast method | Operational pySTEPS implementation fed by the 5-minute radar/gauge quantitative precipitation estimate [15] |
| Data licence | CC BY 4.0. The file carries no licence, attribution or even provider string, so provenance comes from the catalogue record and has to travel with the data |

KNMI publishes a deterministic nowcast, not a calibrated probability of remaining dry. Forecast skill degrades with lead time. A two-hour horizon also limits the set of departure times that can be compared for long journeys.

The source CRS is `+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +x_0=0 +y_0=0 +units=km`, verified cell for cell against PROJ. Placing the grid uses the corner and the pixel vectors, never the bounding rectangle:

```text
east  =  geo_column_offset + (column + 0.5) x geo_x_pixel_size
north = -(geo_row_offset)  + (row + 0.5) x geo_y_pixel_size
```

`geo_row_offset` is the magnitude of a **negative** northing: adding it instead of negating it puts the grid about 7300 km away, near longitude 180, and no other field in the file disagrees. Decoding must therefore confirm the placement against something the file cannot fake - the file's own `geo_product_corners`, the radars in `image_coordinate`, or an independent read - rather than accept numbers that look plausible. Ingestion still has to reject, rather than reinterpret, anything it has not verified: projection parameters it does not know, dimensions in units other than the kilometres the CRS counts, centre instead of corner registration, a raster order that contradicts `DISPLAY_ORIGIN`, or a calibration formula that is not `GEO = scale x PV +/- number` (HDFAG writes the sign pair as `+-`, and losing that sign shifts every value).

A second KNMI product is now part of the same provider relationship: the HARMONIE Dutch-domain model run, dataset `uwcw-ha-det-nl-s1` [16], published hourly and reaching sixty hours. Its measured properties — 390 × 390 cells of a regular latitude-longitude lattice at 0.029° × 0.018°, sixty hourly steps whose labels name the end of the hour they accumulated, a median publication delay of 3.32 h (p99 3.80 h), no mask companion and no `stat_*` worth trusting — are in [docs/feasibility/knmi-longer-range-forecast.md](docs/feasibility/knmi-longer-range-forecast.md), read from real files with the reproduction commands beside them. It is a *longer-range forecast* rather than a second nowcast: coarser in space and time, current where the radar has stopped looking, and it carries no measured rain at all, so a minute it answers is a prediction (GLOSSARY).

### 4.2 Ingestion workflow

1. Subscribe to the KNMI Notification Service (MQTT over TLS) for new or updated files [2].
2. Use the Open Data API to resolve a temporary download URL and retrieve the source HDF5 file [3].
3. Deduplicate events, bound download size and decode into a staging snapshot.
4. Apply source scaling per raster and the domain mask from the verified five-minute accumulation ending at the forecast reference time (ADR 0008). Convert the five-minute accumulation to an average mm/h rate by multiplying by 12, which the verified interval semantics support. Rasters in one file can carry different calibrations, so the scale and offset belong to the raster, not the file.
5. Validate metadata, projection, grid geometry, dimensions and timestamps. Do not validate decoded values against the provider's `stat_*` attributes: they disagree with the rasters they describe (a declared maximum of 0.24803 mm against a decoded largest cell of 0.25 mm), so they cannot tell a correct decode from a wrong one.
6. Encode the normalized grid; publish immutable content before atomically updating the latest manifest.
7. On restart or reconnect, reconcile with the newest available file — against the verified revision evidence in the current publication first, so a restart costs no download for bytes the shelf already holds. Use bounded, infrequent fallback polling with backoff and jitter, never scheduled closer than the feed's own cadence (five minutes for the KNMI nowcast) however configured; respect KNMI quotas and fair-use requirements [14]: honour a `Retry-After` as at least the next wait, and hold the whole round back when the upstream asks for a wait.

One loop serves both products rather than two loops sharing one store lease, because the lease, the notification stream and the backoff are per store: what is per *feed* is the listing cadence, the memory the fetch is allowed to occupy, and the page of the status report an operator reads. A feed's own answer rate gates *polling* — the five-minute radar and the hourly model are asked at their own rates however often the loop wakes — while a notification is the feed answering, so the feed that announced itself is reconciled however recently it was last asked. A quiet round therefore costs one listing per feed whose floor has passed, and one failed product is never another product's reason to stop: a provider's bad hour for one dataset leaves the other publishing and the report naming the product in trouble. `X-KNMI-Deprecation`, when the provider sends one, is logged for the operator who can act on it, since the client that reads a cache cannot.

The backend retains the last valid snapshot if ingestion fails. Stale data remains explicitly marked; it must never be treated as a fresh forecast. API keys belong to whoever runs the ingestion workload and are supplied to it through a secret file or environment variable. Never embed provider keys in distributed clients, logs or public manifests: a credential that ships inside a binary is one that can be extracted from it, and a personal key is nobody's to distribute. KNMI recommends server-side caching for public applications [4][14].

### 4.3 Weather access: a cache, hosted or self-hosted

A client reaches the weather through a cache and nowhere else (issue #52, ADR 0013). That is the whole of what a client knows about where forecasts come from: one HTTPS address, spoken to in the protocol of [docs/protocol.md](docs/protocol.md), asking one region for its latest snapshot. Eliminating the dependency on RainVector's own infrastructure is what the self-hosted choice does, without moving any route processing off-device.

| Source | Weather retrieval | Provider credential | Route calculation |
| --- | --- | --- | --- |
| Hosted cache | Public RainVector distribution endpoint, selected explicitly before first contact | Server operator | Local |
| Self-hosted cache | User-configured cache base URL (HTTPS) | Instance operator | Local |


- Present these two choices in onboarding and settings. The hosted cache is chosen from the app and never typed; a self-hosted cache is typed, tested and saved (4.3.1). Nothing is contacted before the traveler has chosen, and no RainVector account is required for either choice.
- The provider's credential belongs to whoever runs the ingestion workload (4.2), and reaches no client in any form: not in a binary, not in a settings screen, not in an environment variable. The one credential a client may hold is a private cache's user and password, stored in app-private storage encrypted with an Android Keystore-backed key, scoped to the address it was typed beside, and excluded from backup, exports, logs, crash reports and analytics. CLI users keep it in a protected credential file. Never embed credentials in source code or release artifacts.
- Ask fixed dataset identifiers rather than coordinates, and ask the cache, not the provider, for them: one catalog and one manifest per region, never a per-route or per-position query, so one request is the same whoever made it and whatever trip is being planned. Validate HTTPS URLs and refuse a cache address that names the provider's own API host, which speaks no RainVector protocol: the host is compared as the ASCII name a resolver looks up, so case, a trailing dot, a port or a mount path change the spelling and not the refusal, and a host spelled outside ASCII is refused outright rather than normalized by one machine and not another — a cache host that really needs other letters has its punycode spelling, which is an ASCII name like any other.
- Refresh on demand or during active use, with deduplication, bounded retries and exponential backoff; respect HTTP 429 and Retry-After when supplied. A refresh that finds nothing newer costs one conditional request and moves no reported age. Avoid continuous background polling; reacting to the provider's notification service is the cache's ingestion loop's business (ADR 0009), not a phone's. Support Wi-Fi-only refresh and explicit stale/expired states.
- Do not silently substitute one source for another. A failed self-hosted refresh contacts no hosted service, and a refused address, credential or certificate changes no selection and no age. Show what failed and let the traveler switch sources deliberately. Offline evaluation remains available while cached coverage permits it, reading the installed snapshot the same way the CLI does: the newest usable payload any record vouches for, its age shown and the cache its bytes came from named beside the selected one — disclosure, never substitution (ADR 0012 as amended; issue #40, issue #43).
- What a cache learns about a client is an IP address and the moment of a request, and nothing else: no route, no GPS coordinates, no destination and no travel schedule. A self-hosted cache is the choice for a traveler who will not grant even that to a third party. Explain the distinction in the privacy notice.

**Provider access is the operator's problem.** KNMI's fair-use policy prohibits embedding keys in distributed clients and sharing personal credentials [4][14], which is the reason the key stays with the ingestion workload: a hosted cache serves every client from its operator's own credential, and a self-hosted cache from its operator's. Retiring the bring-your-own-key path also retires the need to seek KNMI's approval for a personal key inside a distributed app (ADR 0013); what remains is fair-use behavior on the hosted service, which issue #51 owns.

#### 4.3.1 User-configurable self-hosted cache

Self-hosted cache mode is a first-class Android MVP feature. Users must be able to enter, edit, test and save their own cache server base URL during onboarding or in settings, without rebuilding the app or registering with the public service. The instance operator manages the weather provider credentials; the client does not require a KNMI key in this mode.

- Accept user-supplied HTTPS base URLs, including custom domains, ports and deployment path prefixes (for example, `https://weather.example.org/rainvector/`). Reject malformed URLs, embedded credentials, query strings and fragments. Normalize the trailing slash and resolve API paths relative to the configured base URL, preserving any path prefix.
- Provide an explicit **Test connection** action that fetches `api/v1/catalog.json` from the configured base URL and verifies supported protocol versions and available coverage. Report TLS, DNS, authentication, incompatibility and connectivity errors clearly. Require normal TLS certificate validation; never silently disable it.
- Use the selected base URL for all cache requests. Resolve manifest object references against the same base URL; reject cross-origin redirects or object references in the MVP. Operators using a CDN or reverse proxy must expose compatible paths under the configured origin. A client holds no provider key to transmit, and offers a private cache's own credential to that cache and to no other host.
- Persist the custom URL locally and allow switching between the hosted and the self-hosted cache at any time. Namespace cached manifests and weather snapshots by source/endpoint to avoid mixing data or freshness metadata when switching. Keep saved routes independent of the selected weather source. Switching fetches nothing and deletes nothing: offline evaluation keeps answering from the installed snapshot — the newest payload a record vouches for, its age shown and the cache its bytes came from named — until an explicit refresh follows the new source (ADR 0012 as amended, issue #43).
- In self-hosted mode, do not contact the public RainVector cache for discovery, configuration, updates to forecast data or fallback. A connection failure must leave the selected URL unchanged, clearly mark stale cached forecasts, and allow explicit retry or mode switching. No public-service availability check is required.
- The CLI and reusable client configuration should expose an equivalent cache base URL setting. Document a working Helm ingress example, including deployment below a reverse-proxy path prefix.

For the MVP, HTTPS is required; support for plain HTTP on trusted private networks or additional cache authentication mechanisms is a separate design decision. The public cache URL is a default only for the explicitly selected hosted mode.

### 4.4 Provider extensibility

Future providers may include Open-Meteo for longer forecast horizons, and other national radar products. They may use different projections, resolutions, forecast intervals and licensing/access terms. A provider adapter normalizes metadata and units; the core handles multiple forecast sources without assuming the KNMI layout.

Open-Meteo is a candidate, not an MVP dependency. Verify API usage, redistribution, attribution and hosting terms before selecting a specific product or endpoint [5]. Avoid client requests containing precise route coordinates; fetch fixed regional products through the distribution layer instead. If longer-term forecasts are blended in later, preserve their provenance and distinguish the lower-resolution model forecast from radar nowcasts.

## 5. Weather distribution protocol

### 5.1 Data model

An immutable forecast snapshot contains:

- Provider and source dataset/version; original source file identifier and attribution.
- Forecast reference time, publication time and valid interval(s), in UTC.
- Variable definitions and units; grid CRS, affine transform, dimensions and axis order.
- A time-major precipitation array, an explicit no-data representation, and the domain mask that separates cells the radar never measured from cells it measured as dry.
- Schema version, payload encoding, byte order, checksum and decoded size.

The initial proposal is a small JSON manifest plus a compressed binary payload containing `uint16` quantized precipitation rates and a reserved no-data sentinel. Define scale, offset, quantization bounds and sentinel in the format specification. Use a standard compression codec (Zstandard is a candidate), with deterministic encoding and golden test vectors. The format is MIT-documented and independently implementable; the weather data retains its original licence.

What was a candidate is now measured: v1 states scale and offset per step, keeps both of the provider's no-data codes, splits the samples into byte planes under DEFLATE-9, and carries the mask as its own bitmap ([docs/protocol.md](docs/protocol.md), measured in [docs/feasibility/knmi-snapshot-encoding.md](docs/feasibility/knmi-snapshot-encoding.md)). The golden vectors are the payload and expected values committed under `testdata/protocol/`, written by an implementation that shares no code with the Go one. Zstandard remains the largest known saving and remains unchosen, for the dependency reasons recorded in 5.2.

A payload sentinel alone does not express what is known. `radar_forecast` 2.0 can store zero outside the radar composite, indistinguishable from a dry prediction. The publisher derives a mask from the same reference-time KNMI accumulation and retains its provenance with the snapshot (ADR 0008). Cache clients consume that mask without requesting the accumulation themselves, which is what retiring direct access leaves unchanged (issue #52).

A native projected grid avoids needless resampling and loss of precision. The client transforms WGS84 route coordinates to grid space. Any reprojection introduced later must be tested against a reference implementation.

The format is not radar-shaped. The grid fields describe a placement rather than a projection, so the HARMONIE run's regular latitude-longitude lattice travels in the same document with `displayOrigin: "LL"` and `dimensionUnits: "degrees_east,degrees_north"` in place of the radar's kilometre stereographic pair, and a reader that cannot verify the words refuses the payload rather than sampling it (docs/protocol.md: Forecast payload). Its mask is its own rectangle rather than the radar's accumulation-derived bitmap, its quantization is the model's own 0.01 mm/h around 327.68, and no mask companion is fetched at all — none of which the radar's proven rules would have covered had they been reused as assumptions. Both products are pinned by the client's product table: region, dataset, domain, horizon, interval and freshness bound, one row each, in the order an answer prefers them (issue #49).

### 5.2 HTTP interface (v1 implemented)

| Method | Path | Purpose | Status |
| --- | --- | --- | --- |
| GET | `/api/v1/catalog.json` | Available providers and fixed coverage regions, derived from the store | implemented |
| GET | `/api/v1/forecasts/{provider}/{region}/latest.json` | Manifest for the newest validated snapshot | implemented |
| GET | `/api/v1/objects/{sha256}.bin.zz` | Immutable compressed weather object | implemented |
| GET | `/healthz` | Process liveness | implemented |
| GET | `/readyz` | Whether a snapshot is present and servable; staleness is a field of the answers, not a gate here | implemented |
| GET | `/metrics` | Operator-only Prometheus metrics | implemented |
| GET | `/source` | Corresponding server source and deployed revision | open |

The schema above this table was illustrative; v1 is specified in
[docs/protocol.md](docs/protocol.md) and is what `internal/protocol`,
`internal/server` and `cmd/rainvector-cache` implement. Where v1 differs from
the proposal, the reason is measurement or an argument that the proposal left
open:

- Objects are `.bin.zz` (DEFLATE), not `.bin.zst`: measured on three real
  KNMI pairs, zstd-19 was 25% smaller than DEFLATE-9 on the same layout
  ([measurements](docs/feasibility/knmi-snapshot-encoding.md)), and it was
  still not taken — Go has no standard-library zstd, the module stays cgo-free
  with two dependencies (ADR 0006), and a format any language can read with
  what it already has is what let a second implementation check the first
  (docs/protocol.md: independent implementation).
- Payload names carry the digest of the whole file, and the manifest states two
  digests: the file's address and the digest of the uncompressed body inside
  it. One digest cannot tell a complete forecast from a truncated one.
- Provenance moved from the manifest into the payload, where it cannot disagree
  with the bytes it describes (ADR 0001).
- The manifest's own `updatedAt`, the snapshot's `publishedAt` and the
  `replaces` time it supersedes are what let a client tell "nothing new" from
  "I missed a generation".

Request economy, stated per product because "current" is a fact about each forecast separately: a no-change refresh of the installed set costs one conditional `GET` per product it holds, a quiet ingestion round costs one listing per feed whose own answer rate has passed, and a cache that has never answered for an optional product asks it again on every refresh — there is no validator to remember, and its absence is a note rather than a failure.

All API paths above are relative to the configured cache base URL (the leading slash denotes the root of the RainVector API deployment, not necessarily the origin root). Manifest object references must be relative to that same base; v1 states them without a leading slash to preserve deployment prefixes, and a client refuses a reference that names a host or scheme at all, carries a query, or lands outside the base's `api/v1/` directory. Grid metadata, interval boundaries, checksums and safe decoding limits are defined in docs/protocol.md, and enforced by `internal/snapshot`. Clients use conditional GET (ETag) for manifests and immutable cache headers for content-addressed objects, which is what `internal/server/distribution` serves and `internal/protocol` speaks. Which snapshot a refresh installs is decided by the snapshot, not by the clock of whoever offered it: a client takes a payload whose digest it does not already hold whenever its reference time is not older than the freshest snapshot in the directory, whichever cache made it, and it verifies the payload's own grid and horizon against the region it asked for rather than trusting a manifest that agrees with itself. What each cache last installed is recorded separately, so switching operators neither lends one cache another's validator nor reclaims another operator's files (issue #1 stories 40 and 51). Publish manifest updates only after all referenced objects are available — `internal/server/storage` writes and verifies an object before it replaces a manifest, so a failed publication leaves the previous forecast readable. Retain prior objects long enough for in-flight downloads and clients with older manifests. The public data paths map to S3 object keys and may be served through the Go HTTP service or a configured HTTPS origin/CDN; what is implemented today serves the same three paths from a filesystem root. Health, metrics and source endpoints belong to the service, not the bucket, and remain open.

### 5.3 Privacy versus bandwidth

Start with a single fixed Netherlands region, not route-specific tiles. Consider additional predefined regions only if measured payload size and bandwidth warrant it. Region requests expose approximate area of interest and request timing; they do not carry the route itself. Avoid individualized URLs, identifiers and coordinate query parameters.

The grid is 765 x 700 cells and 25 steps, which is 25.5 MiB of raw `uint16` samples. What actually crosses the wire is far smaller: KNMI's own file for the same product is 0.34 MB on a dry day and 1.15 MB on a wet one, because every raster is a single deflate chunk. Compression, not sample width, is what the transfer budget turns on, so encode and measure a real payload before choosing quantization or a codec. Refresh on demand or during active use, and offer Wi-Fi-only background refresh.

Cropping the country down to a region cannot be done by asking the provider for part of a file - each step is one chunk, so any cell needs the whole step decoded. Region reduction is therefore something RainVector can only do in its own encoding, after decode.

## 6. Forecasting engine

### 6.1 Domain interface

The core is a pure Go library with no HTTP or filesystem dependencies in the calculation path. Network clients and file readers are adapters. A proposed interface is:

```go
package forecast

import (
    "context"
    "time"
)

type Coordinate struct {
    Latitude  float64
    Longitude float64
}

type RoutePoint struct {
    Position Coordinate
    Offset   time.Duration // elapsed time from departure
}

type Route struct {
    Points []RoutePoint
}

type Sample struct {
    RateMMPerHour float64
    Available     bool
}

type Forecast interface {
    At(Coordinate, time.Time) (Sample, error)
}

type Options struct {
    WetThresholdMMPerHour float64
    SampleInterval        time.Duration
}

type Exposure struct {
    RainMM           float64 // precipitation depth along the moving trajectory
    WetDuration      time.Duration
    PeakRateMMPerHour float64
    CoveredDuration  time.Duration
    TotalDuration    time.Duration
}

func Evaluate(ctx context.Context, route Route, departure time.Time,
    weather Forecast, opts Options) (Exposure, error) {
    // Implementation omitted in this design draft.
    panic("not implemented")
}
```

The eventual API should include snapshot provenance and segment-level results. Go interfaces may be richer than the mobile binding surface. All input validation, coverage semantics and cancellation behavior must be documented.

### 6.2 Route timing

- Parse GPX tracks/routes locally. Do not silently connect unrelated track segments; require explicit selection or a defined gap policy.
- Use segment travel durations when supplied. Existing recorded timestamps may be converted to relative timing only with user intent; historical absolute timestamps must not be used as future departure times.
- Otherwise estimate elapsed time using cumulative geodesic distance and user-specified average speed. Support a timed route with nonuniform speeds and stops from the start.
- Interpolate the route by elapsed time. Start with a proposed 30-second integration interval, subdividing further if spatial movement exceeds 250 m. Include the exact trip end and reject invalid or unbounded inputs.

### 6.3 Weather sampling and exposure

1. Convert each sampled route position from WGS84 to the forecast CRS.
2. Locate its grid cell and interpolate spatially (bilinear interpolation where supported).
3. Select the corresponding forecast interval. KNMI values are accumulated over intervals, so use interval-aware piecewise-constant rates for the MVP rather than assuming instantaneous values. Verified: a step label names the end of the interval it describes, `[label - 5 min, label)`, which makes step 1 of a forecast the analysis of the five minutes before the forecast reference time and steps 2..25 the declared horizon.
4. Integrate over the trip, splitting at forecast interval boundaries where practical. The sampled midpoint of each subinterval determines its precipitation rate.
5. When an answer is built from more than one product — the nowcast and a longer-range forecast — choose one product's rate per position and time, in the order current nowcast, current longer-range forecast, stale nowcast, stale longer-range forecast, and credit each minute to that product alone. A product that cannot speak for a minute hands it to the next rather than discarding the other's coverage, and nothing is averaged or counted twice (ADR 0014). Which product measured a minute rather than predicted it, and what interval, cell size and validity it speaks with, are that product's own statements, taken through a `Described` capability the grid and snapshot types implement: a product that states nothing is reported as stating nothing, never with figures inferred from its behaviour.
6. Treat out-of-grid, out-of-time and masked samples as unknown. Do not fill missing grid cells with zero. Use a documented conservative policy for interpolation near masks.

   Apply the snapshot's domain mask to every step. An excluded cell contributes no covered time even when the nowcast stores a literal zero. A missing or unverifiable mask prevents installation of a new snapshot; it does not make the new forecast dry or change the prior snapshot.

For integration subintervals `i` with duration `dt_i` in seconds and rate `r_i` in mm/h:

```
Rain depth (mm) = sum(r_i * dt_i / 3600) over covered intervals
Wet time (s)    = sum(dt_i where r_i >= wet_threshold)
Peak rate       = max(r_i) over covered intervals
Coverage        = sum(covered dt_i) / total journey duration
```

This rain depth is a comparative meteorological exposure metric, not the physical amount of water collected by the cyclist or clothing. Wind, clothing, shelter and speed affect actual wetness. When coverage is incomplete, all rain metrics describe only the covered portion; the UI labels them accordingly.

An evaluation can also state the trip as a timeline: the maximal runs of sampled minutes it can answer for, each in exactly one state — dry, wet, below the wet threshold, or unanswered — carrying the depth, peak and distance range of those minutes. It is the output of the same sampling pass as the metrics, and the time it answers for is the covered time the metrics divide by, so a trip's timeline and its summary cannot disagree. A run the forecast cannot answer for states an absence of evidence, never dry weather. The timeline is asked for rather than assumed, because comparing a thousand departures has no reason to build a thousand lists.

### 6.4 Departure optimization

For each candidate departure in `[earliest, latest]`, run the same evaluation against one immutable weather snapshot. Proposed default spacing: five minutes. The CLI accepts any positive duration; the Android app accepts positive whole-second spacing. Rank fully covered candidates by accumulated rain depth, then wet duration and delay. Expose a configurable delay penalty later, rather than hard-coding a trade-off between minutes and millimeters.

Never rank incomplete forecasts as if unknown intervals were dry. If no candidate is fully covered, present the known portion and coverage, but do not claim a best full-trip departure. Offer a shorter window or wait for a new snapshot; the verified longer-range product is what extends coverage past the nowcast horizon, at its own interval and resolution (ADR 0014).

For example, a 50 km route at 28 km/h takes roughly 107 minutes. With a fresh two-hour forecast, only about 13 minutes of departure flexibility are fully covered; forecast age reduces that further. A 60-minute departure search does not create another hour of forecast data.

With preprojected route coordinates and immutable grids, candidate evaluations are inexpensive. Optimize allocations and parallelism after profiling; avoid goroutines per individual weather sample.

## 7. Android and OsmAnd

### 7.1 Android application

Kotlin and Jetpack Compose provide the native UI. Compile the Go core into an Android Archive through `gomobile bind` [6]; use a small wrapper accepting supported types such as strings, byte arrays and primitive values. Batch route evaluations across the language boundary and execute them off the UI thread.

```sh
gomobile bind -target=android -o android/app/libs/rainvector.aar ./mobile
```

The command is illustrative; module paths and pinned build tooling are to be established. The Android SDK/NDK and Java toolchain are required even if the core itself has no CGO dependencies beyond the mobile binding mechanism.

Initial screens: GPX import through the Storage Access Framework; route overview and speed/departure settings; forecast timeline with rain exposure, coverage and source age; candidate departure comparison; local saved routes and weather source settings (the hosted cache, or a self-hosted one with an editable cache base URL, optional credential and connection test). No location permission is needed for manually imported routes. Live navigation is a later opt-in feature with explicit permission and Android foreground-service lifecycle handling.

Store routes and cached weather in app-private storage. Exclude sensitive route data from Android cloud backup by default. Allow deleting routes, history and cache. Avoid persistent GPS history, Google-dependent libraries and unnecessary permissions.

### 7.2 OsmAnd integration

Use an independent companion app and documented OsmAnd Android AIDL/intent API [7][8]. Existing interfaces support several navigation interactions, GPX import and custom widgets. The first implementation does **not** rely on extracting complete active route geometry directly from OsmAnd; that capability has not been established.

Integration milestones:

1. Import a GPX exported/shared by OsmAnd; evaluate locally.
2. Optionally hand the selected route back to OsmAnd for navigation.
3. Prototype AIDL widgets for upcoming rain and predicted exposure, plus relevant navigation callbacks. Validate permissions, connection lifetime and support across target OsmAnd builds.
4. Investigate an upstream API for active route geometry and segment timings if existing APIs are insufficient. Keep GPX as a fallback.
5. Recalculate for a changed route or actual progress in a future live-navigation mode.

A native OsmAnd plugin is not the initial architecture: it would require upstream acceptance or maintenance of an integrated build and licensing review. The companion approach keeps RainVector useful independently of OsmAnd.

## 8. Security, privacy and operations

| Risk | Mitigation |
| --- | --- |
| Route disclosure | No route API; no route content in logging, analytics or crash reports; local evaluation and storage |
| Metadata leakage | Fixed regions; no user IDs; minimize access logs and retention; document IP/request-time exposure including CDN logs |
| Forecast tampering/corruption | HTTPS, content checksums, strict manifest validation; optional signed manifests if threat model requires them |
| Malformed HDF5/GPX or compressed data | Limit input size, dimensions, samples and decompression; fuzz parsers; reject malformed data; avoid arbitrary URL fetches |
| Credential exposure | Provider keys only on the ingestion server; a private cache's user and password stored locally with Keystore-backed encryption, scoped to the address they belong to and offered to no host that was not given them; redact logs |
| Stale forecasts | Track reference time and coverage; retain last good snapshot with explicit stale state; alert operators |
| Resource exhaustion | Cache limits, request timeouts, bounded work and download concurrency, CDN or rate limits for public distribution |
| Misleading forecasts | Display unknown intervals, source and age; never guarantee dry travel or substitute for official warnings |

### 8.1 Backend deployment: two placement shapes, two stores

A cache is placed in one of two ways and rests on one of two stores, and the two choices are independent (ADR 0003):

- **Placement** — an OCI container installed through a first-party Helm chart on Kubernetes, or Docker Compose on one host ([`deploy/compose/`](../deploy/compose/)). Neither shape pulls in a database, Redis or a message broker, and neither provisions its own weather storage: a bucket is used as an existing resource, and a filesystem store is used as an existing directory or volume.
- **Store** — a filesystem directory, or an externally provisioned S3-compatible bucket. The chart and the Compose file each select between the two. A bucket-backed Kubernetes deployment needs no persistent volume (the reason a bucket is in this design) and a bucket-backed single host needs no volume or mount; a filesystem-backed deployment needs neither an account nor an endpoint, and on Kubernetes shares one volume across its workloads.

The parts, and what each promises, are the same under either pairing:

- **Ingestion:** one active writer, `rainvector-cache ingest`: the KNMI Notification Service subscription (MQTT over TLS, via Paho) with the Open Data listing as the authority, bounded fallback polling, and a store-level lease so an overlapping rollout refuses rather than double-publishes. Prevent overlapping publishers during rollout (initially use a single-replica Deployment with `Recreate`); introduce leader election only if required later.
- **Distribution:** the Go HTTP service reads the published objects and exposes the stable public API. It may run independently as a horizontally scalable, read-only workload; a CDN or separate HTTPS origin can serve immutable data when needed. A single combined worker/service is acceptable initially.
- **Storage:** for the filesystem store, one directory tree shared by the two workloads. For the bucket store, configure endpoint URL, bucket, region/signing region, key prefix and path-style versus virtual-host addressing through AWS SDK for Go v2 [13], with TLS and the provider's own credential mechanism (environment, IAM role or workload identity). Keep write credentials with the publisher and grant serving components read-only access. Do not expose credentials or unrestricted bucket listing to clients.
- **Publication:** write the content-addressed payload first, verify its integrity/availability, and only then replace the small `latest.json` pointer — by rename on a filesystem, by complete PUT on a bucket, which is why one rule cannot be assumed across the two. Confirm read-after-write behavior and retry safely on the chosen S3 implementation; retain the previous manifest on failure. Single-writer ordering comes from a store lease: a kernel lock on a directory, a conditional create plus renewal on a bucket.
- **Retention:** retain every payload a manifest names, and for a grace period after it is replaced — measured from the replacement, not from when the bytes were written — derived from the expiry span the store's own manifests promise rather than from a second number to keep in sync; clean up only objects that no manifest names once that period has run out. Avoid expiring current manifests or their objects. Use lifecycle rules only where they preserve these guarantees. Persist nothing sensitive in the bucket.
- **Caching:** short-lived or revalidated latest manifests; long-lived immutable payloads with ETags/checksums. Serve old snapshots explicitly as stale during upstream outages. Keep optional in-memory or bounded ephemeral cache for hot objects.

Store keys (relative to a configurable prefix), the same layout whichever store holds it:

```text
objects/<sha256>.bin.zz                 the immutable payload; its name is its digest
state/latest/<provider>/<region>.json   the pointer Publish moves
state/superseded/…                      the moment each object stopped being current
state/leases/… , state/ingest.json      the single-writer lease and the ingest loop's report
```

### 8.2 Helm chart

Maintain a first-party chart in `deploy/helm/rainvector/`. The chart exposes configuration for the image tag/digest, the store backend (`filesystem` with a volume claim, or `s3` with an endpoint, bucket, prefix and addressing style), existing Kubernetes Secrets for S3 and KNMI credentials (or workload identity where supported), whether ingestion and serving run as two workloads or one, the public base URL including any ingress path prefix, provider settings, resources, security context, service and optional ingress, and metrics. Do not place real secrets in Helm values or rendered ConfigMaps. Support a non-root container, read-only root filesystem with bounded temporary storage, dropped capabilities, health probes and optional NetworkPolicy and ServiceMonitor resources. Use a dedicated ServiceAccount; no chart component asks for Kubernetes API access, because the single-writer promise is a store lease rather than a `Lease` object.

The local driver lints and renders the chart and holds every rendered manifest against the Kubernetes API schemas. `nix flake check` supplies a pinned set of those schemas as an input, so the check validates rather than reports even in a sandbox with no network; the run that validates nothing is the one whose operator set `HELM_CHECK_ALLOW_OFFLINE=1`, and it says so by name — rendering and the eight refusals and nothing else — because validating against an empty schema set is a pass that means nothing. The end-to-end install on a real cluster against a controlled S3-compatible endpoint (RustFS, chosen for being one container with no account and no license gate) is `tools/helm-smoke.sh`, driven on a machine with a container runtime: the flake sandbox has no network to fetch a node image with, so it cannot be the place a pod ever starts. What the sandbox does hold is a virtual machine, and inside it the compose deployment is driven on both stores — the directory store on a volume, and a bucket served by RustFS started in that same machine — so the pairing that needs no cluster is checked by `nix flake check` on any machine with a hypervisor, and only the Kubernetes half waits for a developer's runtime. Both store backends are installed there, and restart recovery, single-writer rollout, missing credentials, upstream staleness and storage outages are checked there rather than asserted here. API compatibility is a requirement, not an assumption: an endpoint this deployment has not been run against says nothing about this chart.

### 8.3 Observability and self-hosting

Track ingest success/failure, last successful reference time, processing duration, published payload size, age, and cache health. Use structured logging without user-specific identifiers. Liveness must stay independent of provider outages, and readiness too: what fails readiness is having nothing left to serve, while a snapshot's staleness stays a field of the answers and a metric, not a gate (a stale-but-served cache is working, not failing — story 55). Publish a privacy notice explaining network metadata and any third-party infrastructure.

Support hosted and self-hosted distribution endpoints as specified in section 4.3. Document the externally reachable cache base URL that users enter in the app, including any ingress path prefix; verify that the published catalog, manifests and object paths work through that URL. Kubernetes, Helm and S3 are deployment requirements for the caching backend only; a user of someone else's cache needs no RainVector infrastructure of their own, and a cache operator's provider credential is theirs to supply (issue #52).

## 9. Implementation and repository layout

One MIT-licensed Go module holds the Go code (ADR 0006); what exists after the feasibility spike:

```text
rainvector/
├── LICENSE                     # MIT (ADR 0002)
├── go.mod                      # one module (ADR 0006)
├── cmd/
│   └── rvfeas/                 # feasibility CLI (Kong): fetch, decode, compare, intervals
├── internal/
│   ├── geo/                    # polar stereographic transform, PROJ-verified
│   ├── provider/knmi/          # HDF5 decoding, calibration, intervals, provenance
│   └── verify/                 # contract schema, builder, independent comparison
├── tools/
│   ├── knmi_reference/         # h5py + PROJ reference reader, the oracle above
│   └── knmi_domain_mask/       # measures which cells the products actually measured
├── testdata/                   # attributed KNMI fixtures and reference contracts
├── docs/                       # design, ADRs, feasibility findings
├── flake.nix
├── flake.lock
└── README.md
```

Planned packages stay in the same module: `cmd/rainvector` (CLI), `cmd/rainvector-server`, `internal/{route,forecast,weather}`, `internal/server/{ingestion,cache,storage,distribution}`, `mobile/` (gomobile bindings), `android/` (Kotlin/Gradle) and `deploy/helm/rainvector/`. A `REUSE.toml` with the canonical licence texts belongs to the licence audit, not to the calculation code.

Dependency direction, whatever the tree looks like: the calculation core imports no network, storage, server or mobile package; provider adapters import the core, never the reverse; the public weather protocol is versioned separately from the module. Android consumes the mobile bindings and the protocol, not server internals, and no part of it speaks to a weather provider (issue #52). The feasibility code already keeps `internal/geo`, `internal/verify` and `internal/provider/knmi` free of `net/http`, which only `cmd/rvfeas` imports; when the core starts sampling a decoded grid, the grid type must live in a package both the core and the adapter can import, so that reaching for the weather never reaches for the network.

### Technology choices

| Area | Preferred approach |
| --- | --- |
| Backend HTTP | Go `net/http`, `log/slog` |
| Object storage | Filesystem directory or S3-compatible API through AWS SDK for Go v2; either under either deployment shape (ADR 0003) |
| Deployment | OCI image and first-party Helm chart, or Docker Compose on one host |
| HDF5 | Pure-Go `scigolib/hdf5` [9], verified against real KNMI files on desktop with `CGO_ENABLED=0`; a freely licensed Android-compatible native fallback stays open until decoding is measured on a device (ADR 0007) |
| Projection | Own polar stereographic transform in `internal/geo`, verified cell for cell against PROJ 9.9 golden vectors |
| GPX | Standard XML decoder or `gpxgo` after dependency review |
| MQTT | Eclipse Paho Go client |
| Compression | Standard interoperable Zstandard implementation, subject to benchmark |
| Metrics | Hand-written Prometheus text exposition in `internal/server/distribution` — the format is a handful of lines, and a registry would count requests the handler already counts, then disagree |
| Android | Kotlin, Compose, gomobile, Android SDK/NDK |
| Tooling | Nix flake for pinned development dependencies; pinned Go and Gradle tooling; OCI image |

The provider's HDF5 pair is decoded where ingestion runs; a client reads one normalized payload and never re-pairs provider files (issue #52 retires the on-device path that did). A shared pure-Go decoder is preferred. If native dependencies are necessary, verify Android ABI support, F-Droid source-build feasibility, MIT compatibility and resource limits before selection. Keep the forecast core independent of the raw provider decoder.

## 10. Licensing and contribution policy

Use [REUSE](https://reuse.software/) and per-file SPDX identifiers (or `REUSE.toml` annotations where headers are impractical), include canonical licence texts, preserve upstream notices, and run `reuse lint` in CI. First-party work is MIT throughout (ADR 0002), which replaces the earlier proposal to license the server under AGPL-3.0-or-later: a server deployment carries no network-use source obligation, but it still publishes the exact revision it runs so that the corresponding source is identifiable.

All new dependencies, including transitive Go modules, Android/JVM libraries, Gradle plugins, native libraries and OsmAnd integration code, require a recorded licence and compatibility review. F-Droid eligibility is an additional constraint. Prefer permissive dependencies (Apache-2.0, MIT, BSD); reject proprietary or unknown-licence components from the Android build. Do not silently introduce a copyleft dependency that changes the licensing obligations of the permissive client.

KNMI attribution accompanies redistributed forecast data and is visible in clients. Identify any normalization, quantization or reprojection as modifications. The software licences do not replace data licences or API terms.

## 11. Test and release strategy

- **Core unit tests:** constant-rate analytical cases, time boundaries, grid orientation, interpolation, projection, GPX timing, unknown data, zero-length/invalid routes and deterministic tie-breaking.
- **Provider integration tests:** actual attributed KNMI fixtures compared with a trusted HDF5 decoder and PROJ coordinates; malformed data and masks; file updates and ingestion restart. This one runs on every `go test ./...` for desktop: the fixtures and the reference contracts written by h5py and PROJ are in `testdata/`, and `internal/verify` refuses to report agreement when the two reads describe different files or come from the same tool.
- **Protocol tests:** golden payload vectors, independent version compatibility, checksums, interrupted publishing and decoding size limits.
- **End-to-end tests:** simulated upstream -> server -> client cache -> evaluation; complete and partial coverage; offline calculation; stale snapshots.
- **Privacy tests:** intercept client network requests during GPX import, calculation and saved route use; assert that no route coordinates, GPX, destination or travel time are transmitted. Assert zero requests to a RainVector endpoint when a self-hosted cache is selected, including on failure, and no secret in backups, logs or exports.
- **Self-hosted-mode integration tests:** custom hostname, port and path-prefix URL handling; catalog validation; TLS and unavailable-server failures; endpoint persistence and switching; source-isolated caches; rejection of cross-origin object references/redirects; assert zero public RainVector cache requests even on failure.
- **Mobile tests:** Android emulator and physical arm64 device, including a Google-free environment; AAR build, memory and battery profiling, OsmAnd version compatibility.
- **Supply chain:** pinned dependency versions, `go test`, race detector, fuzzing, static analysis, dependency vulnerability scanning, SBOMs and licence checks. Publish signed release artifacts and provenance where practical.

### 11.1 Distribution (planned for later)

**GitHub Releases** is the initial planned public release channel once the project is ready for distribution. Use versioned source tags, signed Android APKs, CLI binaries for supported platforms, checksums, release notes, SBOMs and build provenance where practical. Publish the backend OCI image and packaged Helm chart in an OCI registry (GHCR is a candidate), with matching version references in the release notes. Protect signing keys and make the upstream APK signing strategy explicit. Users should be able to rebuild from the corresponding source tag without private dependencies or keys.

**F-Droid (main repository)** is a later Android distribution target, not a prerequisite for the MVP. Dependency and build choices must nonetheless preserve eligibility from day one. F-Droid's Inclusion Policy and developer guidance [11][12] require a free-software application and dependencies, a public buildable source tree, and a free-software build toolchain. Apply the following project rules:

- Review direct and transitive runtime and build dependencies, including Go modules linked into the AAR, Kotlin/JVM dependencies, Gradle plugins, native libraries and any map SDK. Record SPDX expressions and provenance; use licences recognized as free/open source under the policy and compatible with the project's own licences. Unknown, non-free or source-available-only licences are not acceptable for the F-Droid build.
- Do not use proprietary Google Play Services, Firebase, Crashlytics, analytics, tracking or advertising SDKs. Preserve a fully functional Google-free build; no private service credentials or mandatory proprietary service dependency.
- Build the Go AAR from tagged source during the Android build using pinned Go, gomobile and Android SDK/NDK tooling. Do not require a checked-in opaque AAR or download one from GitHub Releases. Prefer dependencies built from source or eligible freely licensed artifacts from repositories allowed by F-Droid. A trusted repository does not establish a dependency's licence.
- Supply command-line build instructions, pinned dependency versions, verification metadata and the complete source needed to reconstruct the APK. Nix may support local development but must not be a mandatory proprietary or unavailable build dependency; validate a standalone F-Droid-compatible build environment.
- Review asset licences and attribution, app metadata and Anti-Features, including the implications of any non-free service introduced later. Keep the forecast endpoint user-configurable without rebuilding the app, do not implement automatic executable updates, and preserve the self-hosted option. F-Droid acceptance and any Anti-Feature labels remain subject to maintainer review.
- Add dependency-licence checks and SBOM generation to CI, with human review for newly introduced or ambiguous licences. Run F-Droid build/lint checks before submission. Prepare store metadata (e.g. Fastlane), a stable application ID, screenshots and a public issue tracker.
- Plan signing explicitly: the main F-Droid repository normally signs its own builds; switching between differently signed upstream and F-Droid APKs may require reinstalling. Investigate F-Droid's reproducible-build route if retaining the upstream signing key is desired.

F-Droid submission should follow a stable public release and satisfy the then-current inclusion policy, including any project maturity requirements. Recheck the policy before submission; no inclusion is guaranteed.

### 11.2 Performance targets

Provisional performance targets (measure before committing to them): evaluate a 50 km trip with 61 candidate departures in under one second on a representative Android device after decoding; avoid loading multiple full grids on mobile where possible; keep peak memory for a single illustrative forecast and evaluation below 150 MiB on the target device. Benchmark real datasets and compressed transfer size before fixing refresh frequency and regional partitioning.

The desktop side of that measurement exists: opening a 25-step product's metadata takes 48 ms, decoding all 13.4 million cells 198 ms, at 33 MB peak resident memory, in a `CGO_ENABLED=0` binary, measured by the script in `docs/feasibility/knmi-desktop-verification.md`. Anything Android costs beyond that is device work, not decoder work, so measure it on hardware before adjusting the target.

## 12. Delivery roadmap

| Phase | Deliverable | Exit criteria |
| --- | --- | --- |
| 0 — Feasibility | Go KNMI HDF5 decoder and projection proof of concept | Actual file decoded correctly against reference tools; format and interval semantics verified — met on desktop (2026-12-20); on-device decoding still open |
| 1 — Core / CLI | GPX evaluation, synthetic grids, departure optimizer | Analytical tests pass; missing coverage handled explicitly; offline CLI works |
| 2 — Weather distribution / deployment | Ingestion service, versioned grid format, both stores, both deployment shapes, local client cache | Automated ingestion and safe manifest publishing; Compose and Helm installation and restart recovery verified on both stores; route-free HTTP traffic |
| 3 — Android | Kotlin UI, gomobile bindings, GPX import, hosted and self-hosted cache modes with custom cache URL settings | Runs without Google Play Services; saved routes stay local; self-hosted mode works with a user-entered URL and no public-cache dependency; cache credentials protected; mobile performance measured |
| 4 — OsmAnd | GPX handoff and AIDL integration | Supported version matrix and fallback established; at least one useful widget or callback integration |
| 5 — Extensions | Longer-horizon providers, live recalculation, optional route alternatives | Provider terms validated; uncertainty and coverage behavior tested |
| Later — Public distribution | GitHub Releases and OCI artifacts, then F-Droid submission | Tagged reproducible build instructions, signed release artifacts, licence audit and F-Droid-compatible source build; inclusion subject to review |

A first useful CLI might look like this (proposed syntax):

```sh
rainvector forecast --gpx commute.gpx --speed 28 \
  --departure now --optimize-window 15m --provider knmi
```

The CLI downloads the regional grid if necessary and performs all route calculations locally. A longer optimization window remains valid input, but candidates without full forecast coverage must be labeled incomplete.

## 13. Open decisions and validation tasks

| Decision / risk | Current position |
| --- | --- |
| HDF5 pure-Go support | Decided for desktop: pure Go reads real KNMI files correctly and needs no C toolchain. Decoding now runs only beside ingestion, so the Android half of this question closed with direct access (ADR 0013); a freely licensed native fallback stays permitted where decoding runs |
| Provider access from a client | Decided against: a cache holds the provider credential, and no client asks KNMI anything (ADR 0013). What remains is fair-use behavior on the hosted service — issue #51 |
| Grid metadata and interval semantics | Verified against real files and PROJ; see §4.1. The remaining risk is drift in a future product version, which the decoder refuses rather than reinterprets |
| Radar domain mask | Use the exact-reference-time KNMI radar/gauge accumulation in all modes (ADR 0008). [Measurements and refresh cost](docs/feasibility/knmi-domain-mask.md) |
| Distribution format | Proposed binary + JSON + Zstandard; finalize through benchmarks. The source's own deflate chunk per raster reaches 0.34-1.15 MB for the whole product, which is the bar to beat |
| Whole-country download vs fixed regions | Whole country first; the whole country is 0.34-1.15 MB from the provider, so the decision now hinges on our own encoding, not on cropping the provider's file, which its chunk layout makes impossible |
| OsmAnd active route access | Unverified; GPX-first, then AIDL feasibility and possible upstream contribution |
| Mobile bindings and F-Droid | Validate reproducible AAR and NDK build in a supported F-Droid build environment |
| Forecast uncertainty | Deterministic nowcast initially; no invented rain probabilities; evaluate against observations later |
| Longer trips | No full-journey optimum without full data coverage; evaluate regional model providers |
| Hosting and retention | Both stores under both deployment shapes; validate provider consistency, retention and storage costs per provider |
| Public release channels | GitHub Releases and F-Droid planned for later; licence and toolchain compliance required now |
| Project name and identifiers | RainVector working name; availability/trademark checks pending |

## 14. References

1. [KNMI radar forecast dataset 2.0](https://dataplatform.knmi.nl/dataset/radar-forecast-2-0) — dataset specification and licence.
2. [KNMI Notification Service](https://developer.dataplatform.knmi.nl/notification-service) — MQTT subscriptions and authentication.
3. [KNMI Open Data API](https://developer.dataplatform.knmi.nl/open-data-api) — file listing/download workflow and quotas.
4. [KNMI developer FAQ](https://developer.dataplatform.knmi.nl/faq) — API key and caching guidance.
5. [Open-Meteo](https://open-meteo.com/) — candidate supplementary weather provider.
6. [Go mobile tooling](https://pkg.go.dev/golang.org/x/mobile/cmd/gomobile) — Android archive generation and binding interface.
7. [OsmAnd API and SDK samples](https://osmand.net/docs/technical/osmand-api-sdk/) — supported integration approaches.
8. [OsmAnd AIDL interface](https://github.com/osmandapp/OsmAnd/blob/master/OsmAnd-api/src/net/osmand/aidlapi/IOsmAndAidlInterface.aidl) — implementation reference; pin a revision for compatibility testing.
9. [scigolib/hdf5](https://github.com/scigolib/hdf5) — pure-Go decoder, validated against real KNMI files on desktop.
10. [MIT license](https://mit-license.org/), [REUSE specification](https://reuse.software/spec/).
11. [F-Droid Inclusion Policy](https://f-droid.org/docs/Inclusion_Policy/) — software licences, dependencies, toolchain, anti-features and submission requirements.
12. [F-Droid App Developer FAQ](https://f-droid.org/docs/FAQ_-_App_Developers/), [Submitting to F-Droid](https://f-droid.org/docs/Submitting_to_F-Droid_Quick_Start_Guide/), [Building Applications](https://f-droid.org/docs/Building_Applications/) — dependency and source-build guidance.
13. [AWS SDK for Go v2 S3 client](https://github.com/aws/aws-sdk-go-v2/tree/main/service/s3) — candidate S3 client; verify compatibility with selected endpoints.
14. [KNMI Fair Use Policy](https://developer.dataplatform.knmi.nl/fair-use) — personal credentials, public clients, caching, quotas and redistribution requirements.
15. [KNMI radar/gauge 5-minute real-time accumulations 1.0](https://dataplatform.knmi.nl/dataset/nl-rdr-data-rtcor-5m-1-0) — the observation product whose stated span and out-of-image mask settle what a forecast step's interval means.
16. [KNMI HARMONIE Dutch-domain parameter set 1.0](https://dataplatform.knmi.nl/dataset/uwcw-ha-det-nl-s1-1-0) — the numerical model run behind the longer-range forecast; its file semantics are measured in `docs/feasibility/knmi-longer-range-forecast.md`.

---

This document records proposed engineering decisions, not a completed implementation. API examples, package layout, performance targets and encoding choices are subject to validation during the first development phases. The KNMI product properties in §4.1 and the interval rule in §6.3 are no longer proposals: they are measurements, reproducible with the commands in `docs/feasibility/knmi-desktop-verification.md`.
