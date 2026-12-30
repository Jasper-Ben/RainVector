// SPDX-License-Identifier: MIT

package geo

import (
	"math"
	"testing"
)

// A sampler asks a grid two questions and trusts both: where a position falls in
// the cells, and where a cell sits on the ground. They have to be the same
// statement read twice, or a position that lands on a cell centre would read a
// blend of four cells and every rate would be smeared across its neighbours while
// each individual number stayed plausible (DESIGN.md 5.1, issue #49).

// theProjectedGrid is the nowcast's: a kilometre grid on the pole-centred
// stereographic projection of the WGS84 ellipsoid, running south from an upper-left
// corner at 0 km east and 3650 km north.
func theProjectedGrid(t *testing.T) *Projected {
	t.Helper()
	projection, err := PolarStereographicFromProj4(
		"+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +x_0=0 +y_0=0 +units=km")
	if err != nil {
		t.Fatalf("parse the projection: %v", err)
	}
	return &Projected{
		Projection: projection, Rows: 765, Columns: 700,
		XOffset: 0, YOffset: 3650, XSize: 1, YSize: -1,
		DimensionUnits: "KM,KM",
	}
}

// theLatitudeLongitudeGrid is the model's: 390 cells of 0.029 by 0.018 degrees from
// a south-west corner, rows growing north (docs/feasibility/knmi-longer-range-
// forecast.md).
func theLatitudeLongitudeGrid() *LatitudeLongitude {
	return &LatitudeLongitude{
		Rows: 390, Columns: 390,
		West: -0.0145, South: 48.991, LonStep: 0.029, LatStep: 0.018,
	}
}

// TestCellCentresAreIntegerCoordinates is the convention the whole sampler rests
// on, stated once for both kinds of grid: the centre of cell (r, c) is the position
// whose fractional coordinates are exactly (r, c).
func TestCellCentresAreIntegerCoordinates(t *testing.T) {
	projected := theProjectedGrid(t)
	grids := []struct {
		name  string
		grid  Grid
		cells [][2]int
	}{
		{"projected", projected, [][2]int{{0, 0}, {1, 2}, {382, 350}, {764, 699}}},
		{"latitude-longitude", theLatitudeLongitudeGrid(), [][2]int{{0, 0}, {1, 2}, {195, 195}, {389, 389}}},
	}
	for _, one := range grids {
		for _, cell := range one.cells {
			row, column := float64(cell[0]), float64(cell[1])
			lat, lon := one.grid.Centre(row, column)
			if gotRow, gotColumn := one.grid.Position(lat, lon); math.Abs(gotRow-row) > 1e-9 || math.Abs(gotColumn-column) > 1e-9 {
				t.Errorf("%s: the centre of cell (%g, %g) reads back as (%v, %v)", one.name, row, column, gotRow, gotColumn)
			}
		}
	}
}

// TestCentresLandWhereTheGridSaysTheyDo checks each grid's centres against
// arithmetic done from the grid's own definition rather than through its
// Centre method, so a placement that agreed with itself could not pass.
func TestCentresLandWhereTheGridSaysTheyDo(t *testing.T) {
	t.Run("projected", func(t *testing.T) {
		grid := theProjectedGrid(t)
		for _, cell := range [][2]int{{0, 0}, {10, 20}, {764, 699}} {
			row, column := float64(cell[0]), float64(cell[1])
			// The projection's own forward transform says where this cell's centre
			// is in the projected plane: east of the origin by the column, and south
			// of the upper edge by the row, since the rows run south.
			wantEast := grid.XOffset + (column+0.5)*grid.XSize
			wantNorth := -grid.YOffset + (row+0.5)*grid.YSize
			lat, lon := grid.Centre(row, column)
			gotEast, gotNorth := grid.Projection.Forward(lat, lon)
			if math.Abs(gotEast-wantEast) > 1e-6 || math.Abs(gotNorth-wantNorth) > 1e-6 {
				t.Errorf("cell (%g, %g) projects to (%v, %v) km, want (%v, %v)",
					row, column, gotEast, gotNorth, wantEast, wantNorth)
			}
		}
	})
	t.Run("latitude-longitude", func(t *testing.T) {
		grid := theLatitudeLongitudeGrid()
		for _, cell := range [][2]int{{0, 0}, {10, 20}, {389, 389}} {
			row, column := float64(cell[0]), float64(cell[1])
			wantLat := 48.991 + (row+0.5)*0.018
			wantLon := -0.0145 + (column+0.5)*0.029
			lat, lon := grid.Centre(row, column)
			if math.Abs(lat-wantLat) > 1e-9 || math.Abs(lon-wantLon) > 1e-9 {
				t.Errorf("cell (%g, %g) is at %g, %g, want %g, %g", row, column, lat, lon, wantLat, wantLon)
			}
		}
		// Row 0 is the southernmost row, which is the one fact a latitude-longitude
		// grid cannot have deduced from its own numbers and the reason the product
		// states it: the first published axis value is the centre of the first row,
		// at 49 degrees north.
		if lat, _ := grid.Centre(0, 0); math.Abs(lat-49.0) > 1e-9 {
			t.Errorf("the first row's centre is %g degrees north, want 49", lat)
		}
		if _, lon := grid.Centre(0, 0); math.Abs(lon-0.0) > 1e-9 {
			t.Errorf("the first column's centre is %g degrees east, want 0", lon)
		}
	})
}

// TestPositionsOffTheGridComeBackAsTheyAre is the sampler's other input: a position
// outside the cells is not an error to a placement, because being off the grid is a
// fact about the position and the caller turns it into missing coverage — a
// placement that clamped an index would make the sea north of Denmark read as the
// weather at Den Helder. Fractional positions are used so the claim holds whichever
// way a grid's rows run, which is the one thing the two kinds disagree about.
func TestPositionsOffTheGridComeBackAsTheyAre(t *testing.T) {
	grids := []struct {
		name string
		grid Grid
	}{
		{"projected", theProjectedGrid(t)},
		{"latitude-longitude", theLatitudeLongitudeGrid()},
	}
	for _, one := range grids {
		rows, columns := one.grid.Extent()
		if rows < 1 || columns < 1 {
			t.Fatalf("%s: extent %d by %d", one.name, rows, columns)
		}
		for _, cell := range [][2]float64{
			{-1.5, -1.5}, {-0.5, 12.25},
			{float64(rows) + 0.25, 7.5},
			{float64(rows - 1), float64(columns) + 2.75},
		} {
			row, column := cell[0], cell[1]
			lat, lon := one.grid.Centre(row, column)
			if gotRow, gotColumn := one.grid.Position(lat, lon); math.Abs(gotRow-row) > 1e-9 || math.Abs(gotColumn-column) > 1e-9 {
				t.Errorf("%s: a position at (%v, %v), outside the %d by %d grid, reads back as (%v, %v)",
					one.name, row, column, rows, columns, gotRow, gotColumn)
			}
		}
	}
}

// TestUnitsNameTheCellsOwnMeasurement is what makes a CellSize readable: the number
// has to arrive with the thing it is measured in, because a metre figure for a grid
// stated in degrees would have to be taken at some latitude the grid says nothing
// about.
func TestUnitsNameTheCellsOwnMeasurement(t *testing.T) {
	projected := theProjectedGrid(t)
	if got := projected.Units(); got != "KM,KM" {
		t.Errorf("the projected grid states its axes as %q, want the kilometres its projection emits", got)
	}
	if width, height := projected.CellSize(); width != 1 || height != 1 {
		t.Errorf("the projected grid's cells are %v by %v, want 1 by 1 km", width, height)
	}
	model := theLatitudeLongitudeGrid()
	if got := model.Units(); got != "degrees_east,degrees_north" {
		t.Errorf("the model grid states its axes as %q, want the degrees its file names them", got)
	}
	if width, height := model.CellSize(); width != 0.029 || height != 0.018 {
		t.Errorf("the model grid's cells are %v by %v degrees, want 0.029 by 0.018", width, height)
	}
}
