# Can a longer-range forecast carry the trips the nowcast cannot?

Issue: [Jasper-Ben/RainVector#47](https://github.com/Jasper-Ben/RainVector/issues/47)
(parent [#1](https://github.com/Jasper-Ben/RainVector/issues/1)). Date: 2026-12-28.

**Question.** KNMI's HARMONIE Dutch-domain parameter set `uwcw-ha-det-nl-s1/1.0`
is the first candidate for the longer-range half of the combined forecast. Can it
really give a traveler at least 24 hours of usable forecast from the moment they
ask, read fixed-region and route-blind, be decoded by a pure-Go reader on a
phone, and be redistributed under the two cache deployment modes?

**Answer.** Yes, with three properties to design around and one gate left open.
Six files were fetched with a registered key; two of them — the candidate
parameter from two runs a day apart — were read twice, once by h5py and PROJ and
once by this repository's pure-Go HDF5 reader, and compared field against field.
The other four were read once, by the reference reader, to find out what the
candidate is made of. Availability was measured from the provider's own file
listing, over 133,225 records and nine months.

| Criterion | Verdict |
| --- | --- |
| Precipitation identity, units, intervals, geometry | verified: the two readers agree exactly on both runs, on every one of 9,126,000 stored values of each — the digests match, not just the summaries |
| At least 24 hours from the answer time | verified by replaying nine months of arrivals: at the worst moment measured, 51.5 hours of forecast were still ahead; the usual worst moment is 56.5 |
| API access, fixed-region retrieval, licence, terms | verified against the Open Data API and CC BY 4.0; the fair-use policy describes the cache this project runs |
| Download, decode, memory on a phone | measured on Linux x86_64, and on `linux/arm64` only under emulation; **the physical arm64 Android run is a blocker**, no device was reachable from here |
| Freshness semantics | recommended from the measured age distribution: a per-product bound on the age since the forecast reference time, 5 h for this product; provisional, because no skill curve exists |
| Alternative product | screened, not qualified: the deterministic product on the same box ships 962 MB GRIB tarballs a run, and this project has no GRIB decoder |

## Environment

| Tool | Version |
| --- | --- |
| Go | 1.27.4 (`nix` `go_1_27`), `CGO_ENABLED=0`, statically linked |
| HDF5 reader under test | `github.com/scigolib/hdf5` v0.16.1 (MIT, pure Go), reading a NetCDF-4 file |
| Reference reader | h5py 3.16.0 against libhdf5 1.14.6, numpy 2.5.4 |
| Reference projection | pyproj 3.8.0, PROJ 9.9.0 |
| Cross-architecture run | qemu-aarch64 9.x user-mode emulation of a statically linked `GOARCH=arm64` binary |
| Provider | KNMI Open Data API v1 at `https://api.dataplatform.knmi.nl/open-data/v1`, registered key |

## Files, identity and terms

Six files of two hourly runs — checksums, catalogue records and retrieval
commands in
[`testdata/knmi/harmonie/PROVENANCE.md`](../../testdata/knmi/harmonie/PROVENANCE.md).
Two runs of the candidate parameter were read by both readers and compared; four
parameter files were read once, by the reference reader, for the composition and
interval tests. A run holds 22 parameters and 381 MB; a precipitation-only refresh
is one 10.9 MB file.

The file states who made it, which the radar product does not: `institution =
KNMI`, `source = UWCW`, `model_version = ha43`, `title = Arcus dataset`,
`conventions = CF-1.9`, `forecast_run = 2026-12-28T09`, `time_fmt = %Y-%m-%dT%H`
— the format the file name uses for the run — and `_NCProperties =
version=2,netcdf=4.10.1,hdf5=2.2.0`. There is no `history` attribute, and nothing
in the file carries a licence, an attribution string, a disclaimer or a contact,
so provenance still has to come from the catalogue record and travel with the
snapshot: CC BY 4.0, "No use limitations", maintained by KNMI Data Services,
lineage "Bi-linear interpolation from lambert to regular lat-lon(d)".

:::warning "Most recent cycle" is not a version
The catalogue describes the model as "UWC-West HARMONIE model (most recent
cycle)" while the files say `ha43`. A cycle upgrade would therefore change what
the numbers mean without changing the dataset name or version. A snapshot must
keep the file's own `model_version` — it is the only place the cycle is written
down — and an operator who sees it change should treat it as a new product, not
as a newer file.
:::

## How the two readings were compared

`tools/knmi_harmonie/harmonie.py` reads a file with h5py and measures geometry
with PROJ; `go run ./cmd/rvfeas harmonie <file> --reference <record>` derives the
same `rainvector-harmonie-contract/v2` record from the same bytes with the pure-Go
reader and compares every field. Both sides name the reader that wrote their
record, and the comparison refuses two records from one producer: a program
agreeing with itself is not a result.

The record carries the file's byte count and SHA-256 and the dataset it is said to
come from; the globals above; each axis by the name the file gives it, with its
units, the calendar it was decoded with, its complete list of values and the
interval those values imply; the grid with its complete coordinate vectors, the
distance across a cell measured three ways and the spacing's unevenness; the
dimension order read from the file's own `_Netcdf4Dimid` values; and for each of
the 60 steps the cell count, the missing, zero and positive counts, the minimum,
maximum and sum, a CRC-32 and a SHA-256 over **every stored value in file
order**. Beside that, 51 probes: nine fixed places at every twelfth step, and the
first six cells of the first hour that hold water at all.

```console
$ go run ./cmd/rvfeas harmonie /tmp/uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc \
    --reference testdata/knmi/harmonie/uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.harmonie.json
comparing uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc (pure-go-hdf5-reader) with uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc (h5py-and-pyproj)
identical: 60 steps, 9126000 cells, 51 probed cells; grid 390x390 at 0.018 x 0.029 degrees, reference time 2026-12-28T09:00:00Z, 01h steps
```

:::note Three disagreements, all real, all fixed in the method
The first comparison differed in the hourly sums and in one domain distance. The
sums differed because numpy's `nansum` keeps float32 for a float32 array: an hour
of 152,100 cells accumulated in single precision drifts by 1.8e-3 mm. Both sides
now sum in double, and on both runs measured the two totals differ by 0.0 mm. The
distance differed because the shortest path between two points of equal latitude
is the great circle between them, not the parallel they sit on — 762.857 km
against 763.634 km across the domain, 0.1%. The Go side now measures a great
circle, independently of the PROJ measurement it is checked against. The third
fault was in the comparison itself: a probe on the grid's centre cell landed on a
dry cell, so two readers that disagreed about whether "dry" meant zero or nothing
at all could agree on all 19 probes and disagree about the field. The probes now
name where they are, include cells chosen for being wet, and are checked one by
one.
The per-step digests, added afterwards, would have caught the third and neither of the
first two: a digest over stored values says nothing about how a reader adds them up or
how it measures a distance. The three faults needed three different fixes.
:::

| Checked | Value | Outcome |
| --- | --- | --- |
| Variable identity | `total-precipitation-accumulation-01h-gl`, `standard_name = precipitation_amount`, `units = mm`, `time_window = 01h`, `grid_mapping = latitude_longitude`, `_FillValue = NaN` | identical |
| Container | NetCDF-4 (HDF5), CF-1.9, float32, gzip chunks of 1×1×75×75 | readable with the pure-Go reader, no cgo |
| Producer of each record | `h5py-and-pyproj` against `pure-go-hdf5-reader` | different, which is the point |
| Dimension order in the file | `time, gl, latitude, longitude`, read from each axis's `_Netcdf4Dimid` | identical |
| Reference time | `forecast_reference_time`, one int64 in seconds since 1970 = the run in the file name = `forecast_run` | identical, 2026-12-28T09:00Z |
| Valid times | axis `time`, 60 int64, `units = seconds since 1970-01-01T00:00:00+00:00`, `calendar = proleptic_gregorian`, tiling the horizon at exactly `01h` from reference +1 h to +60 h | identical, 60/60 |
| Level | scalar `gl`, `standard_name = ground_level`, named by `level_dimension_name` | identical, one level |
| Grid | 390 × 390, regular lat-lon, latitude +0.018°, longitude +0.029°, row 0 southernmost | identical, both coordinate vectors value by value |
| Domain | lat 49.0–56.002°, lon 0.0–11.281° | identical |
| Cell geometry | 2001.58 m north-south; east-west 2115.6 m at 49°, 1963.1 m at the centre latitude 52.501°, 1803.2 m at 56.002° | agree to 1 mm |
| Domain extent | 778.615 km north-south; 762.857 km east-west as the great-circle distance between the two ends of the centre parallel | agree to 1 m |
| Per-hour content | SHA-256 and CRC-32 of every stored value of each of the 60 rasters | identical, 60/60 |
| Per-hour statistics | known, missing, zero and positive counts; minimum, maximum, sum | identical; both totals differ by 0.0 mm |
| Probed cells | 51, by step, row, column, latitude, longitude and value | identical |
| Second run, second day | the same comparison for run `20261227T06` | identical, 60/60 |

A comparison that can be fooled is worth little, so
`cmd/rvfeas/harmonie_test.go` checks the comparator offline — no KNMI file — against
a contract altered in sixteen ways: a probe moved to the neighbouring cell, a probe
coordinate nudged, a value changed by 0.01 mm, a step's digest changed in its last
hex digit, the digest over the whole run changed, a step's sum drifted by a
thousandth of a millimetre, a coordinate in the middle of an axis moved by 0.001°,
the latitude at which a cell width was measured moved, the dimension order the shape
is indexed by swapped, the file's byte count changed, the source dataset changed, the
reference time shifted by an hour, a valid time dropped, the probes removed, a
reference whose dimension order was inferred from dimension ids rather than read from the
field's links, and a reference attributed to this same reader or to nobody.

## Where the grid actually is

The grid is a regular latitude-longitude point grid, not a projected one, which
removes the trap the radar product sets (whose polar stereographic grid carries
negative northings and runs south as rows increase). Here the rule is plain:

```
latitude  = latitude[row]    row 0 is the southern edge, latitude increases with row
longitude = longitude[column] column 0 is the western edge, longitude increases
```

Two properties would be silently wrong if inferred from a bounding rectangle.

- **The cells are 2 km wide only north-south.** The grid steps a fixed number of
  degrees, so the east-west width is 2115.6 m at 49°N and 1803.2 m at 56.002°N —
  16% across the domain — and 1963.1 m at the centre latitude, a round 2 km
  nowhere. The catalogue's "2 km x 2 km" is true everywhere nearly and nowhere
  exactly. Spatial sampling must therefore work in degrees, as the bilinear
  interpolation the catalogue says the product was made by does, not on a metre
  grid.
- **Two Earth definitions are in play.** The file's grid mapping says
  `+proj=longlat +a=6371229.0 +e=0`, a sphere of 6371229 m; the catalogue names
  EPSG:4326. Both readers measure on the sphere the file states, so this is a
  reading note rather than a disagreement: a metre measurement taken with a
  guessed radius looks exactly like one taken with the right one, and the radius
  is read from the file.

:::note Axes named as the file names them
The variable's four dimensions resolve to their axes through HDF5's own links, and
the file gives the level axis no coordinate variable: `gl` is a scalar dataset with
`standard_name = ground_level`. The two time quantities live in two places — the
axis `time` holds the 60 valid times; `forecast_reference_time` is a scalar of the
same epoch holding the run — and neither has a bounds variable, so the width of a
step comes from `time_window`, not from a stored interval. A reader that assumed the
CF `time = 'valid_time'` spelling, or looked for `lat_bnds`, would find nothing and
would be wrong to proceed quietly.
:::

The radar grid and this one do not coincide, and neither contains the other. The
radar product is stereographic on a 765 × 700 grid of 1 km cells, its own corners
running from lon 0.0 to 10.856 and lat 48.895 to 55.974; this one is a lat-lon
rectangle from lon 0.0 to 11.281 and lat 49.0 to 56.002. The model reaches further
north and east; the nowcast reaches 0.1° further south, which is sea either way.
**Nothing in the Netherlands lies outside either** — the country's cells run
roughly 3.3–7.2 E, 50.7–53.7 N — and a minute of a trip needs a rate from *either*
product, so this shifts no behaviour. What it does decide is the wording of a
failure: an answer that says "outside the forecast region" must mean per-product
bounds, not one rectangle, and being older in reference time than the other product
says nothing about whether a forecast is current.

## What each hour covers

**A step's valid time is the end of the hour it accumulated.** The file says so
twice, in different words: `long_name = "Total precipitation (accumulation past
01 hr) at ground level"`, and `time_window = "01h"` with `units = mm` beside
`units = mm.h-1` and `time_window = "instant"` for the rate variable of the same
run. The structure agrees: 60 valid times at reference +1 h through +60 h, which
is the shape an hour-*ending* label makes; an hour-starting label would need a step
at the reference time and would leave +60 h unused.

So

```
step covers  [valid − 1 h, valid)
the run covers [reference, reference + 60 h)
```

and the first step of run T covers [T, T+1h) — forecast, not analysis, unlike the
nowcast, whose first step looks backwards.

Because wording could be stale bookkeeping, the run's own two variables were
compared numerically (`harmonie.py semantics`, committed as
`semantics-2026-12-28T09.json`) after checking that all four files are what the
test assumes: the same reference time, shape, grid and valid times; the three
accumulations in millimetres over an hour and the rate in millimetres per hour at an
instant; the accumulation's valid times tiling the horizon at exactly the width its
own `time_window` states; a fill declaration each file actually makes and this reader
understands, so a numeric sentinel could not be counted as precipitation; and each
field's own dimension links, so that no companion was indexing its square grid the
other way round while every name still looked right. The counts cover a latitude band:
every longitude of the rows whose latitude lies between 50.7 and 53.7 degrees, rows 95 to
261. The product publishes no land mask, so this is a band, not a land sample.

| Compared | Result | Reading |
| --- | --- | --- |
| correlation of `accumulation[t]` with `rate[t−2]` | 0.392 over 732,571 wet samples | two hours before |
| with `rate[t−1]` | 0.680 over 883,192 | the hour before |
| with `rate[t]` | 0.695 over 904,904 | the label itself |
| with `rate[t+1]` | 0.394 over 754,140 | the hour after |
| with `rate[t+2]` | 0.259 over 691,346 | two hours after |
| RMS difference against `mean(rate[t−1], rate[t])` | **0.4700 mm** over 563,181 cell-pairs of 58 steps | hour ending at the label |
| RMS difference against `mean(rate[t], rate[t+1])` | **0.7615 mm** over the same 563,181 cell-pairs | hour starting at the label |

A correlation with an instantaneous rate peaks at the centre of the accumulated
hour. This one plateaus across −1 and 0 and falls away on both sides, which is
where a label naming the **end** predicts the peak, at −0.5 steps; a label naming
the start would peak at +1. The RMS test decides it directly, on identical cells,
by 38%.

Two more checks from the same command:

- **Total is liquid plus frozen.** `total-precipitation-accumulation-01h` minus
  (`rainfall-accumulation-01h` + `solid-precipitation-accumulation-01h`) is at most
  0.002930 mm in any of 3,907,800 cells of the band, 1,241 of which differ by more
  than a millionth of a millimetre. The addition is done in double after widening, so
binary64 rounding at this scale is far too small to account for the residual; the files
publish no rounding rule, and its cause is not established here. Total precipitation is the
  variable a cyclist wants: frozen water still wets.
- **The declared fill value never appears.** All four variables declare
  `_FillValue = NaN`; across 4 × 9,126,000 = 36,504,000 cells read, **zero** hold
  it — the same behaviour the radar forecast showed in
  [the desktop verification](knmi-desktop-verification.md), with a different
  consequence.

## What the product does not tell you

:::warning Nothing is marked missing, and here that is mostly fine
`_FillValue = NaN` is declared and never written: 0 of 9,126,000 cells. There is
no land/sea mask, no domain flag, no out-of-image code. Over the North Sea the
**all 152,100 cells of every one of the 60 hours carry a value** — 9,126,000 in the
run — so the sea is as speakable-for as the land, and nothing in the file says which
is which.

For the nowcast this mattered, because a zero there meant "no radar", which is no
evidence at all. For a numerical weather model the reading is different: a zero is
the model's own prediction of no precipitation, and sea and land differ in
roughness, not in evidence. So the domain mask this product needs is the rectangle
it samples — 390 by 390 cells, all speakable-for — and ADR 0008's reason for
demanding a mask does not extend past that rectangle. What the rectangle does
mean: a minute of a trip outside lat 49.0–56.002 or lon 0.0–11.281 is **not
covered** by the longer-range product, however dry the model looks just inside the
edge, and that is a different sentence from "nothing is falling there".
:::

:::insight Most cells are wet a little, so the wet threshold matters more here
In the 50.7–53.7 latitude band, 70.3% of cell-hours hold *some* accumulated
precipitation; 32.1% hold 0.05 mm or more, 26.7% 0.1 mm, 12.5% 0.5 mm. The
hour-to-hour spread is enormous — the wettest hour of this run put water in 98.7%
of the band's cells, the driest in 49.8%. The catalogue's lineage statement
explains the shape: bilinear interpolation from the model's Lambert grid spreads an
active cell's water over its neighbours. The rule that follows is a rule about a
threshold, not a number: on the model product "any nonzero value" is not a wet
hour, and the existing wet threshold must not be lowered because the model grid
looks wetter. A measured share on model hours belongs in the skill work, not here.
:::

For scale against the nowcast, from the two products' own committed records: one
HARMONIE run is 9,126,000 float32 samples over roughly 594,000 km² at 3.9 km² a
cell; one radar snapshot is 13,387,500 uint16 samples over 535,500 km² at 1 km² a
cell. The model field has fewer samples, slightly more area, and four times the
area per cell — which is why it decodes in under 40 MiB step by step while carrying thirty times the
nowcast's horizon in hours.

## What it costs

Download, from the provider's own listing records and transfers:

| What | Bytes | Against the radar product |
| --- | --- | --- |
| One precipitation file, `total-precipitation-accumulation-01h` | 10,849,992 | 9.4× the wet 2-hour radar file (1,150,109) |
| The instantaneous rate file | 12,641,634 | — |
| The same hour's frozen part | 576,344 | a parameter that is nearly all zero compresses to nothing |
| All 22 parameters of one run | 381 MB median over the last month's runs | never needed: RainVector wants one |

Decode, on Linux x86_64, `CGO_ENABLED=0`, three repeat runs in fresh processes so
the resident size belongs to the shape of work. `cmd/rvfeas harmonie --measure`
times four things separately, because one "decode" number would mix HDF5 decoding
with the arithmetic done afterwards:

| Shape of work | Decoding | Arithmetic | Peak RSS |
| --- | --- | --- | --- |
| Read all 60 hours in one `Read` (`--measure`) | 479–485 ms | 201–213 ms | 170.9–172.0 MiB |
| Decode all 60 hours step by step (`--stepped`) | 467–473 ms | 130–132 ms | **35.4–37.2 MiB** |

Both shapes print the same digest of every stored value in file order, `ed994b89…`, and
the same 1,649,634.1 mm over 9,126,000 cells: the two ways of reading are two ways of
reaching one answer.

Opening takes 10–12 ms and describing the file 64–75 µs; reading one further hour
after the rest takes 9–10 ms. The library converts every value to `float64`, so one
call over 9.1 M cells allocates 73 MB before this program has counted anything —
that is where 172 MiB comes from, and the wider arithmetic column is that buffer being
walked again. Step by step is no slower and costs **a quarter** of the peak memory.
**The rule for the implementation: never hold the whole field.**

:::important The device gate is not met, and says so
No arm64 Android device was reachable from this environment: `adb` is absent and
no device is attached, so the physical-device measurement that
[#25](https://github.com/Jasper-Ben/RainVector/issues/25) provided for the radar
path has no equivalent here. What was proven is the part provable from this
machine: the same source, `CGO_ENABLED=0`, cross-builds to a statically linked
`linux/arm64` binary with no NDK and no C toolchain, and that binary decodes a
real file step by step to the same totals and the same digest `ed994b89…` as the
x86_64 binary. Under qemu-user that run took 8.245–8.299 s (5.70–5.73 s decoding) against
0.597–0.605 s natively — about twelve times on the decoding, which is what user-mode
emulation costs and says nothing about a phone's memory. The arm64 CalyxOS run of
`tools/knmi-android-verify.sh`, extended to a HARMONIE file, remains open and
belongs with the implementation ticket that touches the device gate.
:::

A snapshot's encoded size is not measured here. It is a decision for the encoding
ticket, which has to say what a 60-hour, 390 × 390 hourly field costs against the
radar's 0.83 MB for 2 hours.

## Availability, cadence and the 24-hour target

`tools/knmi_harmonie/availability.py` walks the dataset's whole file listing —
**133,225 file records in 134 calls**, 6,144 reference times from 2026-04-16T11 to
2026-12-28T15 — and its reduced output is committed as
`availability-2026-12-28.json`. The listing's echoed page token is not honoured:
asked with one, the API answers with the same page again. The tool walks the
documented `begin` cursor, requires the filenames to advance on every call, and
stops rather than counting a repeated page as data. The first attempt at this
measurement read one page of 1,000 of the archive's records and reported a fourth of it
as all of it; that is the failure mode the guard exists for. Requests are made
without following redirects, because the redirect handler would carry the key to
wherever the gateway points.

| Measured | Whole archive | Last 30 days |
| --- | --- | --- |
| Reference times published | 6,144 of 6,149 hourly slots | 719 of 721 |
| Reference times that never appeared | 5: `2026-07-06T10`, `2026-09-01T12`, `2026-09-14T14`, `2026-12-16T08`, `2026-12-27T11` | 2 |
| Delay from reference time to the run's last file | min 2.269 h, median 2.528 h, p90 2.615 h, **max 12.749 h** | min 2.283 h, median 2.526 h, p90 2.629 h, max 3.956 h |
| Runs later than 4 h | 22 of 6,144 | 0 |
| Files per run | 21 or 22 | 22 |
| Bytes per run | 355 MB median | 381 MB median |
| Files with `created` differing from `lastModified` | **0 of 133,225** | 0 |
| `X-KNMI-Deprecation` | recorded per response; see the record's `deprecationHeadersObserved` | |

Zero differing timestamps over nine months and 133,225 files is evidence about the period measured,
not a property of the provider, and it is not enough to make a filename an
immutable byte identity: the ingestion design keeps digest verification and
revision reconciliation regardless.

### What a traveler could actually use

Subtracting the delay from 60 h answers a question nobody asks at a random moment.
So the census replays the arrivals: every run's precipitation file placed on a
timeline in the order it appeared, and at each moment the newest run on the shelf
taken as the **largest reference time published so far** — not the newest file
name, because a late run can arrive after a newer one. 6,136 of the 6,144 arrivals
brought a newer run; eight were late arrivals of an older one.

| Measured over nine months | Hours of forecast still ahead |
| --- | --- |
| When a new precipitation file lands — worst, typical, best | 53.49, 57.48, 57.74 |
| Just before the next one lands — worst, typical, best | **51.49**, 56.48, 57.28 |
| The age of the newest run at those moments | min 2.26 h, median 3.32 h, p90 3.58 h, p99 3.80 h, max 8.51 h |
| Moments older than 4 h, 5 h, 6 h — sampled at the arrival moments, not over elapsed time | 0.62%, 0.22%, 0.11% |

**The 24-hour target of story 69 is met with 27.5 hours to spare at the worst
moment in the record**, and typically with more than two days. Two arithmetic
scenarios, labelled as arithmetic because they are not measurements: at the median
delay a missed run leaves 55.5 h ahead, and two missed runs 54.5 h.

Provider claims, stated separately: a 60-hour horizon, hourly resolution, hourly
updates, a 2 km × 2 km grid, NetCDF, CC BY 4.0. **The horizon and the resolution
are confirmed by the files.** **The cadence is confirmed with a caveat**: hourly
except for five missing reference times, on a shared and maintained supercomputer
(September 2026: "no impact expected" for this dataset; September 2025: three-hourly
runs during the window; an August 2026 notice records files that were "missing and
won't be updated"). KNMI's deprecation policy is carried by an
`X-KNMI-Deprecation` response header; every listing response read by the census is
counted in the committed record, and ingestion must keep reading it rather than
assume its silence.

## Recommended freshness semantics

Recommendation, based on cadence and delay rather than a skill curve, and therefore
**provisional** in the way `--stale-after` is for the nowcast:

- **A per-product bound on the age since the forecast reference time, 5 h for this
  product.** The measured age of the newest available run has a median of 3.32 h
  and a p99 of 3.80 h, so a 4 h bound would warn in about 0.6% of moments and a
  5 h bound in about 0.2% of them; both are overridable per product, like the nowcast's
  15 minutes. The difference between them is the tail of late publication — the
  single worst age in the record was 8.51 h — so neither threshold is a promise,
  and the number should be revisited when a skill curve exists.
- **Never compare reference times across the two products to decide which is
  current.** The model's reference time is always about 2.5 h older than the
  nowcast's, so "newer reference time wins" would always pick the nowcast and
  contradict story 71. Each product is current when its own age is under its own
  bound; the priority order then reads as written.
- **Staleness is about currency, not coverage.** At a 5 h bound the snapshot still
  covers ~55 h ahead: a stale longer-range forecast is a warning that the model run
  being used is older than expected, and it stays usable with the age on screen,
  exactly as story 72 asks.
- **Validity and coverage stay separate**: validity is `[reference, reference +
  60 h)`, coverage adds the rectangle and the per-minute rule, and the first step
  is not analysis — so the model contributes no "measured span" to an answer. That
  sentence belongs to the nowcast alone.

## Access modes and provider terms

[#52](https://github.com/Jasper-Ben/RainVector/issues/52) removes "bring your own
key" from the client surface: a traveler's app reaches a cache, hosted or
self-hosted, and provider credentials stay with the operator. The API facts below
were exercised by this repository's own client; no HARMONIE snapshot has been put
through a deployed cache yet, and nothing here claims otherwise.

| Mode | Measured or published fact |
| --- | --- |
| API shape | `GET /open-data/v1/datasets/{dataset}/versions/{version}/files` and `…/files/{name}/url`. The key is the *whole* `Authorization` value, not a scheme-prefixed one: `Authorization: ClientAPIKey …` is refused with 403 "Access to this API has been disallowed"; the raw key is accepted. `GET /datasets` does not exist in this version (404), so catalogue metadata comes from the CKAN record, without a key. A registered key is limited to 1000 requests an hour and 200 a second; the whole file listing of this dataset costs 134. |
| Fixed region | A file *is* the whole region for one parameter: no request carries a coordinate, a bounding box, or an hour. This is the strongest form of story 43 that any KNMI product offers. |
| Hosted and self-hosted cache | The fair-use policy states the pattern directly: "If you want to serve KDP data to your own users, proxy the requests through your own backend, keep the key there, and add caching in your backend." That is the cache as designed, with the key server-side (ADR 0013). |
| Being recognisable | "Send a descriptive `User-Agent` header that identifies your application." The provider client sent none; it now sends `RainVector/<version> (+https://github.com/Jasper-Ben/RainVector)` on API calls and on signed downloads alike (`internal/provider/knmi/opendata`, pinned by a test that counts one user agent on every request a download makes). |
| Other APIs | The EDR API answers 403 for this project's Open Data key: a separately keyed product, so not an available access mode today, and its rectangle queries would anyway need pinning to the fixed region to stay route-blind. |
| Redistribution | CC BY 4.0 with "No use limitations": use, adapt and redistribute freely with a "Source: KNMI" credit and a link to the dataset, "make clear when you show data that you derived or modified yourself", never imply endorsement. Normalizing to a snapshot is a modification in that sense, so a snapshot's provenance names the dataset, the version, the run, the cycle and the transformation — which [#9](https://github.com/Jasper-Ben/RainVector/issues/9)'s source records already do for the radar path and a second product must do per product. |

What the cache operator owes, product by product, is now measurable rather than
assumed:

| Obligation | Why, for this product |
| --- | --- |
| Learn about new files rather than poll for them | the Notification Service exists for exactly this ("excessive polling of the Open Data API to check for new files" is named as abuse), and the polling design of [#11](https://github.com/Jasper-Ben/RainVector/issues/11) already caps and backs off. If polling is all that exists, the budget is 1000 requests an hour across every dataset the cache serves. |
| Fetch one file, not a run | a refresh needs `total-precipitation-accumulation-01h-gl` alone: 10.9 MB of the run's 381 MB. |
| Read `X-KNMI-Deprecation` on every response | the census counts what it saw; absence is the current state, not a standing one. |
| Attribute per snapshot, and say what changed | CC BY 4.0 requires the credit and the modification statement; `model_version` has to travel because the catalogue calls the model "most recent cycle". |
| Verify the bytes it stored | 0 of 133,225 files were rewritten in nine months, which argues for caching by name; it does not argue for trusting a name without a digest. |

## The alternative that was checked

`harmonie_arome_cy43_p1` is the same model on the same Dutch box — the catalogue
gives it the same bounding box and the same lineage statement, "Bi-linear
interpolation from lambert to regular lat-lon(d)" — so it was screened as the
obvious fallback. It was not qualified: no file of it was decoded. What rules it out
is its own listing record for the run of 2026-12-28T09, `HARM43_V1_P1_2026122809.tar`,
`size: 962652160`:

```sh
curl -sG -H "Authorization: $KNMI_OPEN_DATA_API_KEY" \
  "https://api.dataplatform.knmi.nl/open-data/v1/datasets/harmonie_arome_cy43_p1/versions/1.0/files" \
  -d maxKeys=1 -d orderBy=filename -d begin=HARM43_V1_P1_2026122809.tar
```

A 962 MB GRIB tarball per run where the candidate offers 10.9 MB per parameter, and
GRIB needs a decoder this project does not have. Whether one could be written in
pure Go is a question for its own ticket, not an answer here. The candidate is
therefore not a lucky first pick that needs defending: on the evidence measured here it
is the better fit for this box of the products whose files were read
([the dataset record](https://dataplatform.knmi.nl/dataset/harmonie-arome-cy43-p1-1-0),
[the model's landing page](https://www.knmidata.nl/open-data/harmonie)).

## What this settles, and what it leaves open

Settled, for the spec and the implementation ticket:

1. Use `total-precipitation-accumulation-01h-gl` of `uwcw-ha-det-nl-s1/1.0` as the
   longer-range product: an interval accumulation in millimetres per hour-ending,
   the same shape RainVector already integrates for the nowcast. Read the
   instantaneous `total-precipitation-rate-gl` only as a cross-check, never
   averaged into a depth.
2. A step covers `[valid − 1 h, valid)`; validity is `[reference, reference + 60 h)`;
   the first step is forecast, not analysis.
3. The grid is regular lat-lon, 390 × 390, 0.018° × 0.029°, row 0 southernmost,
   lat 49.0–56.002, lon 0.0–11.281; sample it in degrees; the domain mask is the
   rectangle.
4. Decode step by step, never the whole field: 35–37 MiB against 171–172 MiB, at the
   same speed.
5. A per-product bound on age since the reference time, 5 h here, and never by
   comparing reference times across products.
6. Treat `model_version` as part of the product identity; a cycle change is a new
   product wearing the same dataset name.

Open, and where each one belongs:

- **The physical arm64 Android measurement** — a blocker recorded here, not a pass;
  belongs with the device gate of the implementation ticket
  (`tools/knmi-android-verify.sh` extended to a HARMONIE file).
- **Snapshot encoding and resource budgets for a 60-hour, 390×390 hourly product** —
  the radar measurements are radar-specific, as the spec already says; the encoding
  ticket has to measure this one, including what a distributed snapshot costs to
  decode on a phone, which is not the same path as reading a source file here.
- **A measured skill curve** for the 5-hour age bound and the wet threshold on
  hourly model data.
- **Following the netCDF-4 dimension references in the reader**, so that ingestion
  itself proves which coordinate variable each dimension of the field is rather than
  reading the ids that accompany them. The HDF5 reader in use cannot decode object
  references, so the reader proves the numbering of the dimensions and this record's
  probe proves the links, in a reference reader, with `cmd/rvfeas` refusing a
  comparison whose reference side did not prove the order that way. The case left
  uncovered is an edited file whose references disagree with its own ids on the square
  390 × 390 grid; belongs with [#53](https://github.com/Jasper-Ben/RainVector/issues/53).
- **A HARMONIE snapshot through a deployed cache and the install path**, which is
  the only way to find out what AC5 costs rather than what the manifest format
  allows; see the client limits below.
- **What one HARMONIE file costs inside the Go decoder end to end** — this note
  reads files with the pure-Go reader directly; the ingestion path
  (`internal/direct`, `internal/server`) will need the same file behind the same
  bounds, where the largest single-parameter file of a run is 56 MB.

## What the existing format already accommodates

Checked against the code rather than assumed, because it decides how much of the
next ticket is protocol work.

| Question | Answer |
| --- | --- |
| Can a second product exist alongside the radar product in the cache protocol? | Yes for routing, without a version bump. `snapshot.Region` is already a product identity — provider, dataset, dataset version, region ID (`internal/snapshot/format.go:143`) — and a manifest is addressed by provider plus region (`internal/protocol/client.go:149`). A HARMONIE domain would be a second `Domain` value beside `KNMIRadarDomain` (`internal/snapshot/domain.go:60`) with its own region, horizon of 60 h and interval of 1 h. |
| Would a client today fetch a second product? | No. The cache client is radar-only in three places: it requests `RegionKNMI` whatever the configuration says (`internal/cacheclient/cacheclient.go:232`), refuses a manifest whose region is anything else (`:454`), and records an installed snapshot against the cache *address* rather than the product (`:75-87`), which leaves one install slot per server. A second product needs the region in the request, in the acceptance check, and in the install record — none of it measured yet. |
| Does the payload format fit a lat-lon grid? | Not as written. `Grid` states the cell corner and size in the grid's own kilometres and pins the mapping as `-yOffset + (r+0.5)·ySize`, the rule for a projection that reports northings as negatives (`internal/snapshot/format.go:81-98`). A latitude-longitude grid has the opposite row direction and no metres in it at all. Either `dimensionUnits` starts carrying degrees and the sign rule becomes a property of the CRS, or the format states an axis direction — both protocol-visible, and this is the one place this ticket's findings change the format rather than add a decoder. |
| Do the samples need a wider type? | No. `Step.Values` returns 16-bit codes with a per-step scale and offset (`internal/snapshot/format.go:118-137`); hourly model depths up to 655 mm fit 16-bit codes at 0.01 mm per code, far finer than the model resolves. |
| Does the snapshot need a mask companion file? | No. `checkSources` requires exactly one source in the forecast role and leaves the `domain-mask` role optional (`internal/snapshot/open.go:463`), while the mask bitmap itself is always stored (`MaskBits`, `internal/snapshot/encode.go:301`). A HARMONIE snapshot can state "the whole rectangle is speakable-for" as an all-known mask with one source, which is what the measurement above says is true. |

## Reproducing

```sh
nix develop                          # go_1_27, git, python3 + h5py + numpy + pyproj
export KNMI_OPEN_DATA_API_KEY=…      # a registered key; never committed

# Every command below runs from the checkout root; only the downloaded files live in
# /tmp/harm, so a recipe cannot depend on where the clone happens to sit.
mkdir -p /tmp/harm
for file in uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc \
            uwcw-ha-det-nl-2km_20261227T06_total-precipitation-accumulation-01h-gl.nc \
            uwcw-ha-det-nl-2km_20261228T09_total-precipitation-rate-gl.nc \
            uwcw-ha-det-nl-2km_20261228T09_rainfall-accumulation-01h-gl.nc \
            uwcw-ha-det-nl-2km_20261228T09_solid-precipitation-accumulation-01h-gl.nc; do
  go run ./cmd/rvfeas fetch \
     --dataset uwcw-ha-det-nl-s1 --version 1.0 --out /tmp/harm --file "$file"
done

# 2. the independent read of both runs of the candidate, then the same bytes read by
#    the pure-Go reader, compared field against field with the checked-in records.
#    Comparing against the committed record — not a freshly generated one — is what
#    proves the bytes on the shelf are still the bytes this note measured.
# …still in the checkout root, which is where the paths below are written from
for run in 20261228T09 20261227T06; do
  file="/tmp/harm/uwcw-ha-det-nl-2km_${run}_total-precipitation-accumulation-01h-gl.nc"
  go run ./cmd/rvfeas harmonie "$file" --reference \
    "testdata/knmi/harmonie/uwcw-ha-det-nl-2km_${run}_total-precipitation-accumulation-01h-gl.harmonie.json"
done

# 3. intervals and identity, from the product's own variables
python3 tools/knmi_harmonie/harmonie.py semantics \
  --accumulation /tmp/harm/uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc \
  --rate /tmp/harm/uwcw-ha-det-nl-2km_20261228T09_total-precipitation-rate-gl.nc \
  --rainfall /tmp/harm/uwcw-ha-det-nl-2km_20261228T09_rainfall-accumulation-01h-gl.nc \
  --solid /tmp/harm/uwcw-ha-det-nl-2km_20261228T09_solid-precipitation-accumulation-01h-gl.nc \
  --out /tmp/harm/semantics.json

# 4. the two shapes of decode work a device budget is compared against
CGO_ENABLED=0 go run ./cmd/rvfeas harmonie /tmp/harm/uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc --measure
CGO_ENABLED=0 go run ./cmd/rvfeas harmonie /tmp/harm/uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc --stepped
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/rvfeas-arm64 ./cmd/rvfeas
qemu-aarch64 -L /usr /tmp/rvfeas-arm64 harmonie \
  /tmp/harm/uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc --stepped

# 5. cadence, delay and the arrival replay: the whole file listing, by cursor
python3 tools/knmi_harmonie/availability.py --out /tmp/harm/availability.json
curl -sG -H "Authorization: $KNMI_OPEN_DATA_API_KEY" \
  "https://api.dataplatform.knmi.nl/open-data/v1/datasets/uwcw-ha-det-nl-s1/versions/1.0/files" \
  -d maxKeys=1000 -d orderBy=filename -d sorting=asc
# …and again with -d begin=<the last filename the previous call returned>, until a
# call returns nothing new. One page is 1000 of this dataset's 133,225 records; the
# `pageToken` the answer echoes back is not honoured.

go test ./...                        # needs no network
```

`go test ./...` reads none of these files: it never opens a KNMI NetCDF file. The
committed records are exercised by the comparator's tamper test; the live
comparison of a real file against a record happens only in the commands above.
