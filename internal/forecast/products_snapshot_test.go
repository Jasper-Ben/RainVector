// SPDX-License-Identifier: MIT

package forecast_test

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// The attributed fixture of issue #48: a real forecast, decoded from the verified
// KNMI pair in testdata, normalised into a snapshot payload and opened as one —
// the same bytes the cache would ship, with the provider's own attribution and
// the domain mask folded in (ADR 0008). Its longer-range half is still the
// analytical hourly product: the repository holds no verified longer-range
// snapshot yet, and issue #49's ingestion is what replaces this half with the
// real one. What the pair proves here is that the combined rules are rules about
// real decoded values and real provenance, not about hand-written rates: the
// nowcast half of every figure below came out of a radar composite.

const (
	wetForecastFile     = "RAD_NL25_RAC_FM_202612130600.h5"
	wetAccumulationFile = "RAD_NL25_RAC_RT_202612130600.h5"

	// harmonieRecordFile is the verified reading of one HARMONIE run: the file
	// it was read from, the run's reference time, the interval each of its
	// hours covers and the degree axes of its grid, all measured out of the
	// NetCDF rather than asserted (docs/feasibility/knmi-longer-range-forecast.md).
	harmonieRecordFile = "uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.harmonie.json"
)

// harmonieRecord is the part of that reading this seam can use: the shape of a
// longer-range product and the values the probe recorded for the cells it opened
// the file at. The rasters are not in it, which is why a fixture built from this
// record states a gap wherever it has no value rather than inventing one.
type harmonieRecord struct {
	ReferenceTime string `json:"referenceTime"`
	File          struct {
		Name   string `json:"name"`
		SHA256 string `json:"sha256"`
	} `json:"file"`
	Grid struct {
		Longitude harmonieAxis `json:"longitude"`
		Latitude  harmonieAxis `json:"latitude"`
	} `json:"grid"`
	Steps []struct {
		CoversFrom string `json:"coversFrom"`
		CoversTo   string `json:"coversTo"`
	} `json:"steps"`
	Probes []struct {
		Step      int     `json:"step"`
		Row       int     `json:"row"`
		Column    int     `json:"column"`
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
		Value     float64 `json:"value"`
	} `json:"probes"`
}

// harmonieAxis is one axis of the grid as the record states it: the step between
// cell centres in the axis's own units, and the first and last coordinate the
// grid reaches, which is where its domain ends.
type harmonieAxis struct {
	Step  float64 `json:"step"`
	Units string  `json:"units"`
	First float64 `json:"first"`
	Last  float64 `json:"last"`
}

// verifiedLongRange is a longer-range product shaped by the verified record of a
// real run: the hourly interval, the sixty hours those intervals tile, and the
// degree axes of the grid are read from the record, which is checked here to tile
// contiguously from its own reference time, so an answer that states an hourly
// model states the verified model's shape rather than an assumption about one
// (issue #48 criterion 1). Only the rates are analytical: the record probes 51
// cells at five of its sixty hours, so it carries no hourly series to reuse, and an
// invented raster would be a fixture pretending to be data. The run is anchored at
// the caller's reference time because the verified radar fixture above is from a
// different day; the record's own attribution travels with it.
func verifiedLongRange(t *testing.T, reference time.Time, rates []*float64) *analytical {
	t.Helper()
	record, run, _ := readHarmonieRecord(t)
	if len(record.Steps) != len(rates) {
		t.Fatalf("the record states %d hours and the fixture writes %d rates", len(record.Steps), len(rates))
	}
	product := harmonieProduct(record, run, reference, rates)
	product.provenance = append(product.provenance,
		"anchored at "+reference.UTC().Format(time.RFC3339)+" for the fixture; rates analytical")
	return product
}

// probedHour is one hour's worth of millimetres at one position, as the probe
// recorded them.
type probedHour struct {
	rate     float64
	position forecast.Coordinate
}

// verifiedRunAt is the longer-range product as one verified run can state it at
// one cell of its grid: the run's own intervals, degree axes, domain box and
// attribution, and as rates the millimetres the probe recorded for that cell in
// the hours it opened the file at. The hours the record did not probe are gaps,
// not zeroes and not guesses, so an answer built on this product answers from
// measured model values where they exist and says unknown where they do not
// (issue #48 criterion 1).
func verifiedRunAt(t *testing.T, row, column int) verifiedRun {
	t.Helper()
	record, run, from := readHarmonieRecord(t)
	rates := make([]*float64, len(record.Steps))
	probed := map[int]probedHour{}
	for _, probe := range record.Probes {
		if probe.Row != row || probe.Column != column || probe.Step < 0 || probe.Step >= len(rates) {
			continue
		}
		rate := probe.Value
		rates[probe.Step] = &rate
		if _, seen := probed[probe.Step]; !seen {
			probed[probe.Step] = probedHour{rate: probe.Value, position: coord(probe.Latitude, probe.Longitude)}
		}
	}
	if len(probed) == 0 {
		t.Fatalf("the record holds no probe at cell %d,%d, so this test would prove nothing", row, column)
	}
	product := harmonieProduct(record, run, run, rates)
	product.blind = func(position forecast.Coordinate) bool {
		return position.Latitude < record.Grid.Latitude.First || position.Latitude > record.Grid.Latitude.Last ||
			position.Longitude < record.Grid.Longitude.First || position.Longitude > record.Grid.Longitude.Last
	}
	// The earliest probed hour by lowest index, not by map order: the cell this
	// test uses was probed at hours 0, 12, 24, 36 and 48, and some of those hours
	// are dry, so a fixture that took whichever hour a map happened to yield could
	// quietly test a zero instead of a measured value.
	earliest := -1
	for index := range probed {
		if earliest < 0 || index < earliest {
			earliest = index
		}
	}
	if earliest < 0 {
		t.Fatalf("the record holds no probed hour at cell %d,%d, so this test would prove nothing", row, column)
	}
	entry := probed[earliest]
	return verifiedRun{
		product:  product,
		from:     from,
		position: entry.position,
		hour:     earliest,
		rate:     entry.rate,
		eastEdge: record.Grid.Longitude.Last,
	}
}

// verifiedRun is a verified run reduced to what a test needs: the product, the
// instant its first hour begins, one position and hour the record really probed
// with the value recorded there, and the domain edge the record measured.
type verifiedRun struct {
	product *analytical
	from    time.Time
	// position, hour and rate are the cell, the hour of the run and the
	// millimetres per hour the record recorded for that cell.
	position forecast.Coordinate
	hour     int
	rate     float64
	// eastEdge is the longitude the record's grid stops at.
	eastEdge float64
}

// readHarmonieRecord reads the record and checks the two things a fixture
// silently assumes about it: that its hours tile its run time without a gap, and
// that its grid is the one the feasibility notes measured. A record that stops
// meaning that fails here rather than in a test's arithmetic.
func readHarmonieRecord(t *testing.T) (record harmonieRecord, run, from time.Time) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "testdata", "knmi", "harmonie", harmonieRecordFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	run, err = time.Parse(time.RFC3339, record.ReferenceTime)
	if err != nil {
		t.Fatal(err)
	}
	const interval = time.Hour
	start := run
	for index, step := range record.Steps {
		stepFrom, err := time.Parse(time.RFC3339, step.CoversFrom)
		if err != nil {
			t.Fatal(err)
		}
		to, err := time.Parse(time.RFC3339, step.CoversTo)
		if err != nil {
			t.Fatal(err)
		}
		if index == 0 {
			from = stepFrom
		}
		if !stepFrom.Equal(start) || !to.Equal(stepFrom.Add(interval)) {
			t.Fatalf("step %d of the record covers %s..%s, want the hour beginning %s",
				index, stepFrom.UTC(), to.UTC(), start.UTC())
		}
		start = to
	}
	if away(record.Grid.Longitude.Step, 0.029) > 1e-6 || away(record.Grid.Latitude.Step, 0.018) > 1e-6 {
		t.Fatalf("the record's grid axes are %v by %v, want the verified 0.029 by 0.018 degrees",
			record.Grid.Longitude.Step, record.Grid.Latitude.Step)
	}
	return record, run, from
}

// harmonieProduct is the product both fixtures build from the record: the run's
// intervals and axes, with the rates the caller supplies.
func harmonieProduct(record harmonieRecord, run, reference time.Time, rates []*float64) *analytical {
	return &analytical{
		name:      "longer-range",
		reference: reference,
		from:      reference,
		interval:  time.Hour,
		steps:     rates,
		cellSize:  [2]float64{record.Grid.Longitude.Step, record.Grid.Latitude.Step},
		cellUnits: record.Grid.Longitude.Units + "," + record.Grid.Latitude.Units,
		provenance: []string{
			"read from the verified HARMONIE reading " + record.File.Name +
				" (sha256 " + record.File.SHA256 + "), run " + run.UTC().Format(time.RFC3339),
		},
	}
}

// away is how far a number read out of a verified record sits from the figure the
// feasibility notes quote for it: the record derives its latitude step from
// dividing the span by the cell count, so it carries the float's tail.
func away(got, want float64) float64 {
	return math.Abs(got - want)
}

// TestCombinedAnswersFromAVerifiedModelReading asks a longer-range product the
// question a verified run can actually answer: at the cell the probe opened the
// file at, in the hour it recorded, with the hours it never opened left unknown
// and the domain edge it measured respected. Every number the answer states about
// this product — its interval, its grid, its reach, its attribution and the
// millimetres it predicted — came out of the verified record rather than out of a
// test (issue #48 criterion 1).
func TestCombinedAnswersFromAVerifiedModelReading(t *testing.T) {
	run := verifiedRunAt(t, 0, 0)
	products := forecast.Combined{
		{Name: "longer-range", Forecast: run.product, StaleAfter: modelLimits},
	}
	departure := run.from.Add(time.Duration(run.hour) * time.Hour)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: run.position, Offset: 0},
		{Position: run.position, Offset: 2 * time.Hour},
	}}

	result := evaluateProducts(t, products, departure, departure, route)
	byName := reports(t, result, "longer-range")

	// The record states this hour at this cell and is silent about the next one,
	// so an hour of the trip is answered with measured model values and the hour
	// after it is not answered at all.
	if got := byName["longer-range"].Covered; got != time.Hour {
		t.Errorf("the run answered %v of the two-hour trip, want the hour it probed at this cell", got)
	}
	if result.Complete {
		t.Error("the trip is complete, want the unprobed hour stated as unknown")
	}
	if want := run.rate; math.Abs(result.RainMM-want) > 1e-9 {
		t.Errorf("rain = %v mm, want the %v mm the record measured for that hour", result.RainMM, want)
	}
	if got := byName["longer-range"].Interval; got != time.Hour {
		t.Errorf("the run states a %v interval, want the hour its record tiles with", got)
	}
	if joined := strings.Join(result.Provenance, "\n"); !strings.Contains(joined, "uwcw-ha-det-nl-2km") {
		t.Errorf("the answer's provenance names no HARMONIE file: %v", result.Provenance)
	}

	// East of the grid the record measured, the product cannot speak, and the
	// answer says so by covering nothing rather than by calling the trip dry.
	beyond := coord(run.position.Latitude, run.eastEdge+1)
	past := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: beyond, Offset: 0},
		{Position: beyond, Offset: time.Hour},
	}}
	unknown := evaluateProducts(t, products, departure, departure, past)
	if unknown.CoveredDuration != 0 || unknown.Complete {
		t.Errorf("covered=%v complete=%v beyond the verified domain, want nothing claimed",
			unknown.CoveredDuration, unknown.Complete)
	}
	if unknown.RainMM != 0 {
		t.Errorf("rain = %v mm beyond the domain, want no rain stated about ground nobody looked at", unknown.RainMM)
	}
}

// nowcastSnapshot is the verified nowcast as an installed snapshot: opened from
// the provider's own pair, encoded as a payload, and read back through the
// reader every client uses.
func nowcastSnapshot(t *testing.T) (*snapshot.Snapshot, time.Time) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	file := func(name string) string { return filepath.Join(root, "testdata", "knmi", name) }

	product, err := knmi.Open(file(wetForecastFile))
	if err != nil {
		t.Fatalf("open the forecast fixture: %v", err)
	}
	observation, err := knmi.Open(file(wetAccumulationFile))
	if err != nil {
		t.Fatalf("open the accumulation fixture: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "testdata", "knmi", "domain-mask-revisions.json"))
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
		t.Fatalf("pair the fixtures: %v", err)
	}
	encoded, err := snapshot.KNMI(product, masked)
	if err != nil {
		t.Fatalf("normalise the pair: %v", err)
	}
	payload, err := snapshot.Encode(encoded)
	if err != nil {
		t.Fatalf("encode the snapshot: %v", err)
	}
	opened, err := snapshot.Open(payload)
	if err != nil {
		t.Fatalf("open the snapshot: %v", err)
	}
	return opened, product.ReferenceTime
}

// cellCentre is the position at the centre of one cell of the snapshot's own
// grid, so a trip sitting there reads that cell and no interpolation blends a
// neighbour's value into the answer.
func cellCentre(t *testing.T, opened *snapshot.Snapshot, row, column int) forecast.Coordinate {
	t.Helper()
	east, north := opened.Weather().Geometry.CellCenter(row, column)
	latitude, longitude := opened.Projection().Inverse(east, north)
	return coord(latitude, longitude)
}

// TestCombinedAnswersARealSnapshotBeyondItsOwnHorizon puts an actual verified
// radar nowcast, installed as a snapshot, beside an hourly product, and asks the
// pair about a three-hour trip — two hours of real decoded radar and one hour of
// model, with the boundary drawn at the snapshot's own horizon and every
// attribution kept apart (issue #48 criteria 1, 2, 3 and 5).
func TestCombinedAnswersARealSnapshotBeyondItsOwnHorizon(t *testing.T) {
	opened, reference := nowcastSnapshot(t)
	model := verifiedLongRange(t, reference, every(60, new(6.0)))
	products := pair(opened, model)
	position := cellCentre(t, opened, 382, 350)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: position, Offset: 0},
		{Position: position, Offset: 3 * time.Hour},
	}}

	result := evaluateProducts(t, products, reference, reference, route)

	byName := reports(t, result, "nowcast", "longer-range")
	if byName["nowcast"].Covered != 2*time.Hour {
		t.Errorf("the snapshot covered %v of the trip, want its own two hours", byName["nowcast"].Covered)
	}
	if byName["longer-range"].Covered != time.Hour {
		t.Errorf("the model covered %v, want the hour past the snapshot's horizon", byName["longer-range"].Covered)
	}
	if !result.Complete {
		t.Errorf("Complete = %v with %v of %v covered, want the pair to reach the whole trip",
			result.Complete, result.CoveredDuration, result.TotalDuration)
	}
	// The hour past the horizon is hand-computable at the model's 6 mm/h; what
	// the radar said for the first two hours is not known to this test, so the
	// answer is checked against the snapshot answering alone plus that hour, a
	// sum that only comes out if the model's rate was never also applied to
	// minutes the nowcast had already answered.
	snapshotAlone, err := forecast.Evaluate(context.Background(), route, reference, opened,
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: reference})
	if err != nil {
		t.Fatalf("evaluate the snapshot alone: %v", err)
	}
	if snapshotAlone.CoveredDuration != 2*time.Hour {
		t.Fatalf("the snapshot alone covered %v, want the two hours it is valid for", snapshotAlone.CoveredDuration)
	}
	if want := snapshotAlone.RainMM + 6; math.Abs(result.RainMM-want) > 1e-9 {
		t.Errorf("the pair reports %v mm, want %v mm: the radar's own two hours plus the model's 6 mm/h hour",
			result.RainMM, want)
	}
	// The peak is whichever product said the loudest thing, from real numbers.
	if peak := math.Max(snapshotAlone.PeakRateMMPerHour, 6); math.Abs(result.PeakRateMMPerHour-peak) > 1e-9 {
		t.Errorf("peak = %v mm/h, want %v", result.PeakRateMMPerHour, peak)
	}

	// What the payload itself states about its make-up: five-minute steps on a
	// kilometre grid, predicting from the reference time to the end of its
	// twenty-fifth step, and measuring the five minutes before it.
	now := byName["nowcast"]
	if !now.ReferenceTime.Equal(reference) {
		t.Errorf("snapshot reference = %s, want the provider's %s", now.ReferenceTime.UTC(), reference.UTC())
	}
	if now.Interval != 5*time.Minute {
		t.Errorf("snapshot interval = %v, want the five minutes the product publishes", now.Interval)
	}
	if now.CellSize != [2]float64{1, 1} || now.CellUnits != "KM,KM" {
		t.Errorf("snapshot cells = %v %v, want the grid's own kilometre axes", now.CellSize, now.CellUnits)
	}
	if !now.ValidFrom.Equal(reference) || !now.ValidTo.Equal(reference.Add(2*time.Hour)) {
		t.Errorf("snapshot validity = %s..%s, want %s..%s",
			now.ValidFrom.UTC(), now.ValidTo.UTC(), reference.UTC(), reference.Add(2*time.Hour).UTC())
	}
	if !now.MeasuredFrom.Equal(reference.Add(-5*time.Minute)) || !now.MeasuredTo.Equal(reference) {
		t.Errorf("snapshot measured span = %s..%s, want the five minutes it measured rather than predicted",
			now.MeasuredFrom.UTC(), now.MeasuredTo.UTC())
	}
	if now.Absent || now.Stale {
		t.Errorf("snapshot report says absent=%v stale=%v at the reference time", now.Absent, now.Stale)
	}

	// Each product's attribution stays with its own numbers: the provider's
	// licence and file names belong to the nowcast, and nothing of the kind
	// appears against the model.
	joined := strings.Join(now.Provenance, "\n")
	for _, want := range []string{"KNMI", "CC BY", wetForecastFile} {
		if !strings.Contains(joined, want) {
			t.Errorf("the nowcast's provenance names no %q: %v", want, now.Provenance)
		}
	}
	// The longer-range half states the verified run's shape: sixty hours that
	// begin at its reference time, on the grid whose axes are degrees.
	longer := byName["longer-range"]
	if longer.Interval != time.Hour {
		t.Errorf("model interval = %v, want the hour the record states", longer.Interval)
	}
	if reach := longer.ValidTo.Sub(longer.ValidFrom); reach != 60*time.Hour {
		t.Errorf("model validity = %v, want the sixty hours the record's steps tile", reach)
	}
	if away(longer.CellSize[0], 0.029) > 1e-6 || away(longer.CellSize[1], 0.018) > 1e-6 ||
		longer.CellUnits != "degrees_east,degrees_north" {
		t.Errorf("model cells = %v %v, want the record's degree axes", longer.CellSize, longer.CellUnits)
	}
	if joined := strings.Join(longer.Provenance, "\n"); !strings.Contains(joined, harmonieRecordFile) &&
		!strings.Contains(joined, "uwcw-ha-det-nl-2km") {
		t.Errorf("the model's provenance names no verified HARMONIE file: %v", longer.Provenance)
	}
	for _, line := range byName["longer-range"].Provenance {
		if strings.Contains(line, "KNMI") || strings.Contains(line, wetForecastFile) {
			t.Errorf("the model's provenance claims provider data: %q", line)
		}
	}
}

// TestCombinedKeepsTheMeasuredMinutesOfARealSnapshot states the last part of
// issue #48 criterion 2 on real bytes: a trip that begins in the five minutes of
// rain the nowcast measured rather than predicted counts them as coverage, says
// how many of its minutes were measured, and does not let the model's horizon
// claim them.
func TestCombinedKeepsTheMeasuredMinutesOfARealSnapshot(t *testing.T) {
	opened, reference := nowcastSnapshot(t)
	model := modelProduct(reference, every(60, new(6.0)))
	departure := reference.Add(-5 * time.Minute)
	position := cellCentre(t, opened, 382, 350)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: position, Offset: 0},
		{Position: position, Offset: 10 * time.Minute},
	}}

	result := evaluateProducts(t, pair(opened, model), departure, reference, route)

	byName := reports(t, result, "nowcast", "longer-range")
	if got := byName["nowcast"].Covered; got != 10*time.Minute {
		t.Errorf("the snapshot covered %v of the ten minutes, want all of them: measured rain is evidence about the trip", got)
	}
	if got := byName["nowcast"].Measured; got != 5*time.Minute {
		t.Errorf("%v of the trip is reported as measured rain, want the five minutes before the reference time", got)
	}
	if byName["longer-range"].Covered != 0 {
		t.Errorf("the model covered %v of a trip inside the nowcast's horizon, want none", byName["longer-range"].Covered)
	}
	if !result.Complete {
		t.Errorf("Complete = %v with %v of %v covered, want a trip the snapshot answers end to end",
			result.Complete, result.CoveredDuration, result.TotalDuration)
	}
	// The timeline says the same thing minute by minute: one run of the
	// snapshot's dry-or-wet minutes and no part of it credited to the product
	// that was never asked.
	credited := map[string]time.Duration{}
	for _, stretch := range result.Timeline {
		credited[stretch.Product] += stretch.To - stretch.From
	}
	if len(credited) != 1 || credited["nowcast"] != 10*time.Minute {
		t.Errorf("the timeline credits %v, want ten minutes all of the snapshot", credited)
	}
}
