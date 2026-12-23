<!-- SPDX-License-Identifier: MIT -->

# Forecast snapshot encoding, measured on real KNMI files

Decision for [#9](https://github.com/Jasper-Ben/RainVector/issues/9) and the
payload half of [the protocol](../protocol.md): what a normalized snapshot is
made of, which codec it uses, and what it costs. [DESIGN.md 13](../../DESIGN.md)
left the encoding provisional "until measured with real files"; this is that
measurement. The bar to beat was the provider's own file for the same product,
which is 0.34 MB on a dry day and 1.15 MB on a wet one.

## What was measured

Three attributed KNMI pairs from [`testdata/knmi`](../../testdata/knmi), each
one 25 steps of 765×700 cells, `reference` in UTC:

| Pair | Reference | Provider file | Cells the mask covers | Distinct rate codes | Largest rate |
| --- | --- | ---: | ---: | ---: | ---: |
| wet day | 2026-12-13 06:00Z | 1,150,109 B | 470,237 of 535,500 (87.81%) | 116 | 13.8 mm/h |
| radar outage | 2026-10-15 12:00Z | 223,788 B | 415,040 of 535,500 (77.51%) | 4 | 0.36 mm/h |
| archived grid | 2026-02-15 00:00Z | 273,775 B | 470,236 of 535,500 (87.81%) | 35 | 4.08 mm/h |

Reproduce every number below with one command per pair:

```sh
go run ./cmd/rvfeas measure-encoding \
  testdata/knmi/RAD_NL25_RAC_FM_202612130600.h5 \
  testdata/knmi/RAD_NL25_RAC_RT_202612130600.h5 \
  --revisions testdata/knmi/domain-mask-revisions.json --dump /tmp/enc
for f in /tmp/enc/*.bin; do
  for lvl in 3 12 19; do printf '%s zstd-%s %s\n' "$(basename "$f")" "$lvl" \
    "$(zstd -q -"$lvl" -c "$f" | wc -c)"; done
done
```

Two facts come out of the same run and matter beyond size. Every raster in every
file carries the same affine calibration, `GEO=0.010000*PV+0.000000`, and no
known sample ever lands on a code the product reserves for missing or
out-of-image. A rate grid of `0.12 mm/h` per code therefore states the whole
dataset exactly, which is why the payload loses nothing to quantization
([protocol: steps and units](../protocol.md#steps-and-units)).

## Layout, before any codec

The samples are 16 bits wide, so 26,775,000 bytes raw. Where the domain mask
goes is not free:

| Layout | wet | outage | archived |
| --- | ---: | ---: | ---: |
| mask folded into the samples (out-of-image code over 12% of a grid the source filled with zeros) | 26,775,000 | 26,775,000 | 26,775,000 |
| mask as its own bitmap, samples left as the source stored them | 26,841,938 | 26,841,938 | 26,841,938 |

66,938 bytes for the mask is nothing; what it buys is shown below, and it also
keeps two different facts — the provider marked this cell missing, versus the
composite never measured this cell — answerable from one file
([ADR 0008](../adr/0008-carry-an-explicit-domain-mask.md)).

## Codec and layout together

Compressed bytes, best level of each codec; the smaller of the two layouts
everywhere:

| Layout | DEFLATE-1 | DEFLATE-6 | DEFLATE-9 | zstd-3 | zstd-12 | zstd-19 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| folded samples, one plane | 1,235,633 | 1,060,112 | 954,332 | 1,010,891 | 827,868 | 665,264 |
| folded samples, byte planes | 1,078,034 | 965,347 | 834,838 | — | — | — |
| mask bitmap + samples, one plane | 1,235,265 | 1,068,243 | 976,719 | 1,017,415 | 831,970 | 669,798 |
| mask bitmap + samples, byte planes | 979,909 | 896,111 | **824,801** | 812,737 | 695,930 | 602,697 |

The outage pair, where 22% of the grid is excluded and almost everything is dry:

| Layout | DEFLATE-1 | DEFLATE-9 | zstd-19 |
| --- | ---: | ---: | ---: |
| folded samples, byte planes | 215,672 | 88,320 | — |
| mask bitmap + samples, byte planes | 40,286 | **28,245** | — |

Archived pair: 112,135 / 126,273 / 84,216 for the chosen layout at levels 1, 6
and 9.

Two results decided the format:

- **Byte-plane splitting pays**, at every level and every fixture: 954,332 →
  824,801 bytes on the wet day. The high plane of a 16-bit rate is almost always
  zero and compresses to nothing; the weather lives in the low plane.
- **Keeping the mask out of the samples pays most when the weather is quietest**
  — 88,320 → 28,245 bytes on the outage pair. Rewriting excluded cells to a
  sentinel replaces compressible zeros with a pattern that is not.

zstd-19 on the chosen layout is 25% smaller than DEFLATE-9 (602,697 against
824,801). It was not taken: Go has no standard-library zstd, the Go module stays
cgo-free with two dependencies
([ADR 0006](../adr/0006-start-with-one-go-module.md)), and DEFLATE is readable by
any implementation with nothing installed — which is what let an independent
[Python encoder](../../tools/rainvector_protocol/encode.py) check the format
before a second client existed to disagree with.

## The published payload

DEFLATE-9 with the chosen layout, as the file a cache actually serves
(metadata header, then one DEFLATE stream):

| Pair | Payload | Against the provider file | Encode | Open + first sample | Whole horizon sampled |
| --- | ---: | ---: | ---: | ---: | ---: |
| wet | 830,464 B | 0.72× | 1.17 s | 98 ms | 137 ms |
| outage | 33,906 B | 0.15× | 0.41 s | 64 ms | 124 ms |
| archived | 89,877 B | 0.33× | 0.47 s | 60 ms | 113 ms |

A payload is 12 bytes of framing, the metadata header and one compressed body,
and the three bodies here are exactly the 824,801, 28,245 and 84,216 bytes the
layout table above chose. What the header grew by since this table was first
written is 133 bytes on all three, which is one change to what every payload
says about itself and nothing to the codec.

Encoding is the publisher's cost, once per forecast; a client only decodes, and
what a client holds is a curve rather than a number. `rvfeas measure-snapshot
--memory` prints that curve: `Open` inflates the whole body, so the wet payload
stands at 26.7 MiB before a single sample is read; assembling each step's samples
out of those planes adds 1.02 MiB apiece, and the planes are worth nothing until
the *last* step is assembled — [`stepCodes`](../../internal/snapshot/open.go)
lets them go there — so an evaluation that walks the horizon holds the same
weather twice, reaching 50.5 MiB one step before the release and 25.9 MiB after
it. A trip that reaches three steps never walks that far: it pays the body and
three steps, which is the laziness the reader is built for. The kernel's account
of the same run is its RSS high-water mark, ~70 MiB for the curve above against
the ~31 MiB the provider's own pair peaks at on the same hardware: twice the raw
decoder, on the same data, because the raw decoder holds one representation of a
step and this holds two while they change hands. It is the same order as the 25.5
MiB the raw decoder retains for a comparison, and inside the 48 MiB
[`weather.Grid`](../../internal/weather/grid.go) is willing to cache — true at
rest on either side of that peak, and not in transit.

A refresh of the whole country therefore transfers 0.03–0.83 MB where the
provider's own file is 0.22–1.15 MB, and a client evaluating a trip decodes no
HDF5 at all.

## On a phone

The same binary, one published payload, four fresh processes per platform, run
by the ADB harness on a physical arm64 phone and its host:
[#25](https://github.com/Jasper-Ben/RainVector/issues/25) closed PASS with 830,464
bytes of payload opening in 128 ms and its whole horizon sampled in 54 ms, at
~68 MiB of peak process RSS — against ~31 MiB for decoding the provider's HDF5
pair on that same phone, which is the curve above doubling. Nothing in those
numbers asks for a different codec, a different layout or a format version: the
body is the same 824,801 bytes, `Open` and the sweep are both far inside what a
departure decision can wait for, and the whole path ran as Go's internal PIE with
cgo disabled, no NDK and no external DEFLATE
([the Android verification](knmi-android-verification.md)). What the run bought is
the memory curve being worth printing at all.

## Limits that came out of this

| Limit | Value | Why here |
| --- | --- | --- |
| payload file | 16 MiB | 20× the largest real payload; a hostile response cannot fill a disk |
| uncompressed body | 64 MiB | 2.3× the verified dataset, and the reason a DEFLATE bomb is bounded |
| cells per step | 4,194,304 | 7.8× the verified grid |
| steps | 256 | 10× the verified horizon |
| metadata | 1 MiB | the largest real header measured 2.2 kB |

The declared body length must equal `mask + 2·steps·rows·columns` exactly, so a
header cannot ask a reader to allocate against a promise the file will not keep.
All of them are in [the protocol](../protocol.md#limits-a-reader-must-enforce)
and [the reader](../../internal/snapshot/open.go).

## What stays open

- Payload size on a convective day with rates above 30 mm/h: the fixtures reach
  13.8 mm/h. The 16-bit code covers 7,864 mm/h, so the encoding is safe, but the
  transfer figure is an extrapolation until such a file is measured.
- Region reduction inside RainVector's own encoding. It cannot be done by
  cropping the provider's file, whose chunk layout makes any cell cost a whole
  step; doing it in this format would need a second region, not a smaller one.
