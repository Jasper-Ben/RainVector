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
variable's dimensions run in. The Go reader checks both the `_Netcdf4Dimid` each
axis carries and the field's `DIMENSION_LIST` references; the reference reader
independently dereferences the same links. On a 390 by 390 grid a field whose rows
were attached to longitude would otherwise keep every name intact and every number
wrong. The comparison refuses two contracts from the same producer: agreement
between two files written by one program is not a result.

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

## The synthetic fixture, which is not a KNMI file

Everything above is a statement about a file KNMI published. The files in this
section are not: `synthetic-20260405T06.nc` and its six broken siblings were written
on a development machine by `tools/knmi_harmonie/synthetic.py`, with h5py, for issue
[Jasper-Ben/RainVector#49](https://github.com/Jasper-Ben/RainVector/issues/49), and
**no value in them was published by KNMI and none of them may be attributed to it**.
They are here because `internal/provider/knmi`'s reader has to refuse files that are
*nearly* this product, and a refusal can only be tested with a file that fails in
exactly the one way being tested. A real KNMI file cannot be committed, and a file
this repository's own reader wrote would prove nothing about a reader that disagrees
with it — so the fixture comes from h5py, which shares no code with the Go reader,
and every number it was written to hold is committed beside it in
`synthetic-20260405T06.json`, which is what `go test` reads.

Unlike every other file in this directory, these are opened by `go test`, and no
command above regenerates them:

```bash
python3 tools/knmi_harmonie/synthetic.py --out testdata/knmi/harmonie
```

The script builds the files twice, into two temporary directories, and refuses to
write anything unless the two builds come out byte-identical, so the digests below
stay checkable by anybody who runs it.

| File | Bytes | SHA-256 | What it is for |
| --- | --- | --- | --- |
| `synthetic-20260405T06.nc` | 21,555 | `ecca67a734a396a9acdee80107a71960062253f9826b8666cfc4265b5293a79a` | the good file: read cell by cell against the sidecar |
| `…-wrong-variable.nc` | 21,555 | `4a5aa07f7531e2193684e83c27069601dec42d080762bb92bc0b29159d385837` | names its parameter `total-precipitation-rate-gl`, another parameter of the same run |
| `…-swapped-axes.nc` | 21,683 | `642472a3ccc030d25fb793dca17bebc8209ab6a290bbe88583c2142b559e0b54` | numbers latitude and longitude the other way round, leaving the shape as it was |
| `…-two-hour-window.nc` | 21,555 | `6e767451f8a9954e0d5efc9d749bc187107b531d75fa15cfe53684b466371651` | states `time_window = 02h` |
| `…-blank-model-version.nc` | 21,555 | `33558981d15e20750fe45b4a87dfc65513b95364643818f72a8286fdd5ea9cde` | states an empty `model_version` |
| `…-duplicated-valid-time.nc` | 21,555 | `3989c9d36869fc8a3cd7bccabf8d94e30e24df31aaf0addedd975d822c199640` | labels the eighth step with the seventh step's valid time |
| `…-wrong-units.nc` | 21,555 | `98cacf4ad4ac681421da727147d1c4c02c0061d800ee1e5d3b5f4f9a4e2c4e07` | states the parameter's `units` as `kg m-2` instead of `mm` |

A second cycle is committed as well, written by the same script with
`--reference 2026-12-13T06`: `synthetic-20261213T06.nc`, 21,555 bytes, SHA-256
`9c61b33f3ed575b9a8392103513a0931c5f385ed6e2dfa9f900eee67b700b013`. It is the same
synthetic weather stated for a later model cycle, and it exists because the April run
and every committed radar pair fall in different weeks, so no test through the
publishing or retrieval interfaces could put two *current* products on the same
minute without it (`cmd/rainvector/combined_test.go`). Only the good file is committed
for this cycle: its broken siblings would prove the same refusals the April ones
already prove, under different bytes.

What the good file holds is the real product's wiring on a grid small enough to
check by hand: the parameter under its real name, `(time, gl, latitude, longitude)`
with `_Netcdf4Dimid` on each axis, sixty int64 valid times in seconds since the Unix
epoch with calendar `proleptic_gregorian`, one level named `gl` claiming
`ground_level`, a `latitude_longitude` grid mapping on the sphere of 6371229 m,
`_FillValue = NaN`, and gzip chunks of one step each. Sixty steps of one hour are
the rule the reader enforces, so the fixture carries sixty steps of one hour rather
than a relaxed version of them; only the grid is shrunk, to 5 rows by 6 columns of
whole degrees. Rows and columns differ on purpose: on a square grid a field whose
rows were attached to longitude can still be indexed, and only the wiring check
notices, while on this one it cannot be indexed at all.

Values are quarter-millimetres by a rule with no symmetry between steps, rows and
columns, so a reading that transposed or mis-stepped an axis could not summarize
itself into agreement. Thirty-one cells are left as the declared fill value, one of
them the first corner of the first step, which is where an inverted axis shows
itself, and one cell — step 5, row 4, column 5, counting from zero — holds `+inf`,
because a value that is not a number has to arrive as no value rather than as a
depth. The run token in the file name, `20260405T06`, matches the `forecast_run`
global and the reference-time scalar, as it does in a real file, so the
cross-check between the three is exercised rather than stubbed.

### Square dimension-reference fixtures

`synthetic-20260405T06-square.nc` and
`synthetic-20260405T06-square-swapped-links.nc` are synthetic five-by-five
grids. Their axes and dimension ids agree; only the second file attaches its
latitude and longitude dimensions to the opposite coordinate variables. A square
shape cannot expose this disagreement. Generate the pair with:

```bash
python3 tools/knmi_harmonie/synthetic.py --square-links --out testdata/knmi/harmonie
```

`synthetic-20260405T06-square-length4.nc` is the matching square grid with
eight-byte HDF5 addresses and four-byte lengths. These files are not KNMI data.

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

