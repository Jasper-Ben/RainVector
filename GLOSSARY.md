# RainVector

RainVector estimates the precipitation a traveler may encounter along a planned route and compares possible departure times.

## Language

### Route evaluation

**Route**:
An ordered path the traveler plans to follow, independent of when they leave. It may come with timing information.

**Saved route**:
A route the traveler chooses to keep for reuse, optionally with travel-time preferences. It does not record individual departures.

**Timed route**:
A route with elapsed travel times along its path, including any stops. It has no absolute departure time.

**Continuous segment**:
One unbroken part of an imported route: a track segment, or a whole planned route. A file can hold several; they are never joined into one trip, and one is evaluated only when the traveler selects it.

**Speed timing**:
Travel times estimated from distance and a single average speed. It is a model of a trip, not a record of one.

**Recorded timing**:
Travel times taken from the timestamps a recording carries, expressed as elapsed time from the start of the route. Uneven legs and stops survive; the date the recording was made does not, so it cannot become a departure.

**Trip**:
A timed route placed in time by a specific departure.

**Departure window**:
The time range in which the traveler is willing to leave, including its earliest and latest times.

**Candidate departure**:
A start time within the departure window selected for evaluation against the same timed route as the other candidates.

**Answer time**:
The instant an answer is given at, which every relative time in a request is measured from, a departure written in that form included. It may be named explicitly to replay an answer, which is how the same answer reproduces the same departure.
_Avoid_: Wall clock, current time

**Forecast snapshot**:
A fixed version of a set of weather predictions. A provider correction creates a new snapshot; it does not change the snapshot used for an existing departure comparison.

**Installed snapshot**:
The forecast snapshot that an explicit weather refresh last put in place on a machine, which an evaluation naming no snapshot answers from. Being installed says nothing about how recent it is.
_Avoid_: Latest snapshot, cached forecast

**Forecast reference time**:
The time from which the provider measures forecast lead times. It does not change when a snapshot is published or downloaded.

**Forecast interval**:
The time span over which a forecast precipitation rate applies.

**Forecast validity**:
The times for which a snapshot contains predictions. Being within those times does not guarantee coverage at a particular location.

**Forecast freshness**:
Whether a forecast snapshot is recent enough to be considered current based on its reference time. A stale snapshot can still cover a trip.

**Forecast provenance**:
The identity of a snapshot's source forecast and the changes made to it before use or redistribution.

**Snapshot payload**:
The one immutable file that holds a forecast snapshot: its samples, grid, domain mask and provenance, in an encoding that describes itself and is addressed by the digest of its own bytes. A payload is what a client decodes; nothing about a forecast is answered from a directory listing.

**Latest manifest**:
What a cache keeps for one forecast region naming which payload is current. A client asks it whether anything changed, and asks the payload whether it is what it claimed to be, in that order.

**Coverage**:
The portion of travel time for which the available forecasts give a precipitation rate at the traveler's predicted position and time. A known zero rate is covered; missing data and cells the domain mask excludes are not. A nowcast's first step reports rain measured in the minutes before its reference time rather than predicted, and it counts as coverage: measured rain is evidence about that trip. An answer states both spans, the one the snapshot predicts and the one it measured, so coverage and forecast validity stay different claims about different minutes.

**Domain mask**:
The grid cells a forecast can actually speak for at a given time. A cell outside it is unknown for that time no matter what value the source stores there, which is not the same as the source marking a cell missing.

**Longer-range forecast**:
A numerical model forecast carrying the travel time beyond the nowcast horizon, at its own coarser interval and resolution. An answer states that interval rather than implying the nowcast's precision, and its own spatial bounds — not the nowcast's — decide whether it covers a position. Being older in reference time than the nowcast says nothing about whether it is current.

**Product**:
One weather input to an answer, with its own domain, reference time, validity, forecast interval, resolution and freshness limit: a nowcast or a longer-range forecast. An answer can be built from either alone, and states which minutes came from which.
_Avoid_: Feed, layer, stream.

**Combined forecast**:
Two or more products answering one trip, chosen minute by minute rather than averaged: the current preferred product first, then the other current products, then the same order as stale. Nothing is blended, so every minute still names the forecast it is claiming, and where two products reach the same minute nothing is counted twice (ADR 0014). A product gives up a minute in three different ways — it was never installed, it has nothing to say about that minute, or it cannot be read at all — and only the last of these is stated as a failure, so a short coverage figure never has to be read as dry weather.
_Avoid_: Blend, ensemble, merged forecast.

**Rain depth**:
The precipitation accumulated along the covered portion of a trip. It is not the amount of water that lands on the traveler.

**Wet duration**:
Travel time spent at or above the wet threshold on the covered portion of a trip.

**Peak intensity**:
The highest predicted precipitation rate encountered on the covered portion of a trip.

**Departure recommendation**:
A candidate departure selected from a comparison for which the available forecasts together cover the entire trip. It is not a promise of a dry trip.

**Trip timeline**:
The trip split into the longest runs of travel time one evaluation can answer for, each run in one state — dry, wet, below the wet threshold, or unanswered — naming the rain depth, peak rate and distance range of those minutes. The time it answers for is the trip's coverage, so a timeline and a summary of the same trip cannot disagree; an unanswered run states an absence of evidence, not dry weather.
_Avoid_: Track, trace, weather profile.

### Weather access

**Weather source**:
The selected cache — RainVector's hosted one, or a self-hosted one — from which forecasts are obtained. A weather provider is not a source a client can select (ADR 0013).

**Forecast region**:
A fixed geographic area for which a weather product is distributed, independent of any route. A location in the region is not necessarily covered at every time.

**Weather refresh**:
A check for newer forecasts from the selected weather source, separate from evaluating a route.

**Hosted cache**:
RainVector's public service for distributing weather forecasts without receiving travel plans.

**Self-hosted cache**:
An independently operated RainVector-compatible forecast service selected by the user.

### Stores and shelves

**Store**:
The forecasts a cache has published, together with the state that says which of them is current. One cache runs one store, and its serving and writing halves share it and nothing else.

**Shelf**:
Where a store's bytes physically rest — a directory, or one bucket in an S3-compatible service. The two are interchangeable to every reader of a store, so the word buys nothing in an error message, and an error names the shelf as a place instead: `bucket s3://weather/cache`, `directory /var/lib/rainvector`.

**Publication**:
One forecast made current, at one moment, in one store: the payload, the manifest that points at it, and the note of what it replaced. Publication is serialised within a store, whichever halves or hosts are asking.

