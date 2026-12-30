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
operator configures, which must be HTTPS wherever it points
([ADR 0003](adr/0003-support-single-host-and-kubernetes-cache-deployments.md), [ADR 0004](adr/0004-terminate-cache-tls-and-authentication-at-the-proxy.md)). A client resolves
them itself and refuses a reference that names a scheme or a host at all — even
one matching the configured base — as well as one that carries credentials, a
query or a fragment, contains a `..` segment, or lands outside the `api/v1/`
directory of the configured base. Only relative references are honoured, which is
what lets a cache be mounted, moved or proxied without republishing the
documents it serves ([ADR 0004](adr/0004-terminate-cache-tls-and-authentication-at-the-proxy.md)).
Every address in this protocol is derived from that base, so a manifest is never
arbitrary remote input ([DESIGN.md 5.2](../DESIGN.md)).

There is no plaintext in what this client sends, and no exception to it: not a
credential, and not a request to a port on the machine's own address. The one hop in
the deployment that speaks plaintext is between a proxy and the cache behind it
([ADR 0004](adr/0004-terminate-cache-tls-and-authentication-at-the-proxy.md)), and
that hop is the proxy's own, on the machine running it — a client on it has already
walked past the front door it was configured to reach, which is the half with the
certificate and, for a private cache, the credential. A weather provider's key is
never sent to a cache at all, at any depth ([DESIGN.md 4.3](../DESIGN.md)).

A base whose path holds an empty segment
(`https://cache.example/rain//vector`) is refused rather than cleaned, because proxies
disagree about what that spelling names, and cleaning would let the machine rather
than the operator choose which mount the credential is offered to.

### Mounted below a proxy

An operator who already runs a reverse proxy mounts the cache below a path instead
of giving it a host. The address a client configures is the mounted one, with its
trailing slash; nothing the cache publishes mentions the mount, because every
reference in it is relative.

```nginx
location /rainvector/ {
  proxy_pass http://127.0.0.1:8080/; # the trailing slash is what removes the mount
  auth_basic "rainvector";
  auth_basic_user_file /etc/nginx/rainvector.passwd;
  proxy_set_header Authorization ""; # the cache behind has no accounts of its own
}
location = /rainvector/metrics {
  allow 10.0.0.0/8; # the operator network; DESIGN.md 5.2 keeps metrics from clients
  deny  all;
  proxy_pass http://127.0.0.1:8080/metrics;
}
```

The same arrangement as an ingress, where the controller does not strip a prefix
until it is told to:

```yaml
metadata:
  annotations:
    nginx.ingress.kubernetes.io/rewrite-target: /$2
    nginx.ingress.kubernetes.io/auth-type: basic
    nginx.ingress.kubernetes.io/auth-secret: rainvector/basic-auth
spec:
  rules:
    - host: weather.example.org
      http:
        paths:
          - path: /rainvector(/|$)(.*)
            pathType: ImplementationSpecific
            backend:
              service:
                name: rainvector-cache
                port:
                  number: 8080
```

Either arrangement catches the whole API with its wildcard, and the cache
behind answers `/metrics` for anyone who asks. Metrics are for operators
(DESIGN.md 5.2), so the proxy is where that stays true: keep `/metrics` off
the public listener, or confine it to the operator network as the nginx
block above does.

A proxy forwards what it is given, so an ingress has to be told to drop the header the
way the nginx block above does with `proxy_set_header`. ingress-nginx has no first-class
annotation for it: the way is
`nginx.ingress.kubernetes.io/configuration-snippet: 'proxy_set_header Authorization
"";'`, which needs two ConfigMap settings before it does anything: the controller
ignores snippets unless `allow-snippet-annotations: "true"`, and it rates this one
Critical risk, above the High ceiling it enforces by default, so
`annotations-risk-level` has to be raised as well
([the controller's own note on both](https://kubernetes.github.io/ingress-nginx/user-guide/nginx-configuration/configmap/#annotations-risk-level)).
Ask for it only where that is an accepted risk — a proxy in front that is configured to strip the
header needs no snippet at all. Nothing the client does depends on any of this: its
credential is offered to the address it was configured with and to nothing else,
whatever the proxy then does with it. But ADR 0004 says authentication ends at the
front door, and an operator reading that literally will want the cache's own log to
agree.

A client configured with `https://weather.example.org/rainvector/` then asks for
`/rainvector/api/v1/catalog.json`, and the credential travels no further than the
proxy. Both halves of that sentence are executed rather than asserted: a deployment
of exactly this shape, with two mount prefixes, two independent caches and a front
door that ends the TLS and answers for the credential itself, is in
[`cmd/rainvector/proxy_test.go`](../cmd/rainvector/proxy_test.go), and the caches'
own logs are read both for the prefix and for a credential that must not be in them.

One thing does not travel the client's road: `/healthz`, `/readyz` and `/metrics`
are what an orchestrator and a Prometheus scraper ask the cache directly, not what
a weather client asks, and the cache answers them at the origin root — the upstream
root of the proxy examples above, which is where probes are pointed. A client that
fetches them fetches something outside this protocol; the protocol's own paths are
the three under `api/v1/` and nothing else.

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

The list is the whole statement of what a cache serves, and a cache may serve
more than one forecast product from one provider: today `knmi/nl`, the radar
nowcast, and `knmi/nl-model`, the longer-range model run. Each is a region of its
own with a manifest of its own, so two products never share a pointer, an `ETag`
or a "current" — and a cache that serves one and not the other is describing its
configuration, not failing. Which regions mean which product, with what domain
and what freshness bound, is a client's table rather than a document here: a
payload states its own region, and a client that cannot say what a region is asks
nothing behind its `href` rather than guessing at weather.

`schemaVersion` says which manifest schema an entry's `href` leads to, and the
promise runs one way only: a client new enough to know a version may read the
older schemas too, and a client that does not know one asks nothing behind that
`href` and says which versions it does speak. Guessing at a newer document would
turn a version bump into silently wrong weather, which is the one failure a cache
cannot answer away by serving something else.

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

The radar product is not the only shape a grid comes in. A numerical model run
publishes a regular latitude-longitude lattice, and the same fields describe it —
with the words they take on differing, and the words being what a reader accepts
or refuses:

```json
{
  "grid": {
    "columns": 390,
    "crs": "+proj=longlat +a=6371229 +b=6371229 +lon_0=0",
    "dimensionUnits": "degrees_east,degrees_north",
    "parPixel": "X,Y",
    "pixelRegistration": "LU",
    "displayOrigin": "LL",
    "rows": 390,
    "xOffset": "-1.45000000000000007e-02",
    "yOffset": "+4.89909999999999997e+01",
    "xSize": "+2.90000000000000015e-02",
    "ySize": "+1.79999999999999986e-02"
  }
}
```

`displayOrigin` is `LL` there rather than `UL`, because the file's own first row is
its southernmost: the first index walks east along row 0 and then north, so a
reader that assumed the radar's row direction would read the country upside down
and never notice. Both `xSize` and `ySize` are positive here, because both of this
product's axes increase with their index; the radar's `ySize` is negative because
its rows run south from `UL`, and a cell size's sign is the direction its axis
runs, never a property of the product. The CRS is a sphere of the 6371229 m radius the model itself
states, and its degrees are 2115.6 m wide at 52°N — which is why the units are
stated as degrees and a metre figure is never implied. The sphere is the one the
product's own file names, and a mapping that states two unequal axes or a flattening
is an ellipsoid rather than that sphere, so it is refused. A `+lon_0`, `+x_0` or `+y_0`
that is not zero is refused too: the coordinates place the grid absolutely, so a shift
stated in the projection would be a silently wrong grid rather than an unreadable one.
Both readers apply the same parser to this text — the one that reads the provider's
file and the one that reads a payload — so a grid cannot be accepted as one earth on
the way in and re-drawn as another on the way out. As with the
radar profile, a reader accepts these words because they have been checked against
PROJ and the provider's own file, and refuses any others.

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
a client that gets a CRS it cannot load must say so rather than sample anyway.

A writer states that string in the form PROJ reads, which is not always the form the
provider published it in: one product revision writes its ellipsoid axes in kilometres
and never says so, and PROJ reads such a string as a planet six kilometres across. The
archived spelling is therefore written out with metre axes and `+units=km`, which is the
same projection stated so that a reader with no knowledge of the archive can place the
grid — the alternative is a format only readers who have been told the quirk can read.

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
like with like ([ADR 0005](adr/0005-publish-immutable-forecast-snapshots.md)).
`sources` records each provider file the snapshot was made from, with the
provider's own timestamps and byte length; no URL or query that could identify a
person appears in it, and a client that re-checks one of these digests must
fetch it from the provider's published location by file name and
`created`, not from any URL embedded here
([fixture provenance](testdata/knmi/PROVENANCE.md)).
A source may additionally carry `bracketed: true`, the publisher's attestation
that it fetched those bytes between two agreeing provider listings. It appears
only beside a record whose `lastModified` is later than its `created` — the
statement that a file KNMI corrected after publication was verified by
retrieval rather than by timestamp — and never on an original publication,
which needs no attestation. A corrected accumulation is listed bracketed only
when the forecast was re-issued strictly after the correction — a mask
that moved after the forecast's last word is the one pairing the bracket
cannot resolve, and it stays refused
([ADR 0009](adr/0009-trigger-ingestion-from-notifications-with-the-listing-as-authority.md)).
Readers that predate corrections refuse payloads carrying the field and keep
their last good snapshot; how long such a reader stays shut out depends on the
cache's next compatible publication rather than on KNMI's next file, and
publishing corrections at all was accepted as that reader's bounded break
([ADR 0010](adr/0010-publish-corrected-snapshots-as-a-bounded-v1-addition.md)).

A reader enforces five things about those records, on reading rather than only on
writing, because a cache can be handed a payload nobody in this repository encoded:
exactly one file may be named as the forecast the samples came from — two such records
leave each reader to pick which claim to check, and the program publishing a manifest
would not be forced to pick the same one as the program installing it; every record has
to state a digest of its file and the provider's publication moment for it, since a
record that identifies a file by name alone can never be checked afterwards; a record's
`dataset` and `datasetVersion` have to be the ones its role describes, since a role is a
label somebody typed and the pair is the address of the thing, and a record under a
`knmi/nl` snapshot whose forecast dataset is blank or belongs to another revision credits
these samples to a source nobody can go and look at; the two timestamps of a record have
to be the same instant, or the payload attests the bracketed retrieval of that file,
since they are copied from one listing entry and an entry that says a file was modified
after it appeared is reporting an overwriting — which the digests beside them exist to
notice, and which only a retrieval that agreed with the listing on both sides of the
download can honestly state (above); and a `knmi/nl` snapshot names the accumulation its domain mask came
from as well, published no earlier than the minutes it measured ended and before the
forecast that was compared to it, because a mask that cannot be traced to five minutes of
measurements cannot be audited
([ADR 0005](adr/0005-publish-immutable-forecast-snapshots.md),
[ADR 0008](adr/0008-carry-an-explicit-domain-mask.md)).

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
sample is available or it is unknown. Two codes is the most a step may list,
because two is what the two meanings are, and a reader that sampled only the first
two would report a third as rainfall.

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
bitmap for the whole forecast ([ADR 0008](adr/0008-carry-an-explicit-domain-mask.md),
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

Two of the bounds are framing, and a reader has to look for them rather than be
told: the metadata region holds one JSON object and ends there, and the DEFLATE
stream ends at the last byte of the file — bytes past either are bytes whose
meaning nothing states, and a payload that carries them is refused whole.

The grid also has to describe this domain rather than merely parse. The projection
must be the north polar stereographic on the WGS84 ellipsoid with a true scale at
60°N from the Greenwich meridian, which are the parameters
[DESIGN.md](../DESIGN.md) verifies against PROJ, and the cells must run east and
south from the stated upper-left corner: a positive size in x and a negative one in
y. Every one of those parameters can differ while the offsets, the cell sizes and
the samples beside them stay perfectly self-consistent, and the result is plausible
rain in the wrong part of the world — which is why a reader refuses it rather than
sampling it. A client pins more, because it knows what it asked for: the extent the
product publishes, and the whole forecast horizon, neither of which a manifest that
agrees with its own payload can be asked about
([issue #9](https://github.com/Jasper-Ben/RainVector/issues/9)).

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
outside `api/v1/`, a path with a `.` or `..` segment left in it after cleaning, a
malformed object address (which is not a name this protocol can hold), or a region
nothing was published for is `404`. A cache that cannot read its own store answers
`503` rather than `404`, because a failing disk and an empty region must not look
alike to the machine deciding whether to throw away a usable snapshot — and a
manifest whose object is no longer in the store is exactly that case, so it is
reported as corruption rather than listed or answered with a document that sends
the client to a `404` of its own. A conditional request is answered `304` only
after the bytes it asks about have been found: a `304` is a promise about bytes
this cache has, and one granted for a file that is gone would leave a device
holding a forecast nobody can name, and no reason to ask again. The promise is an
answer to a question, and the client half follows from that: a refresh that sent no
validator — a first refresh, or one recovering a file that went unreadable — reads a
`304` as a cache that has broken the rules, not as permission to report a forecast it
does not hold. An empty cache
serves a catalog with an empty `forecasts` list, which is a true statement rather
than an absence.

A product nothing was published for is a `404`, and one a cache withdrew is a
`410`: the same absence to a machine, and not a fault. A client refreshing two
products reads that absence per product — for the nowcast it is a cache that is
not serving what makes it a RainVector cache, and for the longer-range forecast it
is a cache configured for the radar alone, one release behind, or a dataset its
operator's key cannot read. In the second case the client keeps the snapshot it
installed last, says the product is not being offered, and is not wrong about the
weather it does hold (issue #49).

A manifest and the catalog are revalidated on every refresh, so a client's notion
of "current" costs one conditional `GET` — one per product it holds, since
"current" is a fact about each forecast separately — and an unchanged forecast
returns `304` with no body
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

Before any of that, the publisher reads the payload and asks what it covers: the
region it comes from, the extent of its grid and how far its last step reaches. A
manifest promises coverage as much as it promises bytes, and a payload can name a
region it only partly describes — so a check that runs only when a client installs
something would leave a cache advertising weather that every client is obliged to
refuse, and the operator learning about it from a stranger's error message
([DESIGN.md](../DESIGN.md): 4.1 and 4.2).

A publication whose reference time is older than the region's current one is
refused. Such a payload is not a correction of what is served but the previous
forecast arriving late — a publisher restarted onto an old file, or a provider
that republished below the one already taken — and pointing at it would make every
client's forecast older, which no client can detect from the document, because the
publication time there is newer and the validator has changed
([ADR 0002](adr/0002-report-the-forecasts-age.md)). A payload with the *same*
reference time stays publishable: that is the same forecast re-measured or
repaired, and superseding it is what a correction means
([issue #1](https://github.com/Jasper-Ben/RainVector/issues/1)).

[ADR 0005](adr/0005-publish-immutable-forecast-snapshots.md) bounds retention in
both directions: a superseded payload stays available at least through the grace
period that covers cached manifests and in-flight retries, and nothing is kept longer
than that period asks. The period is measured from the replacement, not from when the
bytes were written — a forecast that stayed the latest for a month is still a forecast
somebody fetched minutes ago when it is finally replaced — so the store writes down
the moment each publication moved a pointer off an object, and reclamation measures
from that note. The length of the period the store takes from the promise it already
issues: the span between a manifest's publication and its `expires`, which is exactly
how long a client may still be acting on a document it was handed, and how long a fetch
of the object that document names may run. An object that no manifest names and whose
replacement is older than that span is unreachable by construction, and
`rainvector-cache prune` removes precisely those.

Nothing a manifest names is ever removed, and nothing is removed early: a client that
was handed a manifest is entitled to the bytes it names until that manifest expires.
That question is asked of the manifests rather than of the note, so bytes that were
replaced and then published again — the same forecast offered as a correction — are
simply back in service. Prune takes the lock publishers take, so no object can be
listed as unreachable and then reclaimed out from under a publication reusing it. Two
things fall out of measuring this way and are worth knowing before a disk fills up: an
object that no manifest ever named, which is what a publication interrupted between
writing the bytes and moving the pointer leaves behind, is not reclaimed, because
nothing recorded it as replaced and an unexplained hole is worth noticing; and a store
with no manifest has no span to measure against and prunes nothing at all.
Reclamation is an operator's command rather than a background job, and where the
objects live in a bucket the same bound is a lifecycle rule
([DESIGN.md](../DESIGN.md): retention).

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

The pairing rule that comparison rests on is stated in this document and enforced by
both readers: the accumulation has to sit on the forecast's grid in every field that
says where a cell is, its period has to be the forecast's own interval, and it has to
end at the reference time. The script takes the same `--revisions` listing an
ingestion passes to `rainvector-cache publish`, and refuses a file that is not in it:
a timestamp this machine inferred from a file would be a provenance lie that nobody
downstream could tell from the truth, and a payload that cannot state what the
provider said about its files is not a publishable payload (ADR 0005).
