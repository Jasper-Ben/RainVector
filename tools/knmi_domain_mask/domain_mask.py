#!/usr/bin/env python3
"""Measure the radar domain mask the products do and do not provide.

The forecast product declares two sentinel codes and never emits either, so the
question "was this cell measured?" has no answer inside a forecast file. The
accumulation product answers it, on the identical grid, with code 65535 ("out of
image"). This tool compares the two and reports what a mask could be built from:

    python tools/knmi_domain_mask/domain_mask.py \
        --mask testdata/knmi/RAD_NL25_RAC_RT_202612130600.h5 \
        --against testdata/knmi/RAD_NL25_RAC_RT_202612130605.h5 \
        --forecast testdata/knmi/RAD_NL25_RAC_FM_202612130600.h5

It is the evidence behind ADR 0008 and reads with h5py and pyproj, so that none
of it depends on the Go decoder it describes.
"""

import argparse
import math

import h5py
import numpy as np
import pyproj

MISSING = 65534
OUT_OF_IMAGE = 65535
PRECIP = "PRECIP_[MM]"


def product(path):
    """Read the precipitation rasters, grid geometry and radars of one file."""
    handle = h5py.File(path, "r")
    geo = handle["geographic"].attrs
    rows = int(one(geo["geo_number_rows"]))
    columns = int(one(geo["geo_number_columns"]))
    images = sorted(
        (name for name in handle if name.startswith("image")),
        key=lambda name: int(name.removeprefix("image")),
    )
    rasters = []
    for name in images:
        if text(handle[name].attrs.get("image_geo_parameter", "")) != PRECIP:
            continue
        rasters.append(np.asarray(handle[f"{name}/image_data"]).reshape(rows, columns))
    radars = []
    for name in sorted(
        (key for key in handle if key.startswith("radar")),
        key=lambda key: int(key.removeprefix("radar")),
    ):
        lon, lat = (one(value) for value in np.asarray(handle[name].attrs["radar_location"]).reshape(-1)[:2])
        radars.append((text(handle[name].attrs["radar_name"]).strip(), lon, lat))
    return {
        "handle": handle,
        "rows": rows,
        "columns": columns,
        "column_offset": one(geo["geo_column_offset"]),
        "row_offset": one(geo["geo_row_offset"]),
        "x_pixel_size": one(geo["geo_pixel_size_x"]),
        "y_pixel_size": one(geo["geo_pixel_size_y"]),
        "proj4": text(handle["geographic/map_projection"].attrs["projection_proj4_params"]),
        "rasters": rasters,
        "radars": radars,
        "missing": sentinel(handle, "missing_data"),
        "out_of_image": sentinel(handle, "out_of_image"),
    }


def one(value):
    return float(np.asarray(value).reshape(-1)[0])


def text(value):
    return value.decode() if isinstance(value, bytes) else str(value)


def sentinel(handle, attribute):
    """The sentinel code the first calibration group declares for one state."""
    for name in sorted(key for key in handle if key.startswith("image")):
        try:
            return int(one(handle[f"{name}/calibration"].attrs[f"calibration_{attribute}"]))
        except KeyError:
            continue
    return None


def centres(file):
    east = file["column_offset"] + (np.arange(file["columns"]) + 0.5) * file["x_pixel_size"]
    # geo_row_offset is the magnitude of a negative northing (see the findings
    # document): the grid sits south of the pole projection origin.
    north = -file["row_offset"] + (np.arange(file["rows"]) + 0.5) * file["y_pixel_size"]
    return np.meshgrid(east, north)


def out_of_image(file):
    return np.stack([raster == OUT_OF_IMAGE for raster in file["rasters"]])


def fitted_domain(east, north, measured):
    """Least-squares circle through the domain boundary, and its agreement."""
    samples = []
    for row in range(measured.shape[0]):
        known = np.flatnonzero(measured[row])
        if known.size:
            samples.append((east[0, known[0]], north[row, 0]))
            samples.append((east[0, known[-1]], north[row, 0]))
    points = np.asarray(samples)
    design = np.column_stack([2 * points[:, 0], 2 * points[:, 1], np.ones(len(points))])
    solved = np.linalg.lstsq(design, points[:, 0] ** 2 + points[:, 1] ** 2, rcond=None)[0]
    centre_east, centre_north = solved[0], solved[1]
    radius = math.sqrt(solved[2] + centre_east**2 + centre_north**2)
    inside = np.hypot(east - centre_east, north - centre_north) <= radius
    identical = int((inside == measured).sum())
    union = int((inside | measured).sum())
    return centre_east, centre_north, radius, identical, inside[~measured].sum(), int((~inside & measured).sum()), union


def main():
    parser = argparse.ArgumentParser(description="Report what the KNMI radar products do and do not say about which cells they measured.")
    parser.add_argument("--mask", required=True, help="accumulation product that marks cells out of image")
    parser.add_argument("--against", help="a second frame of the same product, to see whether the mask moves")
    parser.add_argument("--forecast", help="forecast product on the same grid, to see what it writes instead of a mask")
    arguments = parser.parse_args()

    mask = product(arguments.mask)
    rows, columns = mask["rows"], mask["columns"]
    cells = rows * columns
    states = out_of_image(mask)
    print(f"{arguments.mask}: {rows} rows x {columns} columns, "
          f"{len(mask['rasters'])} precipitation rasters")
    print(f"  sentinel codes declared: missing {mask['missing']}, out of image {mask['out_of_image']}")
    print(f"  cells out of image per raster: {states.reshape(states.shape[0], -1).sum(1).tolist()}")

    if mask["missing"] != MISSING or mask["out_of_image"] != OUT_OF_IMAGE:
        raise SystemExit("unexpected sentinel codes; this tool's thresholds need reviewing")

    edge_rows = np.minimum(np.arange(rows)[:, None], rows - 1 - np.arange(rows)[:, None])
    edge_columns = np.minimum(np.arange(columns)[None, :], columns - 1 - np.arange(columns)[None, :])
    edge = np.minimum(edge_rows, edge_columns)
    outside = states[0]
    print(f"  distance from an out-of-image cell to the frame edge: "
          f"min {edge[outside].min():.0f}, 90th percentile {np.percentile(edge[outside], 90):.0f}, "
          f"max {edge[outside].max():.0f} cells; "
          f"{int((outside & (edge > 40)).sum())} of them lie more than 40 cells from any edge")

    east, north = centres(mask)
    projection = pyproj.Transformer.from_crs(
        pyproj.CRS.from_epsg(4326), pyproj.CRS.from_proj4(mask["proj4"]), always_xy=True
    ).transform
    points = [projection(lon, lat)[:2] for _, lon, lat in mask["radars"]]
    nearest = np.min([np.hypot(east - e, north - n) for e, n in points], axis=0)
    print(f"  radars in the file: {len(points)}; cell distance to the nearest one: "
          f"min {nearest.min():.0f}, max {nearest.max():.0f} km")
    for radius in range(30, 160, 30):
        guess = nearest > radius
        identical = int((guess == outside).sum())
        print(f"    union of {radius} km radar ranges: {identical} of {cells} cells agree "
              f"({identical / cells * 100:.2f}%)")

    measured = ~outside
    centre_east, centre_north, radius, identical, inside_wrong, outside_wrong, union = fitted_domain(east, north, measured)
    to_wgs84 = pyproj.Transformer.from_crs(
        pyproj.CRS.from_proj4(mask["proj4"]), pyproj.CRS.from_epsg(4326), always_xy=True
    ).transform
    lon, lat = to_wgs84(centre_east, centre_north)[:2]
    print(f"  one fitted circle: centre {lat:.3f}N {lon:.3f}E, radius {radius:.0f} km; "
          f"{identical} of {cells} cells agree ({identical / cells * 100:.2f}%), IoU {measured.sum() + outside_wrong and (measured & (np.hypot(east - centre_east, north - centre_north) <= radius)).sum() / max(union, 1):.3f}")
    print(f"    inside that circle yet not measured: {inside_wrong} cells; "
          f"outside it yet measured: {outside_wrong} cells")
    for shift in (-40, -20, 0, 20, 40, 60):
        guess = np.hypot(east - centre_east, north - centre_north) <= radius + shift
        identical = int((guess == measured).sum())
        print(f"    radius {radius + shift:.0f} km: {identical} of {cells} cells agree "
              f"({identical / cells * 100:.2f}%)")

    if arguments.against:
        other = product(arguments.against)
        if (other["rows"], other["columns"]) != (rows, columns):
            raise SystemExit("the two products do not share a grid")
        difference = int((states.reshape(-1) != out_of_image(other).reshape(-1)).sum())
        print(f"  cells whose measured state changes between the two frames: {difference}")
        other["handle"].close()

    if arguments.forecast:
        forecast = product(arguments.forecast)
        if (forecast["rows"], forecast["columns"]) != (rows, columns):
            raise SystemExit("the forecast does not share the mask product's grid")
        raw = forecast["rasters"][0]
        print(f"  forecast step 1 at the cells the mask product marks out of image: "
              f"raw zero in {int((raw[outside] == 0).sum())} of {int(outside.sum())}")
        print(f"  forecast step 1 sentinels: missing {int((raw == MISSING).sum())}, "
              f"out of image {int((raw == OUT_OF_IMAGE).sum())}")
        for index, raster in enumerate(forecast["rasters"], start=1):
            if np.any((raster == MISSING) | (raster == OUT_OF_IMAGE)):
                print(f"    step {index} emits a sentinel after all")
        forecast["handle"].close()

    mask["handle"].close()


if __name__ == "__main__":
    main()
