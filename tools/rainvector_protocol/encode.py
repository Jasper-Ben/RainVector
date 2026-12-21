#!/usr/bin/env python3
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


def from_knmi(forecast_path: str, accumulation_path: str) -> dict:
    """A real pair, read with h5py alone: the same rule Go applies, implemented here."""
    forecast = read_product(forecast_path)
    observation = read_product(accumulation_path)
    if forecast["grid"]["rows"] != observation["grid"]["rows"] or \
            forecast["grid"]["columns"] != observation["grid"]["columns"]:
        raise SystemExit("the accumulation is on a different grid than the forecast")
    if len(observation["steps"]) != 1:
        raise SystemExit("the accumulation is not the single five-minute period ending at the forecast")

    measured = observation["steps"][0]["codes"]
    # The mask: a cell the accumulation put out of image is one the composite
    # never measured, whatever the forecast stores there (ADR 0008).
    # A cell is excluded when the accumulation holds either of its two
    # "nothing measured here" codes: out of image, or the product's missing
    # value. Both mean the composite never saw the cell.
    excluded = {observation["outOfImage"], observation["missing"]}
    forecast["covered"] = [[0 if value in excluded else 1 for value in row] for row in measured]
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
            source("forecast", "radar_forecast", "2.0", forecast_path),
            source("domain-mask", "nl_rdr_data_rtcor_5m", "1.0", accumulation_path),
        ],
        "transformations": [
            "accumulation depths divided by the forecast interval to interval-average rates",
            "cells the domain mask excludes marked unknown",
            "the domain mask taken from the five-minute accumulation ending at the reference time",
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
            missing = int(calibration["calibration_missing_data"][0])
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
        "steps": steps,
        "grid": grid,
        "outOfImage": out_of_image,
        "missing": missing,
    }


IMAGE_NAME = __import__("re").compile(r"image\d+$")
PRECIP_PARAMETERS = ("PRECIP_[MM]", "ACCUMULATION_[MM]")


def source(role: str, dataset: str, version: str, path: str) -> dict:
    import os  # noqa: PLC0415

    digest = hashlib.sha256()
    with open(path, "rb") as handle:
        for block in iter(lambda: handle.read(1 << 20), b""):
            digest.update(block)
    # The format names whole seconds, and a file's mtime does not.
    # What a published payload must state here is the provider's own listing,
    # which this script has no business inventing; the file's mtime stands in so
    # the header is complete, and only the body matters for --compare.
    stamp = utc(dt.datetime.fromtimestamp(int(os.path.getmtime(path)), dt.timezone.utc))
    return {
        "bytes": os.path.getsize(path),
        "created": stamp,
        "dataset": dataset,
        "datasetVersion": version,
        "file": os.path.basename(path),
        "lastModified": stamp,
        "role": role,
        "sha256": digest.hexdigest(),
    }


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


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--out", required=True, help="payload to write")
    parser.add_argument("--expected", help="write the values a reader must reach")
    parser.add_argument("--forecast", help="real KNMI nowcast file instead of the fixture")
    parser.add_argument("--accumulation", help="its exact-time accumulation, the domain mask")
    parser.add_argument("--compare", metavar="PAYLOAD",
                        help="after writing, check the body against another payload of the same forecast")
    arguments = parser.parse_args()

    if bool(arguments.forecast) != bool(arguments.accumulation):
        parser.error("--forecast and --accumulation belong together")
    forecast = (synthetic() if not arguments.forecast
                else from_knmi(arguments.forecast, arguments.accumulation))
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
