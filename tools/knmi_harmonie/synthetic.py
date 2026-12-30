#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Writes a synthetic stand-in for a KNMI HARMONIE parameter file, with h5py.

Nothing here is KNMI data. The Go reader in `internal/provider/knmi/harmonie.go`
has to refuse files that are *nearly* this product — a different parameter, the
axes wired the other way round, a step that is not an hour — and the only way to
test a refusal offline is a file that fails in exactly that one way. A real KNMI
file cannot be committed (`testdata/knmi/harmonie/PROVENANCE.md`), and a file this
repository's own reader wrote would prove nothing about a reader that disagrees
with it. So the fixture and its broken siblings are written by h5py, which shares
no code with the Go reader, and every value they were written with is committed
beside them in a JSON sidecar the Go test reads back.

Run it from the checkout root, with the flake's Python, which carries h5py:

    nix develop
    python3 tools/knmi_harmonie/synthetic.py --out testdata/knmi/harmonie

That writes `synthetic-<run>.nc`, the sidecar `synthetic-<run>.json`, and one
`synthetic-<run>-<defect>.nc` per refusal the Go reader is tested against. It is
deterministic, and it checks that before writing anything: a fixture whose bytes
wander from run to run leaves the digests recorded in the sidecar quietly stale.

What the fixture states, and why each choice was made:

  * The real product's wiring, copied from the feasibility record
    (`docs/feasibility/knmi-longer-range-forecast.md`): one four-dimensional
    float32 field `(time, gl, latitude, longitude)` on 60 hourly valid times,
    `time` and `forecast_reference_time` in seconds since the Unix epoch with
    calendar `proleptic_gregorian`, one level named by `level_dimension_name`, a
    `latitude_longitude` grid mapping on the sphere of 6371229 m the product
    declares, `_Netcdf4Dimid` on every axis, and the parameter under its real
    name so no reader can special-case a fixture.
  * Sixty steps, not a handful. The rule the reader enforces is that sixty labels
    tile the horizon at exactly one hour from the run, so the fixture carries
    sixty labels and the rule is exercised rather than described.
  * A 5 x 6 grid rather than the product's 390 x 390. Rows and columns differ on
    purpose: on a non-square grid a field whose latitude dimension is attached to
    longitude cannot be indexed at all, so a reader that ignored the axis wiring
    fails loudly here instead of reading a square grid transposed and summarizing
    itself into agreement.
  * Depths at a quarter of a millimetre, which a float32 holds exactly, so the
    sidecar's numbers are the stored bytes and not a rounding argument. One cell
    of the first step is left as the declared fill value and one holds a value
    that is not a number: both have to come back as "no value" rather than as a
    depth, which is the rule the record established for this product.
"""

import argparse
import datetime as dt
import hashlib
import json
import math
import os
import tempfile

import h5py
import numpy as np

SCHEMA = "rainvector-harmonie-synthetic/v1"

RUN = "20260405T06"
REFERENCE = dt.datetime(2026, 4, 5, 6, tzinfo=dt.timezone.utc)
STEPS = 60
INTERVAL = dt.timedelta(hours=1)
ROWS, COLUMNS = 5, 6

DATASET, VERSION = "uwcw-ha-det-nl-s1", "1.0"
VARIABLE = "total-precipitation-accumulation-01h-gl"

# A regular lat-lon lattice of whole degrees. Whole numbers are exact in a
# float64, so the sidecar states the axis the file holds rather than a decimal
# approximation of it, and the step the reader has to state is exactly 1 and 2
# degrees. The real product's spacing is finer (0.018 by 0.029 degrees) and just
# as regular; what matters here is that the fixture's is regular, because the
# reader refuses an axis that is not.
LATITUDES = [49.0, 50.0, 51.0, 52.0, 53.0]
LONGITUDES = [0.0, 2.0, 4.0, 6.0, 8.0, 10.0]
EARTH_RADIUS = 6371229.0
# The real files end this string with the inert +no_defs flag that GDAL writes, so the
# fixture does too: a reader that refused a flag it did not recognise would pass here
# and refuse the product (testdata/knmi/harmonie/*.harmonie.json).
PROJ4_PARAMS = "+proj=longlat +a=%s +e=0 +no_defs" % ("%.1f" % EARTH_RADIUS)

EPOCH = dt.datetime(1970, 1, 1, tzinfo=dt.timezone.utc)
TIME_UNITS = "seconds since 1970-01-01T00:00:00+00:00"

MODEL_VERSION = "ha-synthetic"
INSTITUTION = "RainVector (not KNMI)"
SOURCE = "synthetic"
TITLE = "RainVector synthetic fixture; not a KNMI product"
CONVENTIONS = "CF-1.9"
TIME_FORMAT = "%Y-%m-%dT%H"
FORECAST_RUN = "2026-04-05T06"

AXES = ("time", "gl", "latitude", "longitude")

# One entry per refusal the Go reader is tested against, and the sentence the
# reader owes when it refuses: the defect, and what it found. The test reads
# these from the sidecar and asserts that opening really does say so, so a
# reader that refused for the wrong reason would notice nothing here — it would
# simply be caught naming something else.
DEFECTS = {
    "wrong-variable": {
        "states": "names its parameter total-precipitation-rate-gl, which is another "
                  "parameter of the same run, not the accumulation this reader reads",
        "refusal": r"no four-dimensional float32 variable .*total-precipitation-accumulation-01h-gl",
    },
    "swapped-axes": {
        "states": "numbers latitude and longitude the other way round, so its shape "
                  "would put its rows against longitudes",
        "refusal": r"attaches dimension 2 to longitude",
    },
    "two-hour-window": {
        "states": "states time_window 02h, so a step is two hours and sixty of them "
                  "would reach twice the horizon the run labels",
        "refusal": r"time_window .*02h.*not the one hour",
    },
    "blank-model-version": {
        "states": "states an empty model_version, so the cycle the numbers came from "
                  "is written down nowhere in the file or out of it",
        "refusal": r"states a blank model_version",
    },
    "wrong-units": {
        "states": "states its parameter's units as kg m-2 rather than mm, which is a "
                  "different claim about the same numbers, and the only depth unit this "
                  "reader's conversion to a rate was verified against",
        "refusal": r"states units .*kg m-2.*not the millimetres",
    },
    "duplicated-valid-time": {
        "states": "labels the eighth step with the seventh step's valid time, so the "
                  "steps no longer tile the horizon at one hour",
        "refusal": r"step 7 of .* is valid .*no later than the step before it",
    },
}


def iso(at):
    return at.astimezone(dt.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def cell(step, row, column):
    """The millimetres the fixture stores in one cell, as the float32 it writes.

    Three cases, each there to be read back: the first corner of the first step is
    left unfilled, one cell of step 6 holds something that is not a number, and
    everything else is a quarter of a millimetre times a whole number by a rule
    with no symmetry between rows, columns and steps — so a reading that
    transposed or off-by-one'd an axis could not summarize itself into agreement.
    """
    if step == 0 and row == 0 and column == 0:
        return np.float32("nan")
    if (step + row + column) % 41 == 0:
        return np.float32("nan")
    if step == 5 and row == ROWS - 1 and column == COLUMNS - 1:
        return np.float32("inf")
    return np.float32(0.25 * ((13 * step + 7 * row + 5 * column + 3) % 64))


def field():
    out = np.empty((STEPS, 1, ROWS, COLUMNS), dtype=np.float32)
    for step in range(STEPS):
        for row in range(ROWS):
            for column in range(COLUMNS):
                out[step, 0, row, column] = cell(step, row, column)
    return out


def write(path, defect=None, length_size=8):
    """Writes one fixture, optionally breaking exactly one thing about it."""
    valid = [REFERENCE + (index + 1) * INTERVAL for index in range(STEPS)]
    if defect == "duplicated-valid-time":
        valid[7] = valid[6]

    if length_size == 8:
        file = h5py.File(path, "w", track_order=False)
    else:
        creation = h5py.h5p.create(h5py.h5p.FILE_CREATE)
        creation.set_sizes(8, length_size)
        file_id = h5py.h5f.create(os.fsencode(path), h5py.h5f.ACC_TRUNC, fcpl=creation)
        file = h5py.File(file_id)
    with file as handle:
        # The product's own globals, with the two that would mislead a reader of
        # this file — who made it, and what it is — stating what is true of a
        # fixture: nobody at KNMI made it, and it is a fixture.
        handle.attrs["institution"] = INSTITUTION
        handle.attrs["source"] = SOURCE
        handle.attrs["model_version"] = "" if defect == "blank-model-version" else MODEL_VERSION
        handle.attrs["title"] = TITLE
        handle.attrs["conventions"] = CONVENTIONS
        handle.attrs["forecast_run"] = FORECAST_RUN
        handle.attrs["time_fmt"] = TIME_FORMAT
        # _NCProperties names the software that wrote the file, which is the one
        # attribute the reader insists on because it is the only provenance the
        # bytes themselves carry. It says h5py because h5py wrote it, and says
        # synthetic because that is what it is.
        handle.attrs["_NCProperties"] = ("version=1,h5py=" + h5py.version.version +
                                        ",synthetic=1")

        scales = {}
        for position, name in enumerate(AXES):
            values = {
                "time": np.array([(at - EPOCH).total_seconds() for at in valid], dtype="i8"),
                "gl": np.array([0], dtype="i8"),
                "latitude": np.array(LATITUDES, dtype="f8"),
                "longitude": np.array(LONGITUDES, dtype="f8"),
            }[name]
            dataset = handle.create_dataset(name, data=values, track_times=False)
            dataset.make_scale(name)
            # Written as the product writes it: netCDF-4 numbers its dimensions, and
            # a reader that wants to know which axis a shape runs by reads the ids
            # rather than assuming the order the names were mentioned in.
            dataset.attrs["_Netcdf4Dimid"] = np.int32(position)
            dataset.attrs["standard_name"] = {
                "time": "time", "gl": "ground_level",
                "latitude": "latitude", "longitude": "longitude",
            }[name]
            if name == "time":
                dataset.attrs["units"] = TIME_UNITS
                dataset.attrs["calendar"] = "proleptic_gregorian"
                dataset.attrs["axis"] = "T"
                dataset.attrs["long_name"] = "time"
            elif name == "gl":
                dataset.attrs["units"] = "1"
                dataset.attrs["axis"] = "Z"
                dataset.attrs["long_name"] = "ground level"
            else:
                dataset.attrs["units"] = ("degrees_north" if name == "latitude" else "degrees_east")
                dataset.attrs["axis"] = "Y" if name == "latitude" else "X"
                dataset.attrs["long_name"] = name
            scales[name] = dataset

        reference = handle.create_dataset("forecast_reference_time",
                                         data=np.array([(REFERENCE - EPOCH).total_seconds()], dtype="i8"),
                                         track_times=False)
        reference.attrs["standard_name"] = "forecast_reference_time"
        reference.attrs["units"] = TIME_UNITS
        reference.attrs["calendar"] = "proleptic_gregorian"
        reference.attrs["long_name"] = "Reference time of model run"

        mapping = handle.create_group("latitude_longitude")
        mapping.attrs["grid_mapping_name"] = "latitude_longitude"
        mapping.attrs["earth_radius"] = np.float64(EARTH_RADIUS)
        # The sphere the product's own grid mapping declares. The record notes two
        # Earths in play — the file's sphere and the catalogue's EPSG:4326 — which is
        # why a reader reads the radius from here rather than assuming one.
        mapping.attrs["proj4_params"] = PROJ4_PARAMS

        name = VARIABLE if defect != "wrong-variable" else "total-precipitation-rate-gl"
        parameter = handle.create_dataset(name, data=field(), chunks=(1, 1, ROWS, COLUMNS),
                                         compression="gzip", compression_opts=1,
                                         track_times=False)
        # The product's own short label, stated here as a synthetic one: the reader
        # records it verbatim, so the fixture has to carry one too.
        parameter.attrs["short_name"] = "tp_acc1_gl_synthetic"
        parameter.attrs["standard_name"] = "precipitation_amount"
        parameter.attrs["long_name"] = "Total precipitation (accumulation past 01 hr) at ground level"
        parameter.attrs["units"] = "kg m-2" if defect == "wrong-units" else "mm"
        parameter.attrs["time_window"] = "02h" if defect == "two-hour-window" else "01h"
        parameter.attrs["cell_methods"] = "time: sum"
        # No `coordinates`, `time`, `valid_time` or `bounds` attribute, because the
        # product writes none: a reader that went looking for CF coordinate metadata
        # on the variable would find nothing and would be wrong to proceed quietly
        # (docs/feasibility/knmi-longer-range-forecast.md, "Axes named as the file
        # names them").
        parameter.attrs["level_dimension_name"] = "gl"
        parameter.attrs["grid_mapping"] = "latitude_longitude"
        parameter.attrs["_FillValue"] = np.float32("nan")
        attached = ("time", "gl", "longitude", "latitude") if defect == "swapped-links" else AXES
        for position, axis in enumerate(attached):
            parameter.dims[position].attach_scale(scales[axis])
        if defect == "swapped-axes":
            # Only the ids move: the shape stays (time, gl, 5 rows, 6 columns), which
            # is the point. A reader that indexed the shape by the names rather than
            # the ids would go looking for 6 rows of 5.
            scales["latitude"].attrs["_Netcdf4Dimid"] = np.int32(3)
            scales["longitude"].attrs["_Netcdf4Dimid"] = np.int32(2)

    return valid


def record(valid):
    """The sidecar: what every byte of the fixture was written to say."""
    values = [[[None if not math.isfinite(float(cell(step, row, column)))
                          else float(cell(step, row, column))
                for column in range(COLUMNS)] for row in range(ROWS)]
               for step in range(STEPS)]
    return {
        "schema": SCHEMA,
        # Stated first because it is the fact a reader of this directory most needs.
        "synthetic": True,
        "notKNMI": "Written by h5py on a development machine. No value here was "
                   "published by KNMI, and none of these files may be attributed to it.",
        "generator": "python3 tools/knmi_harmonie/synthetic.py --out testdata/knmi/harmonie",
        "cellRule": "0.25 * ((13*step + 7*row + 5*column + 3) mod 64) millimetres, except "
                    "NaN at (0,0,0) and wherever (step+row+column) mod 41 is 0, and +inf "
                    "at (5,4,5)",
        "file": {"name": f"synthetic-{RUN}.nc"},
        "dataset": DATASET,
        "datasetVersion": VERSION,
        "producer": "h5py " + h5py.version.version,
        "referenceTime": iso(REFERENCE),
        "forecastRun": FORECAST_RUN,
        "timeFormat": TIME_FORMAT,
        "modelVersion": MODEL_VERSION,
        "institution": INSTITUTION,
        "source": SOURCE,
        "title": TITLE,
        "conventions": CONVENTIONS,
        "variable": {
            "name": VARIABLE,
            "shortName": "tp_acc1_gl_synthetic",
            "standardName": "precipitation_amount",
            "longName": "Total precipitation (accumulation past 01 hr) at ground level",
            "units": "mm",
            "timeWindow": "01h",
            "levelDimension": "gl",
            "levelStandardName": "ground_level",
            "fillValue": "NaN",
            "shape": [STEPS, 1, ROWS, COLUMNS],
            "dimensionOrder": list(AXES),
        },
        "interval": "1h",
        "steps": STEPS,
        "validTimes": [iso(at) for at in valid],
        "stepCovers": "the hour ending at the valid time: [valid - 1h, valid)",
        "axes": {
            "validTime": {"name": "time", "units": TIME_UNITS, "calendar": "proleptic_gregorian"},
            "referenceTime": {"name": "forecast_reference_time", "units": TIME_UNITS},
            "bounds": None,
        },
        "grid": {
            "rows": ROWS,
            "columns": COLUMNS,
            "latitude": {"name": "latitude", "units": "degrees_north",
                         "values": LATITUDES, "step": 1.0},
            "longitude": {"name": "longitude", "units": "degrees_east",
                          "values": LONGITUDES, "step": 2.0},
            "gridMapping": {"name": "latitude_longitude", "gridMappingName": "latitude_longitude",
                            "proj4Params": PROJ4_PARAMS, "earthRadiusMetres": EARTH_RADIUS},
        },
        # The cells the reader has to report as holding nothing, for the two
        # different reasons the rule covers. Listed so the test can prove both are
        # really in the file rather than passing because neither case occurs.
        "unfilledCells": [{"step": step, "row": row, "column": column}
                          for step in range(STEPS) for row in range(ROWS) for column in range(COLUMNS)
                          if math.isnan(float(cell(step, row, column)))],
        "nonFiniteCells": [{"step": step, "row": row, "column": column, "stored": "inf"}
                           for step in range(STEPS) for row in range(ROWS) for column in range(COLUMNS)
                           if math.isinf(float(cell(step, row, column)))],
        # Every cell, step by step, row by row, as the millimetres the stored
        # float32 means. A null is a cell that holds no value.
        "values": values,
        "variants": [],
    }


def digest(path):
    with open(path, "rb") as raw:
        return hashlib.sha256(raw.read()).hexdigest()


def build(directory):
    """Writes every file into a directory and returns the names written."""
    valid = write(os.path.join(directory, f"synthetic-{RUN}.nc"))
    written = [f"synthetic-{RUN}.nc"]
    for defect in DEFECTS:
        name = f"synthetic-{RUN}-{defect}.nc"
        write(os.path.join(directory, name), defect)
        written.append(name)
    return valid, written


def main():
    global RUN, REFERENCE, FORECAST_RUN  # noqa: PLW0603 - the names above are the run.
    global COLUMNS, LONGITUDES
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--out", default="testdata/knmi/harmonie",
                        help="Where to write the fixture, its variants and its sidecar.")
    parser.add_argument("--reference", default=None,
                        help="The model cycle to write, as an ISO instant. A second cycle buys a "
                             "fixture whose hours overlap another product's, which is what a test "
                             "that has both products answer the same trip needs.")
    parser.add_argument("--square-links", action="store_true",
                        help="Write a square pair with matching and swapped dimension references.")
    arguments = parser.parse_args()

    if arguments.reference is not None:
        REFERENCE = dt.datetime.fromisoformat(arguments.reference)
        if REFERENCE.tzinfo is None:
            REFERENCE = REFERENCE.replace(tzinfo=dt.timezone.utc)
        RUN = REFERENCE.strftime("%Y%m%dT%H")
        FORECAST_RUN = REFERENCE.strftime("%Y-%m-%dT%H")

    if arguments.square_links:
        COLUMNS = ROWS
        LONGITUDES = LONGITUDES[:ROWS]
        os.makedirs(arguments.out, exist_ok=True)
        for suffix, defect, length_size in (("square", None, 8),
                                            ("square-swapped-links", "swapped-links", 8),
                                            ("square-length4", None, 4)):
            write(os.path.join(arguments.out, f"synthetic-{RUN}-{suffix}.nc"), defect, length_size)
        return

    # Two builds into two temporary directories. A fixture whose bytes differ
    # between runs cannot carry digests anyone can check later, so the choice is
    # between refusing here and committing a fixture that quietly goes stale.
    with tempfile.TemporaryDirectory() as first, tempfile.TemporaryDirectory() as second:
        valid, written = build(first)
        build(second)
        for name in written:
            left, right = digest(os.path.join(first, name)), digest(os.path.join(second, name))
            if left != right:
                raise SystemExit(f"{name} is not reproducible: {left[:12]} against {right[:12]}; "
                                 "a fixture whose bytes wander cannot carry recorded digests")

        os.makedirs(arguments.out, exist_ok=True)
        stated = record(valid)
        for name in written:
            with open(os.path.join(first, name), "rb") as raw:
                blob = raw.read()
            with open(os.path.join(arguments.out, name), "wb") as out:
                out.write(blob)
            entry = {"file": name, "bytes": len(blob), "sha256": hashlib.sha256(blob).hexdigest()}
            if name == f"synthetic-{RUN}.nc":
                stated["file"].update(entry)
            else:
                defect = name[len(f"synthetic-{RUN}-"):-len(".nc")]
                entry["defect"] = DEFECTS[defect]["states"]
                entry["refusal"] = DEFECTS[defect]["refusal"]
                stated["variants"].append(entry)
        sidecar = os.path.join(arguments.out, f"synthetic-{RUN}.json")
        with open(sidecar, "w") as out:
            json.dump(stated, out, indent=1, sort_keys=True)
            out.write("\n")
        print(f"{os.path.join(arguments.out, written[0])}: {stated['file']['bytes']} bytes, "
              f"{stated['file']['sha256'][:12]}…; {len(written) - 1} broken siblings; {sidecar}")


if __name__ == "__main__":
    main()
