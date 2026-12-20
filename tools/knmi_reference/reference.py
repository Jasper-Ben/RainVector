#!/usr/bin/env python3
"""Independent reference reader for KNMI radar_forecast HDF5 files.

This is the oracle side of the RainVector feasibility checks: it decodes a file
with h5py and projects grid coordinates with PROJ (pyproj), and writes the same
comparison contract that the Go decoder produces. The two contracts are compared
by `rvfeas compare`; a difference means the Go decoder disagrees with the
reference tools, not that this script disagrees with itself.

Contract schema: rainvector-knmi-contract/v1 (see docs/feasibility/).

Usage in the Nix dev shell (nix develop):

    python3 tools/knmi_reference/reference.py \
        --file testdata/knmi/RAD_NL25_RAC_FM_202612200040.h5 \
        --out testdata/knmi/RAD_NL25_RAC_FM_202612200040.reference.json

The interval rule applied to every step is the same rule the Go decoder applies,
recorded and justified in docs/feasibility/knmi-desktop-verification.md: a step
label is the *end* of the five-minute accumulation interval it describes. Both
producers apply the rule; the rule itself is verified by `rvfeas intervals` and
by the product-span invariant, not by this comparison.
"""

from __future__ import annotations

import argparse
import datetime as dt
import hashlib
import json
import re
import struct
import zlib

import h5py
import numpy as np
import pyproj

SCHEMA = "rainvector-knmi-contract/v1"

# The only raster parameter that is a forecast step.
PRECIP_PARAMETER = "PRECIP_[MM]"


def fixed_probes(rows: int, columns: int) -> list[tuple[int, int]]:
    """Grid corners, edge midpoints and the centre, as (row, column).

    Independent of the file's data so that both producers probe the same cells
    without reading values first.
    """
    return [
        (0, 0),
        (0, columns - 1),
        (rows - 1, 0),
        (rows - 1, columns - 1),
        (0, columns // 2),
        (rows - 1, columns // 2),
        (rows // 2, 0),
        (rows // 2, columns - 1),
        (rows // 2, columns // 2),
    ]


# Number of additional data-derived probes per step: the first cells in
# row-major order holding a known, non-zero accumulation.
WET_PROBES_PER_STEP = 6

MONTHS = {
    "JAN": 1, "FEB": 2, "MAR": 3, "APR": 4, "MAY": 5, "JUN": 6,
    "JUL": 7, "AUG": 8, "SEP": 9, "OCT": 10, "NOV": 11, "DEC": 12,
}

HDFTAG_TIME = re.compile(
    r"(\d{2})-([A-Z]{3})-(\d{4});(\d{2}):(\d{2}):(\d{2})(?:\.(\d+))?"
)


def text(value) -> str:
    if isinstance(value, bytes):
        return value.decode("utf-8")
    return str(value)


def scalar(value):
    """h5py hands back 0-d arrays for scalar attributes; take the element."""
    if isinstance(value, np.ndarray):
        return value.item() if value.size == 1 else value.tolist()
    return value.item() if isinstance(value, np.generic) else value


def parse_hdftag_datetime(value: str) -> dt.datetime:
    match = HDFTAG_TIME.match(value.strip())
    if not match:
        raise ValueError(f"unparsable HDFAG datetime: {value!r}")
    day, month, year, hour, minute, second, fraction = match.groups()
    return dt.datetime(
        int(year), MONTHS[month], int(day), int(hour), int(minute), int(second),
        tzinfo=dt.timezone.utc,
    )


def image_group_names(root: h5py.Group, overview: h5py.Group) -> list[str]:
    count = int(scalar(overview.attrs["number_image_groups"]))
    names = sorted(
        (name for name in root if re.fullmatch(r"image\d+", name)),
        key=lambda name: int(name[len("image"):]),
    )
    if len(names) != count:
        raise ValueError(f"{count} image groups declared, found {len(names)}")
    return names


def precip_group_names(root: h5py.Group, overview: h5py.Group) -> list[str]:
    """The image groups holding a precipitation raster, in file order.

    A product may carry other parameters in the same shape, such as a quality
    field or a gauge adjustment factor. They have their own calibration and are
    not forecast steps, so they are counted but never decoded.
    """
    names = [
        name for name in image_group_names(root, overview)
        if text(root[name].attrs["image_geo_parameter"]) == PRECIP_PARAMETER
    ]
    if not names:
        raise ValueError("no precipitation raster among the image groups")
    return names


def parse_calibration(image: h5py.Group) -> tuple[str, float, float, int, int]:
    """(formula, scale, offset, missing, out_of_image) for one raster.

    HDFAG writes the offset's own sign after the operator, so "+-20.24" means
    "add minus 20.24"; folding that pair of signs into one would silently change
    the sign of the decoded values.
    """
    formula = text(image["calibration"].attrs["calibration_formulas"])
    left, _, offset_text = formula.replace(" ", "").partition("*PV")
    if not left.startswith("GEO=") or "*PV" not in formula.replace(" ", ""):
        raise ValueError(f"unparsable calibration formula: {formula!r}")
    scale = float(left[len("GEO="):])
    if scale == 0:
        raise ValueError(f"calibration scales every sample to one value: {formula!r}")
    offset = 0.0
    if offset_text:
        # The offset carries its own sign after the operator, so "+-20.24" means
        # "add minus 20.24".
        sign, digits = 1.0, offset_text
        if digits[0] in "+-":
            sign, digits = (1.0, digits[1:]) if digits[0] == "+" else (-1.0, digits[1:])
        offset = sign * float(digits)
    missing = int(scalar(image["calibration"].attrs["calibration_missing_data"]))
    out_of_image = int(scalar(image["calibration"].attrs["calibration_out_of_image"]))
    return formula, scale, offset, missing, out_of_image


def accumulation_interval(
    labels: list[dt.datetime | None],
    start: dt.datetime,
    end: dt.datetime,
    labelled: bool,
) -> dt.timedelta:
    """The accumulation period a product states for itself.

    A label names the instant at which an accumulation *ended*, so consecutive
    labels are exactly one period apart and their spacing decides the period.
    The raster stamped with the reference time therefore looks backwards at the
    period that produced the analysis, and the declared horizon covers the
    remaining periods; the span is used only to check that claim, never to
    invent a period. A product whose rasters carry no label at all simply tiles
    its declared span.
    """
    count = len(labels)
    if labelled:
        if count < 2:
            raise ValueError("a single labelled raster cannot state an interval")
        spacings = [labels[i] - labels[i - 1] for i in range(1, count)]
        if any(spacing != spacings[0] for spacing in spacings):
            raise ValueError(f"raster labels are not evenly spaced: {spacings}")
        if end - start != spacings[0] * (count - 1):
            raise ValueError(
                f"the declared horizon {end - start} is not {count - 1} intervals of {spacings[0]}"
            )
        return spacings[0]
    span = end - start
    if span <= dt.timedelta(0) or span.total_seconds() % count:
        raise ValueError(f"the declared span {span} is not a whole number of intervals")
    return span / count


def to_wgs84(proj4: str) -> pyproj.Transformer:
    return pyproj.Transformer.from_crs(
        pyproj.CRS.from_proj4(proj4), "EPSG:4326", always_xy=True
    )


def from_wgs84(proj4: str) -> pyproj.Transformer:
    return pyproj.Transformer.from_crs(
        "EPSG:4326", pyproj.CRS.from_proj4(proj4), always_xy=True
    )


class Grid:
    """Grid geometry of the HDF-EOS style `geographic` group.

    `geo_column_offset`/`geo_row_offset` name the corner of cell (0, 0) in the
    file's own grid axes. For this CRS PROJ returns a *negative* northing
    (polar aspect, y_0=0), so the northing of that corner is -row_offset and
    rows run south as `geo_pixel_size_y` makes them. `rvfeas compare` checks
    the resulting rectangle corners against the file's own
    `geo_product_corners`, which is what pins this reading down; nothing here
    is inferred from the bounding rectangle.
    """

    def __init__(self, geographic: h5py.Group):
        self.rows = int(scalar(geographic.attrs["geo_number_rows"]))
        self.columns = int(scalar(geographic.attrs["geo_number_columns"]))
        self.origin_x = float(scalar(geographic.attrs["geo_column_offset"]))
        self.origin_y = float(scalar(geographic.attrs["geo_row_offset"]))
        self.pixel_x = float(scalar(geographic.attrs["geo_pixel_size_x"]))
        self.pixel_y = float(scalar(geographic.attrs["geo_pixel_size_y"]))
        self.registration = text(geographic.attrs["geo_pixel_def"])
        self.dimensions = text(geographic.attrs["geo_dim_pixel"])
        self.axes = text(geographic.attrs["geo_par_pixel"])
        self.corners = [float(v) for v in geographic.attrs["geo_product_corners"]]
        self.proj4 = text(
            geographic["map_projection"].attrs["projection_proj4_params"]
        )
        self.projection_name = text(
            geographic["map_projection"].attrs["projection_name"]
        )
        self.forward = from_wgs84(self.proj4)
        self.inverse = to_wgs84(self.proj4)

    def cell(self, row: float, column: float, center: bool = True) -> tuple[float, float]:
        """(easting, northing) in CRS units (km) of a grid position."""
        half = 0.5 if center else 0.0
        e = self.origin_x + (column + half) * self.pixel_x
        n = -self.origin_y + (row + half) * self.pixel_y
        return e, n

    def position(self, e: float, n: float) -> tuple[float, float]:
        """(row, column) of a projected position, fractional."""
        return ((n + self.origin_y) / self.pixel_y - 0.5,
                (e - self.origin_x) / self.pixel_x - 0.5)

    def unproject(self, e: float, n: float) -> tuple[float, float]:
        lon, lat = self.inverse.transform(e, n)
        return float(lon), float(lat)

    def project(self, lon: float, lat: float) -> tuple[float, float]:
        e, n = self.forward.transform(lon, lat)
        return float(e), float(n)


def contract(path: str, producer: str) -> dict:
    raw_bytes = open(path, "rb").read()
    with h5py.File(path, "r") as handle:
        geographic = handle["geographic"]
        overview = handle["overview"]
        grid = Grid(geographic)

        radars = []
        for name in sorted(
            (n for n in handle if re.fullmatch(r"radar\d+", n)),
            key=lambda n: int(n[len("radar"):]),
        ):
            location = handle[name].attrs["radar_location"]
            lon, lat = float(location[0]), float(location[1])
            e, n = grid.project(lon, lat)
            row, col = grid.position(e, n)
            radars.append({
                "name": text(handle[name].attrs["radar_name"]),
                "operational": int(scalar(handle[name].attrs["radar_operational"])),
                "lonDeg": lon,
                "latDeg": lat,
                "eKm": e,
                "nKm": n,
                "col": col,
                "row": row,
            })

        groups = precip_group_names(handle, overview)
        start = parse_hdftag_datetime(text(overview.attrs["product_datetime_start"]))
        end = parse_hdftag_datetime(text(overview.attrs["product_datetime_end"]))
        labels = []
        for group in groups:
            attribute = handle[group].attrs.get("image_datetime_valid")
            labels.append(
                None if attribute is None else parse_hdftag_datetime(text(attribute))
            )
        labelled = all(label is not None for label in labels)
        if labelled != any(label is not None for label in labels):
            raise ValueError("the product mixes labelled and unlabelled rasters")
        interval = accumulation_interval(labels, start, end, labelled)
        interval_minutes = interval.total_seconds() / 60.0

        steps = []
        probes = []
        shared: tuple[str, float, float, int, int] | None = None
        for index, group in enumerate(groups, start=1):
            image = handle[f"{group}"]
            formula, scale, offset, missing, out_of_image = parse_calibration(image)
            if shared is None:
                shared = (formula, scale, offset, missing, out_of_image)
            elif shared != (formula, scale, offset, missing, out_of_image):
                raise ValueError(f"{group} does not share the rasters' calibration")
            if labelled:
                label = labels[index - 1]
                valid_start, valid_end = label - interval, label
                label_utc = _iso(label)
            else:
                valid_start = start + interval * (index - 1)
                valid_end = valid_start + interval
                label_utc = None

            data: np.ndarray = image["image_data"][...]
            if data.dtype != np.uint16:
                raise ValueError(f"{group}/image_data has dtype {data.dtype}")
            state = np.full(data.shape, "known", dtype=object)
            state[data == missing] = "missing"
            state[data == out_of_image] = "outOfImage"
            known = (data != missing) & (data != out_of_image)
            values = data.astype(np.float64)
            accum = values * scale + offset

            selected = [list(cell) for cell in fixed_probes(grid.rows, grid.columns)]
            flat = np.flatnonzero(known.reshape(-1) & (data.reshape(-1) != 0))
            for linear in flat[:WET_PROBES_PER_STEP]:
                selected.append([int(linear // data.shape[1]), int(linear % data.shape[1])])
            for row, column in selected:
                x, y = grid.cell(row, column)
                lon, lat = grid.unproject(x, y)
                raw = int(data[row, column])
                kind = str(state[row, column])
                probes.append({
                    "step": index,
                    "row": int(row),
                    "col": int(column),
                    "raw": raw,
                    "accumulationMm": None if kind != "known" else float(accum[row, column]),
                    "rateMmPerHour": (
                        None if kind != "known"
                        else float(accum[row, column] * (60.0 / interval_minutes))
                    ),
                    "state": kind,
                    "centerXKm": x,
                    "centerYKm": y,
                    "lonDeg": lon,
                    "latDeg": lat,
                })

            steps.append({
                "index": index,
                "group": group,
                "labelUTC": label_utc,
                "validStartUTC": _iso(valid_start),
                "validEndUTC": _iso(valid_end),
                "intervalMinutes": interval_minutes,
                "rawCrc32": zlib.crc32(
                    np.ascontiguousarray(data, dtype="<u2").view(np.uint8).tobytes()
                ),
                "knownCells": int(known.sum()),
                "missingCells": int((data == missing).sum()),
                "outOfImageCells": int((data == out_of_image).sum()),
                "knownRawSum": int(values[known].sum()),
                "accumulationSumMm": float(accum[known].sum()),
                "statsMin": float(scalar(image["statistics"].attrs["stat_min_value"])),
                "statsMax": float(scalar(image["statistics"].attrs["stat_max_value"])),
                "observedMaxMm": float(accum[known].max()) if known.any() else None,
            })

        # Centroid of the cells the composite can actually see: an orientation
        # and origin check that never consults the bounding rectangle.
        first = handle[groups[0]]["image_data"][...]
        known_mask = (first != missing) & (first != out_of_image)
        rows, cols = np.nonzero(known_mask)
        stride = max(1, len(rows) // 2000)
        es = grid.origin_x + (cols[::stride] + 0.5) * grid.pixel_x
        ns = -grid.origin_y + (rows[::stride] + 0.5) * grid.pixel_y
        lons, lats = grid.inverse.transform(es, ns)

        declared = [
            [grid.corners[i], grid.corners[i + 1]]
            for i in range(0, len(grid.corners), 2)
        ]
        computed = [
            list(grid.unproject(*grid.cell(row, column, center=False)))
            for row, column in [
                (0, 0),
                (0, grid.columns),
                (grid.rows, 0),
                (grid.rows, grid.columns),
            ]
        ]
        return {
            "schema": SCHEMA,
            "producer": producer,
            "source": {
                "name": path.split("/")[-1],
                "sha256": hashlib.sha256(raw_bytes).hexdigest(),
                "bytes": len(raw_bytes),
            },
            "crs": {
                "proj4": grid.proj4,
                "projectionName": grid.projection_name,
                "units": "km" if "units=km" in grid.proj4 else "m",
                "dimensionUnits": grid.dimensions,
                "parametricAxes": grid.axes,
            },
            "grid": {
                "rows": grid.rows,
                "columns": grid.columns,
                "originXKm": grid.origin_x,
                "originYKm": grid.origin_y,
                "pixelSizeXKm": grid.pixel_x,
                "pixelSizeYKm": grid.pixel_y,
                "registration": grid.registration,
                "displayOrigin": text(handle[f"{groups[0]}/image_data"].attrs["DISPLAY_ORIGIN"]),
                "rowsToward": "south" if grid.pixel_y < 0 else "north",
                "cellCenters": [
                    {"row": row, "col": column, **_center(grid, row, column)}
                    for row, column in [
                        (0, 0), (0, grid.columns - 1),
                        (grid.rows - 1, 0), (grid.rows - 1, grid.columns - 1),
                        (grid.rows // 2, grid.columns // 2),
                    ]
                ],
            },
            "calibration": {
                "formula": shared[0],
                "scale": shared[1],
                "offset": shared[2],
                "parameter": PRECIP_PARAMETER,
                "missingRaw": shared[3],
                "outOfImageRaw": shared[4],
                "rateMultiplier": 60.0 / interval_minutes,
            },
            "product": {
                "name": text(overview.attrs["product_group_name"]),
                "productName": text(handle[groups[0]].attrs["image_product_name"]),
                "datetimeStartUTC": _iso(
                    start
                ),
                "datetimeEndUTC": _iso(end),
                "missing": text(overview.attrs["product_missing"]),
                "hdftagVersion": text(overview.attrs["hdftag_version_number"]),
                "imageGroups": int(scalar(overview.attrs["number_image_groups"])),
                "radarGroups": int(scalar(overview.attrs["number_radar_groups"])),
            },
            "steps": steps,
            "probes": probes,
            "geography": {
                "radars": radars,
                "visibleCentroid": {
                    "lonDeg": float(np.mean(lons)),
                    "latDeg": float(np.mean(lats)),
                    "sampleCells": len(lons),
                },
                # What the file says its corners are, and what PROJ puts at the
                # corners of the grid the file's own geometry describes.
                "declaredCorners": declared,
                "gridCorners": computed,
            },
        }


def _center(grid: Grid, row: int, column: int) -> dict:
    x, y = grid.cell(row, column)
    lon, lat = grid.unproject(x, y)
    return {"centerXKm": x, "centerYKm": y, "lonDeg": lon, "latDeg": lat}


def _iso(value: dt.datetime) -> str:
    return value.isoformat().replace("+00:00", "Z")


def projection_goldens(path: str) -> dict:
    """Forward/inverse vectors for the dataset CRS, straight from PROJ."""
    with h5py.File(path, "r") as handle:
        proj4 = text(
            handle["geographic/map_projection"].attrs["projection_proj4_params"]
        )
        radars = [
            (
                text(handle[name].attrs["radar_name"]),
                float(handle[name].attrs["radar_location"][0]),
                float(handle[name].attrs["radar_location"][1]),
            )
            for name in sorted(
                (n for n in handle if re.fullmatch(r"radar\d+", n)),
                key=lambda n: int(n[len("radar"):]),
            )
        ]
    forward_transformer = from_wgs84(proj4)
    inverse_transformer = to_wgs84(proj4)
    points = radars + [
        ("pole", 0.0, 90.0),
        ("equator-prime-meridian", 0.0, 0.0),
        ("equator-90e", 90.0, 0.0),
        ("equator-180", 180.0, 0.0),
        ("equator-90w", 270.0, 0.0),
        ("ts-60-0", 0.0, 60.0),
        ("ts-60-90", 90.0, 60.0),
        ("ts-60-180", 180.0, 60.0),
        ("ts-60-270", 270.0, 60.0),
        ("nl-west", 3.3, 51.5),
        ("nl-east", 7.2, 53.5),
        ("svalbard", 15.6, 78.2),
    ]
    forward = []
    for name, lon, lat in points:
        e, n = forward_transformer.transform(lon, lat)
        forward.append({"name": name, "lonDeg": lon, "latDeg": lat, "eKm": e, "nKm": n})
    inverse = []
    for e_km, n_km in [
        (0.5, -3649.5), (350.5, -3649.5), (699.5, -3649.5),
        (0.5, -4414.5), (350.5, -4414.5), (699.5, -4414.5),
        (350.5, -4032.5), (0.5, -4032.5), (699.5, -4032.5),
        (0.0, -3650.0), (700.0, -3650.0), (350.0, -4032.0),
        (1.0, 0.0), (0.0, -1.0), (-1.0, 0.0), (0.0, 1.0),
    ]:
        lon, lat = inverse_transformer.transform(e_km, n_km)
        inverse.append({"eKm": e_km, "nKm": n_km, "lonDeg": lon, "latDeg": lat})
    return {
        "schema": "rainvector-proj-golden/v1",
        "crs": {"proj4": proj4, "units": "km"},
        "producer": {
            "name": "pyproj",
            "pyproj": pyproj.__version__,
            "proj": pyproj.proj_version_str,
            "proj_data": pyproj.datadir.get_data_dir(),
        },
        "forward": forward,
        "inverse": inverse,
    }


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--file", required=True, help="KNMI radar_forecast HDF5 file")
    parser.add_argument("--out", help="write the comparison contract here")
    parser.add_argument("--proj-goldens", help="write PROJ goldens here")
    args = parser.parse_args()

    producer = {
        "name": "reference-reader",
        "h5py": h5py.__version__,
        "numpy": np.__version__,
        "pyproj": pyproj.__version__,
        "proj": pyproj.proj_version_str,
    }
    if args.out:
        with open(args.out, "w") as handle:
            json.dump(contract(args.file, producer), handle, indent=1, sort_keys=True)
            handle.write("\n")
        print(f"wrote contract {args.out}")
    if args.proj_goldens:
        with open(args.proj_goldens, "w") as handle:
            json.dump(projection_goldens(args.file), handle, indent=1, sort_keys=True)
            handle.write("\n")
        print(f"wrote PROJ goldens {args.proj_goldens}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
