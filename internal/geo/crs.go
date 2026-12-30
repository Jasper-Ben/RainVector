// SPDX-License-Identifier: MIT

package geo

import (
	"fmt"
	"sort"
)

// ProjKind names the projection a PROJ.4 string asks for. It is the first
// question a reader asks a grid, because it decides how the numbers beside it are
// read: the same four offsets place a grid in kilometres running south on one
// surface and in degrees running north on another.
//
// The kind is not a licence to proceed. Whoever hears it still has to parse the
// projection it names and check its parameters, because a string can name a
// projection it does not actually describe.
func ProjKind(proj4 string) (string, error) {
	params, err := parseProj4(proj4)
	if err != nil {
		return "", err
	}
	return params["proj"], nil
}

// SphereRadiusInMetres is the radius of the sphere a latitude-longitude grid
// mapping states, which is the only size such a mapping can give: the coordinates
// themselves are angles, so nothing in the string is a distance until two of them
// are compared.
//
// The radius is read rather than assumed because both readers of the verified
// model grid measured on the sphere the file names — a sphere of 6371229 m, not
// the WGS84 mean radius — while the catalogue points at EPSG:4326
// (docs/feasibility/knmi-longer-range-forecast.md, "Two Earth definitions are in
// play"). A measurement taken with a guessed radius looks exactly like one taken
// with the right one.
func SphereRadiusInMetres(proj4 string) (float64, error) {
	params, err := latitudeLongitudeParams(proj4)
	if err != nil {
		return 0, err
	}
	radius, err := requiredNumber(params, "a")
	if err != nil {
		return 0, err
	}
	// Both axes spelled is how a sphere is written for a reader that has not been
	// told the flattening convention; either way the two have to agree, because an
	// ellipsoid is not the earth a latitude-longitude grid mapping states.
	if stated, ok := params["b"]; ok {
		other, err := parseNumber("b", stated)
		if err != nil {
			return 0, err
		}
		if other != radius {
			return 0, fmt.Errorf("geo: +a=%v and +b=%v are two different axes, which is an ellipsoid rather than a sphere", radius, other)
		}
	}
	if flattening, ok := params["e"]; ok && flattening != "0" {
		return 0, fmt.Errorf("geo: +e=%s is a flattened earth, which a latitude-longitude grid mapping does not state", flattening)
	}
	if flattening, ok := params["es"]; ok && flattening != "0" {
		return 0, fmt.Errorf("geo: +es=%s is a flattened earth, which a latitude-longitude grid mapping does not state", flattening)
	}
	if radius <= 0 {
		return 0, fmt.Errorf("geo: a sphere of radius %v m is not a planet", radius)
	}
	return radius, nil
}

// LongitudeOriginInDegrees is the meridian a latitude-longitude PROJ.4 string
// counts its longitudes from: the +lon_0 it states, and zero when it states none,
// which is what such a string means when it says nothing.
//
// It is worth asking because a latitude-longitude grid places its cells with the
// longitudes themselves — there is no transformation between a coordinate and a
// place, which is what makes such a grid cheap to read. A reader that took the
// coordinates at face value while the string shifted their origin would place every
// cell that many degrees away from where the payload means them, and every sample
// beside them would stay self-consistent, which is what makes the mistake invisible
// from inside the grid.
func LongitudeOriginInDegrees(proj4 string) (float64, error) {
	params, err := latitudeLongitudeParams(proj4)
	if err != nil {
		return 0, err
	}
	return optionalNumber(params, "lon_0", 0)
}

// FalseOffsetsInDegrees is the false easting and northing a latitude-longitude
// PROJ.4 string states, in degrees, zero when it states none. PROJ applies them to
// the coordinates of such a projection exactly as it applies metres to a projected
// one, so a grid that carried them would put its cells somewhere else than its
// stated corner says — and, like a shifted meridian, would look consistent from
// inside.
func FalseOffsetsInDegrees(proj4 string) (easting, northing float64, err error) {
	params, err := latitudeLongitudeParams(proj4)
	if err != nil {
		return 0, 0, err
	}
	if easting, err = optionalNumber(params, "x_0", 0); err != nil {
		return 0, 0, err
	}
	if northing, err = optionalNumber(params, "y_0", 0); err != nil {
		return 0, 0, err
	}
	return easting, northing, nil
}

// latitudeLongitudeParams reads the parameters of a string that claims to be a
// latitude-longitude grid mapping, refusing anything else: a shift is only
// meaningful in the units the projection answers in.
func latitudeLongitudeParams(proj4 string) (map[string]string, error) {
	params, err := parseProj4(proj4)
	if err != nil {
		return nil, err
	}
	if kind := params["proj"]; kind != "longlat" {
		return nil, fmt.Errorf("geo: +proj=%s is not a latitude-longitude grid mapping, so its shifts, its earth and its meridian are not the ones a degree grid states", kind)
	}
	for _, name := range sortedKeys(params) {
		if verifiedLongLatParameters[name] || isIgnored(name, params[name]) {
			continue
		}
		return nil, fmt.Errorf("geo: +%s=%s is not a parameter of a latitude-longitude grid mapping that has been read here, and one the reader does not read is a placement or an earth changed in silence",
			name, params[name])
	}
	return params, nil
}

// verifiedLongLatParameters are the PROJ.4 parameters this module has actually read
// a latitude-longitude grid mapping through: the projection itself, the earth stated
// as one sphere, and the three shifts that would move the grid. `parseProj4` already
// refuses the parameters no projection here reads at all; this is the narrower list of
// what a degree grid is read through, because a parameter can be meaningful in the
// stereographic grid's metres and meaningless here — `+units` is that case.
//
// The list is what makes a parameter a decision rather than an oversight. A mapping
// string is a set of instructions, and PROJ honours several that change what the
// coordinates mean without changing any number a reader of the grid sees — `+pm`
// counts longitudes from another meridian, `+datum` or `+towgs84` moves the whole
// earth under them, `+units` says the axes are in something other than degrees. A
// denylist would be extended one such key at a time by whoever met it first, so
// anything not on this list is refused and the refusal names it: `+R` is refused with
// the rest, although it can spell the very same sphere as `+a`, because the files
// this product was verified against name the radius as `+a`
// (docs/feasibility/knmi-longer-range-forecast.md).
var verifiedLongLatParameters = map[string]bool{
	"proj":  true,
	"a":     true,
	"b":     true,
	"e":     true,
	"es":    true,
	"lon_0": true,
	"x_0":   true,
	"y_0":   true,
}

func sortedKeys(params map[string]string) []string {
	names := make([]string, 0, len(params))
	for name := range params {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
