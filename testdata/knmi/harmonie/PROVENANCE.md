# KNMI HARMONIE Dutch-domain probe fixtures

The files here are the evidence behind `docs/feasibility/knmi-longer-range-forecast.md`,
the verification of the candidate longer-range forecast for issue
Jasper-Ben/RainVector#47. No source data from KNMI is committed: the NetCDF files
themselves are re-fetched with the commands below (a registered key, see
`docs/adr/0001-desktop-feasibility-harness.md`), and what is committed instead is what
each file was *shown to be* — a contract per source file, a semantics record, and an
availability record reduced from the dataset's own file listing.

## Source files

Nothing here was generated to make the checks pass. The NetCDF files were fetched from
KNMI's public open-data platform with the environment variable
`KNMI_OPEN_DATA_API_KEY` set, and recorded by SHA-256 so a reader can confirm the file
this probe read is the file still on the provider's shelf:

```bash
set -a && . ./.env && set +a
# Two runs of the one parameter that answers the ticket, fetched a day apart, so the
# reader sees a second run and not a second copy of one run.
go run ./cmd/rvfeas fetch \
  --file uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc \
  --dataset uwcw-ha-det-nl-s1 --version 1.0 --out /tmp
go run ./cmd/rvfeas fetch \
  --file uwcw-ha-det-nl-2km_20261227T06_total-precipitation-accumulation-01h-gl.nc \
  --dataset uwcw-ha-det-nl-s1 --version 1.0 --out /tmp
# The three companions of the first run, read once for the semantics test. They are
# fetched, hashed, and used; they are not compared reader-to-reader.
for parameter in total-precipitation-rate-gl rainfall-accumulation-01h-gl \
                 solid-precipitation-accumulation-01h-gl; do
  go run ./cmd/rvfeas fetch \
    --file uwcw-ha-det-nl-2km_20261228T09_${parameter}.nc \
    --dataset uwcw-ha-det-nl-s1 --version 1.0 --out /tmp
done
```

| File | Bytes | SHA-256 | What it was used for |
| --- | --- | --- | --- |
| `uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc` | 10,849,992 | `ef8d52c7ca1e2d16e1f1e4e8e7860c1d52ba1d37a21249dab3198b5e36403470` | the candidate: compared reader against reader, and the field the semantics test questions |
| `uwcw-ha-det-nl-2km_20261227T06_total-precipitation-accumulation-01h-gl.nc` | 11,208,982 | `a57888d53211c4bce863af5c2ae37646c029386b9661d5596201846c7daa2ca5` | a second run of the same parameter, compared reader against reader |
| `uwcw-ha-det-nl-2km_20261228T09_total-precipitation-rate-gl.nc` | 12,641,634 | `7658025bd1eb797035585daf15249555ea10bd1ba420356eecc318b628bafa69` | the instantaneous rate, for which hour the accumulation covers |
| `uwcw-ha-det-nl-2km_20261228T09_rainfall-accumulation-01h-gl.nc` | 10,835,649 | `01e9cd5ef3a7a91bd56902b64ffd6d407756dfb96a0b41dae51f01567ac106e5` | liquid share, to test the sum identity |
| `uwcw-ha-det-nl-2km_20261228T09_solid-precipitation-accumulation-01h-gl.nc` | 576,344 | `7c6d229f17c72f70a66b68359b7918817bba7dc922a591450c4b4c0b7afeeca8` | frozen share, to test the sum identity |

Six files were fetched. Two of them were compared between the two readers; the other
four were read once, by the Python reader, for the composition and interval tests.
The distinction matters: only the first kind is evidence that the two readers agree.

One further parameter, `snowfall-rate-gl`, was fetched during the first pass of this
investigation (539,470 bytes, `ac6450e8de9ef3a6c098bb3f78393d51c8c45f247a91b905aa0f367fe0ead9a6`).
It showed only how sharply the stored values are compressed when a field holds almost
nothing, and no longer feeds any check here.

## The contracts

`uwcw-ha-det-nl-2km_<run>_total-precipitation-accumulation-01h-gl.harmonie.json` records
what a reference reader saw in one source file, and `…_go.json` is the same statement
about one of them made by the pure-Go reader. The comparison that matters is the live
one — the pure-Go probe against the Python contract for the same file — and it needs
the source file, so it is not part of `go test`:

```bash
nix develop --command go run ./cmd/rvfeas harmonie \
  /tmp/uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc \
  --reference testdata/knmi/harmonie/uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.harmonie.json
```

A contract states the file's identity, byte count and SHA-256; the globals that name the
product (`institution`, `source`, `model_version`, `title`, `conventions`, `forecast_run`,
`time_fmt` and the `_NCProperties` software record); each axis by the name the file gives
it, with its unit, its calendar, its full list of values and the interval it implies; the
grid with its full coordinate vectors, the distance across one cell measured at three
latitudes and the spacing's unevenness, on the spherical Earth the file's own grid mapping
declares; the time the forecast was made; each of the sixty steps with the number of cells,
the missing count, the sum, a CRC-32 and a SHA-256 of every stored value, and a further
SHA-256 over all of them in file order; and 51 cells probed by row, column, latitude,
longitude, valid time and value. A missing cell is hashed as the canonical quiet NaN
whatever bit pattern the file stored, so the digest compares what is stored, not how a
particular library chose to spell "no value".

The values are millimetres accumulated over the hour **ending** at the step's valid
time, established in `semantics-2026-12-28T09.json` and argued in the report. The
contract records `timeWindow: 01h`, which names the width of an interval and not its
position — the position is what the semantics test settled — and both readers now
refuse a `time_window` they cannot parse and an axis that does not tile the horizon at
that width: labels that merely increase could still overlap or leave hours nobody
covers.

Each contract also names the reader that wrote it (`producer`) and the order the
variable's dimensions run in. The Go reader reads that order from the `_Netcdf4Dimid`
each axis carries; the reference reader additionally dereferences the field's own
`DIMENSION_LIST`, so it can say which coordinate variable each dimension of the field is
attached to rather than which order a set of names would imply — on a 390 by 390 grid a
field whose rows were attached to longitude would keep every name intact and every number
wrong. The comparison refuses two contracts from the same producer: agreement between two
files written by one program is not a result.

The two readers agree exactly, on both runs. Every step's value digest and the digest
over all sixty are identical, so agreement is not an artefact of a coarse comparison, and
the sums agree to 0.0 on both runs. The axes agree to the last printed digit, and so do the
distances, to within a millimetre: both readers measure on the spherical Earth the file
declares (`+proj=longlat +a=6371229`), one with its own trigonometry and one through
pyproj, and the distances differ from what an ellipsoidal Earth would give — which is
precisely why the radius is read from the file rather than assumed. The 51 probes agree
exactly: 45 of them are the nine fixed places visited at every twelfth step, and six are
the first cells of the first step that hold any water, so that a reader that stored only
dry cells cannot agree either.

`cmd/rvfeas/harmonie_test.go` is the offline half of the same idea: it needs no source
file, and it checks that the comparison calls the two contracts' agreement clean when
they carry the same content and different producers, and notices each of sixteen
alterations — a probe moved to a neighbouring cell or its coordinate nudged, a value
changed by a hundredth of a millimetre, a step's digest changed in its last hex digit, the
digest over the whole run changed, a sum drifted by a thousandth, a coordinate in the
middle of an axis moved, the latitude at which a cell width was measured moved, the
dimension order swapped, a reference whose dimension order was inferred from dimension ids
rather than read from the field's links, the file's byte count or source dataset changed,
the reference time shifted by an hour, a valid time dropped, the probes removed, and a
reference attributed to this same reader or to nobody.

## The semantics record

`semantics-2026-12-28T09.json` is one run read four times by the Python reader:

```bash
python3 tools/knmi_harmonie/harmonie.py semantics \
  --accumulation /tmp/uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc \
  --rate /tmp/uwcw-ha-det-nl-2km_20261228T09_total-precipitation-rate-gl.nc \
  --rainfall /tmp/uwcw-ha-det-nl-2km_20261228T09_rainfall-accumulation-01h-gl.nc \
  --solid /tmp/uwcw-ha-det-nl-2km_20261228T09_solid-precipitation-accumulation-01h-gl.nc \
  --out testdata/knmi/harmonie/semantics-2026-12-28T09.json
```

It records three facts, after checking that each of the four files is what the test
assumes — the three accumulations in millimetres over an hour, the rate in millimetres
per hour at an instant, all four with the same reference time, grid and valid times.

A correlation of an accumulation with an instantaneous rate peaks at the centre of the
hour the accumulation covers. This one plateaus across lag −1 and 0 — 0.680 and 0.695 over
wet samples — and falls away on both sides, to 0.392 two steps back and 0.394 one step
forward. A label naming the **end** of the accumulated hour predicts exactly that, with
its peak at −0.5 steps; a label naming the start would peak at +1. The direct test decides
it on identical cells: the reading that the label names the end leaves a root-mean-square
difference of 0.4700 mm against 0.7615 mm for the reading that it names the start, over
the same 563,181 cell-pairs of 58 steps.

Both counts cover a latitude band, recorded as `grid.latitudeBand`: every longitude of
the rows whose latitude lies between 50.7 and 53.7 degrees, rows 95 to 261. The grid spans
49 to 56 degrees and most of it is sea, and the product publishes no land mask, so this is
a band and not a land sample. Within it, the sum of the liquid and frozen accumulations
reproduces the total to 0.002930 mm over 3,907,800 cells, 1,241 of which differ by more
than a millionth of a millimetre. The addition is done in double after widening the
stored float32 values, so binary64 rounding at this scale is far too small to account
for the difference; the files publish no rounding rule, and the cause is not established
here.

