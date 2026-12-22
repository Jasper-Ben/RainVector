package geo

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// projGoldens are forward and inverse vectors produced by PROJ 9 for the CRS
// that KNMI writes into its radar forecast files. They are the oracle: the
// numbers below are not recomputed by this package.
type projGoldens struct {
	Schema string `json:"schema"`
	CRS    struct {
		Proj4 string `json:"proj4"`
		Units string `json:"units"`
	} `json:"crs"`
	Forward []struct {
		Name   string  `json:"name"`
		LonDeg float64 `json:"lonDeg"`
		LatDeg float64 `json:"latDeg"`
		EKm    float64 `json:"eKm"`
		NKm    float64 `json:"nKm"`
	} `json:"forward"`
	Inverse []struct {
		EKm    float64 `json:"eKm"`
		NKm    float64 `json:"nKm"`
		LonDeg float64 `json:"lonDeg"`
		LatDeg float64 `json:"latDeg"`
	} `json:"inverse"`
}

func loadGoldens(t *testing.T) projGoldens {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "geo", "knmi-stere-proj-golden.json"))
	if err != nil {
		t.Fatalf("read PROJ goldens: %v", err)
	}
	var g projGoldens
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("decode PROJ goldens: %v", err)
	}
	return g
}

// The transform must agree with PROJ to well below a millimetre: 1e-7 CRS
// units is 0.1 mm, and 1e-9 degrees is 0.1 mm on the ground.
const (
	toleranceKm  = 1e-7
	toleranceDeg = 1e-9
)

func TestForwardMatchesPROJ(t *testing.T) {
	g := loadGoldens(t)
	p, err := PolarStereographicFromProj4(g.CRS.Proj4)
	if err != nil {
		t.Fatalf("parse CRS %q: %v", g.CRS.Proj4, err)
	}
	for _, want := range g.Forward {
		east, north := p.Forward(want.LatDeg, want.LonDeg)
		if math.Abs(east-want.EKm) > toleranceKm || math.Abs(north-want.NKm) > toleranceKm {
			t.Errorf("forward(%s lat=%v lon=%v) = (%.9f, %.9f), want (%.9f, %.9f)",
				want.Name, want.LatDeg, want.LonDeg, east, north, want.EKm, want.NKm)
		}
	}
}

func TestInverseMatchesPROJ(t *testing.T) {
	g := loadGoldens(t)
	p, err := PolarStereographicFromProj4(g.CRS.Proj4)
	if err != nil {
		t.Fatalf("parse CRS %q: %v", g.CRS.Proj4, err)
	}
	for _, want := range g.Inverse {
		lat, lon := p.Inverse(want.EKm, want.NKm)
		if math.Abs(lat-want.LatDeg) > toleranceDeg || math.Abs(wrapLon(lon)-wrapLon(want.LonDeg)) > toleranceDeg {
			t.Errorf("inverse(%.4f, %.4f) = (lat %.9f, lon %.9f), want (lat %.9f, lon %.9f)",
				want.EKm, want.NKm, lat, lon, want.LatDeg, want.LonDeg)
		}
	}
}

// wrapLon brings a longitude to (-180, 180] so that the same point expressed
// as 180 or -180 compares equal.
func wrapLon(lon float64) float64 {
	for lon <= -180 {
		lon += 360
	}
	for lon > 180 {
		lon -= 360
	}
	return lon
}

func TestRejectsUnknownProjection(t *testing.T) {
	if _, err := PolarStereographicFromProj4("+proj=tmerc +lat_0=52 +lon_0=5"); err == nil {
		t.Error("accepted a non-stereographic CRS without complaining")
	}
}

func TestRejectsUnknownUnits(t *testing.T) {
	if _, err := PolarStereographicFromProj4("+proj=stere +lat_0=90 +lat_ts=60 +a=6378137 +b=6356752 +units=fathoms"); err == nil {
		t.Error("accepted an unrecognised linear unit without complaining")
	}
}

// TestOutputUnit: both spellings of the verified projection emit kilometres, which is
// what the grid metadata beside them is stated in. One states its axes in metres and
// says so; the other states axes in kilometres and says nothing, which is how KNMI's
// grid metadata has been published, and whose numbers are kilometres all the same
// because everything the projection emits is derived from the semimajor axis.
func TestOutputUnit(t *testing.T) {
	for _, proj4 := range []string{
		"+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +x_0=0 +y_0=0 +units=km",
		"+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378.14 +b=6356.75 +x_0=0 y_0=0",
	} {
		projection, err := PolarStereographicFromProj4(proj4)
		if err != nil {
			t.Fatalf("%s: %v", proj4, err)
		}
		if got := projection.OutputUnit(); got != "km" {
			t.Errorf("%s: emits %s, want km", proj4, got)
		}
	}
	metric, err := PolarStereographicFromProj4("+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +units=m")
	if err != nil {
		t.Fatal(err)
	}
	if got := metric.OutputUnit(); got != "m" {
		t.Errorf("a metre projection emits %s; a reader that trusts this would place a kilometre grid a thousand times too wide", got)
	}
}

// TestNumbersThatAreNotPlaces: `NaN` is a number to strconv, and every check that a
// meridian, a parallel or an origin is this domain's is a subtraction followed by a
// comparison — and NaN compares false against everything, so it passes them all on its
// way to answering NaN for every address on earth.
func TestNumbersThatAreNotPlaces(t *testing.T) {
	for _, proj4 := range []string{
		"+proj=stere +lat_0=90 +lon_0=0 +lat_ts=NaN +a=6378137 +b=6356752 +units=km",
		"+proj=stere +lat_0=90 +lon_0=NaN +lat_ts=60 +a=6378137 +b=6356752 +units=km",
		"+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +x_0=Inf +units=km",
		"+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +y_0=-inf +units=km",
		"+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=1e999 +b=6356752 +units=km",
	} {
		if _, err := PolarStereographicFromProj4(proj4); err == nil {
			t.Errorf("%s was accepted as a projection, and would answer with infinities or worse", proj4)
		} else if !strings.Contains(err.Error(), "finite") && !strings.Contains(err.Error(), "not a number") {
			t.Errorf("%s was refused for the wrong reason: %v", proj4, err)
		}
	}
}
