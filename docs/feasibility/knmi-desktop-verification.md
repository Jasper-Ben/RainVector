# Verifying a real KNMI forecast on a desktop machine

Issue: [Jasper-Ben/RainVector#2](https://github.com/Jasper-Ben/RainVector/issues/2)
(parent [#1](https://github.com/Jasper-Ben/RainVector/issues/1)). Date: 2026-12-20.

**Question.** Can RainVector read a real KNMI `radar_forecast` 2.0 HDF5 file with
nothing but Go on a desktop machine, and know what each step actually means?

**Answer.** Yes for reading, with two documented gaps. A pure-Go decoder agrees
with h5py + PROJ on every field of the fixture file, opens a 25-step forecast in
45 ms and decodes all of its 13.4 million cells in 214 ms, and needs no C
toolchain. The gaps are both in the data, not in the reader: the forecast product
states no domain mask, so "outside the composite" arrives as dry, and its own
summary statistics are unreliable.

## Environment

| Tool | Version |
| --- | --- |
| Go | 1.27.4 (`nix` `go_1_27`), `CGO_ENABLED=0` build verified, no dynamic libraries |
| HDF5 reader under test | `github.com/scigolib/hdf5` v0.16.1 (MIT, pure Go) |
| Reference reader | h5py 3.16.0 against libhdf5 1.14.6, numpy 2.5.4 |
| Reference projection | pyproj 3.8.0, PROJ 9.9.0 |

## Files, source identity and usage terms

Seven files: four unmodified products fetched from KNMI Open Data (two forecast
products, one dry day and one wet day, and two 5-minute radar/gauge accumulation
products from `nl_rdr_data_rtcor_5m` 1.0), plus three reference contracts. All
are listed with checksums, byte counts, retrieval commands and catalogue records
in [`testdata/knmi/PROVENANCE.md`](../../testdata/knmi/PROVENANCE.md).

:::important Usage terms are not in the file
Every attribute of both products was read: an HDFAG KNMI radar file contains no
licence, disclaimer, author or even provider string. Its only descriptive
content is product bookkeeping (`product_group_name` = `RAD_NL25_COR_NA`,
`product_missing`, `hdftag_version_number`, group counts, timestamps, radar
names). Source identity and usage terms therefore come from the catalogue record
the download came from: organisation `knmi`, author field "KNMI Radarteam",
licence *Creative Commons Attribution 4.0*, and a lineage statement naming
pySTEPS and the 5-minute QPE product. Redistribution has to carry that itself;
nothing in the file will remind it.
:::

## How the two readings were compared

Both sides describe one file in the same JSON layout, schema
`rainvector-knmi-contract/v1`:

- **Reference side** (`tools/knmi_reference/reference.py`): h5py reads the file,
  pyproj/PROJ does every coordinate.
- **Side under test** (`internal/verify.Build`): `internal/provider/knmi` reads
  the file, `internal/geo` does every coordinate.

`verify.Compare` then compares them field by field. Exact where nothing
floating-point is involved (strings, counts, raw samples, CRC-32 of each raster,
timestamps as instants); tolerance only where arithmetic can drift: 0.5 mm in
kilometres, 5e-9 degrees, and an addition-order allowance on long sums.
`Compare` refuses to report anything if the two contracts describe different
files or were produced by the same tool.

Coordinates are not compared only in summary. Each side reports: the centres of
five cells (four corners plus centre), the four corners of the whole grid, the
grid position of all eight contributing radars, the centre of mass of the cells
the composite can see, and 15 probe cells per step (9 fixed ones at corners,
edge midpoints and the centre, plus the first 6 wet cells) with their raw
sample, decoded depth, rate and position. A shifted origin, a half-pixel offset,
a flipped row axis or a transposed axis all move at least one of those.

`verify.Check` adds the assertions a field-by-field comparison cannot make,
described below.

## Result

```console
$ go run ./cmd/rvfeas compare --reference testdata/knmi/RAD_NL25_RAC_FM_202612200040.reference.json
comparing RAD_NL25_RAC_FM_202612200040.h5 (go-decoder) with RAD_NL25_RAC_FM_202612200040.h5 (reference-reader)
identical: 25 steps, 375 probed cells, 8 radars; grid 765x700, reference time 2026-12-20T00:40:00Z, 5m0s intervals
```

| Checked | Value | Outcome |
| --- | --- | --- |
| Dimensions, dtype | 765 rows x 700 columns, uint16, 2 bytes/cell | identical |
| Origin, pixel size | `geo_column_offset` 0.0, `geo_row_offset` 3650.0, +1.0/-1.0 km | identical |
| Registration, order | `LU` corner registration, `DISPLAY_ORIGIN=UL` | identical |
| Units | `KM,KM` dimensions, `X,Y` parametric axes | identical |
| CRS | `+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +units=km` | identical |
| Cell centres | (0, 0) at lat 55.96916 lon 0.00785; (764, 699) at lat 48.90013 lon 9.00395 | agree to 5e-9 deg |
| Grid corners vs the file's own `geo_product_corners` | worst distance | 0.005 km, the float32 quantum of the file's own corner list |
| Radar positions | all 8 inside the grid, rows ordered by latitude | agree to 5e-6 cell |
| Calibration | `GEO=0.010000*PV+0.000000`, missing 65534, out of image 65535 | identical |
| Per-step content | CRC-32 of all 535,500 raw samples, 25 steps | identical, 25/25 |
| Per-step volume | sum of decoded depths, e.g. 277.09 mm in step 1 | agree to 1e-9 |
| Probe cells | 375 cells: raw value, depth, rate, position | identical |

Sentinel handling is checked against h5py as well, not only against this
repository's own classifier: the accumulation product marks 65,263 cells 65535
("out of image") and h5py's counts of known, missing and out-of-image cells are
what `TestDecodedAccumulationMatchesReference` compares against. The forecast
fixture cannot cover that, because it never emits a sentinel at all.

Timing on the machine this was run on, whole process, best of four:

| Operation | Time | Peak RSS |
| --- | --- | --- |
| Open and report the wet-day file's metadata (25 rasters, 13.4 M cells) | 45 ms | 13 MB |
| The same plus decoding every raster, summing and hashing it (`decode --out`) | 214 ms | 34 MB |
| Prove the 25 step intervals against two accumulation products | 95 ms | 33 MB |
| Build a contract and compare it field by field | 210 ms | – |

Measured as described in the reproduction section; each figure is a separate run.

## Where the grid actually is

`geo_row_offset` is not an offset to add. PROJ reports negative northings for
this CRS (polar aspect, `y_0=0`), and the grid's cell (0, 0) corner sits at
northing `-geo_row_offset`, with rows running south while
`geo_pixel_size_y` stays negative:

```
east  = geo_column_offset + (column + 0.5) * geo_pixel_size_x
north = -geo_row_offset   + (row + 0.5) * geo_pixel_size_y
```

Adding `geo_row_offset` instead places the grid near longitude 180 and is wrong
by 7300 km. This is recorded, not inferred from the bounding rectangle, and
`verify.Check` proves it three ways independently: the computed grid corners
must land within 10 m of the file's own `geo_product_corners`; the northernmost
radar must have the smaller row index (Borkum row 248, Wideumont row 679); and
the centre of the visible cells must sit within 2.5 degrees of the centre of the
eight contributing radars. Each of these fails under a row flip, a sign error or
a half-pixel slip, and `TestCheckCatchesMisreadGeometry` asserts that they do.

## What each step covers

**A step label is the end of the accumulation period, not its start.**
`image_datetime_valid` names the instant at which the 5 minutes ended:

```
step covers  [label - interval, label)
```

The file does not say so, and the bounding rectangle (`product_datetime_start`
to `product_datetime_end`) does not decide it either. The evidence is the
independent accumulation product, whose *own* attributes state its span, and
whose rasters are the same numbers the forecast is built from:

| Compared | Cells identical | Reading |
| --- | --- | --- |
| forecast step 1 (label 06:00Z) vs accumulation 05:55-06:00Z | 470,237 of 470,237 (100.00%) | label ends the period |
| forecast step 1 vs accumulation 06:00-06:05Z | 385,647 of 470,237 (82.01%) | label starts it: wrong |
| forecast step 2 (label 06:05Z) vs accumulation 06:00-06:05Z | 412,129 of 470,237 (87.64%) | the actual forecast for the next interval |

`TestStepLabelIsIntervalEnd` asserts exactly this pair: one reading is identical
cell for cell, the other is not. The third line is the forecast's own skill
against the same ground truth, which is a useful by-product: one interval later,
the nowcast and the measurement disagree in 12.4% of the cells both describe as
inside the domain (58,108 of 470,237). Where those disagreements sit, and whether
they are the nowcast or the gauge-adjusted measurement at fault, is a question
for the skill work, not for this spike.

Two consequences for RainVector's clock:

- Step 1 of a product with reference time T covers **[T-5m, T)**: it is the
  analysis of what already fell, not a forecast. The declared horizon
  `[T, T+120m]` is covered by steps 2..25, and `verify.Check` refuses any
  reading where the steps do not tile that span exactly.
- The accumulation product needs no such rule: one raster, declared span,
  interval = span. `internal/verify` handles both shapes and rejects files where
  the two readings of the timestamps disagree.

## What the forecast product does not tell you

:::warning Missing data is not marked, so it reads as dry
Across 16 forecast files from 2026-12-01 to 2026-12-20 (400 precipitation rasters,
214,200,000 cells) the declared sentinels 65534 and 65535 appear **zero** times:
every cell of every step is "known", including the cells far outside the radar
composite, which are written as literal `0`.

The accumulation product, by contrast, marks 65,263 cells (12.2% of 535,500) as
65535 out-of-image in the same 06:00Z frame. Those cells hold no information and
are not dry.

So a forecast-only reader cannot tell "no rain" from "no radar", and 12% of the
domain is the latter. The domain mask has to come from somewhere else: the
observation product's out-of-image mask, a domain polygon, or a visibility map.
This is a data gap that no decoder can close, and it belongs in the spec before
any average-rate or "dry since" claim is made over the full grid.
:::

**Provider statistics are not an oracle.** The fixture's step 1 declares
`stat_max_value` = 0.24803 mm while the raster's largest cell decodes to 0.25 mm
(the declared value is float32 bookkeeping of something else). Decoded values are
computed from samples; `stat_*` attributes are carried in the contract only so a
disagreement is visible.

**One chunk per raster.** Each 765x700 uint16 raster is a single deflate-compressed
chunk (1.05 MB uncompressed), so any read decodes the whole step. Fine for a
desktop reader of the full grid; irrelevant for sub-grid queries, which would
want a different product.

## Decoder: capabilities and blockers

Works, on real files, with no C dependency:

- nested group/dataset walk, chunked uint16 rasters with deflate
- attributes of every type the products use: fixed-length strings, int32,
  float32, 1-element and 2-element arrays
- nothing about the product is assumed beyond what the file states and what the
  tests below prove; anything else stops the pipeline instead of moving numbers

The decoder refuses anything it has not verified rather than returning numbers of
unknown meaning: an unusable projection, a grid in units other than the verified
kilometres, a centre rather than corner registration, a raster stored in an
order other than the rasters around it, a calibration formula that is not
`GEO=scale*PV+/-number` (including HDFAG's `+-` sign pair, whose sign must
survive), rasters that disagree with the declared grid, group numbering that does
not run from 1, and timestamps that do not tile the span the product declares.

Ergonomic constraints of the library, both worked around:

- groups have `Attributes()` but no `ReadAttribute(name)`, so the decoder indexes
  the file once with `Walk` and caches group attribute values
  (`internal/provider/knmi/attributes.go`); datasets do have a direct accessor,
  which is used for `DISPLAY_ORIGIN`.
- attribute values come back as Go values of library-chosen types, so reading one
  needs a small typed conversion layer with an explicit error for anything
  unexpected.

Blockers for later work, not for this spike: `radar_forecast` 2.0 needs nothing
the library lacks, but a compound-typed or variable-length-string product,
external links, or a larger-than-RAM product would need support checked first.

## Reproducing

```sh
nix develop                          # go_1_27, git, python3 + h5py + pyproj
go run ./cmd/rvfeas fetch --file RAD_NL25_RAC_FM_202612200040.h5   # needs KNMI_OPEN_DATA_API_KEY
for f in RAD_NL25_RAC_FM_202612200040 RAD_NL25_RAC_FM_202612130600 RAD_NL25_RAC_RT_202612130600; do
  python tools/knmi_reference/reference.py \
    --file "testdata/knmi/$f.h5" --out "testdata/knmi/$f.reference.json"
done
python tools/knmi_reference/reference.py \
  --file testdata/knmi/RAD_NL25_RAC_FM_202612200040.h5 \
  --proj-goldens testdata/geo/knmi-stere-proj-golden.json --out /dev/null
go run ./cmd/rvfeas compare --reference testdata/knmi/RAD_NL25_RAC_FM_202612200040.reference.json
go run ./cmd/rvfeas compare --reference testdata/knmi/RAD_NL25_RAC_RT_202612130600.reference.json
go run ./cmd/rvfeas intervals testdata/knmi/RAD_NL25_RAC_FM_202612130600.h5 \
  testdata/knmi/RAD_NL25_RAC_RT_202612130600.h5 testdata/knmi/RAD_NL25_RAC_RT_202612130605.h5
go test ./...
```

`go test ./...` needs no network: the fixtures and the reference contracts are in
the repository, and `TestDecodedContractMatchesReference` and
`TestDecodedAccumulationMatchesReference` compare them on every run.

The `intervals` command prints the alternate-hypothesis comparison of the table
above as a side effect: it matches every step against whichever accumulation
product declares that step's period, so the period that matches exactly cell for
cell and the one that does not are both visible in one run (steps with no
matching accumulation file print no match line).

To reproduce the timing table, run each operation from a fresh process and read
the peak resident size of that one child:

```sh
go build -o /tmp/rvfeas ./cmd/rvfeas
python3 -c 'import resource,subprocess;subprocess.run(["/tmp/rvfeas","decode","--out","/tmp/contract.json","testdata/knmi/RAD_NL25_RAC_FM_202612130600.h5"]);print(resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss/1024,"MB")'
```

## Carried into #1

1. Use `internal/provider/knmi` + `internal/geo` as the KNMI reader; the pure-Go
   path needs no packaging concession.
2. Requirement to add: obtain a domain mask independently of the forecast file
   (spec story 21 depends on it), and treat "outside the domain" as a distinct
   state from "dry" everywhere upstream.
3. Step semantics are settled: `[label-interval, label)`, step 1 is the analysis
   interval; the reader exposes both endpoints and asserts the tiling.
4. Do not use `stat_*` attributes for validation.
