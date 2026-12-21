<!-- SPDX-License-Identifier: MIT -->

# RainVector distribution protocol, version 1

This is the wire contract between RainVector's cache and a RainVector client.
[DESIGN.md 5.2](../DESIGN.md) says which endpoints exist and what must be true
about them; this says what is on them. It is written against the version 1
snapshot format only; the version is part of every path, so a second format gets
a second document rather than an amendment to this one.

A client may not assume anything that is not stated here. Where this document is
silent, a client must treat the answer as unspecified and fall back to the rule
in [DESIGN.md 5.2](../DESIGN.md): a refresh that cannot improve on what is
installed changes nothing.

## Version

`rainvector-snapshot-v1` — the payload magic, the metadata `format` field, and
the `api/v1` prefix of every path all carry the same string. A client that does
not understand it says so and keeps its current snapshot; it does not guess.

## Addresses

```text
api/v1/catalog.json
api/v1/forecasts/{provider}/{region}/latest.json
api/v1/objects/{sha256}.bin.zz
```

`{provider}` and `{region}` are lower-case identifiers matching
`[a-z0-9][a-z0-9._-]*`; `{sha256}` is 64 lower-case hex characters, the digest of
the whole object file. All three are relative references under one base URL the
operator configures, which must be HTTPS except on loopback
([ADR 0003](../adr/0003-distribute-forecasts-over-https.md)). A client resolves
them itself and refuses a reference that names another scheme or host, carries
credentials, a query or a fragment, contains a `..` segment, or lands outside
the `api/v1/` directory of the configured base. Every address in this protocol
is derived from that base, so a manifest is never arbitrary remote input
([DESIGN.md 5.2](../DESIGN.md)).

## Catalog

Derived from the store, not configured ([DESIGN.md 5.2](../DESIGN.md)): it lists
what the cache can actually serve.

```json
{
  "protocolVersion": "rainvector-snapshot-v1",
  "catalog": {
    "etag": "0f4c0afe9a0d3f2b",
    "expires": "2026-12-13T06:20:00Z",
    "publishedAt": "2026-12-13T06:03:12Z",
    "updatedAt": "2026-12-13T06:03:12Z"
  },
  "forecasts": [
    {
      "etag": "e3b0c44298fc1c14",
      "href": "api/v1/forecasts/knmi/nl/latest.json",
      "latestPublication": "2026-12-13T06:02:58Z",
      "region": "nl",
      "provider": "knmi",
      "schemaVersion": 1
    }
  ]
}
```

`publishedAt` of a forecast entry is when that snapshot was published; the
catalog's own `publishedAt` is when this document was derived.

## Latest manifest

```json
{
  "protocolVersion": "rainvector-snapshot-v1",
  "snapshot": {
    "bodyBytes": 26841938,
    "bodySha256": "c8a2b51189f3e2d0f6d3e8d7d5e9b8f9b5f78f1e5a5db8e0d5f7e9f5f3c1db19",
    "bytes": 830331,
    "expires": "2026-12-13T06:20:00Z",
    "format": "rainvector-snapshot-v1",
    "href": "api/v1/objects/1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b.bin.zz",
    "publishedAt": "2026-12-13T06:02:58Z",
    "region": "nl",
    "replaces": "2026-12-13T05:02:41Z",
    "sha256": "1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b",
    "steps": 25,
    "updatedFrom": "2026-12-13T05:55:00Z",
    "url": "https://cache.example/api/v1/forecasts/knmi/nl/latest.json",
    "validFrom": "2026-12-13T05:55:00Z",
    "validTo": "2026-12-13T08:00:00Z"
  },
  "source": {
    "etag": "5f4e6d3c2b1a09988776655443322110ffeeddccbbaa99887766554433221100",
    "lastModified": "2026-12-13T06:01:37Z",
    "revision": "RAD_NL25_RAC_FM_202612130600.h5",
    "url": "https://dataplatform.knmi.nl/datasets/radar_forecast/2.0/files/RAD_NL25_RAC_FM_202612130600.h5"
  },
  "updatedAt": "2026-12-13T06:03:12Z"
}
```

Two digests, because they answer different questions:

- `sha256` is of the whole compressed file and is also the object's address. It
  is what the cache promises to hand back.
- `bodySha256` is of the uncompressed body inside the payload. It is what the
  samples must hash to once inflated, and it is what makes a truncated payload
  impossible to pass off as complete ([payload](#forecast-payload)).

`bodyBytes` is declared, not trusted: it must equal
`ceil(rows·columns/8) + 2·steps·rows·columns` for the grid the payload declares.

`replaces` is the `publishedAt` of the snapshot this one superseded, so a client
that last refreshed at that publication can tell it missed a generation rather
than merely seeing a different file ([DESIGN.md 5.2](../DESIGN.md)).

`source` is the provider record behind the payload, repeated from the payload's
own provenance rather than asserted beside it. Its `etag` is the SHA-256 of the
provider's file: the provider publishes no weaker validator that survives a file
being overwritten after publication, and an overwriting is precisely what this
field exists to detect. `source.url` is a human-readable pointer into the
provider's catalogue, built from the dataset, version and file name — never a
stored download link, which would be signed, would expire, and would turn a
cache's documents into a route into a provider's bucket.

## Forecast payload

Path `api/v1/objects/{sha256}.bin.zz`. The name says `.zz` because the body is
DEFLATE-compressed, and the payload is a fixed framing of three parts, in order:

| Part | Size | Contents |
| --- | --- | --- |
| magic | 8 | `RVSNAP1` then a zero byte |
| metadata length | 4 | unsigned 32-bit little-endian |
| metadata | that many bytes | one JSON object, UTF-8, keys as below |
| body | the rest | one DEFLATE stream, raw, no zlib or gzip wrapper |

Nothing else may follow: the body ends at the end of the file.

### Metadata

Field names are lower-case, keys appear in this order, and there are no extra
keys at the top level. Order matters: the body digest is over the body, but a
canonical header is what makes two implementations comparable byte for byte.

```json
{
  "body": {
    "bytes": 26841938,
    "compression": "deflate",
    "maskBits": 535500,
    "sha256": "3f7a2c1b9d8e4a56c7f0b2e9d4a8c1f6e3b5a7d9c2f4e6a8b1d3f5c7e9a2b4d6"
  },
  "format": "rainvector-snapshot-v1",
  "grid": {
    "columns": 700,
    "crs": "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +x_0=0 +y_0=0 +units=km",
    "dimensionUnits": "KM,KM",
    "parPixel": "X,Y",
    "pixelRegistration": "LU",
    "displayOrigin": "UL",
    "rows": 765,
    "xOffset": "+0.00000000000000000e+00",
    "yOffset": "+3.65000000000000000e+03",
    "xSize": "+1.00000000000000000e+00",
    "ySize": "-1.00000000000000000e+00"
  },
  "provenance": { "...": "see below" },
  "referenceTime": "2026-12-13T06:00:00Z",
  "region": {
    "dataset": "radar_forecast",
    "datasetVersion": "2.0",
    "id": "nl",
    "provider": "knmi"
  },
  "steps": [ { "from": "2026-12-13T05:55:00Z", "noData": [65534, 65535], "offset": "+0.00000000000000000e+00", "scale": "+1.20000000000000001e-01", "to": "2026-12-13T06:00:00Z" }, "..." ],
  "variable": { "bytesPerSample": 2, "name": "precipitation_rate", "unit": "mm/h" }
}
```

A number in a quoted field is a binary64 value written as a decimal string in
exactly this form: a minus sign when negative, one leading digit, a point,
seventeen fractional digits, lowercase `e`, a signed exponent of at least two
digits — C's `%.17e`. Any correctly rounded reader recovers the same bits;
JSON's own number formatting differs between languages and is not used.
Integers are JSON integers. Times are UTC, whole seconds, RFC 3339.

`xOffset` and `yOffset` are the corner of cell (0, 0) in the CRS named by
`dimensionUnits`, `xSize` and `ySize` the edge length of a cell in the same
units, and `pixelRegistration` (`LU`, corner registration) says the sample
stands at the cell centre. All of `pixelRegistration`, `displayOrigin` (`UL`,
first row at the top), `parPixel` (`X,Y`) and `dimensionUnits` must name the
placement that has been verified against PROJ; a reader refuses anything else
rather than guessing at where the grid might be
([DESIGN.md 4.1](../DESIGN.md)). The centre of cell `(r, c)` is therefore
`(xOffset + (c + 0.5)·xSize, −yOffset + (r + 0.5)·ySize)` in that CRS. Read the
CRS string with PROJ; nothing in RainVector reimplements a transformation, and
a client that gets a CRS it cannot load must say so rather than sample anyway
([ADR 0003](../adr/0003-distribute-forecasts-over-https.md)).

`provenance` carries what a client needs to attribute the data it displays and to
check that it is comparing like with like, and nothing else:

```json
"provenance": {
  "attribution": "KNMI, https://dataplatform.knmi.nl, CC BY 4.0",
  "license": "CC BY 4.0",
  "licenseUrl": "https://creativecommons.org/licenses/by/4.0/",
  "normalizationVersion": "1",
  "organization": "KNMI Radarteam",
  "platform": "KNMI Open Data",
  "platformUrl": "https://dataplatform.knmi.nl",
  "provider": "KNMI",
  "sources": [
    {
      "bytes": 1150109,
      "created": "2026-12-13T06:01:37Z",
      "dataset": "radar_forecast",
      "datasetVersion": "2.0",
      "file": "RAD_NL25_RAC_FM_202612130600.h5",
      "lastModified": "2026-12-13T06:01:37Z",
      "role": "forecast",
      "sha256": "8e4a56c7f0b2e9d4a8c1f6e3b5a7d9c2f4e6a8b1d3f5c7e9a2b4d63f7a2c1b9d"
    }
  ],
  "transformations": [
    "accumulation depths divided by the forecast interval to interval-average rates",
    "cells the domain mask excludes marked unknown"
  ]
}
```

`normalizationVersion` is the version of the unit conversion and masking rules,
and is the field a comparison must check before trusting two snapshots to be
like with like ([ADR 0001](../adr/0001-separate-forecast-sources-from-comparable-snapshots.md)).
`sources` records each provider file the snapshot was made from, with the
provider's own timestamps and byte length; no URL or query that could identify a
person appears in it, and a client that re-checks one of these digests must
fetch it from the provider's published location by file name and
`created`, not from any URL embedded here
([fixture provenance](testdata/knmi/PROVENANCE.md)).

### Steps and units

A step's samples are the mean rate over `[from, to)`, in `variable.unit`:

> value = code · scale + offset

`scale` is already the rate per unit, not a depth: encoding divides the
provider's accumulation by the step interval, so the reader must not do it
again. For the Netherlands grid that is 0.01 mm per code over five minutes,
which is exactly 1.2·10⁻¹ mm/h per code, and a rate step's `offset` is 0.
`scale` and `offset` may differ per step, which is what lets an interval-average
step and an accumulated step live in one snapshot.

`noData` lists the codes that mean "nothing is known here" — the provider's
missing and out-of-image codes. They are not interpolated and not zeroed: a
sample is available or it is unknown.

A step carries whole seconds only, and `from` and `to` must be one interval
apart: a reader that cannot state the interval exactly must say so rather than
assume it ([DESIGN.md 6](../DESIGN.md)).

### Body

Inflating the body yields exactly `body.bytes` bytes, laid out as:

| Offset | Length | Contents |
| --- | --- | --- |
| 0 | `ceil(maskBits/8)` | the domain mask, one bit per cell |
| that | `steps·rows·columns` | the high byte of every sample |
| that | `steps·rows·columns` | the low byte of every sample |

Cells run row-major, `maskBits` equals `rows·columns`, and a set mask bit means
the composite measured that cell — for every step, because the domain mask is one
bitmap for the whole forecast ([ADR 0008](../adr/0008-carry-an-explicit-domain-mask.md),
[domain mask](feasibility/knmi-domain-mask.md)). A cell is excluded when the
accumulation the mask comes from holds either code that means nothing was
measured there, its missing value or its out-of-image value. The mask is not
folded into the
codes: a code that names a provider-missing cell and a code in a mask-excluded
cell are two different facts, and one payload must keep them apart. The mask is
applied when a sample is read, so a client that crops a route still reads the
same mask.

The samples follow byte-plane-split, little-endian, order step-major then
row-major. Every sample is 16 bits, so the high plane is a whole plane: a
16-bit split rather than 8+4+4, because every known product codes rates in
uint16. This layout is what measured smallest on real files — a wet-day
composite is 0.83 MB here against 1.15 MB for the provider's own file, and a
dry-day one is 0.03 MB against 0.22 MB
([measured](feasibility/knmi-snapshot-encoding.md)). An external codec may
compress it further; the format does not require one.

### Limits a reader must enforce

| Limit | Value |
| --- | --- |
| payload file | 16 MiB |
| uncompressed body | 64 MiB |
| cells per step | 4,194,304 (2048×2048) |
| steps | 256 |
| metadata | 1 MiB |

`body.bytes` must equal `ceil(rows·columns/8) + 2·steps·rows·columns` before
anything is allocated, `rows·columns` must not overflow, and the inflated body
must hash to `body.sha256`. A file that exceeds a limit is rejected whole, not
truncated to fit; the client then keeps what it already had. These bounds are
what make a hostile cache unable to exhaust a device's memory.

## HTTP rules

| Resource | `Content-Type` | `Cache-Control` | Validator |
| --- | --- | --- | --- |
| `catalog.json` | `application/json` | `no-cache` | strong `ETag` |
| `latest.json` | `application/json` | `no-cache` | strong `ETag` |
| `objects/…` | `application/octet-stream` | `public, max-age=31536000, immutable` | `ETag` of the object digest |

An `ETag` on the wire is quoted as RFC 9110 requires, and is the same token the
JSON documents carry unquoted in their `etag` fields, so a client that reads a
catalog and then asks a question about one of its entries sends back the token it
was given. `If-None-Match` is matched exactly, or as `*`.

Anything else a client may send has one answer each: a method other than `GET` or
`HEAD` is `405` with `Allow: GET, HEAD` (writing is not part of this protocol, at
any path); a URL carrying a query is `400`, because nothing here is a parameter
and a cache that answered one would be guessing what a stranger meant; a path
outside `api/v1/`, a path with a `.` or `..` segment left in it after cleaning, or
a region nothing was published for is `404`. A cache that cannot read its own
store answers `503` rather than `404`, because a failing disk and an empty region
must not look alike to the machine deciding whether to throw away a usable
snapshot. An empty cache serves a catalog with an empty `forecasts` list, which
is a true statement rather than an absence.

A manifest and the catalog are revalidated on every refresh, so a client's notion
of "current" costs one conditional `GET`, and an unchanged forecast returns `304`
with no body
([DESIGN.md 5.2](../DESIGN.md)). An object, addressed by digest, is served
forever unchanged or not at all.

## Publication order

A new snapshot is installed before it is pointed at. The object is written and
read back, its digest and its body digest verified against the payload itself,
and only then does the latest manifest replace the pointer. A failure at any
point before that leaves the previous manifest — and therefore the previous
snapshot — exactly as it was; a failure after it is impossible to hide, which is
why the order is this way round. An object is never rewritten: the content digest
is its address, so two different files cannot occupy one name, and a client that
has already fetched an object will never be told its cached copy is wrong.

Objects are retained while reachable from the latest manifest and for a
documented grace period after that; the store may then delete unreachable
objects. A client never needs to know which, because it only ever follows the
manifest.

## Independent implementation

[`tools/rainvector_protocol/encode.py`](../tools/rainvector_protocol/encode.py)
writes this format from the Python side, so the bytes a client must cope with are
not defined by whichever program wrote them first.

`testdata/protocol/rainvector-snapshot-v1.bin.zz` is a committed fixture written
by that script from a small hand-stated forecast, and
`rainvector-snapshot-v1.json` beside it states every cell's expected rate,
interval and arithmetic. `internal/snapshot` must decode both without any help
from the Go writer — a change to the Go encoder cannot quietly change what the
format means. Regenerate the pair inside `nix develop` with the command at the
top of the script.

The same script can read a real KNMI pair with `h5py` instead, which is how the
format was checked against data rather than against itself. Given one attributed
pair, the two implementations' uncompressed bodies — mask, codes and all — hash
identically, and their metadata agrees field for field; only the compressed files
differ in length, and that difference is permitted:

```sh
python3 tools/rainvector_protocol/encode.py \
  --forecast testdata/knmi/RAD_NL25_RAC_FM_202602150000.h5 \
  --accumulation testdata/knmi/RAD_NL25_RAC_RT_202602150000.h5 \
  --out /tmp/python.bin.zz --compare /tmp/go.bin.zz
```
