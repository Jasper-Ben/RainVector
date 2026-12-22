#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Write a RainVector forecast snapshot payload, without any Go code.

This is the independent implementation of the payload format: it reads the
contract in docs/protocol.md and writes the same file the Go package writes,
so the bytes a reader must cope with are not defined by whichever program wrote
them first. The fixture under testdata/protocol/ was produced here and
internal/snapshot must decode it without any help from the Go encoder.

Two kinds of input:

    # the deterministic fixture, standard library only
    python3 tools/rainvector_protocol/encode.py \
        --out testdata/protocol/rainvector-snapshot-v1.bin.zz \
        --expected testdata/protocol/rainvector-snapshot-v1.json

    # a real KNMI pair, checked against what the files actually hold
    python3 tools/rainvector_protocol/encode.py \
        --forecast RAD_NL25_RAC_FM_202610151200.h5 \
        --accumulation RAD_NL25_RAC_RT_202610151200.h5 \
        --out /tmp/published.bin.zz

With --forecast the script also reads the two products back with h5py, so a
payload that agrees with the Go reader cell for cell agrees with h5py too, which
is the point of running it that way rather than only with the fixture.

Payload format: rainvector-snapshot-v1 (docs/protocol.md).
"""

from __future__ import annotations

import argparse
import datetime as dt
import hashlib
import json
import math
import os
import struct
import sys
import zlib

MAGIC = b"RVSNAP1\x00"
FORMAT = "rainvector-snapshot-v1"
COMPRESSION = "deflate"
NORMALIZATION_VERSION = "1"

# The files carry none of this, so a redistributor states it itself
# (testdata/knmi/PROVENANCE.md); the Go provider adapter keeps the same values.
ATTRIBUTION = "KNMI, https://dataplatform.knmi.nl, CC BY 4.0"
LICENSE = "CC BY 4.0"
LICENSE_URL = "https://creativecommons.org/licenses/by/4.0/"
PLATFORM = "KNMI Open Data"
PLATFORM_URL = "https://dataplatform.knmi.nl"

def number(value: float) -> str:
    """The protocol's number form: %.17e, which round-trips exactly."""
    if math.isnan(value) or math.isinf(value):
        raise ValueError(f"{value!r} cannot be written as a metadata number")
    return "%.17e" % value


# The one grid the format distributes in v1: the Netherlands radar composite.
FIXED_GRID = {
    "columns": 20,
    "crs": ("+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 "
            "+a=6378137 +b=6356752 +x_0=0 +y_0=0 +units=km"),
    "dimensionUnits": "KM,KM",
    # The placement the projection has been verified against: corner
    # registration, first row at the top, easting and northing in kilometres.
    "displayOrigin": "UL",
    "parPixel": "X,Y",
    "pixelRegistration": "LU",
    "rows": 8,
    "xOffset": number(0.0),
    "xSize": number(1.0),
    "yOffset": number(3650.0),
    "ySize": number(-1.0),
}


def instant(stated: str) -> dt.datetime:
    """One of this format's own timestamps, back to an instant to compare against."""
    return dt.datetime.strptime(text(stated), "%Y-%m-%dT%H:%M:%SZ").replace(tzinfo=dt.timezone.utc)


def utc(moment: dt.datetime) -> str:
    if moment.tzinfo is not None:
        moment = moment.astimezone(dt.timezone.utc)
    if moment.microsecond:
        raise ValueError("the format names whole seconds only")
    return moment.strftime("%Y-%m-%dT%H:%M:%SZ")


def mask_bits(covered: list[list[int]], rows: int, columns: int) -> bytes:
    """Row-major cells, least significant bit first within each byte."""
    packed = bytearray((rows * columns + 7) // 8)
    for row in range(rows):
        for column in range(columns):
            if covered[row][column]:
                cell = row * columns + column
                packed[cell // 8] |= 1 << (cell % 8)
    return bytes(packed)


def planes(steps: list[dict], rows: int, columns: int) -> tuple[bytes, bytes]:
    """High byte of every sample, step-major then row-major, then the low byte."""
    high = bytearray()
    low = bytearray()
    for step in steps:
        for row in range(rows):
            for column in range(columns):
                code = step["codes"][row][column]
                low.append(code & 0xFF)
                high.append((code >> 8) & 0xFF)
    return bytes(high), bytes(low)


def synthetic() -> dict:
    """A small forecast whose every cell can be checked by reading the source."""
    rows, columns = FIXED_GRID["rows"], FIXED_GRID["columns"]
    covered = [[1] * columns for _ in range(rows)]
    # One cell the composite never measured, and the corner cells.
    covered[4][12] = 0
    covered[0][0] = 0
    covered[rows - 1][columns - 1] = 0

    # Three steps: a code per cell, all small enough to read. Step 0 states a
    # rate of 0.12 mm/h per code, step 1 the same with an offset, step 2 a
    # coarser grid, which is the only way to show the arithmetic is per step.
    step_millimetres = [0.01, 0.01, 0.05]
    step_codes: list[list[list[int]]] = []
    horizon = dt.datetime(2026, 12, 13, 6, 5, tzinfo=dt.timezone.utc)
    steps = []
    # Two steps the composite already measured and one it forecasts, so the
    # reference time falls inside the run the way it does in a real nowcast.
    for index in range(3):
        start = horizon + dt.timedelta(minutes=5 * (index - 2))
        steps.append({
            "from": utc(start),
            "noData": [65534, 65535],
            "offset": number(0.0 if index != 1 else 0.25),
            "scale": number(step_millimetres[index] * 12.0),
            "to": utc(start + dt.timedelta(minutes=5)),
        })
        step_codes.append([[(row * columns + column + index * 7) % 97 for column in range(columns)]
                            for row in range(rows)])
    # One cell the provider itself marked missing, inside the covered domain.
    step_codes[2][3][3] = 65534
    for index, step in enumerate(steps):
        step["codes"] = step_codes[index]

    return {
        "reference": utc(horizon),
        "steps": steps,
        "covered": covered,
        "grid": FIXED_GRID,
        "region": {
            "dataset": "radar_forecast",
            "datasetVersion": "2.0",
            "id": "nl",
            "provider": "knmi",
        },
        "provenance": {
            "attribution": ATTRIBUTION,
            "license": LICENSE,
            "licenseUrl": LICENSE_URL,
            "normalizationVersion": NORMALIZATION_VERSION,
            "organization": "KNMI Radarteam",
            "platform": PLATFORM,
            "platformUrl": PLATFORM_URL,
            "provider": "KNMI",
            "sources": [{
                "bytes": 1234,
                "created": "2026-12-13T06:01:00Z",
                "dataset": "radar_forecast",
                "datasetVersion": "2.0",
                "file": "SYNTHETIC_RAC_FM.h5",
                "lastModified": "2026-12-13T06:01:00Z",
                "role": "forecast",
                "sha256": "a" * 64,
            }, {
                "bytes": 567,
                "created": "2026-12-13T06:00:30Z",
                "dataset": "nl_rdr_data_rtcor_5m",
                "datasetVersion": "1.0",
                "file": "SYNTHETIC_RAC_RT.h5",
                "lastModified": "2026-12-13T06:00:30Z",
                "role": "domain-mask",
                "sha256": "b" * 64,
            }],
            "transformations": [
                "accumulation depths divided by the forecast interval to interval-average rates",
                "cells the domain mask excludes marked unknown",
            ],
        },
    }


def same_grid(forecast: dict, observation: dict) -> None:
    """Refuse two grids that do not put the same cell at the same place.

    The mask is read by position: a cell of the accumulation stands in for the
    cell of the forecast at the same row and column. That is only true when the
    two grids are the same grid, so every field that says where a cell is has to
    agree, and agree exactly: the two products are published on one grid, so any
    difference at all is two different grids, however small. This is the rule the
    Go reader applies to the same pair (internal/provider/knmi: sameMaskGrid), and
    an independent implementation that let a drifted grid through would be a
    pairing rule with two answers (ADR 0008).
    """
    for field in ("rows", "columns", "pixelRegistration", "displayOrigin", "parPixel",
                  "dimensionUnits", "crs", "xOffset", "yOffset", "xSize", "ySize"):
        if forecast[field] != observation[field]:
            raise SystemExit(
                f"the accumulation states {field} {observation[field]!r}, the forecast states {forecast[field]!r}: "
                "a domain mask read by position is only this forecast's mask on this grid")


def canonical_crs(grid: dict) -> str:
    """The grid's CRS as an ordinary PROJ library would read it.

    One published revision of the product states its ellipsoid axes in kilometres and
    never says so, which PROJ reads as a planet six kilometres across; the Go decoder
    has learned that quirk, and this script has to reach the same answer. What a payload
    states must be something a reader can hand to PROJ, because that is what
    docs/protocol.md tells an independent reader to do — so the archived spelling is
    written out in the units PROJ assumes, which is the same projection, not a new one.
    """
    if grid["crs"] == LEGACY_PROJECTION and grid["dimensionUnits"] == "KM,KM":
        return CANONICAL_PROJECTION
    return grid["crs"]


def from_knmi(forecast_path: str, accumulation_path: str, listing: str) -> dict:
    """A real pair, read with h5py alone: the same rule Go applies, implemented here."""
    revisions = read_revisions(listing)
    forecast_record = listing_record(revisions, listing, forecast_path)
    observation_record = listing_record(revisions, listing, accumulation_path)
    forecast = read_product(forecast_path)
    observation = read_product(accumulation_path)
    forecast["grid"]["crs"] = canonical_crs(forecast["grid"])
    observation["grid"]["crs"] = canonical_crs(observation["grid"])
    same_grid(forecast["grid"], observation["grid"])
    if len(observation["steps"]) != 1:
        raise SystemExit("the accumulation is not the single five-minute period ending at the forecast")
    # The mask is only the forecast's own mask if it is the mask of the same five
    # minutes: an accumulation from another time says where the composite was
    # looking then, which would exclude cells the forecast does describe, or
    # claim cells it does not (ADR 0008's exact-time pairing).
    if observation["steps"][0]["to"] != forecast["reference"]:
        raise SystemExit(
            f"the accumulation covers until {observation['steps'][0]['to']}, while the forecast was measured at "
            f"{forecast['reference']}: pairing needs the accumulation of the period ending at the reference time")
    if observation["interval"] != forecast["interval"]:
        raise SystemExit(
            f"the accumulation states {observation['interval']} to a period while the forecast steps "
            f"{forecast['interval']}: pairing needs the composite of the same periods the forecast is built from, and "
            "one that covers a longer stretch says where the radar was looking over a stretch of time rather than for "
            "the minutes the forecast starts from (ADR 0008)")

    # The provider's listing says when each file was made, and the order of those two
    # moments is part of the pairing. An accumulation created after the forecast file
    # was assembled cannot be the stretch of sky that forecast started from; one
    # created before the forecast's own reference time describes weather that had not
    # happened yet when the file was written, which means the name is not the file
    # (ADR 0008, and what Go's pairing demands).
    forecast_created = moment(forecast_record.get("created"), os.path.basename(forecast_path), "creation")
    observation_created = moment(observation_record.get("created"), os.path.basename(accumulation_path), "creation")
    if observation_created >= forecast_created:
        raise SystemExit(
            f"{os.path.basename(accumulation_path)} was created at {utc(observation_created)}, not before the "
            f"forecast's {utc(forecast_created)}: the mask would describe the radar after the composite was made")
    if observation_created < instant(forecast["reference"]):
        raise SystemExit(
            f"{os.path.basename(accumulation_path)} was created at {utc(observation_created)}, before the weather "
            f"it is paired with was measured at {forecast['reference']}: nobody writes an accumulation of minutes "
            "that have not happened, so this is a stale or misnamed file (ADR 0008, and what Go's pairing demands)")

    analysis = forecast["steps"][0]
    measured_step = observation["steps"][0]
    # Before the mask is trusted for anything: the two products have to be measuring
    # precipitation the same way, or the accumulation is a picture of something else
    # that happens to carry the right filename (ADR 0008, and what Go's pairing
    # demands before it will hand over a mask).
    if (measured_step["scale"], measured_step["offset"]) != (analysis["scale"], analysis["offset"]):
        raise SystemExit(
            f"{os.path.basename(accumulation_path)} calibrates with {measured_step['scale']} plus "
            f"{measured_step['offset']} times the code while the forecast calibrates with {analysis['scale']} plus "
            f"{analysis['offset']} times the code: these are not two views of one measurement")

    measured = measured_step["codes"]
    # The mask: a cell the accumulation put out of image is one the composite
    # never measured, whatever the forecast stores there (ADR 0008).
    # A cell is excluded when the accumulation holds either of its two
    # "nothing measured here" codes: out of image, or the product's missing
    # value. Both mean the composite never saw the cell.
    excluded = {observation["outOfImage"], observation["missing"]}
    # And where the accumulation says it did look, its own measurement has to be the
    # measurement the forecast starts from. Names, times and listing records can all
    # agree about a pair and still be about two different files; the cells cannot.
    covered = []
    for row, (measured_row, analysis_row) in enumerate(zip(measured, analysis["codes"])):
        line = []
        for column, (value, initial) in enumerate(zip(measured_row, analysis_row)):
            if value in excluded:
                line.append(0)
                continue
            if value != initial or value in {analysis["outOfImage"], analysis["missing"]}:
                raise SystemExit(
                    f"{os.path.basename(accumulation_path)} and {os.path.basename(forecast_path)} disagree at row "
                    f"{row} column {column}: the forecast's first raster says {initial}, the accumulation says "
                    f"{value}, so whatever the two filenames and the listing records claim, this is not the "
                    "accumulation the forecast was built from (ADR 0008)")
            line.append(1)
        covered.append(line)
    forecast["covered"] = covered
    forecast["region"] = {
        "dataset": "radar_forecast",
        "datasetVersion": "2.0",
        "id": "nl",
        "provider": "knmi",
    }
    forecast["provenance"] = {
        "attribution": ATTRIBUTION,
        "license": LICENSE,
        "licenseUrl": LICENSE_URL,
        "normalizationVersion": NORMALIZATION_VERSION,
        "organization": "KNMI Radarteam",
        "platform": PLATFORM,
        "platformUrl": PLATFORM_URL,
        "provider": "KNMI",
        "sources": [
            source("forecast", "radar_forecast", "2.0", forecast_path, forecast_record),
            source("domain-mask", "nl_rdr_data_rtcor_5m", "1.0", accumulation_path, observation_record),
        ],
        "transformations": [
            "accumulation depths divided by the forecast interval to interval-average rates",
            "cells the domain mask excludes marked unknown",
            # Word for word what the Go encoder states, because the list is payload
            # content: two implementations that describe the same work in different
            # words produce different digests for the same weather.
            "the domain mask taken from the accumulation ending at the reference time",
        ],
    }
    return forecast


def read_product(path: str) -> dict:
    """One KNMI radar product, read the way the HDF5 layout says."""
    import h5py  # noqa: PLC0415 - only the real-input mode needs it

    with h5py.File(path, "r") as handle:
        geographic, overview = handle["geographic"].attrs, handle["overview"].attrs
        numbers = lambda name: int(geographic[name][0])  # noqa: E731
        grid = {
            "columns": numbers("geo_number_columns"),
            "crs": text(handle["geographic/map_projection"].attrs["projection_proj4_params"]),
            "dimensionUnits": text(geographic["geo_dim_pixel"]),
            "displayOrigin": None,  # filled from the first raster below
            "parPixel": text(geographic["geo_par_pixel"]),
            "pixelRegistration": text(geographic["geo_pixel_def"]),
            "rows": numbers("geo_number_rows"),
            "xOffset": number(float(geographic["geo_column_offset"][0])),
            "xSize": number(float(geographic["geo_pixel_size_x"][0])),
            "yOffset": number(float(geographic["geo_row_offset"][0])),
            "ySize": number(float(geographic["geo_pixel_size_y"][0])),
        }
        reference = parse_time(overview["product_datetime_start"])
        product_end = parse_time(overview["product_datetime_end"])

        steps, out_of_image, missing = [], None, None
        for name in sorted((one for one in handle if IMAGE_NAME.match(one)),
                           key=lambda one: int(one[5:])):
            image = handle[name]
            if text(image.attrs["image_geo_parameter"]) not in PRECIP_PARAMETERS:
                continue  # a quality or adjustment raster, not precipitation
            parameter = image["image_data"]
            calibration = image["calibration"].attrs
            scale, offset = affine(text(calibration["calibration_formulas"]))
            missing = int(calibration["calibration_missing_data"][0])
            out_of_image = int(calibration["calibration_out_of_image"][0])
            if grid["displayOrigin"] is None:
                grid["displayOrigin"] = text(parameter.attrs["DISPLAY_ORIGIN"])
            steps.append({
                "codes": parameter[:].tolist(),
                "formula": text(calibration["calibration_formulas"]),
                "missing": missing,
                "outOfImage": out_of_image,
                "scale": scale,
                "offset": offset,
                "valid": (parse_time(image.attrs["image_datetime_valid"])
                          if "image_datetime_valid" in image.attrs else None),
            })
        if not steps:
            raise SystemExit(f"{path}: no precipitation raster in it")

    # The accumulation period a product states for itself: consecutive raster
    # labels when it carries them, and the declared span over rasters when it
    # does not. Nothing here assumes five minutes.
    if steps[0]["valid"] is not None:
        if len(steps) < 2:
            raise SystemExit(f"{path}: one labelled raster states no period")
        interval = steps[1]["valid"] - steps[0]["valid"]
        for earlier, later in zip(steps, steps[1:]):
            if later["valid"] - earlier["valid"] != interval:
                raise SystemExit(f"{path}: raster labels are not evenly spaced")
    else:
        interval = (product_end - reference) / len(steps)
    if interval <= dt.timedelta(0):
        raise SystemExit(f"{path}: states an accumulation period of {interval}")

    for step in steps:
        end = step["valid"] if step["valid"] is not None else product_end
        step["from"] = utc(end - interval)
        step["to"] = utc(end)
        step["noData"] = sorted({step["missing"], step["outOfImage"]})
        # Depths per step become interval-average rates, exactly as the Go
        # reader does: 0.01 mm over five minutes is 0.12 mm/h.
        seconds = interval.total_seconds()
        step["scale"] = number(step["scale"] * 3600 / seconds)
        step["offset"] = number(step["offset"] * 3600 / seconds)

    return {
        "reference": utc(reference),
        # The accumulation period the product states for itself, which is what a
        # pairing question is asked of: nothing here assumes five minutes.
        "interval": interval,
        "steps": steps,
        "grid": grid,
        "outOfImage": out_of_image,
        "missing": missing,
    }


IMAGE_NAME = __import__("re").compile(r"image\d+$")
PRECIP_PARAMETERS = ("PRECIP_[MM]", "ACCUMULATION_[MM]")


def read_revisions(path: str) -> dict:
    """The provider's own listing of its files, which is what provenance restates.

    A payload is supposed to say what the provider said about the files its samples
    came from (ADR 0005), and this script is not the provider. Anything it could
    invent here — above all a timestamp — would be a provenance lie that nobody
    downstream could tell from the truth, so a file missing from the listing stops
    the run instead of falling back to this machine's clock.
    """
    try:
        with open(path) as handle:
            listing = json.load(handle)
    except (OSError, ValueError) as failure:
        raise SystemExit(f"the provider's revision listing {path} cannot be read: {failure}")
    if not isinstance(listing, dict):
        raise SystemExit(f"the provider's revision listing {path} is not a mapping of file names")
    return listing


def listing_record(revisions: dict, listing: str, path: str) -> dict:
    """What the provider's own listing says about one file, or nothing."""
    name = os.path.basename(path)
    record = revisions.get(name)
    if not isinstance(record, dict):
        raise SystemExit(
            f"{name} is not in the provider's revision listing {listing}, so its provenance cannot be stated; "
            "a timestamp this machine inferred from the file would be a provenance lie (ADR 0005)")
    return record


def source(role: str, dataset: str, version: str, path: str, record: dict) -> dict:
    name = os.path.basename(path)
    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for block in iter(lambda: handle.read(1 << 20), b""):
            digest.update(block)
    size = os.path.getsize(path)
    if "size" not in record:
        raise SystemExit(
            f"the provider's listing gives no size for {name}, so nothing here ties these bytes to the file the "
            "provider named (ADR 0005)")
    if int(record["size"]) != size:
        raise SystemExit(
            f"{name} is {size} bytes here and {record['size']} in the provider's listing: this is not the file "
            "the listing describes, and its provenance would be about a different file")
    created = moment(record.get("created"), name, "creation")
    modified = moment(record.get("lastModified"), name, "last modification")
    if created == EPOCH:
        raise SystemExit(f"the provider's listing dates {name}'s creation as nobody knows when")
    if created != modified:
        raise SystemExit(
            f"{name} was written again at {utc(modified)} after being created at {utc(created)}: the provider "
            "publishes each file once, so a file with a later stamp is not the file the forecast was measured "
            "from, whatever its name still says (ADR 0008)")
    return {
        "bytes": size,
        "created": utc(created),
        "dataset": dataset,
        "datasetVersion": version,
        "file": name,
        "lastModified": utc(modified),
        "role": role,
        "sha256": digest.hexdigest(),
    }


def moment(stated: str, name: str, what: str) -> dt.datetime:
    """A provider's timestamp as an instant, in the whole seconds this format states."""
    try:
        stamp = dt.datetime.fromisoformat(text(stated))
    except ValueError:
        raise SystemExit(f"the provider's listing dates {name} with {stated!r}, which is not an ISO 8601 instant")
    if stamp.utcoffset() is None:
        raise SystemExit(f"the provider's listing dates {name}'s {what} without a zone, which this format cannot place")
    if stamp.microsecond:
        raise SystemExit(f"the provider's listing dates {name}'s {what} at {stated!r}, finer than this format states")
    return stamp


def parse_time(value) -> dt.datetime:
    text_value = text(value).strip()
    for pattern in ("%d-%b-%Y;%H:%M:%S.%f", "%d-%b-%Y;%H:%M:%S"):
        try:
            return dt.datetime.strptime(text_value, pattern).replace(tzinfo=dt.timezone.utc)
        except ValueError:
            continue
    raise SystemExit(f"cannot read the time {text_value!r}")


def body_of(payload: bytes) -> bytes:
    """The body of a payload written by any implementation of this format."""
    if not payload.startswith(MAGIC):
        raise SystemExit("not a payload of this format")
    length = struct.unpack("<I", payload[len(MAGIC):len(MAGIC) + 4])[0]
    metadata = json.loads(payload[12:12 + length])
    inflated = zlib.decompressobj(-15).decompress(payload[12 + length:])
    if len(inflated) != metadata["body"]["bytes"]:
        raise SystemExit("the payload inflated to a length it did not declare")
    return inflated


def attr(group, name: str):
    value = group.attrs[name]
    text_value = text(value)
    for pattern, format in (("%d-%b-%Y;%H:%M:%S", None),):
        try:
            return dt.datetime.strptime(text_value, pattern).replace(tzinfo=dt.timezone.utc)
        except ValueError:
            continue
    raise SystemExit(f"cannot read the time attribute {name}: {text_value!r}")


def _attrs(group):
    return group.attrs


def text(value) -> str:
    if isinstance(value, bytes):
        return value.decode("utf-8", "replace").rstrip("\x00")
    if isinstance(value, (list, tuple)):
        return text(value[0])
    return str(value)


def affine(formula: str) -> tuple[float, float]:
    body = formula.split("=", 1)[1]
    scale, _, rest = body.partition("*PV")
    offset = rest.lstrip("+-") or "0"
    sign = -1.0 if rest.startswith("-") else 1.0
    return float(scale), sign * float(offset)


def encode(forecast: dict) -> tuple[bytes, dict, bytes]:
    grid, steps = forecast["grid"], forecast["steps"]
    rows, columns = grid["rows"], grid["columns"]
    body = mask_bits(forecast["covered"], rows, columns)
    high, low = planes(steps, rows, columns)
    body += high + low

    metadata = {
        "body": {
            "bytes": len(body),
            "compression": COMPRESSION,
            "maskBits": rows * columns,
            "sha256": hashlib.sha256(body).hexdigest(),
        },
        "format": FORMAT,
        "grid": grid,
        "provenance": forecast["provenance"],
        "referenceTime": forecast["reference"],
        "region": forecast["region"],
        # The codes and their timestamps live elsewhere; the header states what
        # the codes mean.
        "steps": [header_of(step) for step in steps],
        "variable": {"bytesPerSample": 2, "name": "precipitation_rate", "unit": "mm/h"},
    }
    header = json.dumps(metadata, sort_keys=True, separators=(",", ":")).encode("utf-8")
    compressor = zlib.compressobj(9, zlib.DEFLATED, -15)
    payload = MAGIC + struct.pack("<I", len(header)) + header
    payload += compressor.compress(body) + compressor.flush()
    return payload, metadata, body


HEADER_KEYS = ("from", "to", "scale", "offset", "noData")


def header_of(step: dict) -> dict:
    """The step's own header fields, and nothing it carries for convenience."""
    return {key: step[key] for key in HEADER_KEYS}


def expected(forecast: dict, metadata: dict) -> dict:
    """What a reader must reach: the same numbers, expressed as values."""
    grid, steps = forecast["grid"], forecast["steps"]
    samples = []
    for step, code in ((index, one["codes"]) for index, one in enumerate(forecast["steps"])):
        for row in range(grid["rows"]):
            for column in range(grid["columns"]):
                if not forecast["covered"][row][column]:
                    continue
                value = code[row][column]
                no_data = [int(one) for one in steps[step]["noData"]]
                if value in no_data:
                    continue
                samples.append({
                    "row": row,
                    "column": column,
                    "step": step,
                    "rate": float(value) * float(steps[step]["scale"]) + float(steps[step]["offset"]),
                })
    return {
        "fixture": "rainvector-snapshot-v1",
        "grid": {
            "rows": grid["rows"],
            "columns": grid["columns"],
            "xOffset": float(grid["xOffset"]),
            "yOffset": float(grid["yOffset"]),
            "xSize": float(grid["xSize"]),
            "ySize": float(grid["ySize"]),
            "crs": grid["crs"],
        },
        "referenceTime": forecast["reference"],
        "steps": [{"from": one["from"], "to": one["to"],
                   "scale": float(one["scale"]), "offset": float(one["offset"])} for one in steps],
        "body": metadata["body"],
        "samples": samples,
    }


# The two spellings of the verified projection: how one product revision states it, and
# what it means in the units PROJ assumes.
LEGACY_PROJECTION = "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378.14 +b=6356.75 +x_0=0 y_0=0"
CANONICAL_PROJECTION = "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378140 +b=6356750 +x_0=0 +y_0=0 +units=km"

# The instant a listing would use for "the provider does not say when".
EPOCH = dt.datetime(1970, 1, 1, tzinfo=dt.timezone.utc)

REPOSITORY = os.path.normpath(os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".."))


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--out", required=True, help="payload to write")
    parser.add_argument("--expected", help="write the values a reader must reach")
    parser.add_argument("--forecast", help="real KNMI nowcast file instead of the fixture")
    parser.add_argument("--accumulation", help="its exact-time accumulation, the domain mask")
    parser.add_argument("--compare", metavar="PAYLOAD",
                        help="after writing, check the body against another payload of the same forecast")
    parser.add_argument("--revisions", default=os.path.join(REPOSITORY, "testdata", "knmi", "domain-mask-revisions.json"),
                        help="the provider's revision listing, whose records the payload restates")
    arguments = parser.parse_args()

    if bool(arguments.forecast) != bool(arguments.accumulation):
        parser.error("--forecast and --accumulation belong together")
    forecast = (synthetic() if not arguments.forecast
                else from_knmi(arguments.forecast, arguments.accumulation, arguments.revisions))
    payload, metadata, body = encode(forecast)
    with open(arguments.out, "wb") as handle:
        handle.write(payload)
    print(f"{arguments.out}: {len(payload)} bytes, sha256 {hashlib.sha256(payload).hexdigest()}")
    if arguments.expected:
        with open(arguments.expected, "w") as handle:
            json.dump(expected(forecast, metadata), handle, indent=1, sort_keys=True)
            handle.write("\n")
        print(f"{arguments.expected}: {len(expected(forecast, metadata)['samples'])} samples")
    if arguments.compare:
        with open(arguments.compare, "rb") as handle:
            other = handle.read()
        want = body_of(other)
        print(f"{arguments.compare}: body sha256 {hashlib.sha256(want).hexdigest()}")
        if want != body:
            print("the two implementations disagree about the samples")
            return 1
        print("identical samples: the same cells, the same codes, the same mask")
    return 0


if __name__ == "__main__":
    sys.exit(main())
