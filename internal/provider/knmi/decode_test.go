package knmi

import (
	"strings"
	"testing"
	"time"
)

// TestParseFormula covers the sign forms HDFAG writes. The offset's own sign
// follows the operator, so "+-20.24" is a negative offset: reading it as a
// positive one would shift every value of that raster by twice the offset.
func TestParseFormula(t *testing.T) {
	cases := []struct {
		formula string
		scale   float64
		offset  float64
	}{
		{"GEO=0.010000*PV+0.000000", 0.01, 0},
		{"GEO=0.004*PV+0", 0.004, 0},
		{"GEO=0.16*PV+-20.24", 0.16, -20.24},
		{"GEO=0.16*PV-20.24", 0.16, -20.24},
		{"GEO=0.16*PV++20.24", 0.16, 20.24},
		{"GEO=-2*PV--3", -2, 3},
		{"GEO = 0.01 * PV + 0.5", 0.01, 0.5},
		{"GEO=1*PV", 1, 0},
	}
	for _, test := range cases {
		scale, offset, err := parseFormula(test.formula)
		if err != nil {
			t.Errorf("parseFormula(%q): %v", test.formula, err)
			continue
		}
		if scale != test.scale || offset != test.offset {
			t.Errorf("parseFormula(%q) = %v, %v, want %v, %v", test.formula, scale, offset, test.scale, test.offset)
		}
	}

	for _, formula := range []string{
		"",
		"GEO=0*PV+1",
		"GEO=0.01*PV*2",
		"PV*0.01",
		"GEO=0.01+PV",
	} {
		if _, _, err := parseFormula(formula); err == nil {
			t.Errorf("parseFormula(%q) accepted a formula it cannot decode", formula)
		}
	}
}

// TestDecodeRawKeepsSentinelsApart states the distinction the rest of the
// product depends on: a sentinel is not a measurement of zero.
func TestDecodeRawKeepsSentinelsApart(t *testing.T) {
	calibration := Calibration{Scale: 0.01, MissingRaw: 65534, OutOfImage: 65535}
	for _, test := range []struct {
		raw   uint16
		mm    float64
		state ValueState
	}{
		{0, 0, Known},
		{25, 0.25, Known},
		{65534, 0, Missing},
		{65535, 0, OutOfImage},
	} {
		mm, state := calibration.DecodeRaw(test.raw)
		if state != test.state || (state == Known && mm != test.mm) {
			t.Errorf("DecodeRaw(%d) = %v, %v, want %v, %v", test.raw, mm, state, test.mm, test.state)
		}
	}
}

func TestCheckGeometryRejectsUnverifiedGrids(t *testing.T) {
	good := Geometry{
		Rows: 765, Columns: 700, XSize: 1, YSize: -1,
		Registration: "LU", DisplayOrigin: "UL", DimUnits: "KM,KM", ParAxes: "X,Y",
		Proj4: "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +units=km",
	}
	if err := checkGeometry(good); err != nil {
		t.Fatalf("the verified grid was rejected: %v", err)
	}

	cases := map[string]func(*Geometry){
		"a projection this decoder cannot place":   func(g *Geometry) { g.Proj4 = "+proj=merc +lon_0=5" },
		"centimetre cells":                         func(g *Geometry) { g.DimUnits = "CM,CM" },
		"a metre projection on a kilometre grid":   func(g *Geometry) { g.Proj4 = strings.Replace(g.Proj4, "+units=km", "+units=m", 1) },
		"a metre grid on a kilometre projection":   func(g *Geometry) { g.DimUnits = "M,M" },
		"axes the decoder would read transposed":   func(g *Geometry) { g.ParAxes = "Y,X" },
		"a centre rather than corner registration": func(g *Geometry) { g.Registration = "CC" },
		"rows stored bottom first":                 func(g *Geometry) { g.DisplayOrigin = "LL" },
		"no rows":                                  func(g *Geometry) { g.Rows = 0 },
		"cells with no width":                      func(g *Geometry) { g.XSize = 0 },
	}
	for name, breakIt := range cases {
		broken := good
		breakIt(&broken)
		if err := checkGeometry(broken); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// TestStepIntervalNamesThePeriodEndingAtTheLabel pins the helper the interval
// proof in intervals_test.go uses: a label is the end, not the start.
func TestStepIntervalNamesThePeriodEndingAtTheLabel(t *testing.T) {
	label := time.Date(2026, time.December, 13, 6, 0, 0, 0, time.UTC)
	from, to := StepInterval(label, 5*time.Minute)
	if !to.Equal(label) {
		t.Errorf("the interval ends at %v, want the label %v", to, label)
	}
	if want := label.Add(-5 * time.Minute); !from.Equal(want) {
		t.Errorf("the interval starts at %v, want %v", from, want)
	}
}
