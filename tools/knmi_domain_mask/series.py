#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""Compare KNMI accumulation masks through time; verify Go pairs with h5py."""

import argparse
import csv
import hashlib
import pathlib
import subprocess
import sys
from typing import NamedTuple

import h5py
import numpy as np
from pyproj import CRS, Transformer


def attr(group, name):
    value = np.asarray(group.attrs[name]).item()
    return value.decode() if isinstance(value, bytes) else value


class Grid(NamedTuple):
    rows: int
    columns: int
    dy: float
    dx: float
    y_offset: float
    x_offset: float
    layout: tuple[str, str, str, str]
    projection: str


def read_observation(path):
    with h5py.File(path) as file:
        geo = file["geographic"]
        image, = (file[name] for name in file if name.startswith("image")
                  and attr(file[name], "image_geo_parameter") in ("PRECIP_[MM]", "ACCUMULATION_[MM]"))
        raster = image["image_data"]
        grid = Grid(
            rows=attr(geo, "geo_number_rows"), columns=attr(geo, "geo_number_columns"),
            dy=attr(geo, "geo_pixel_size_y"), dx=attr(geo, "geo_pixel_size_x"),
            y_offset=attr(geo, "geo_row_offset"), x_offset=attr(geo, "geo_column_offset"),
            layout=(attr(geo, "geo_dim_pixel"), attr(geo, "geo_par_pixel"),
                    attr(geo, "geo_pixel_def"), attr(raster, "DISPLAY_ORIGIN")),
            projection=attr(geo["map_projection"], "projection_proj4_params"),
        )
        raw = raster[:]
        if raw.shape != (grid.rows, grid.columns) or grid.layout != ("KM,KM", "X,Y", "LU", "UL"):
            raise ValueError(f"{path}: unexpected raster geometry")
        calibration = image["calibration"]
        outside = raw == attr(calibration, "calibration_out_of_image")
        missing = raw == attr(calibration, "calibration_missing_data")
        offline = ";".join(attr(file[name], "radar_name") for name in sorted(file)
                           if name.startswith("radar") and not attr(file[name], "radar_operational"))
        return grid, outside, missing, int(np.count_nonzero((raw > 0) & ~(outside | missing))), offline


def grid_shift(grid, baseline):
    """Prove that nearest-cell alignment by index is valid across metadata editions."""
    if grid == baseline:
        return 0.0
    if (grid.rows, grid.columns, grid.layout) != (baseline.rows, baseline.columns, baseline.layout):
        raise ValueError("observation and baseline use different grid layouts")

    def crs(g):
        descriptor = g.projection
        legacy = "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378.14 +b=6356.75 +x_0=0 y_0=0"
        if descriptor == legacy:
            descriptor = "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378140 +b=6356750 +x_0=0 +y_0=0 +units=km"
        return CRS.from_proj4(descriptor)

    c, r = np.meshgrid(np.arange(grid.columns) + 0.5, np.arange(grid.rows) + 0.5)
    x, y = Transformer.from_crs(crs(grid), crs(baseline), always_xy=True).transform(
        grid.x_offset + c * grid.dx, -grid.y_offset + r * grid.dy)
    dc = x - (baseline.x_offset + c * baseline.dx)
    dr = y - (-baseline.y_offset + r * baseline.dy)
    if np.max(np.abs(dc)) >= abs(baseline.dx) / 2 or np.max(np.abs(dr)) >= abs(baseline.dy) / 2:
        raise ValueError("observation grid no longer aligns by index with the baseline")
    return float(np.max(np.hypot(dc, dr)))


def max_distance(changed, target, spacing):
    """Largest distance from a changed cell centre to the nearest target cell centre."""
    points = np.argwhere(changed)
    if not len(points):
        return 0.0
    # The nearest target from outside is always on its four-neighbor boundary.
    interior = target.copy()
    interior[1:] &= target[:-1]
    interior[:-1] &= target[1:]
    interior[:, 1:] &= target[:, :-1]
    interior[:, :-1] &= target[:, 1:]
    edge = np.argwhere(target & ~interior) * spacing
    if not len(edge):
        return float("inf")
    farthest = 0.0
    for start in range(0, len(points), 256):
        batch = points[start:start + 256] * spacing
        row_distance = batch[:, None, 0] - edge[:, 0]
        column_distance = batch[:, None, 1] - edge[:, 1]
        squared = np.square(row_distance, out=row_distance) + np.square(column_distance, out=column_distance)
        farthest = max(farthest, float(squared.min(axis=1).max()))
    return farthest ** 0.5


def verify_pair(rvfeas, revisions, forecast, observation, covered):
    process = subprocess.run([rvfeas, "domain-mask", forecast, observation, "--revisions", revisions],
                             capture_output=True, text=True)
    if process.returncode:
        raise ValueError(f"{forecast.name}: {process.stderr.strip()}")
    result = process.stdout
    digest = hashlib.sha256(covered.tobytes()).hexdigest()
    if not result.startswith(f"covered={int(covered.sum())}/{covered.size} mask-sha256={digest} source="):
        raise ValueError(f"{forecast}: Go and h5py disagree on the domain mask: {result.strip()}")
    return digest


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", type=pathlib.Path, required=True)
    parser.add_argument("--rvfeas", type=pathlib.Path, required=True, help="Path to the built Go command")
    parser.add_argument("--revisions", type=pathlib.Path, required=True, help="JSON map of KNMI file listing records")
    parser.add_argument("observations", nargs="+", type=pathlib.Path,
                        help="Accumulation files alongside their forecasts, if available")
    args = parser.parse_args()

    grid, baseline_outside, baseline_missing, _, _ = read_observation(args.baseline)
    baseline = baseline_outside | baseline_missing
    spacing = np.abs((grid.dy, grid.dx))
    metrics = {}
    shifts = {}
    writer = csv.writer(sys.stdout, lineterminator="\n")
    writer.writerow(["observation", "bytes", "sha256", "positive", "missing", "out_of_image",
                     "offline", "static_false_covered", "max_false_covered_km",
                     "static_false_unknown", "max_false_unknown_km", "grid_shift_km", "paired_coverage_sha256",
                     "forecast_sha256"])
    for path in sorted(args.observations, key=lambda p: p.name):
        own_grid, outside, missing, positive, offline = read_observation(path)
        if own_grid not in shifts:
            shifts[own_grid] = grid_shift(own_grid, grid)
        excluded = outside | missing
        key = np.packbits(excluded).tobytes()
        if key not in metrics:
            false_covered, false_unknown = excluded & ~baseline, baseline & ~excluded
            metrics[key] = (int(false_covered.sum()), f"{max_distance(false_covered, baseline, spacing):.3f}",
                            int(false_unknown.sum()), f"{max_distance(false_unknown, excluded, spacing):.3f}")
        forecast = path.with_name(path.name.replace("_RT_", "_FM_", 1))
        coverage_hash, forecast_hash = "", ""
        if forecast.is_file():
            coverage_hash = verify_pair(args.rvfeas.resolve(), args.revisions, forecast, path, ~excluded)
            forecast_hash = hashlib.sha256(forecast.read_bytes()).hexdigest()
        writer.writerow([path.name, path.stat().st_size, hashlib.sha256(path.read_bytes()).hexdigest(),
                         positive, int(missing.sum()), int(outside.sum()), offline,
                         *metrics[key], f"{shifts[own_grid]:.3f}", coverage_hash, forecast_hash])


if __name__ == "__main__":
    main()
