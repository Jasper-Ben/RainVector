// SPDX-License-Identifier: MIT

package geo

import "math"

// Grid places a rectangular grid of samples on the Earth and reads a position
// back onto it. One interface covers the two shapes RainVector's products
// actually publish, because a sampler that had to know which shape it held would
// be a sampler with two grid rules and one way to get them mixed up:
//
//   - a Projected grid, whose axes are the units of a projection and whose rows
//     grow south while the northing falls, as the radar product's polar
//     stereographic grid does (DESIGN.md 4.1);
//   - a LatitudeLongitude grid, whose axes are degrees and whose rows grow north
//     with the latitude, as a numerical model's regular lat-lon grid does
//     (docs/feasibility/knmi-longer-range-forecast.md).
//
// Both count cell centres, so the centre of cell (r, c) is exactly (r, c): a
// position that falls on a cell centre reads that cell alone, whichever grid it
// is read on.
type Grid interface {
	// Position returns the fractional row and column of a WGS84 position in
	// degrees. Values outside [0, rows) and [0, columns) are returned as they
	// are: being off the grid is a fact about the position, not an error, and
	// the sampler turns it into missing coverage.
	Position(latDeg, lonDeg float64) (row, column float64)

	// Centre returns the WGS84 position in degrees of a fractional (row, column)
	// position, so a reader can name the cell it sampled rather than the number
	// it landed on.
	Centre(row, column float64) (latDeg, lonDeg float64)

	// CellSize is one cell's width and height as absolute values in the units
	// Units names. They are stated in the grid's own units on purpose: a metre
	// figure would have to be computed at some latitude a grid stated in degrees
	// knows nothing about, since the same 0.029 degrees is 2115.6 m at 49 degrees
	// north and 1803.2 m at 56 (docs/feasibility/knmi-longer-range-forecast.md).
	CellSize() (width, height float64)

	// Units is the grid's own word for its two axes, and is what makes a CellSize
	// readable rather than merely numeric.
	Units() string

	// Extent is the size of the grid in cells: a position outside it is not
	// covered, whichever side of it it falls.
	Extent() (rows, columns int)
}

// Projected is a grid laid out in the units of a polar stereographic projection.
//
// YOffset is the magnitude of a negative northing, which is how KNMI states
// geo_row_offset and why the placement formula negates it: this projection puts
// the Netherlands at a northing of about -3650 km, so adding the offset instead
// of subtracting it places the grid near longitude 180 while every other number
// in the file still looks right (DESIGN.md 4.1, verified against the file's own
// corners by knmi.CheckGeometry).
type Projected struct {
	Projection *PolarStereographic

	Rows    int
	Columns int

	XOffset float64 // easting of the corner of cell (0, 0), CRS units
	YOffset float64 // magnitude of the corner's northing, CRS units
	XSize   float64 // east-west edge of a cell, CRS units; positive
	YSize   float64 // north-south edge of a cell, CRS units; negative

	// DimensionUnits is the grid's own word for its axes as the product states
	// them — "KM,KM" for a KNMI raster — which is what an answer quotes beside a
	// cell size. It is carried here rather than derived from the projection so
	// that the units an answer names are the ones the payload named, even where
	// a projection string leaves its own unit unstated.
	DimensionUnits string
}

var _ Grid = (*Projected)(nil)

// Position places a coordinate on this grid, as Grid describes placing; the
// methods below are that interface implemented against the radar's projected
// axes, and differ from the latitude-longitude grid's only in the maths.
func (g *Projected) Position(latDeg, lonDeg float64) (row, column float64) {
	east, north := g.Projection.Forward(latDeg, lonDeg)
	return (north+g.YOffset)/g.YSize - 0.5, (east-g.XOffset)/g.XSize - 0.5
}

// Centre is the inverse of Position, and so is a centre rather than a corner: the
// offsets name the corner of cell (0, 0), while a row and column count centres,
// which is what the half-cell adds. A sampler that read a cell centre as a corner
// would blend four cells at every position that sits exactly on one, and the
// rounding of a trip point would decide which neighbours leaked in.
func (g *Projected) Centre(row, column float64) (latDeg, lonDeg float64) {
	east := g.XOffset + (column+0.5)*g.XSize
	north := -g.YOffset + (row+0.5)*g.YSize
	return g.Projection.Inverse(east, north)
}

// CellSize states the edge of a cell in the grid's own units, which for this
// grid are the projection's metres or, as the payload words them, kilometres.
func (g *Projected) CellSize() (width, height float64) {
	return math.Abs(g.XSize), math.Abs(g.YSize)
}

// Units names the units those edges are stated in, as the payload states them.
func (g *Projected) Units() string { return g.DimensionUnits }

// Extent is how many cells this grid holds.
func (g *Projected) Extent() (rows, columns int) { return g.Rows, g.Columns }

// LatitudeLongitude is a grid whose axes are the coordinates themselves: West
// and South name the corner of cell (0, 0) in degrees — the south-west corner,
// since this is the corner such a grid states — and the steps say how far a
// column and a row advance. Row 0 is therefore the southernmost row and column
// 0 the westernmost, which is the opposite of a projected grid's and the one
// property a latitude-longitude grid cannot have inferred: a square grid read
// with its rows against longitudes says something plausible about the wrong
// cells (docs/feasibility/knmi-longer-range-forecast.md, "Axes named as the
// file names them").
//
// The steps are positive: degrees increase as the indices grow.
type LatitudeLongitude struct {
	Rows    int
	Columns int

	West    float64 // longitude of the corner of cell (0, 0), degrees east
	South   float64 // latitude of the corner of cell (0, 0), degrees north
	LonStep float64 // east-west edge of a cell, degrees
	LatStep float64 // north-south edge of a cell, degrees
}

var _ Grid = (*LatitudeLongitude)(nil)

// Position places a coordinate on this grid: the inverse of Centre, linear in the
// two axes, which is why no projection is involved and why degrees in and degrees
// out are the whole of the arithmetic.
func (g *LatitudeLongitude) Position(latDeg, lonDeg float64) (row, column float64) {
	return (latDeg-g.South)/g.LatStep - 0.5, (lonDeg-g.West)/g.LonStep - 0.5
}

// Centre is the inverse of Position, which is what the half-cell is for: West and
// South name a corner, while a row and column count centres. Stating one without
// the other would put every sample half a cell south-west of where the grid says
// it is, and bilinear weights would quietly absorb the shift.
func (g *LatitudeLongitude) Centre(row, column float64) (latDeg, lonDeg float64) {
	return g.South + (row+0.5)*g.LatStep, g.West + (column+0.5)*g.LonStep
}

// CellSize states the edge of a cell, in degrees, which is the only unit this
// grid measures in.
func (g *LatitudeLongitude) CellSize() (width, height float64) {
	return math.Abs(g.LonStep), math.Abs(g.LatStep)
}

// Units names the axes in the vocabulary the product itself uses: a
// latitude-longitude grid comes out of a CF file, where the two axes are
// degrees_east and degrees_north.
// Units names the degrees the payload's own words state, because a reader that
// guessed kilometres from a number near 0.029 would be wrong by five orders of
// magnitude.
func (g *LatitudeLongitude) Units() string { return "degrees_east,degrees_north" }

// Extent is how many cells this grid holds.
func (g *LatitudeLongitude) Extent() (rows, columns int) { return g.Rows, g.Columns }
