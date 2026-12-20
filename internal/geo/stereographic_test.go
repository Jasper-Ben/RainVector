package geo

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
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
