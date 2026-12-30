// SPDX-License-Identifier: MIT

package snapshot

import (
	"fmt"
	"math"
	"strings"

	"github.com/Jasper-Ben/RainVector/internal/geo"
)

// The shapes of the two worlds this format carries. The radar product's is the
// Netherlands on the pole-centred polar stereographic projection of the WGS84
// ellipsoid, true scale at 60 degrees north from Greenwich, a kilometre of ground
// per cell, rows running south from an upper-left corner (DESIGN.md 4.1). The
// model product's is the same country on the sphere its own grid mapping names,
// sampled in degrees (docs/feasibility/knmi-longer-range-forecast.md). What is
// pinned here is the shape of the world these numbers are measured on, not the
// corner or the extent, which belong to the domain each product states.
const (
	domainStandardParallel = 60.0
	domainCentralMeridian  = 0.0
	domainEccentricity     = 0.08181919084462523 // WGS84
	domainSemiMajor        = 6378.137            // km, WGS84, in either spelling
	radiusTolerance        = 0.05                // km, which is how the kilometre spelling rounds
	degreesTolerance       = 1e-9
	originTolerance        = 1e-9
	eccentricityTolerance  = 1e-4

	// domainModelRadius is the earth the model's grid mapping names, in metres —
	// 6371229, not the WGS84 mean radius, which is why it is read from the file
	// rather than assumed.
	domainModelRadius    = 6371229.0
	modelRadiusTolerance = 0.5
)

// radiusInKilometres is the semimajor axis the projection's coordinates are scaled by,
// brought back to kilometres from whatever unit its own string declared — which is why
// the two spellings this repository accepts land on the same number.
func radiusInKilometres(projection *geo.PolarStereographic) float64 {
	if projection.OutputUnit() == "m" {
		return projection.SemiMajor() / 1000
	}
	return projection.SemiMajor()
}

// A payload states where its cells are with five numbers — two offsets, two
// sizes and a CRS — plus four fields that say how to read them. That is enough
// to be plausible and wrong: each of them can stay self-consistent while the grid
// they place lands somewhere else entirely, which is why a reader checks them
// against a pinned profile instead of computing with whatever it was handed
// (docs/protocol.md, "The grid also has to describe this domain rather than
// merely parse").
//
// The profile is chosen by the CRS, because the CRS is what decides the two facts
// a payload's numbers cannot state for themselves: the unit an offset is measured
// in, and whether a row grows south or north. Two profiles exist because two
// products are published — the projected radar grid and a latitude-longitude
// model grid — and each is stated exactly one way. A CRS outside them is refused
// rather than approximated, because a reader that guessed at a projection reports
// plausible rain in the wrong part of the world.
//
// The writer and the reader both ask here, so the two can never disagree about
// what a grid is allowed to say.
type profile struct {
	// Kind is the +proj this profile places.
	Kind string

	// The four placement fields, each with exactly one verified spelling.
	Registration string // pixel registration: a cell is an area, so its coordinates name a corner
	Origin       string // which corner of cell (0, 0) the offsets name
	ParAxes      string // which axis a pixel offset advances
	Units        string // what a cell size is measured in

	// Rows states, for whoever is told a grid was refused, which way the rows
	// grow on this surface.
	Rows string

	// YSizeSign is the sign a cell height must carry for this surface: a row
	// index always grows, so the sign is what says which way that leaves the
	// northing.
	YSizeSign float64
}

// The words a payload states its placement with, each with exactly one verified
// spelling. A snapshot naming another would describe a grid no reader here can
// place, so both the writer and the reader refuse it instead of sampling an
// invented map (DESIGN.md 4.1).
const (
	// registrationCorner says a sample stands for an area, so the coordinates
	// beside it name a corner of that area rather than its centre.
	registrationCorner = "LU"
	originUpperLeft    = "UL"
	originLowerLeft    = "LL"
	axesEastNorth      = "X,Y"
	unitsKilometres    = "KM,KM"
	// unitsDegrees is the vocabulary of the CF file a model grid comes from, where
	// the two axes are degrees east and degrees north — stated in that order
	// because a grid states x before y, whatever the file calls them.
	unitsDegrees = "degrees_east,degrees_north"
)

var profiles = []profile{
	{
		Kind: "stere", Registration: registrationCorner, Origin: originUpperLeft,
		ParAxes: axesEastNorth, Units: unitsKilometres, Rows: "south", YSizeSign: -1,
	},
	{
		Kind: "longlat", Registration: registrationCorner, Origin: originLowerLeft,
		ParAxes: axesEastNorth, Units: unitsDegrees, Rows: "north", YSizeSign: 1,
	},
}

// profileOf names the one way a payload may state a grid on the surface its CRS
// describes, and refuses a CRS this format has no placement for.
func profileOf(grid *Grid) (profile, error) {
	kind, err := geo.ProjKind(grid.CRS)
	if err != nil {
		return profile{}, fmt.Errorf("snapshot: %w", err)
	}
	for _, one := range profiles {
		if one.Kind == kind {
			return one, nil
		}
	}
	return profile{}, fmt.Errorf("snapshot: +proj=%s is not a surface this format knows how to place; the projections its payloads state are %s", kind, placedProjections())
}

// placedProjections is what an operator gets told to look at instead, in the
// order the profiles are stated, so the refusal says which surfaces a reader
// could have come from rather than merely that this one was not recognized.
func placedProjections() string {
	kinds := make([]string, 0, len(profiles))
	for _, one := range profiles {
		kinds = append(kinds, "+proj="+one.Kind)
	}
	return strings.Join(kinds, " and ")
}

// checkPlacement refuses a grid whose placement fields do not say what this
// surface needs. The signs of the cell sizes are part of the statement rather
// than a detail: a grid can name a correct corner in correct units and still
// place every sample on the wrong side of its own origin (DESIGN.md 4.1).
func checkPlacement(grid *Grid) error {
	want, err := profileOf(grid)
	if err != nil {
		return err
	}
	for _, field := range []struct {
		name, value, verified string
	}{
		{"pixelRegistration", grid.Registration, want.Registration},
		{"displayOrigin", grid.DisplayOrigin, want.Origin},
		{"parPixel", grid.ParAxes, want.ParAxes},
		{"dimensionUnits", grid.DimensionUnits, want.Units},
	} {
		if field.value != field.verified {
			return fmt.Errorf("snapshot: grid %s is %q, and only %q says where a cell is on a %s grid",
				field.name, field.value, field.verified, want.Kind)
		}
	}
	if grid.XSize.Float() <= 0 {
		return fmt.Errorf("snapshot: cells %v wide do not run east as a %s grid's do", grid.XSize.Float(), want.Kind)
	}
	if size := grid.YSize.Float(); (size > 0) != (want.YSizeSign > 0) {
		return fmt.Errorf("snapshot: cells %v high would run the wrong way: rows grow %s on a %s grid, so the height has to be stated as %v",
			size, want.Rows, want.Kind, opposite(want.Rows))
	}
	return nil
}

// placementOf is the reader's half of the profile: the grid a payload states, as
// the surface a sampler can ask a question of.
func placementOf(grid *Grid) (geo.Grid, error) {
	want, err := profileOf(grid)
	if err != nil {
		return nil, err
	}
	if err := checkPlacement(grid); err != nil {
		return nil, err
	}
	switch want.Kind {
	case "stere":
		return projectedPlacement(grid)
	default:
		return latitudeLongitudePlacement(grid)
	}
}

// projectedPlacement is the radar product's grid: kilometres from the origin of a
// north polar stereographic projection, cells running east and south from an
// upper-left corner.
func projectedPlacement(grid *Grid) (*geo.Projected, error) {
	projection, err := geo.PolarStereographicFromProj4(grid.CRS)
	if err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	if parallel := projection.StandardParallel(); math.Abs(parallel-domainStandardParallel) > degreesTolerance {
		return nil, fmt.Errorf("snapshot: the payload is projected with a true scale at %g degrees north, not this domain's %g",
			parallel, domainStandardParallel)
	}
	if meridian := projection.CentralMeridian(); math.Abs(meridian-domainCentralMeridian) > degreesTolerance {
		return nil, fmt.Errorf("snapshot: the payload is projected from the meridian %g degrees, not this domain's %g",
			meridian, domainCentralMeridian)
	}
	if eccentric := projection.Eccentricity(); math.Abs(eccentric-domainEccentricity) > eccentricityTolerance {
		return nil, fmt.Errorf("snapshot: the payload is projected on an ellipsoid of eccentricity %.9f, not WGS84's %.9f",
			eccentric, domainEccentricity)
	}
	// Whether the grid is shifted off the projection's own origin is a separate
	// question from which way its rows run, and each hides the other: a false
	// northing moves the whole country by a stated distance, while the corner, the
	// cell size and every sample beside them stay perfectly self-consistent.
	if easting := projection.FalseEasting(); math.Abs(easting) > originTolerance {
		return nil, fmt.Errorf("snapshot: the payload's grid is shifted %v km east of the projection's origin, which is not this domain", easting)
	}
	if northing := projection.FalseNorthing(); math.Abs(northing) > originTolerance {
		return nil, fmt.Errorf("snapshot: the payload's grid is shifted %v km north of the projection's origin, which is not this domain", northing)
	}
	// The grid's own numbers are kilometres, so a projection that emits metres would
	// place every cell a thousand times too far from the origin while the sampler
	// multiplied the two together (DESIGN.md 4.1).
	if unit := projection.OutputUnit(); unit != "km" {
		return nil, fmt.Errorf("snapshot: the projection emits %s while the grid is stated in kilometres", unit)
	}
	// And the scale of it, which no angle carries: halve both axes and the shape, the
	// angles and the units all still read correctly, while every cell lands at half
	// the distance from the origin. Both spellings the provider has published state
	// one Earth, and this is the check that says so rather than a tolerance on the
	// string.
	if radius := radiusInKilometres(projection); math.Abs(radius-domainSemiMajor) > radiusTolerance {
		return nil, fmt.Errorf("snapshot: the payload's projection is scaled by a %v km earth, not the %v km one this domain is measured on",
			radius, domainSemiMajor)
	}
	return &geo.Projected{
		Projection:     projection,
		Rows:           grid.Rows,
		Columns:        grid.Columns,
		XOffset:        grid.XOffset.Float(),
		YOffset:        grid.YOffset.Float(),
		XSize:          grid.XSize.Float(),
		YSize:          grid.YSize.Float(),
		DimensionUnits: grid.DimensionUnits,
	}, nil
}

// latitudeLongitudePlacement is a numerical model's grid: degrees from a
// south-west corner, cells running east and north. Nothing here converts a degree
// into a metre, because a degree is not worth the same at both ends of the
// domain — the same 0.029 degrees is 2115.6 m at 49 degrees north and 1803.2 m at
// 56 (docs/feasibility/knmi-longer-range-forecast.md).
//
// The sphere the file names for its grid mapping is stated but not used: a
// latitude-longitude grid needs no transformation to place a cell, only a radius
// to say how far apart two cells are, and this format quotes the degrees rather
// than a distance measured at a latitude the payload never names.
func latitudeLongitudePlacement(grid *Grid) (*geo.LatitudeLongitude, error) {
	if radius, err := geo.SphereRadiusInMetres(grid.CRS); err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	} else if math.Abs(radius-domainModelRadius) > modelRadiusTolerance {
		return nil, fmt.Errorf("snapshot: the payload's grid mapping is a %.0f m earth, not the %.0f m one the model grid was measured on",
			radius, domainModelRadius)
	}
	// What the radius check cannot see: a string can name the right sphere and
	// still move every coordinate. A grid in degrees is placed by its coordinates,
	// so a shift stated in the projection would be a claim that the payload's
	// corner is not where its cells are, and the samples would go on agreeing with
	// each other.
	if origin, err := geo.LongitudeOriginInDegrees(grid.CRS); err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	} else if origin != 0 {
		return nil, fmt.Errorf("snapshot: the payload's grid counts its longitudes from %v degrees rather than Greenwich, while a grid in degrees places its cells by the longitudes themselves", origin)
	}
	if easting, northing, err := geo.FalseOffsetsInDegrees(grid.CRS); err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	} else if easting != 0 || northing != 0 {
		return nil, fmt.Errorf("snapshot: the payload's grid shifts its coordinates by %v degrees east and %v north, which moves every cell that far from the corner the payload states", easting, northing)
	}
	return &geo.LatitudeLongitude{
		Rows:    grid.Rows,
		Columns: grid.Columns,
		West:    grid.XOffset.Float(),
		South:   grid.YOffset.Float(),
		LonStep: grid.XSize.Float(),
		LatStep: grid.YSize.Float(),
	}, nil
}

// opposite words a wrong row direction for an error message, because the fix is
// always a sign the writer has to change and never a value.
func opposite(direction string) string {
	if direction == "north" {
		return "a positive number"
	}
	return "a negative number"
}
