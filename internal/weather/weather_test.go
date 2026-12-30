// SPDX-License-Identifier: MIT

package weather_test

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/geo"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/weather"
)

// A three-by-three 25 km synthetic grid with one 5-minute step: test
// positions come from the grid's own cell centers, while every expected
// value is worked out by hand (raw 50 is 0.5 mm at scale 0.01, and 0.5 mm
// across five minutes is 6 mm/h).
func testGrid(t *testing.T) (*weather.Grid, *geo.PolarStereographic) {
	t.Helper()
	projection, err := geo.PolarStereographicFromProj4(
		"+proj=stere +lat_0=90 +lon_0=0 +lat_ts=70 +a=6371000 +b=6371000 +units=km")
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
	geometry := knmi.Geometry{
		Rows: 3, Columns: 3,
		XOffset: 200, YOffset: 200, XSize: 25, YSize: -25,
	}
	known, excluded := uint16(50), uint16(65535)
	values := []uint16{
		known, known, known,
		known, known, excluded,
		known, known, known,
	}
	from := time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC)
	grid := &weather.Grid{
		Placement: &geo.Projected{
			Projection:     projection,
			Rows:           geometry.Rows,
			Columns:        geometry.Columns,
			XOffset:        geometry.XOffset,
			YOffset:        geometry.YOffset,
			XSize:          geometry.XSize,
			YSize:          geometry.YSize,
			DimensionUnits: "KM,KM",
		},
		Reference: from.Add(-5 * time.Minute),
		Sources:   []string{"synthetic"},
		Steps: []weather.Step{{
			From: from, To: from.Add(5 * time.Minute),
			Calibration: knmi.Calibration{Scale: 0.01, OutOfImage: 65535, MissingRaw: 65534},
			Values:      func() ([]uint16, error) { return values, nil },
		}},
	}
	return grid, projection
}

// at answers at the fractional cell-center position (row, column), where
// cell centers sit at integer coordinates.
func at(t *testing.T, grid *weather.Grid, projection *geo.PolarStereographic, row, column float64, when time.Time) forecast.Sample {
	t.Helper()
	placed, ok := grid.Placement.(*geo.Projected)
	if !ok {
		t.Fatalf("the test grid's placement is %T, want the projected grid it states", grid.Placement)
	}
	// The corner of the cell whose centre is at (row, column), which is the
	// arithmetic the sampler inverts, done here instead.
	east := placed.XOffset + (column+0.5)*placed.XSize
	north := -placed.YOffset + (row+0.5)*placed.YSize
	lat, lon := projection.Inverse(east, north)
	sample, err := grid.At(forecast.Coordinate{Latitude: lat, Longitude: lon}, when)
	if err != nil {
		t.Fatalf("At(row %v, column %v): %v", row, column, err)
	}
	return sample
}

var stepStart = time.Date(2026, 12, 20, 6, 0, 0, 0, time.UTC)

// TestCellCenterUsesThatCellOnly proves that a trip point exactly on a cell
// center reads just that cell: the masked neighbour cannot dilute it.
func TestCellCenterUsesThatCellOnly(t *testing.T) {
	grid, projection := testGrid(t)
	sample := at(t, grid, projection, 1, 2, stepStart.Add(90*time.Second)) // dead centre of the excluded cell
	if sample.Available {
		t.Fatalf("the centre of an excluded cell read as %v mm/h", sample.RateMMPerHour)
	}
	// The cell next to it is known even though the excluded cell touches it.
	sample = at(t, grid, projection, 1, 1, stepStart)
	if !sample.Available || sample.RateMMPerHour != 6 {
		t.Fatalf("known centre read %+v, want 6 mm/h available", sample)
	}
	if sample.IntervalFrom != stepStart || !sample.IntervalTo.Equal(stepStart.Add(5*time.Minute)) {
		t.Errorf("interval = [%v,%v), want the step's five minutes", sample.IntervalFrom, sample.IntervalTo)
	}
}

// TestMaskedNeighbourLeavesSampleUnknown pins the policy recorded in
// docs/feasibility/knmi-domain-mask.md: within a valid snapshot, a masked
// cell with positive interpolation weight makes the sample unknown — a
// departure touching the domain edge cannot claim that stretch as covered.
// The interval is still named, so integration splits at the edges around it.
func TestMaskedNeighbourLeavesSampleUnknown(t *testing.T) {
	grid, projection := testGrid(t)
	edge := at(t, grid, projection, 1, 1.5, stepStart) // half known 0.5 mm, half excluded
	if edge.Available {
		t.Errorf("mask edge read %v mm/h, want unknown", edge.RateMMPerHour)
	}
	if !edge.IntervalFrom.Equal(stepStart) || !edge.IntervalTo.Equal(stepStart.Add(5*time.Minute)) {
		t.Errorf("unknown edge sample lost its interval: [%v,%v)", edge.IntervalFrom, edge.IntervalTo)
	}
}

// TestBilinearBetweenKnownCells takes the exact midpoint of two known
// centres: with equal values the average must be the same 6 mm/h, proving
// the weights sum to one across cell centers.
func TestBilinearBetweenKnownCells(t *testing.T) {
	grid, projection := testGrid(t)
	middle := at(t, grid, projection, 0.5, 0.5, stepStart)
	if !middle.Available || middle.RateMMPerHour != 6 {
		t.Errorf("cell-centre midpoint read %+v, want 6 mm/h", middle)
	}
}

// TestOutsideGridAndHorizonAreUnknown, never dry.
func TestOutsideGridAndHorizonAreUnknown(t *testing.T) {
	grid, projection := testGrid(t)
	if sample := at(t, grid, projection, 1, 5, stepStart); sample.Available {
		t.Errorf("east of the grid read %v mm/h, want unknown", sample.RateMMPerHour)
	}
	if sample := at(t, grid, projection, 1, 1, stepStart.Add(5*time.Minute)); sample.Available {
		t.Errorf("the instant the step ends read %v mm/h, want unknown", sample.RateMMPerHour)
	}
	if sample := at(t, grid, projection, 1, 1, stepStart.Add(-time.Second)); sample.Available {
		t.Errorf("before the step began read %v mm/h, want unknown", sample.RateMMPerHour)
	}
}

// TestAccumulationBecomesARate proves the interval-aware conversion: the
// rasters hold a depth, and dividing by the step's five minutes is what
// makes mm/h honest. An empty step is a known zero, not unknown.
func TestAccumulationBecomesARate(t *testing.T) {
	grid, projection := testGrid(t)
	grid.Steps[0].Values = func() ([]uint16, error) { return make([]uint16, 9), nil }
	sample := at(t, grid, projection, 1, 1, stepStart)
	if !sample.Available || sample.RateMMPerHour != 0 {
		t.Errorf("dry step read %+v, want a known zero rate", sample)
	}
}

// TestEveryRasterIsDecodedOnce: a departure comparison revisits the same
// steps for every candidate, and decoding a KNMI raster takes milliseconds,
// so reading one twice is the difference between a fast comparison and a
// six-second one. Alternating between steps must still answer with the
// interval each instant belongs to.
func TestEveryRasterIsDecodedOnce(t *testing.T) {
	grid, projection := testGrid(t)
	calibration := grid.Steps[0].Calibration
	grid.Steps = nil
	var reads [3]int
	for step := range 3 {
		grid.Steps = append(grid.Steps, weather.Step{
			From:        stepStart.Add(time.Duration(step) * 5 * time.Minute),
			To:          stepStart.Add(time.Duration(step+1) * 5 * time.Minute),
			Calibration: calibration,
			Values: func() ([]uint16, error) {
				reads[step]++
				// 0.5, 1.5 and 2.5 mm across five minutes: 6, 18 and
				// 30 mm/h, so a step read for the wrong instant shows
				// up as the wrong rate, not just a counter.
				return []uint16{
					uint16(50 + step*100), uint16(50 + step*100), uint16(50 + step*100),
					uint16(50 + step*100), uint16(50 + step*100), uint16(50 + step*100),
					uint16(50 + step*100), uint16(50 + step*100), uint16(50 + step*100),
				}, nil
			},
		})
	}
	wants := [3]float64{6, 18, 30}
	// Forwards across all three steps and back again, the way candidates
	// walk the same steps in overlapping order.
	for _, minutes := range []int64{1, 6, 11, 12, 7, 2} {
		when := stepStart.Add(time.Duration(minutes) * time.Minute)
		step := int(when.Sub(stepStart) / (5 * time.Minute))
		sample := at(t, grid, projection, 1, 1, when)
		if !sample.Available || sample.RateMMPerHour != wants[step] {
			t.Errorf("%s read %v mm/h, want %v", when, sample.RateMMPerHour, wants[step])
		}
	}
	if reads != [3]int{1, 1, 1} {
		t.Errorf("raster reads = %v, want one per step", reads)
	}
}

func TestGridSatisfiesForecastInterface(t *testing.T) {
	var _ forecast.Forecast = (*weather.Grid)(nil)
}

// TestKNMIFixtureParity runs the adapter over the real decoder and the real
// domain mask of the verified wet forecast fixture, with nothing invented:
// a covered cell inside the horizon answers with its interval, the North
// Sea corner the mask excluded stays unknown, and provenance names both
// files the numbers came from.
func TestKNMIFixtureParity(t *testing.T) {
	root := "../../testdata/knmi/"
	product, err := knmi.Open(root + "RAD_NL25_RAC_FM_202612130600.h5")
	if err != nil {
		t.Fatalf("open forecast: %v", err)
	}
	observation, err := knmi.Open(root + "RAD_NL25_RAC_RT_202612130600.h5")
	if err != nil {
		t.Fatalf("open accumulation: %v", err)
	}
	raw, err := os.ReadFile(root + "domain-mask-revisions.json")
	if err != nil {
		t.Fatal(err)
	}
	var revisions map[string]knmi.FileRevision
	if err := json.Unmarshal(raw, &revisions); err != nil {
		t.Fatal(err)
	}
	masked, err := product.WithDomainMask(observation,
		revisions[product.Source.Name], revisions[observation.Source.Name])
	if err != nil {
		t.Fatalf("pair domain mask: %v", err)
	}
	grid, err := weather.KNMI(product, masked)
	if err != nil {
		t.Fatalf("adapt: %v", err)
	}

	reference := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	if !grid.ReferenceTime().Equal(reference) {
		t.Errorf("reference time = %v, want %v", grid.ReferenceTime(), reference)
	}
	provenance := strings.Join(grid.Provenance(), "\n")
	for _, want := range []string{"RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5", "SHA-256"} {
		if !strings.Contains(provenance, want) {
			t.Errorf("provenance %q misses %q", provenance, want)
		}
	}

	inside, err := grid.At(forecast.Coordinate{Latitude: 52.10, Longitude: 5.18}, reference.Add(150*time.Second))
	if err != nil {
		t.Fatalf("sample De Bilt: %v", err)
	}
	if !inside.Available || inside.RateMMPerHour < 0 || math.IsNaN(inside.RateMMPerHour) {
		t.Errorf("covered land cell at 06:02:30 read %+v", inside)
	}
	if want := reference.Add(5 * time.Minute); !inside.IntervalTo.Equal(want) || !inside.IntervalFrom.Equal(reference) {
		t.Errorf("interval = [%v,%v), want [%v,%v)", inside.IntervalFrom, inside.IntervalTo, reference, want)
	}

	// The centre of grid cell (0,0), over water the accumulation never
	// measured: unknown for every step, no matter what the forecast stores.
	excluded, err := grid.At(forecast.Coordinate{Latitude: 55.969161, Longitude: 0.007848}, reference.Add(150*time.Second))
	if err != nil {
		t.Fatalf("sample North Sea corner: %v", err)
	}
	if excluded.Available {
		t.Errorf("mask-excluded corner read %v mm/h, want unknown", excluded.RateMMPerHour)
	}

	late, err := grid.At(forecast.Coordinate{Latitude: 52.10, Longitude: 5.18}, reference.Add(155*time.Minute))
	if err != nil {
		t.Fatalf("sample past the horizon: %v", err)
	}
	if late.Available {
		t.Errorf("08:35 read %v mm/h, want unknown past the 08:05 horizon", late.RateMMPerHour)
	}
}
