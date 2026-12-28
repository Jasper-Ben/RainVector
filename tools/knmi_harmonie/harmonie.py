#!/usr/bin/env python3
"""The independent reader of the KNMI HARMONIE Dutch-domain parameter files.

Issue Jasper-Ben/RainVector#47 asks whether this product can be RainVector's
longer-range forecast: what variable it holds, which hour each step covers, what its
grid is in degrees and in metres, and what it weighs. This program answers those
with h5py and PROJ, deliberately without reusing any RainVector code, so that
`go run ./cmd/rvfeas harmonie --reference` is a comparison of two implementations
rather than a restatement of one.

Run it with the flake's Python, which carries h5py, numpy and pyproj:

    nix develop
    python3 tools/knmi_harmonie/harmonie.py contract \
        --file /tmp/uwcw-ha-det-nl-2km_20281228T09_total-precipitation-accumulation-01h-gl.nc \
        --out /tmp/20261228T09.json
    python3 tools/knmi_harmonie/harmonie.py semantics \
        --accumulation /tmp/…_total-precipitation-accumulation-01h-gl.nc \
        --rate /tmp/…_total-precipitation-rate-gl.nc \
        --rainfall /tmp/…_rainfall-accumulation-01h-gl.nc \
        --solid /tmp/…_solid-precipitation-accumulation-01h-gl.nc \
        --out /tmp/semantics.json

The contract it writes is `rainvector-harmonie-contract/v2`, whose shape is defined
by `harmonieContract` in cmd/rvfeas/harmonie.go. Both sides state the same facts and
refuse the same files: the same CF time form, the same evenly-spaced test on the
coordinate axes, the same missing-value rule, the same digest of every stored value,
and the same probe cells.

What the product says about itself, and what this reader therefore does:
  * `time` is the CF time dimension scale holding the 60 valid times, in seconds
    since the Unix epoch, calendar proleptic_gregorian.
  * `forecast_reference_time` is the scalar the run is named by. Neither of those is
    referenced by an attribute on the variable, so they are found by their CF names
    and then checked against the standard names they claim.
  * the level axis is the variable named by `level_dimension_name`, which is `gl`,
    the ground level; `latitude` and `longitude` are the coordinate dimension scales.
  * the grid mapping is `latitude_longitude`, a sphere of radius 6371229 m, while the
    catalogue names EPSG:4326 — so the metres reported here are measured on the
    sphere the file itself declares, by PROJ's geodesic routines.
"""

import argparse
import datetime as dt
import hashlib
import io
import json
import math
import re
import zlib
from pathlib import Path, PurePosixPath

import h5py
import numpy as np
import pyproj

SCHEMA = "rainvector-harmonie-contract/v2"

# The one CF time form this reader accepts. A different epoch or calendar would
# shift every timestamp in a file while leaving the intervals inside it looking
# right, which is the kind of wrong a reader must refuse rather than produce quietly.
CF_UNIT_SECONDS = "seconds since "
CF_EPOCH = "1970-01-01T00:00:00+00:00"
CF_CALENDAR = "proleptic_gregorian"

# The relative tolerance with which an axis is called evenly spaced: far tighter than
# any rounding in a generated axis, far looser than exact equality of floats that
# came from a decimal file. Both readers state the same number.
EVEN_TOLERANCE = 1e-6

# The probe set, identical in both readers: nine fixed places on the grid at every
# twelfth step, and the first cells of the first step that hold water.
PROBE_STRIDE = 12
PROBE_WET_CELLS = 6

WET_SAMPLE = 0.05  # mm/h, the rate a lagged correlation counts as wet
REFERENCE_PRODUCER = "h5py-and-pyproj"
MAX_INPUT_BYTES = 256 << 20  # the same ceiling the Go probe enforces

DEFAULT_PROVIDER = "KNMI"
DEFAULT_DATASET = "uwcw-ha-det-nl-s1"
DEFAULT_DATASET_VERSION = "1.0"


def text(value):
    """An attribute as the string it holds, however the file stored it.

    Fixed-length byte strings come back from h5py as numpy bytes rather than str, and
    `str()` of one of those is its repr: an attribute read that way looks like a fact
    that happens to begin with "np.bytes_".
    """
    if isinstance(value, bytes):
        return value.decode("utf-8", "replace")
    if isinstance(value, np.ndarray):
        if value.dtype.kind in "SU":
            return "".join(text(item) for item in value.reshape(-1))
        flat = value.reshape(-1)
        if flat.size == 1:
            return text(flat[0])
        return "".join(text(item) for item in flat)
    if isinstance(value, np.generic):
        return text(value.item())
    return value if isinstance(value, str) else str(value)


def iso(instant):
    """An instant as the contract states it."""
    return instant.astimezone(dt.timezone.utc).isoformat().replace("+00:00", "Z")


def cf_epoch(handle, name):
    """The epoch a CF units string names, refusing anything but seconds since the
    Unix epoch and any calendar but the one verified."""
    units = text(handle[name].attrs["units"])
    if not units.startswith(CF_UNIT_SECONDS):
        raise SystemExit(f"{name}: units {units!r} are not {CF_UNIT_SECONDS + CF_EPOCH!r}, "
                         "the only time form verified for this product")
    try:
        epoch = dt.datetime.fromisoformat(units[len(CF_UNIT_SECONDS):])
    except ValueError as failure:
        raise SystemExit(f"{name}: units {units!r} name an epoch this reader cannot parse: {failure}")
    if epoch != dt.datetime.fromisoformat(CF_EPOCH):
        raise SystemExit(f"{name}: units {units!r} name an epoch other than the Unix epoch, "
                         "so every timestamp in the file would shift")
    calendar = text(handle[name].attrs.get("calendar", CF_CALENDAR))
    if calendar != CF_CALENDAR:
        raise SystemExit(f"{name}: states the calendar {calendar!r}, which this reader has not verified")
    return epoch, units


def values_of(handle, name):
    """One variable's values as doubles, widening whatever type it stores."""
    stored = handle[name][...]
    try:
        return np.asarray(stored, dtype=np.float64).reshape(-1)
    except (TypeError, ValueError) as failure:
        raise SystemExit(f"{name} came back as {getattr(stored, 'dtype', type(stored))}, want numbers") from failure


def require_standard_name(handle, name, standard):
    claim = text(handle[name].attrs["standard_name"])
    if claim != standard:
        raise SystemExit(f"{name} claims the standard name {claim!r}, not {standard!r}")


def spacing(values):
    """The step of an axis, and whether every increment is that step."""
    step = float(values[1] - values[0])
    if step <= 0:
        return step, False
    return step, bool(np.max(np.abs(np.diff(values) - step)) <= abs(step) * EVEN_TOLERANCE)


def coordinate(handle, name, standard):
    """One coordinate axis: a dimension scale carrying a coordinate of CF standard
    name `standard`. The parameter carries no `coordinates` attribute, so the axis is
    found by name and then checked against the name it claims — a file wired
    differently fails here rather than having its grid relocated."""
    require_standard_name(handle, name, standard)
    units = text(handle[name].attrs["units"])
    if not units.startswith("degrees"):
        raise SystemExit(f"the coordinate {name} states units {units!r}, which is neither a latitude nor a longitude")
    axis = np.asarray(handle[name][...], dtype=np.float64).reshape(-1)
    if axis.size < 2:
        raise SystemExit(f"the coordinate {name} holds {axis.size} values, too few to measure a spacing from")
    step, even = spacing(axis)
    if not even:
        raise SystemExit(f"{name} is not evenly spaced, so one cell size cannot describe it")
    if step <= 0:
        raise SystemExit(f"{name} does not increase: it steps by {step}")
    return axis, units, step


def find_variable(handle, wanted):
    """The parameter to read: the file's four-dimensional float32 field.

    A file holding more than one would make the answer depend on dictionary order,
    which is a coin toss, so the caller has to name the variable.
    """
    candidates = []
    for name in sorted(handle.keys()):
        item = handle[name]
        if not isinstance(item, h5py.Dataset) or item.ndim != 4:
            continue
        stored = np.dtype(item.dtype)
        if stored.kind != "f" or stored.itemsize != 4:
            continue
        candidates.append(name)
    if wanted:
        if wanted not in candidates:
            listed = ", ".join(candidates) if candidates else "none"
            raise SystemExit(f"the file holds no four-dimensional float32 variable {wanted!r}; it holds {listed}")
        return wanted
    if not candidates:
        raise SystemExit("the file holds no four-dimensional float32 field, which is what a HARMONIE parameter is")
    if len(candidates) > 1:
        raise SystemExit(f"the file holds {len(candidates)} four-dimensional float32 fields "
                         f"({', '.join(candidates)}); name the one to read with --variable")
    return candidates[0]


def fill_value(field):
    """The value the file says means "no data", refusing a numeric one.

    Mapping a declared number to a missing cell is a product decision that has not
    been verified; the NaN convention has, across every file measured.
    """
    held = field.attrs.get("_FillValue")
    if held is None:
        return math.nan
    declared = float(np.asarray(held, dtype=np.float64).reshape(-1)[0])
    if not math.isnan(declared):
        raise SystemExit(f"the variable declares the numeric fill value {declared}, "
                         "and only the NaN convention has been verified for this product")
    return math.nan


def geodesy(proj):
    """The sphere the file measures its own grid on, and PROJ's way around it.

    Refusing a missing or absurd radius is the point: a metre measurement taken with
    a guessed radius looks exactly like one taken with the right one.
    """
    match = re.search(r"\+a=([0-9.]+)", proj)
    if match is None:
        raise SystemExit(f"the grid mapping states no +a= radius, so its metres cannot be checked: {proj!r}")
    radius = float(match.group(1))
    if not 6e6 < radius < 7e6:
        raise SystemExit(f"the grid mapping states an Earth radius of {radius} m, which is not a planet")
    return radius, pyproj.Geod(a=radius, f=0)


def times(handle, name, epoch):
    """The instants one time variable states."""
    return [epoch + dt.timedelta(seconds=float(value)) for value in values_of(handle, name)]


def step_interval(time_window, name):
    """How long one step covers, from the variable's own `time_window`.

    The convention this product and its catalogue use is two digits and an h. A bare
    number, a negative one or a fraction is refused rather than multiplied into a
    window, because the window is what an answer says the water fell in.
    """
    lowered = str(time_window).lower()
    if lowered == "instant":
        return dt.timedelta(0)
    if not lowered.endswith("h") or len(lowered) < 2:
        raise SystemExit(f"{name} states the time_window {time_window!r}, which is not the "
                         f'"01h" form this product uses for an interval')
    try:
        hours = int(lowered[:-1])
    except ValueError:
        raise SystemExit(f"{name} states the time_window {time_window!r}, which is not the "
                         f'"01h" form this product uses for an interval')
    if hours <= 0:
        raise SystemExit(f"{name} states the time_window {time_window!r}, which is not a length of time")
    return dt.timedelta(hours=hours)


def check_tiling(valid_times, reference, interval, name):
    """Every step exactly one interval after the last, starting one interval on.

    Labels that merely increase are not enough: an accumulation stepping by half an
    hour would describe every hour twice, and one stepping by two would leave hours
    nobody covers.
    """
    if interval == dt.timedelta(0):
        return
    for index, at in enumerate(valid_times):
        expected = reference + (index + 1) * interval
        if at != expected:
            raise SystemExit(f"{name} step {index} is valid at {iso(at)}, which does not tile "
                             f"{interval} from the reference time {iso(reference)}")


def declared_fill(handle, name):
    """The fill value the file declares, as the file writes it."""
    try:
        value = handle[name].attrs["_FillValue"]
    except KeyError:
        return None
    if isinstance(value, np.ndarray):
        value = value.item() if value.size == 1 else value
    if isinstance(value, float) and math.isnan(value):
        return "NaN"
    return repr(value)


def attached_dimensions(handle, field, names):
    """The axes the field's own dimensions point at, in shape order.

    Sorting `_Netcdf4Dimid` values of named axes says which order those names would
    imply. It does not say that the field is attached to those axes. A square grid
    could hold its rows against longitude while every name still read correctly, and
    the numbers would be wrong in a way no summary would show. HDF5 answers the
    question directly, so this asks it.
    """
    try:
        listing = field.attrs["DIMENSION_LIST"]
    except KeyError:
        raise SystemExit("the field carries no DIMENSION_LIST, so which axis its dimensions are "
                         "cannot be read from the file")
    # Counted before anything is dereferenced: a field that listed three links for a
    # four-dimensional shape would otherwise pass a comparison of what was there and
    # be read with one axis left to whatever the reader happened to assume, and a
    # fourth entry would be a dimension nobody resolved at all.
    entries = np.atleast_1d(listing)
    if entries.size != len(names):
        raise SystemExit(f"the field lists {entries.size} dimension links for a shape this reader "
                         f"indexes by {len(names)} axes, so one axis is unaccounted for")
    attached, expected = [], []
    for position, entry in enumerate(entries):
        scales = np.atleast_1d(entry)
        if scales.size != 1:
            raise SystemExit(f"the field's dimension {position} is attached to {scales.size} "
                             "coordinate variables, and this reader reads one per dimension")
        # Compared as objects, not as names: the axis used to place the samples is a
        # particular dataset in this file, and a scale elsewhere in the tree with the
        # same basename would satisfy a name and not the reading.
        attached.append(handle[scales[0]].name)
        expected.append(handle[names[position]].name)
    if attached != expected:
        raise SystemExit(f"the field attaches its dimensions to {attached}, but this reader places its "
                         f"samples with {expected}; reading it would put values against the wrong axis")
    return [PurePosixPath(path).name for path in attached]


def contract(file, out, variable, provider, dataset, dataset_version):
    # The same ceiling the Go probe enforces: this reader is used on one parameter
    # file of this product, and something larger is a different product.
    # One handle, one read, and the ceiling applies to the bytes actually taken — a
    # size seen from a directory entry is a promise about a file that could still
    # change before it is read. h5py is handed the bytes that were hashed, so the
    # digest below and the values decoded below are readings of one and the same
    # sequence.
    with open(file, "rb") as source:
        raw = source.read(MAX_INPUT_BYTES + 1)
    if len(raw) > MAX_INPUT_BYTES:
        raise SystemExit(f"{file} holds more than the {MAX_INPUT_BYTES} bytes this reader will "
                         f"hold for one parameter file")
    with h5py.File(io.BytesIO(raw), "r") as handle:
        name = find_variable(handle, variable)
        field = handle[name]
        steps, levels, rows, columns = (int(side) for side in field.shape)
        if levels != 1:
            raise SystemExit(f"{name} holds {levels} levels, and this reader reads a parameter at the ground only")
        if rows < 2 or columns < 2:
            raise SystemExit(f"{name} is {rows} by {columns} cells, too small a grid to measure spacing and extent from")
        if steps * levels * rows * columns > 64 << 20:
            raise SystemExit(f"{name} holds {steps * levels * rows * columns} cells, far beyond this product")
        fill = fill_value(field)
        run_digest = hashlib.sha256()
        latitudes, latitude_units, latitude_step = coordinate(handle, "latitude", "latitude")
        longitudes, longitude_units, longitude_step = coordinate(handle, "longitude", "longitude")
        if len(latitudes) != rows or len(longitudes) != columns:
            raise SystemExit(f"{name} is {rows} by {columns} cells, but its axes hold "
                             f"{len(latitudes)} and {len(longitudes)} values")

        valid_name, reference_name = "time", "forecast_reference_time"
        require_standard_name(handle, valid_name, "time")
        require_standard_name(handle, reference_name, "forecast_reference_time")
        epoch, valid_units = cf_epoch(handle, valid_name)
        _, reference_units = cf_epoch(handle, reference_name)
        valid_times = times(handle, valid_name, epoch)
        reference_values = values_of(handle, reference_name)
        if reference_values.size != 1:
            raise SystemExit(f"{reference_name} holds {reference_values.size} values, not one reference time")
        reference = epoch + dt.timedelta(seconds=float(reference_values[0]))
        if len(valid_times) != steps:
            raise SystemExit(f"{name} has {steps} steps but its valid-time axis holds {len(valid_times)} values")
        leads = [(at - reference).total_seconds() / 60 for at in valid_times]
        if any(lead <= 0 for lead in leads):
            raise SystemExit("a valid time is not after the reference time, which is not a forecast")
        if any(lead > 240 * 60 for lead in leads):
            raise SystemExit("a valid time is further from the reference time than this product reaches")
        if any(after <= before for before, after in zip(leads, leads[1:])):
            raise SystemExit("the valid-time axis does not increase, so the steps would overlap")

        level_name = text(field.attrs["level_dimension_name"])
        if level_name not in handle:
            raise SystemExit(f"{name} puts its levels in {level_name}, which the file does not hold")
        level_shape = [int(side) for side in handle[level_name].shape]
        if level_shape != [levels]:
            raise SystemExit(f"{name} has {levels} levels but its level axis {level_name} has shape {level_shape}")
        level_standard = text(handle[level_name].attrs.get("standard_name", ""))

        bounds_name = text(field.attrs.get("bounds", ""))
        bounds_shape = [int(side) for side in handle[bounds_name].shape] if bounds_name in handle else []

        mapping_name = text(field.attrs["grid_mapping"])
        proj = text(handle[mapping_name].attrs["proj4_params"])
        radius, geod = geodesy(proj)
        # Geod.inv takes longitude first, which is the opposite of how this product,
        # and the contract, write a position.
        north_south = geod.inv(0, latitudes[0], 0, latitudes[1])[2]
        middle = (latitudes[0] + latitudes[-1]) / 2
        east_west = [{"latitude": float(at), "metres": float(geod.inv(longitudes[0], at, longitudes[1], at)[2])}
                     for at in (latitudes[0], middle, latitudes[-1])]
        domain_north_south = geod.inv(0, latitudes[0], 0, latitudes[-1])[2] / 1000
        domain_east_west = geod.inv(longitudes[0], middle, longitudes[-1], middle)[2] / 1000

        result = {
            "schema": SCHEMA,
            # Which reader wrote this. A comparison is between two programs or it is
            # nothing, and a contract has to say whose it is.
            "producer": REFERENCE_PRODUCER,
            "file": {"name": Path(file).name, "bytes": len(raw), "sha256": hashlib.sha256(raw).hexdigest(),
                     "source": {"provider": provider, "dataset": dataset, "datasetVersion": dataset_version}},
            "referenceTime": iso(reference),
            "globals": {
                "institution": text(handle.attrs["institution"]),
                "source": text(handle.attrs["source"]),
                "modelVersion": text(handle.attrs["model_version"]),
                "title": text(handle.attrs["title"]),
                "conventions": text(handle.attrs["conventions"]),
                "forecastRun": text(handle.attrs["forecast_run"]),
                "timeFormat": text(handle.attrs["time_fmt"]),
                "software": text(handle.attrs["_NCProperties"]),
            },
            "variable": {
                "name": name,
                # The dimension each of the variable's axes is attached to, in the
                # order the shape runs, which has to be the order this reader indexes
                # by: a file could attach the same four axes in another order and hold
                # the same numbers in another layout, and on a square grid no summary
                # would notice the rows were being read against longitudes.
                "dimensionOrder": attached_dimensions(handle, field,
                                                      [valid_name, level_name, "latitude", "longitude"]),
                # The claim is worth its proof: this reader has followed the links the
                # field itself carries, which the Go reader cannot do and so does not
                # claim — see `dimensionOrderProof` there.
                "dimensionOrderProof": "hdf5-dimension-list",
                "shortName": text(field.attrs["short_name"]),
                "standardName": text(field.attrs["standard_name"]),
                "longName": text(field.attrs["long_name"]),
                "units": text(field.attrs["units"]),
                "timeWindow": text(field.attrs["time_window"]),
                "levelDimension": level_name,
                # The attribute value, not a paraphrase: a file that declared a number
                # rather than NaN must not be recorded as if it declared NaN.
                "fillValue": declared_fill(handle, name),
                "shape": [steps, levels, rows, columns],
            },
            "grid": {
                "rows": rows, "columns": columns,
                "latitude": {"name": "latitude", "units": latitude_units, "first": float(latitudes[0]),
                              "last": float(latitudes[-1]), "step": float(latitude_step), "size": rows,
                              "even": True, "axis": [float(value) for value in latitudes]},
                "longitude": {"name": "longitude", "units": longitude_units, "first": float(longitudes[0]),
                               "last": float(longitudes[-1]), "step": float(longitude_step), "size": columns,
                               "even": True, "axis": [float(value) for value in longitudes]},
                "gridMapping": {"name": mapping_name,
                                "gridMappingName": text(handle[mapping_name].attrs["grid_mapping_name"]),
                                "proj4Params": proj, "earthRadiusMetres": radius},
                "cellMetres": {"northSouth": float(north_south), "eastWest": east_west},
                "domainKilometres": {"northSouth": float(domain_north_south),
                                     "eastWestAtCentre": float(domain_east_west)},
            },
            "axes": {
                "validTime": {"name": valid_name, "units": valid_units,
                              "calendar": text(handle[valid_name].attrs.get("calendar", CF_CALENDAR)),
                              "size": len(valid_times),
                              "min": iso(valid_times[0]), "max": iso(valid_times[-1]), "leads": leads,
                              "values": [iso(at) for at in valid_times]},
                "referenceTime": {"name": reference_name, "units": reference_units, "size": 1},
                "level": {"name": level_name, "standardName": level_standard, "size": levels},
                "bounds": {"name": bounds_name, "present": bounds_name in handle, "shape": bounds_shape},
            },
            "steps": [],
            "totals": {"cells": 0, "known": 0, "missing": 0, "zero": 0, "positive": 0, "sum": 0.0,
                    # Every stored value of every step in file order, missing cells
                    # included as stored: reading the field whole and step by step
                    # must reach the same number.
                    "digest": None},
            "probes": [],
        }

        # The window comes from the variable's own time_window, and the axis is then
        # checked against it: labels that merely increase could still overlap or
        # leave hours nobody covers.
        interval = step_interval(result["variable"]["timeWindow"], name)
        check_tiling(valid_times, reference, interval, name)
        for index in range(steps):
            values = field[index, 0]
            flat = values.ravel()
            # The digest covers every stored value in file order, missing cells
            # included as the pattern the file stores: one definition, so a digest
            # proves both sides looked at the same bytes and says nothing about what
            # a missing cell means. Sums are kept in double: a float32 accumulator
            # loses the last 1.8e-3 mm of a 75,000 mm hour.
            # A missing value is hashed as the canonical quiet NaN whatever bit
            # pattern the file carried: the payload of a NaN is not a measurement, and
            # two readers that disagreed about it would disagree about a digest for a
            # reason that says nothing about the weather. The Go reader does the same.
            encoded = np.ascontiguousarray(
                np.where(np.isnan(flat), np.float32("nan"), flat).astype("<f4")).tobytes()
            known = ~np.isnan(flat)
            step = {
                "index": index,
                "validTime": iso(valid_times[index]),
                "coversFrom": iso(valid_times[index] - interval),
                "coversTo": iso(valid_times[index]),
                "cells": int(flat.size),
                "known": int(known.sum()),
                "missing": int((~known).sum()),
                "zero": int(((flat == 0) & known).sum()),
                "positive": int(((flat > 0) & known).sum()),
                "min": float(np.min(flat[known])) if known.any() else None,
                "max": float(np.max(flat[known])) if known.any() else None,
                "sum": float(np.sum(flat[known], dtype=np.float64)),
                "digest": hashlib.sha256(encoded).hexdigest(),
                "crc32": zlib.crc32(encoded) & 0xFFFFFFFF,
            }
            result["steps"].append(step)
            for key in ("cells", "known", "missing", "zero", "positive"):
                result["totals"][key] += step[key]
            run_digest.update(encoded)
            result["totals"]["sum"] += step["sum"]
        result["totals"]["digest"] = run_digest.hexdigest()

        def probe(step, row, column):
            value = float(field[step, 0, row, column])
            result["probes"].append({
                "step": step, "row": row, "column": column,
                "latitude": float(latitudes[row]), "longitude": float(longitudes[column]),
                # A cell holding nothing is null: a bare NaN is not a JSON value, and
                # a contract that cannot be parsed cannot be compared.
                "value": None if math.isnan(value) else value,
            })

        for step in range(0, steps, PROBE_STRIDE):
            for row, column in [(0, 0), (0, columns - 1), (rows - 1, 0), (rows - 1, columns - 1),
                                 (rows // 2, 0), (rows // 2, columns - 1), (0, columns // 2),
                                 (rows - 1, columns // 2), (rows // 2, columns // 2)]:
                probe(step, row, column)
        found = 0
        for index, value in enumerate(field[0, 0].ravel()):
            if math.isnan(float(value)) or float(value) == 0:
                continue
            probe(0, index // columns, index % columns)
            found += 1
            if found == PROBE_WET_CELLS:
                break

    if out:
        Path(out).write_text(json.dumps(result, indent=1, allow_nan=False))
    print(f"{Path(file).name}: {result['variable']['shortName']} {result['variable']['units']} "
          f"({result['variable']['longName']}), {len(result['steps'])} steps of "
          f"{result['variable']['timeWindow']} from {result['referenceTime']}, "
          f"grid {rows}x{columns} at {latitude_step:.3f} x {longitude_step:.3f} degrees")
    print(f"  missing cells {result['totals']['missing']} of {result['totals']['cells']}; "
          f"zero {result['totals']['zero']}; positive {result['totals']['positive']}; "
          f"sum {result['totals']['sum']:.1f} mm")
    print(f"  cell {north_south:.0f} m N-S, {east_west[0]['metres']:.0f}..{east_west[-1]['metres']:.0f} m E-W "
          f"across the domain; domain {domain_north_south:.1f} x {domain_east_west:.1f} km")
    print(f"  {len(result['probes'])} probed cells; axes {valid_name}, {reference_name}, {level_name}")
    return result


def open_aligned(paths, expected):
    """Open several parameter files and prove they describe one run on one grid.

    Same-shaped arrays from different runs or grids line up perfectly by index and
    still mean two different things, so alignment is established before anything is
    compared, and the comparison is then made by valid time rather than by position.
    """
    handles = {role: h5py.File(path, "r") for role, path in paths.items()}
    try:
        opened = {}
        for role, handle in handles.items():
            name = find_variable(handle, None)
            field = handle[name]
            epoch, _ = cf_epoch(handle, "time")
            require_standard_name(handle, "time", "time")
            reference_values = values_of(handle, "forecast_reference_time")
            # The same two things the contract command refuses a file without: the
            # field's own dimension links, so a square grid cannot have its rows
            # attached to longitude and be scored cell for cell against the wrong
            # coordinates; and a fill declaration this reader understands, so a
            # companion that meant -9999 for "missing" cannot contribute those
            # numbers to a census of precipitation.
            declared = declared_fill(handle, name)
            if declared not in (None, "NaN"):
                raise SystemExit(f"{role} declares the fill value {declared}; this reader only "
                                 "recognises NaN, and a numeric sentinel would be counted as a "
                                 "measurement")
            level_name = text(field.attrs.get("level_dimension_name", ""))
            if not level_name:
                raise SystemExit(f"{role} states no level_dimension_name, so the axis its levels "
                                 "sit on is unknown")
            order = attached_dimensions(handle, field, ["time", level_name, "latitude", "longitude"])
            opened[role] = {
                "handle": handle, "name": name, "field": field,
                "dimensionOrder": order,
                "reference": epoch + dt.timedelta(seconds=float(reference_values[0])),
                "validTimes": times(handle, "time", epoch),
                "latitudes": np.asarray(handle["latitude"][...], dtype=np.float64),
                "longitudes": np.asarray(handle["longitude"][...], dtype=np.float64),
                "units": text(field.attrs["units"]), "timeWindow": text(field.attrs["time_window"]),
                "declaredFill": declared,
                "longName": text(field.attrs["long_name"]),
                "shape": tuple(int(side) for side in field.shape),
            }
            if expected.get(role) and name != expected[role]:
                raise SystemExit(f"{role} is {name}, not the variable this test expects")
        first_role = next(iter(opened))
        first = opened[first_role]
        for role, one in opened.items():
            if one["reference"] != first["reference"]:
                raise SystemExit(f"{role} belongs to run {iso(one['reference'])}, not "
                                 f"{iso(first['reference'])}: the hours would come from different runs")
            if one["shape"] != first["shape"]:
                raise SystemExit(f"{role} has shape {one['shape']}, not {first['shape']}")
            if not np.array_equal(one["latitudes"], first["latitudes"]) \
                    or not np.array_equal(one["longitudes"], first["longitudes"]):
                raise SystemExit(f"{role} is on a different grid than {first_role}")
            if [iso(at) for at in one["validTimes"]] != [iso(at) for at in first["validTimes"]]:
                raise SystemExit(f"{role} names different valid times than {first_role}")
        return opened
    except BaseException:
        for handle in handles.values():
            handle.close()
        raise


def pearson(left, right):
    if len(left) < 2:
        return float("nan")
    first, second = np.asarray(left), np.asarray(right)
    centred_first = first - first.mean()
    centred_second = second - second.mean()
    denominator = math.sqrt(float((centred_first * centred_first).sum()) * float((centred_second * centred_second).sum()))
    return float((centred_first * centred_second).sum() / denominator) if denominator else float("nan")


def semantics(args):
    opened = open_aligned(
        {"accumulation": args.accumulation, "rate": args.rate,
         "rainfall": args.rainfall, "solid": args.solid},
        {"accumulation": "total-precipitation-accumulation-01h-gl",
         "rate": "total-precipitation-rate-gl",
         "rainfall": "rainfall-accumulation-01h-gl",
         "solid": "solid-precipitation-accumulation-01h-gl"})
    try:
        accumulation, rate = opened["accumulation"], opened["rate"]
        # What each file has to be before the comparison below means what it claims:
        # the three accumulations in millimetres over an hour, the rate in
        # millimetres per hour at an instant. A companion in a different unit would
        # otherwise be scored as millimetres, silently.
        for role, expect_units, expect_window in (
                ("accumulation", "mm", "01h"), ("rainfall", "mm", "01h"), ("solid", "mm", "01h"),
                ("rate", "mm.h-1", "instant")):
            one = opened[role]
            if one["units"] != expect_units:
                raise SystemExit(f"the {role} file states units {one['units']!r}, not {expect_units!r}, "
                                 f"so its numbers are not the ones this test is written against")
            if one["timeWindow"].lower() != expect_window:
                raise SystemExit(f"the {role} file states the time_window {one['timeWindow']!r}, not {expect_window!r}")
        if accumulation["timeWindow"] == "instant":
            raise SystemExit("the accumulation file states an instantaneous time_window, so it is not an interval variable")
        # The spacing both readings assume — one hour from one label to the next —
        # comes from the file and is checked, not assumed: scoring a hypothesis on an
        # axis that is not hourly would compare hours that were never an hour apart.
        check_tiling(accumulation["validTimes"], accumulation["reference"],
                     step_interval(accumulation["timeWindow"], "accumulation"), "accumulation")
        if rate["timeWindow"] != "instant":
            raise SystemExit("the rate file does not state an instantaneous time_window, so it is not the "
                             "instantaneous companion this test expects")

        steps = len(accumulation["validTimes"])
        rows, columns = accumulation["shape"][2], accumulation["shape"][3]
        grids = {role: (len(one["latitudes"]), len(one["longitudes"])) for role, one in opened.items()}
        # The rows over the Netherlands, named by the latitude axis rather than
        # assumed: the grid reaches from 49 to 56 degrees and most of it is sea. This
        # is a latitude band across every longitude, not a land mask — the product
        # publishes none — so the shares below are of the band's cells, sea included.
        band_south, band_north = 50.7, 53.7
        indices = [index for index, value in enumerate(accumulation["latitudes"])
                   if band_south <= value <= band_north]
        south, north = indices[0], indices[-1]
        inside = lambda array: np.asarray(array[0], dtype=np.float64)[south:north + 1, :]

        # The two candidate readings of an hour-ending label differ by exactly one
        # step of the rate axis: the hour that ends at the label is bounded by the
        # rates at index-1 and index, the hour that starts at it by the rates at
        # index and index+1. Both are scored on the identical steps and the identical
        # cells, so neither can win by being measured on easier ground.
        hypotheses = {"hour ends at the label": lambda index: (index - 1, index),
                       "hour starts at the label": lambda index: (index, index + 1)}
        shared = [index for index in range(steps)
                  if all(0 <= bound < steps for bounds in hypotheses.values() for bound in bounds(index))]

        rms = {}
        for label, bounds in hypotheses.items():
            total, count, hours = 0.0, 0, []
            for index in shared:
                first, second = bounds(index)
                deep = inside(accumulation["field"][index])
                bound = (inside(rate["field"][first]) + inside(rate["field"][second])) / 2
                # One mask for both readings: the accumulation speaks, and every rate
                # either reading could use speaks and is wet.
                speaking = np.ones(deep.shape, dtype=bool)
                for series in (deep, bound):
                    speaking &= ~np.isnan(series)
                for written in (index - 1, index, index + 1):
                    if 0 <= written < steps:
                        speaking &= inside(rate["field"][written]) > WET_SAMPLE
                difference = (deep - bound)[speaking]
                total += float((difference * difference).sum())
                count += int(difference.size)
                hours.append(index)
            rms[label] = {"firstStep": hours[0], "lastStep": hours[-1], "steps": len(hours),
                          "cells": count, "rmseMm": math.sqrt(total / count) if count else float("nan")}

        lagged = {}
        for lag in (-2, -1, 0, 1, 2):
            left, right = [], []
            for index in range(steps):
                other = index + lag
                if not 0 <= other < steps:
                    continue
                deep = inside(accumulation["field"][index]).ravel()
                quick = inside(rate["field"][other]).ravel()
                both = (~np.isnan(deep) & ~np.isnan(quick) & (deep > 0.05) & (quick > WET_SAMPLE))
                left.append(deep[both])
                right.append(quick[both])
            pairs_first = np.concatenate(left) if left else np.array([])
            pairs_second = np.concatenate(right) if right else np.array([])
            lagged[lag] = {"cells": int(pairs_first.size), "pearson": pearson(pairs_first, pairs_second)}

        fill_counts = {}
        for role, one in opened.items():
            cells, holding = 0, 0
            for index in range(steps):
                values = one["field"][index, 0]
                cells += int(values.size)
                holding += int(np.isnan(values).sum())
            fill_counts[role] = {"variable": one["name"], "cells": cells, "holdingNaN": holding,
                                 # Read from this file's own attribute: a companion
                                 # that declared a numeric fill would make the counts
                                 # below mean something other than "nothing is stored
                                 # as missing", and the test would have to say so.
                                 "declaredFill": one["declaredFill"]}

        worst, differing, cells = 0.0, 0, 0
        for index in range(steps):
            one = inside(accumulation["field"][index])
            plus = inside(opened["rainfall"]["field"][index]) + inside(opened["solid"]["field"][index])
            both = ~np.isnan(one) & ~np.isnan(plus)
            difference = np.abs(one - plus)[both]
            worst = max(worst, float(difference.max()) if difference.size else 0.0)
            differing += int((difference > 1e-6).sum())
            cells += int(difference.size)

        # How wet the band looks, per threshold, in two ways: the share of cell-hours
        # that reach it (the whole-run view), and the mean
        # of the per-hour shares (what a single hour looks like). A bilinearly
        # interpolated model grid spreads an active cell's water over its
        # neighbours, so "anything nonzero" is a much weaker statement here than on
        # a radar analysis.
        wet_fractions = {}
        band_cells = (north - south + 1) * columns
        for threshold in (0.0, 0.05, 0.1, 0.5):
            # Zero is "holds any water at all", which is a strict comparison; a
            # positive threshold is a depth reached. Both rules are stated in the
            # record, because "at or above 0" would count every dry cell as wet.
            rule = "greater than" if threshold == 0.0 else "at least"
            holding, per_hour = 0, []
            for index in range(steps):
                values = inside(accumulation["field"][index])
                wet = values > threshold if threshold == 0.0 else values >= threshold
                wet = wet & ~np.isnan(values)
                per_hour.append(float(wet.sum()) / band_cells)
                holding += int(wet.sum())
            wet_fractions[f"{threshold}mm"] = {
                "rule": rule,
                "cellHourShare": holding / (band_cells * steps),
                "meanHourShare": sum(per_hour) / len(per_hour),
                "lowestHourShare": min(per_hour),
                "highestHourShare": max(per_hour),
            }

        result = {
            "schema": "rainvector-harmonie-semantics/v2",
            "run": iso(accumulation["reference"]),
            "grid": {"rows": rows, "columns": columns, "spatialExtent": grids,
                      "latitudeBand": {"what": "every longitude of the rows whose latitude lies between these two",
                        "latitudeFrom": band_south, "latitudeTo": band_north,
                                    "firstRow": south, "lastRow": north,
                                    "rows": north - south + 1,
                                    "columns": columns}},
            "aligned": {"sameReferenceTime": True, "sameGrid": True, "sameValidTimes": True,
                         "steps": steps, "variables": {role: one["name"] for role, one in opened.items()}},
            "interval": {
                "accumulation": {"longName": accumulation["longName"], "units": accumulation["units"],
                                 "timeWindow": accumulation["timeWindow"]},
                "rate": {"longName": rate["longName"], "units": rate["units"], "timeWindow": rate["timeWindow"]},
                "laggedCorrelation": {str(lag): lagged[lag] for lag in sorted(lagged)},
                "rmsOnIdenticalStepsAndCells": rms,
                "validTimes": {"first": iso(accumulation["validTimes"][0]),
                                "last": iso(accumulation["validTimes"][-1]),
                                "reference": iso(accumulation["reference"])},
            },
            "wetFractions": wet_fractions,
            "fillValues": fill_counts,
            "identity": {
                "totalMinusLiquidPlusFrozen": {"cells": cells, "largestDifferenceMm": worst,
                                                "cellsDifferingByMoreThan1e-6": differing},
                "note": "the liquid and frozen variables of the same run and hour added together and compared "
                        "with the total, over the rows of the latitude band; the largest difference is a few "
                        "thousandths of a millimetre on a scale of millimetres, and the product states no "
                        "rounding rule, so the cause is measured rather than attributed",
            },
        }
        print(f"run {result['run']}: {steps} steps, grid {rows}x{columns}, "
              f"{accumulation['name']} against {rate['name']}, "
              f"rows {south}..{north} of the band at lat {accumulation['latitudes'][south]:.2f}..{accumulation['latitudes'][north]:.2f}")
        print("  correlation of the accumulation with the rate at lag, over wet samples of the latitude band:")
        for lag in sorted(lagged):
            print(f"    {lag:+d} step: r {lagged[lag]['pearson']:+.5f} over {lagged[lag]['cells']:,} pairs")
        for label, one in rms.items():
            print(f"  rms {label}: {one['rmseMm']:.4f} mm over {one['cells']:,} cells of {one['steps']} steps")
        print(f"  total minus (rainfall + solid): largest {worst:.6f} mm over {cells:,} cells")
        print("  share of cell-hours of the latitude band meeting a threshold:")
        for key, one in wet_fractions.items():
            print(f"    {key}: {one['cellHourShare']:.3f} of cell-hours, "
                  f"a mean hour {one['meanHourShare']:.3f} (range {one['lowestHourShare']:.3f}..{one['highestHourShare']:.3f})")
        if args.out:
            Path(args.out).write_text(json.dumps(result, indent=1, allow_nan=False))
            print(f"  wrote {args.out}")
        return result
    finally:
        for one in opened.values():
            one["handle"].close()


def main():
    parser = argparse.ArgumentParser(prog="harmonie.py", description="Independent reader of HARMONIE parameter files")
    commands = parser.add_subparsers(dest="command", required=True)

    contract_parser = commands.add_parser("contract", help="write the contract for one parameter file")
    contract_parser.add_argument("--file", required=True, help="the NetCDF-4 parameter file")
    contract_parser.add_argument("--variable", help="which variable to read, when the file holds more than one")
    contract_parser.add_argument("--out", help="where to write the contract")
    contract_parser.add_argument("--provider", default=DEFAULT_PROVIDER)
    contract_parser.add_argument("--dataset", default=DEFAULT_DATASET)
    contract_parser.add_argument("--dataset-version", default=DEFAULT_DATASET_VERSION)

    semantics_parser = commands.add_parser("semantics", help="test the interval and composition of one run")
    semantics_parser.add_argument("--accumulation", required=True)
    semantics_parser.add_argument("--rate", required=True)
    semantics_parser.add_argument("--rainfall", required=True)
    semantics_parser.add_argument("--solid", required=True)
    semantics_parser.add_argument("--out")

    args = parser.parse_args()
    if args.command == "contract":
        contract(args.file, args.out, args.variable, args.provider, args.dataset, args.dataset_version)
    else:
        semantics(args)


if __name__ == "__main__":
    main()
