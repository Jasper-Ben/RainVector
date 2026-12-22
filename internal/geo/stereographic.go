// Package geo holds the coordinate transforms RainVector needs, verified
// against PROJ rather than reimplemented from a sketch.
package geo

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// meanEarthRadiusMetres is the IUGG mean earth radius, used where a route's
// spherical geometry is close enough: the difference against the ellipsoid
// is well under a second per hour at cycling speeds.
const meanEarthRadiusMetres = 6371008.8

// GreatCircleMetres is the haversine distance between two WGS84 positions
// in degrees, on the spherical earth used for route timing and subdivision.
func GreatCircleMetres(lat1, lon1, lat2, lon2 float64) float64 {
	φ1, φ2 := lat1*math.Pi/180, lat2*math.Pi/180
	Δφ, Δλ := φ2-φ1, (lon2-lon1)*math.Pi/180
	h := math.Sin(Δφ/2)*math.Sin(Δφ/2) + math.Cos(φ1)*math.Cos(φ2)*math.Sin(Δλ/2)*math.Sin(Δλ/2)
	return 2 * meanEarthRadiusMetres * math.Asin(math.Sqrt(h))
}

// PolarStereographic is the ellipsoidal polar stereographic projection: the
// aspect KNMI writes into its radar grid metadata. It is evaluated through the
// conformal-latitude auxiliary sphere, which reproduces PROJ to well under a
// millimetre over the whole domain (see the PROJ golden vectors in testdata).
//
// The projection is deliberately narrow: it accepts only the parameter shapes
// that have been checked against PROJ, and reports an error on anything else
// instead of guessing what the numbers might mean.
type PolarStereographic struct {
	ecc          float64 // first eccentricity of the ellipsoid
	lon0         float64 // reference longitude, radians
	latTS        float64 // the parallel where the scale is true, radians
	x0, y0       float64 // false easting and northing, metres
	k            float64 // rho = k * t(phi), metres
	unitsPerUnit float64 // metres per CRS unit (1000 for a +units=km CRS)
	semiMajor    float64 // the +a as written, whatever unit that was
}

// PolarStereographicFromProj4 parses a PROJ.4 string such as the one stored in
// a KNMI forecast file:
//
//	+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752
//	+x_0=0 +y_0=0 +units=km
func PolarStereographicFromProj4(proj4 string) (*PolarStereographic, error) {
	params, err := parseProj4(proj4)
	if err != nil {
		return nil, err
	}
	if got := params["proj"]; got != "stere" {
		return nil, fmt.Errorf("geo: +proj=%q is not the verified polar stereographic", got)
	}
	lat0, err := requiredAngle(params, "lat_0")
	if err != nil {
		return nil, err
	}
	if math.Abs(lat0-math.Pi/2) > 1e-12 {
		return nil, fmt.Errorf("geo: +lat_0=%v is not the north polar aspect that has been verified against PROJ", params["lat_0"])
	}
	latTS, err := requiredAngle(params, "lat_ts")
	if err != nil {
		return nil, err
	}
	lon0, err := optionalAngle(params, "lon_0", 0)
	if err != nil {
		return nil, err
	}
	a, err := requiredNumber(params, "a")
	if err != nil {
		return nil, err
	}
	b, err := requiredNumber(params, "b")
	if err != nil {
		return nil, err
	}
	if !(b > 0 && b <= a) {
		return nil, fmt.Errorf("geo: semiminor axis b=%v does not fit inside a=%v", b, a)
	}
	x0, err := optionalNumber(params, "x_0", 0)
	if err != nil {
		return nil, err
	}
	y0, err := optionalNumber(params, "y_0", 0)
	if err != nil {
		return nil, err
	}
	if _, ok := params["k_0"]; ok {
		return nil, fmt.Errorf("geo: +k_0 is not verified against PROJ for this projection; use +lat_ts")
	}
	perMetre, err := linearScale(params)
	if err != nil {
		return nil, err
	}

	ecc2 := 1 - (b*b)/(a*a)
	ecc := math.Sqrt(ecc2)
	ts := tFunction(latTS, ecc)
	if ts == 0 {
		return nil, fmt.Errorf("geo: +lat_ts=%v degenerates", params["lat_ts"])
	}
	// True scale at lat_ts means the projected radius there equals the radius of
	// the parallel on the ellipsoid: rho_ts = N(phi_ts) * cos(phi_ts).
	rhoTS := a * math.Cos(latTS) / math.Sqrt(1-ecc2*math.Sin(latTS)*math.Sin(latTS))

	return &PolarStereographic{
		ecc:          ecc,
		lon0:         lon0,
		latTS:        latTS,
		semiMajor:    a,
		x0:           x0,
		y0:           y0,
		k:            rhoTS / ts,
		unitsPerUnit: perMetre,
	}, nil
}

// SemiMajor reports the semimajor axis this projection's coordinates are scaled by,
// in the unit those coordinates come out in. It is the projection's scale: the
// eccentricity says only what shape the earth has, and halving both axes leaves the
// shape untouched while halving every distance.
func (p *PolarStereographic) SemiMajor() float64 { return p.semiMajor / p.unitsPerUnit }

// OutputUnit names the linear unit this projection's own coordinates come out in,
// which is not always the unit its string declares. A PROJ string states its axes in
// metres unless `+units` rescales them, and everything the projection emits is
// derived from the semimajor axis — so a file that states `+a=6378.14` with no
// `+units` at all, which is one way KNMI's grid metadata has been published, emits
// kilometres, while `+a=6378137 +units=m` emits metres. What is being asked here is
// the unit of the numbers, not the intent behind the string.
func (p *PolarStereographic) OutputUnit() string {
	if p.semiMajor/p.unitsPerUnit < 100_000 {
		return "km"
	}
	return "m"
}

// Units names the linear unit of the CRS this projection was built for.
func (p *PolarStereographic) Units() string {
	if p.unitsPerUnit == 1 {
		return "m"
	}
	return "km"
}

// StandardParallel reports the latitude in degrees whose scale is true, the
// +lat_ts this projection was built with.
func (p *PolarStereographic) StandardParallel() float64 { return p.latTS * 180 / math.Pi }

// CentralMeridian reports the longitude in degrees this projection's north lies
// along, the +lon_0 it was built with.
func (p *PolarStereographic) CentralMeridian() float64 { return p.lon0 * 180 / math.Pi }

// FalseEasting and FalseNorthing report the +x_0 and +y_0 the projection was built
// with, in CRS units: where the projection's own origin sits in the coordinates it
// emits. They matter for the same reason the ellipsoid does — the numbers beside them
// stay self-consistent while everything they place moves elsewhere.
func (p *PolarStereographic) FalseEasting() float64  { return p.x0 / p.unitsPerUnit }
func (p *PolarStereographic) FalseNorthing() float64 { return p.y0 / p.unitsPerUnit }

// Eccentricity reports the first eccentricity of the ellipsoid the projection was
// built on. It is how an ellipsoid is recognised after a file has written its axes
// in metres, or in kilometres, or rounded to two decimals, which is what the
// published files do.
func (p *PolarStereographic) Eccentricity() float64 { return p.ecc }

// Forward returns the easting and northing, in CRS units, of a WGS84 position
// given in degrees.
func (p *PolarStereographic) Forward(latDeg, lonDeg float64) (east, north float64) {
	phi := latDeg * math.Pi / 180
	lambda := lonDeg*math.Pi/180 - p.lon0
	rho := p.k * tFunction(phi, p.ecc)
	e := p.x0 + rho*math.Sin(lambda)
	n := p.y0 - rho*math.Cos(lambda)
	return e / p.unitsPerUnit, n / p.unitsPerUnit
}

// Inverse returns the WGS84 latitude and longitude in degrees of an easting and
// northing given in CRS units. Longitudes come back in (-180, 180].
func (p *PolarStereographic) Inverse(east, north float64) (latDeg, lonDeg float64) {
	dx := east*p.unitsPerUnit - p.x0
	dy := north*p.unitsPerUnit - p.y0
	rho := math.Hypot(dx, dy)
	lon := math.Atan2(dx, -dy) + p.lon0
	if rho == 0 {
		return 90, normalizeLongitude(lon * 180 / math.Pi)
	}
	t := rho / p.k
	phi := math.Pi/2 - 2*math.Atan(t)
	for range 12 {
		next := math.Pi/2 - 2*math.Atan(t*scaleFactor(phi, p.ecc))
		if math.Abs(next-phi) < 1e-15 {
			phi = next
			break
		}
		phi = next
	}
	return phi * 180 / math.Pi, normalizeLongitude(lon * 180 / math.Pi)
}

// tFunction is the conformal-latitude tangent half-angle, tan(pi/4 - chi/2),
// written directly in terms of the geodetic latitude.
func tFunction(phi, ecc float64) float64 {
	return math.Tan(math.Pi/4-phi/2) / scaleFactor(phi, ecc)
}

// scaleFactor is ((1 - e sin phi) / (1 + e sin phi))^(e/2).
func scaleFactor(phi, ecc float64) float64 {
	s := ecc * math.Sin(phi)
	return math.Pow((1-s)/(1+s), ecc/2)
}

func normalizeLongitude(lon float64) float64 {
	lon = math.Mod(lon, 360)
	if lon <= -180 {
		lon += 360
	}
	if lon > 180 {
		lon -= 360
	}
	return lon
}

// parseProj4 splits a PROJ.4 string into its plus-prefixed key/value pairs.
func parseProj4(proj4 string) (map[string]string, error) {
	out := map[string]string{}
	for _, token := range strings.Fields(proj4) {
		key, value, found := strings.Cut(strings.TrimPrefix(token, "+"), "=")
		if key == "" {
			return nil, fmt.Errorf("geo: unparsable PROJ.4 token %q", token)
		}
		if !found {
			value = ""
		}
		out[key] = value
	}
	if _, ok := out["proj"]; !ok {
		return nil, fmt.Errorf("geo: PROJ.4 string has no +proj: %q", proj4)
	}
	for _, key := range []string{"ellps", "zone", "datum", "towgs84", "nadgrids", "no_defs", "over", "south", "R", "lat_1", "lat_2", "alpha", "gamma"} {
		if value, ok := out[key]; ok && !isIgnored(key, value) {
			return nil, fmt.Errorf("geo: PROJ.4 parameter +%s=%q is not verified against PROJ for this projection", key, value)
		}
	}
	return out, nil
}

// isIgnored allows only the inert spellings of non-geographic parameters.
func isIgnored(key, value string) bool {
	switch key {
	case "no_defs", "over":
		return true
	default:
		return false
	}
}

func linearScale(params map[string]string) (float64, error) {
	switch params["units"] {
	case "", "m":
		return 1, nil
	case "km":
		return 1000, nil
	default:
		return 0, fmt.Errorf("geo: unsupported +units=%q", params["units"])
	}
}

func requiredAngle(params map[string]string, key string) (float64, error) {
	value, err := requiredNumber(params, key)
	if err != nil {
		return 0, err
	}
	return value * math.Pi / 180, nil
}

func optionalAngle(params map[string]string, key string, absent float64) (float64, error) {
	value, err := optionalNumber(params, key, absent)
	if err != nil {
		return 0, err
	}
	return value * math.Pi / 180, nil
}

func requiredNumber(params map[string]string, key string) (float64, error) {
	raw, ok := params[key]
	if !ok {
		return 0, fmt.Errorf("geo: PROJ.4 string is missing +%s", key)
	}
	return parseNumber(key, raw)
}

func optionalNumber(params map[string]string, key string, absent float64) (float64, error) {
	raw, ok := params[key]
	if !ok || raw == "" {
		return absent, nil
	}
	return parseNumber(key, raw)
}

func parseNumber(key, raw string) (float64, error) {
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("geo: +%s=%q is not a number", key, raw)
	}
	// A number that is not finite is not a place. `NaN` parses, and every test that a
	// coordinate, an axis or an origin is this domain's is a subtraction and a
	// comparison — and NaN compares false against everything, so it slips past them
	// all and the projection goes on to answer NaN for every address on earth.
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("geo: +%s=%q is not a finite number", key, raw)
	}
	return value, nil
}
