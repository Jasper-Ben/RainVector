// SPDX-License-Identifier: MIT

package forecast_test

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
)

func coord(lat, lon float64) forecast.Coordinate {
	return forecast.Coordinate{Latitude: lat, Longitude: lon}
}

var (
	eastStart = coord(52.00, 5.00)
	eastEnd   = coord(52.00, 5.3574) // ~25 km east of the start at 52°N
)

// TestConstantRateTrip is the analytical anchor: a one-hour trip under a
// steady 2 mm/h rate accumulates exactly 2 mm, is wet the whole hour at the
// default-scale threshold of 1 mm/h, peaks at 2 mm/h, and is fully covered.
func TestConstantRateTrip(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastEnd, Offset: time.Hour},
	}}

	result, err := forecast.Evaluate(context.Background(), route, departure,
		steadyRate{rate: 2}, forecast.Options{
			WetThresholdMMPerHour: 1,
			SampleInterval:        30 * time.Second,
			Now:                   departure.Add(time.Minute),
		})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if result.RainMM != 2 {
		t.Errorf("rain depth = %v mm, want 2", result.RainMM)
	}
	if result.WetDuration != time.Hour {
		t.Errorf("wet duration = %v, want 1h", result.WetDuration)
	}
	if result.PeakRateMMPerHour != 2 {
		t.Errorf("peak rate = %v mm/h, want 2", result.PeakRateMMPerHour)
	}
	if result.CoveredDuration != time.Hour || result.TotalDuration != time.Hour {
		t.Errorf("coverage = %v of %v, want a full hour", result.CoveredDuration, result.TotalDuration)
	}
	if !result.Complete || !result.Estimate {
		t.Errorf("Complete=%v Estimate=%v, want a complete estimate", result.Complete, result.Estimate)
	}
}

// steadyRate answers every position and time with the same rate. It reports
// the hourly interval it belongs to, like a real interval product would.
type steadyRate struct{ rate float64 }

func (s steadyRate) At(_ forecast.Coordinate, at time.Time) (forecast.Sample, error) {
	from := at.Truncate(time.Hour)
	return forecast.Sample{
		RateMMPerHour: s.rate,
		Available:     true,
		IntervalFrom:  from,
		IntervalTo:    from.Add(time.Hour),
	}, nil
}

// TestSubSecondStepSplitsAtHorizon: a sampling step finer than a second
// must still split at the forecast interval boundary it straddles — the
// 100 ms of covered travel before the horizon are covered, not unknown.
func TestSubSecondStepSplitsAtHorizon(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 4, 59, 900_000_000, time.UTC)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastStart, Offset: 500 * time.Millisecond},
	}}
	weather := intervalSteps{from: time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC), step: 5 * time.Minute, rates: []float64{6}}

	result, err := forecast.Evaluate(context.Background(), route, departure, weather,
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 500 * time.Millisecond})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if result.CoveredDuration != 100*time.Millisecond {
		t.Errorf("covered = %v, want exactly 100 ms", result.CoveredDuration)
	}
	if want := 6 * 0.1 / 3600; math.Abs(result.RainMM-want) > 1e-12 {
		t.Errorf("rain = %v, want %v", result.RainMM, want)
	}
}

func (steadyRate) ReferenceTime() time.Time { return time.Time{} }
func (steadyRate) Provenance() []string     { return nil }

// TestIntervalAwareIntegrationAtOffsetDeparture proves the integration
// splits at forecast interval boundaries rather than trusting one midpoint
// per step: the trip starts 20 seconds into the 12 mm/h interval, and the
// 08:10 boundary falls 20 seconds before the trip end. One midpoint per
// 30-second step would smear each boundary across a whole step.
func TestIntervalAwareIntegrationAtOffsetDeparture(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 20, 0, time.UTC)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastStart, Offset: 10 * time.Minute},
	}}
	weather := intervalSteps{
		from:  time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC),
		step:  5 * time.Minute,
		rates: []float64{12, 0, 6},
	}

	result, err := forecast.Evaluate(context.Background(), route, departure, weather,
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	// Analytically: 280 s at 12 mm/h and 20 s at 6 mm/h; 300 s wet at a
	// 1 mm/h threshold; the 5 mm/h-free middle interval adds only dry time.
	want := (12*280.0 + 6*20.0) / 3600
	if diff := math.Abs(result.RainMM - want); diff > 1e-12 {
		t.Errorf("rain depth = %v mm, want %v (diff %v)", result.RainMM, want, diff)
	}
	if result.WetDuration != 300*time.Second {
		t.Errorf("wet duration = %v, want 300 s", result.WetDuration)
	}
	if result.PeakRateMMPerHour != 12 {
		t.Errorf("peak = %v, want 12", result.PeakRateMMPerHour)
	}
	if result.CoveredDuration != 10*time.Minute || !result.Complete {
		t.Errorf("covered = %v complete=%v, want the full 10 minutes", result.CoveredDuration, result.Complete)
	}
}

// TestExactTripEnd gives the trip a tail shorter than the sampling
// interval, landing inside the final forecast interval: the five remaining
// seconds must count as covered travel at that interval's rate, not be
// dropped or clamped to the interval boundary.
func TestExactTripEnd(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastEnd, Offset: 10*time.Minute + 5*time.Second},
	}}
	weather := intervalSteps{
		from:  departure,
		step:  5 * time.Minute,
		rates: []float64{12, 0, 6},
	}

	result, err := forecast.Evaluate(context.Background(), route, departure, weather,
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	want := (12*300.0 + 6*5.0) / 3600
	if diff := math.Abs(result.RainMM - want); diff > 1e-12 {
		t.Errorf("rain depth = %v mm, want %v (diff %v)", result.RainMM, want, diff)
	}
	if result.TotalDuration != 10*time.Minute+5*time.Second {
		t.Errorf("total duration = %v, want 10 m 5 s", result.TotalDuration)
	}
	if result.CoveredDuration != result.TotalDuration || !result.Complete {
		t.Errorf("covered = %v of %v complete=%v, want the full trip covered",
			result.CoveredDuration, result.TotalDuration, result.Complete)
	}
	if result.WetDuration != 305*time.Second {
		t.Errorf("wet duration = %v, want 305 s", result.WetDuration)
	}
}

// intervalSteps answers with the listed rate for each `step` starting at
// `from`, and reports nothing once the rates run out or before `from`.
type intervalSteps struct {
	from  time.Time
	step  time.Duration
	rates []float64
}

func (s intervalSteps) At(_ forecast.Coordinate, at time.Time) (forecast.Sample, error) {
	if at.Before(s.from) {
		return forecast.Sample{Available: false, IntervalFrom: s.from.Add(-s.step), IntervalTo: s.from}, nil
	}
	index := int(at.Sub(s.from) / s.step)
	to := s.from.Add(time.Duration(index+1) * s.step)
	if index >= len(s.rates) {
		// Past the listed rates: unknown, but the closing boundary is
		// still named so integration can split at it.
		return forecast.Sample{Available: false, IntervalFrom: s.from.Add(time.Duration(len(s.rates)) * s.step), IntervalTo: farFuture}, nil
	}
	return forecast.Sample{
		RateMMPerHour: s.rates[index],
		Available:     true,
		IntervalFrom:  s.from.Add(time.Duration(index) * s.step),
		IntervalTo:    to,
	}, nil
}

func (intervalSteps) ReferenceTime() time.Time { return time.Time{} }
func (intervalSteps) Provenance() []string     { return nil }

// TestNoEstimateAtZeroCoverage: a forecast valid elsewhere must not read as
// "dry": with no covered travel time the answer is "no estimate", not zero.
func TestNoEstimateAtZeroCoverage(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastEnd, Offset: time.Hour},
	}}
	weather := knownWindow{from: departure.Add(time.Hour), horizon: time.Hour, rate: 4} // starts exactly when the trip ends

	result, err := forecast.Evaluate(context.Background(), route, departure, weather,
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if result.Estimate {
		t.Errorf("Estimate=true with zero coverage; metrics=%+v", result.Exposure)
	}
	if result.RainMM != 0 || result.WetDuration != 0 || result.PeakRateMMPerHour != 0 {
		t.Errorf("metrics = %+v, want all zero for no estimate", result.Exposure)
	}
	if result.CoveredDuration != 0 || result.TotalDuration != time.Hour || result.Complete {
		t.Errorf("covered = %v of %v complete=%v", result.CoveredDuration, result.TotalDuration, result.Complete)
	}
}

// TestPartialCoverageQualifiesMetrics pins that metrics describe only the
// covered stretch: half an hour at 4 mm/h under an unknown half reports the
// wet half's numbers with a half-trip coverage, never the unknown as dry.
func TestPartialCoverageQualifiesMetrics(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastEnd, Offset: time.Hour},
	}}
	weather := knownWindow{from: departure, rate: 4, horizon: 30 * time.Minute}

	result, err := forecast.Evaluate(context.Background(), route, departure, weather,
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if !result.Estimate || result.Complete {
		t.Errorf("Estimate=%v Complete=%v, want a qualified partial estimate", result.Estimate, result.Complete)
	}
	if want := 4.0 * 0.5; math.Abs(result.RainMM-want) > 1e-12 {
		t.Errorf("rain depth = %v mm, want %v", result.RainMM, want)
	}
	if result.WetDuration != 30*time.Minute || result.CoveredDuration != 30*time.Minute {
		t.Errorf("wet=%v covered=%v, want both a half hour", result.WetDuration, result.CoveredDuration)
	}
	if result.TotalDuration != time.Hour {
		t.Errorf("total duration = %v, want 1h", result.TotalDuration)
	}
}

// knownWindow answers with `rate` inside [from, from+horizon) and nothing
// outside it, in half-hour intervals.
type knownWindow struct {
	from    time.Time
	horizon time.Duration
	rate    float64
}

func (w knownWindow) At(_ forecast.Coordinate, at time.Time) (forecast.Sample, error) {
	if at.Before(w.from) {
		return forecast.Sample{Available: false, IntervalTo: w.from}, nil
	}
	if !at.Before(w.from.Add(w.horizon)) {
		return forecast.Sample{Available: false, IntervalFrom: w.from.Add(w.horizon), IntervalTo: farFuture}, nil
	}
	from := at.Truncate(30 * time.Minute)
	to := from.Add(30 * time.Minute)
	if end := w.from.Add(w.horizon); to.After(end) {
		to = end // a known interval never outlives the window's horizon
	}
	return forecast.Sample{RateMMPerHour: w.rate, Available: true, IntervalFrom: from, IntervalTo: to}, nil
}

var farFuture = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)

func (knownWindow) ReferenceTime() time.Time { return time.Time{} }
func (knownWindow) Provenance() []string     { return nil }

// TestHorizonBoundarySplitsExactly: the last covered seconds before an
// unknown horizon must count as covered even when the sampling midpoint of
// a step lands past the horizon — integration splits at the boundary the
// unknown sample names.
func TestHorizonBoundarySplitsExactly(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 3, 0, 0, time.UTC)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastEnd, Offset: 4 * time.Minute},
	}}
	// The window is [08:00, 08:05:10) and the trip starts at 08:03: the
	// horizon falls 10 seconds inside a sampling step, so only splitting
	// at the boundary the unknown sample names gives exactly 130 s.
	weather := knownWindow{from: departure.Add(-3 * time.Minute), horizon: 5*time.Minute + 10*time.Second, rate: 6}

	result, err := forecast.Evaluate(context.Background(), route, departure, weather,
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if result.CoveredDuration != 130*time.Second {
		t.Errorf("covered = %v, want exactly 130 s", result.CoveredDuration)
	}
	if result.Complete || !result.Estimate {
		t.Errorf("Estimate=%v Complete=%v, want a partial estimate", result.Estimate, result.Complete)
	}
	if want := 6 * 130.0 / 3600; math.Abs(result.RainMM-want) > 1e-12 {
		t.Errorf("rain = %v, want %v", result.RainMM, want)
	}
}

// TestFastTripSubdividesSpace: a trip faster than the time grid's spatial
// honesty bound must split its steps at the rain front, not smear the
// front across a whole midpoint (DESIGN.md 6.2: subdivide beyond 250 m).
func TestFastTripSubdividesSpace(t *testing.T) {
	// The front sits 427 seconds into the trip: deliberately off the
	// midpoint grid (15 s + k·30 s), so a single sample per step is off by
	// whole steps and only genuine subdivision lands within tolerance.
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: coord(52, 5.0), Offset: 0},
		{Position: coord(52, 5.5), Offset: 820 * time.Second},
	}}
	front := 5.0 + 0.5*427.0/820.0
	result, err := forecast.Evaluate(context.Background(), route,
		time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC), lonFront{lon: front, rate: 6},
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	want := 6 * 393.0 / 3600 // 393 s of travel east of the front
	// Measured with subdivision: rain 0.65417, wet 6m32.5s. With one
	// sample per 30-second step (no subdivision): 0.66667 and 6m40s — the
	// tolerances below exclude that trace while clearing the subdivided
	// answer's own error bound (a crossing piece ends under 250 m wide).
	if diff := math.Abs(result.RainMM - want); diff > 0.004 {
		t.Errorf("rain = %v mm, want %v ± 0.004 (diff %v)", result.RainMM, want, diff)
	}
	if wet := result.WetDuration; wet < 390*time.Second || wet > 396*time.Second {
		t.Errorf("wet duration = %v, want 393 s ± 3 s", wet)
	}
}

type lonFront struct {
	lon  float64
	rate float64
}

func (f lonFront) At(position forecast.Coordinate, at time.Time) (forecast.Sample, error) {
	from := at.Truncate(time.Hour)
	rate := 0.0
	if position.Longitude >= f.lon {
		rate = f.rate
	}
	return forecast.Sample{RateMMPerHour: rate, Available: true, IntervalFrom: from, IntervalTo: from.Add(time.Hour)}, nil
}

func (lonFront) ReferenceTime() time.Time { return time.Time{} }
func (lonFront) Provenance() []string     { return nil }

// TestWetThresholdCountsAtTheThreshold pins the glossary: wet duration is
// travel time at *or above* the threshold. Exactly 0.1 mm/h counts as wet;
// 0.05 mm/h does not.
func TestWetThresholdCountsAtTheThreshold(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastEnd, Offset: 10 * time.Minute},
	}}
	weather := intervalSteps{from: departure, step: 5 * time.Minute, rates: []float64{0.05, 0.1}}

	result, err := forecast.Evaluate(context.Background(), route, departure, weather,
		forecast.Options{WetThresholdMMPerHour: 0.1, SampleInterval: 30 * time.Second})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if result.WetDuration != 5*time.Minute {
		t.Errorf("wet duration = %v, want the 0.1 mm/h half only", result.WetDuration)
	}
	if result.RainMM <= 0 {
		t.Errorf("rain depth = %v, want both stretches counted", result.RainMM)
	}
}

// TestCancellationStopsAWorkingEvaluation proves Evaluate watches its
// context between samples: cancelling after a few weather lookups must
// return the context error, not a half-integrated answer.
func TestCancellationStopsAWorkingEvaluation(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastEnd, Offset: time.Hour},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.Cleanup(cancel)

	result, err := forecast.Evaluate(ctx, route, departure, &cancelAfter{cancel: cancel, calls: 5},
		forecast.Options{SampleInterval: 30 * time.Second})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if result.RainMM != 0 || result.TotalDuration != 0 {
		t.Errorf("a cancelled evaluation returned a result: %+v", result.Exposure)
	}
}

// TestInvalidRoutesFailExplicitly pins the request validation: no point, no
// travel time, a teleport, a backwards clock, or a NaN position must each
// produce an error, never a truncated route or a dry-looking answer.
func TestInvalidRoutesFailExplicitly(t *testing.T) {
	noon := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	nan := math.NaN()
	cases := map[string]forecast.TimedRoute{
		"no points":      {},
		"no travel time": {Points: []forecast.RoutePoint{{Position: eastStart, Offset: 0}}},
		"teleport": {Points: []forecast.RoutePoint{
			{Position: eastStart, Offset: 0},
			{Position: eastStart, Offset: time.Minute},
			{Position: eastEnd, Offset: time.Minute},
		}},
		"backwards": {Points: []forecast.RoutePoint{
			{Position: eastStart, Offset: time.Minute},
			{Position: eastEnd, Offset: 0},
		}},
		"not a number": {Points: []forecast.RoutePoint{
			{Position: coord(52, nan), Offset: 0},
			{Position: eastEnd, Offset: time.Hour},
		}},
		"off the earth": {Points: []forecast.RoutePoint{
			{Position: coord(91, 5), Offset: 0},
			{Position: eastEnd, Offset: time.Hour},
		}},
	}
	for name, route := range cases {
		if _, err := forecast.Evaluate(context.Background(), route, noon,
			steadyRate{rate: 1}, forecast.Options{SampleInterval: time.Minute}); err == nil {
			t.Errorf("%s: Evaluate accepted an invalid route", name)
		}
	}
}

// TestNonpositiveSampleIntervalRefused: a negative step would walk the
// clock backwards forever; refusing is the only honest answer.
func TestNonpositiveSampleIntervalRefused(t *testing.T) {
	noon := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastEnd, Offset: time.Hour},
	}}
	if _, err := forecast.Evaluate(context.Background(), route, noon,
		steadyRate{rate: 1}, forecast.Options{SampleInterval: -time.Second}); err == nil {
		t.Error("a negative sampling interval was accepted")
	}
}

// TestOversizedRequestFailsInsteadOfCoarsening refuses a trip whose sample
// count exceeds the limit: the answer must be an error, not silently
// coarser sampling or a shorter trip.
func TestOversizedRequestFailsInsteadOfCoarsening(t *testing.T) {
	noon := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastEnd, Offset: 400 * time.Hour},
	}}
	if _, err := forecast.Evaluate(context.Background(), route, noon,
		steadyRate{rate: 1}, forecast.Options{SampleInterval: 30 * time.Second}); err == nil {
		t.Fatal("a 400-hour trip at 30 s sampling should exceed the sample limit")
	}
	// The same trip on a coarser deliberate grid still works: the refusal
	// is about hidden coarsening, not about long trips per se.
	if _, err := forecast.Evaluate(context.Background(), route, noon,
		steadyRate{rate: 1}, forecast.Options{SampleInterval: time.Hour}); err != nil {
		t.Fatalf("hourly sampling of the same trip: %v", err)
	}
}

type cancelAfter struct {
	cancel context.CancelFunc
	calls  int
	done   int
}

func (c *cancelAfter) At(_ forecast.Coordinate, _ time.Time) (forecast.Sample, error) {
	c.done++
	if c.done == c.calls {
		c.cancel()
	}
	return forecast.Sample{RateMMPerHour: 1, Available: true}, nil
}

func (*cancelAfter) ReferenceTime() time.Time { return time.Time{} }
func (*cancelAfter) Provenance() []string     { return nil }

// TestOutAndBackTurnaroundIsNotSkipped: a route corner inside one sampling
// step must be visited even when the step starts and ends at the same spot.
// Endpoint displacement alone reports the dry start for the whole step.
func TestOutAndBackTurnaroundIsNotSkipped(t *testing.T) {
	d300 := 300.0 / (111320 * math.Cos(52*math.Pi/180)) // 300 m in degrees
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: coord(52, 5.0), Offset: 0},
		{Position: coord(52, 5.0+d300), Offset: 5 * time.Second},
		{Position: coord(52, 5.0), Offset: 10 * time.Second},
		{Position: coord(52, 5.0), Offset: 30 * time.Second},
	}}
	result, err := forecast.Evaluate(context.Background(), route,
		time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC),
		lonFront{lon: 5.0 + d300/2, rate: 6}, // wet from 150 m east of the start
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if result.WetDuration == 0 || result.RainMM == 0 {
		t.Fatalf("the turnaround 300 m east went unseen: wet=%v rain=%v", result.WetDuration, result.RainMM)
	}
}
