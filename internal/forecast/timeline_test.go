// SPDX-License-Identifier: MIT

package forecast_test

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/geo"
)

// The timeline is what issue #15's second acceptance criterion asks a screen
// to show: not one summary number per candidate but where and when along the
// trip rain is predicted — and which of that travel time the forecast could
// not speak for at all, because unknown minutes must never read as dry ones.
//
// Every expectation below is worked out from the fixture's definition by hand
// rather than read off an earlier run: the times come from the arithmetic of
// the route's own clock, the depths from rate × hours, and the distances from
// the great-circle length the route itself states.

// thirtyMinutes is the trip every case here rides: one straight 25 km leg
// east, covered at a steady speed in half an hour, so elapsed time and
// distance along the route are the same axis in different units.
func thirtyMinutes() forecast.TimedRoute {
	return forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastEnd, Offset: 30 * time.Minute},
	}}
}

func evaluateTimeline(t *testing.T, weather forecast.Forecast, departure time.Time,
	opts forecast.Options) forecast.Result {
	t.Helper()
	if opts.WetThresholdMMPerHour == 0 {
		opts.WetThresholdMMPerHour = 1
	}
	if opts.SampleInterval == 0 {
		opts.SampleInterval = 30 * time.Second
	}
	result, err := forecast.Evaluate(context.Background(), thirtyMinutes(), departure, weather, opts)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	return result
}

// describeTimeline is what a failing expectation prints: the stretches as the
// traveler would read them, so a wrong one is a wrong line and not a diff of
// struct dumps.
func describeTimeline(stretches []forecast.Stretch) string {
	out := ""
	for _, stretch := range stretches {
		out += stretch.From.String() + ".." + stretch.To.String() + " " + stretch.State.String() +
			" at " + formatMetres(stretch.FromMetres) + ".." + formatMetres(stretch.ToMetres) +
			" rain=" + formatFloat(stretch.RainMM) + " peak=" + formatFloat(stretch.PeakRateMMPerHour) + "\n"
	}
	return out
}

func formatMetres(metres float64) string { return fmt.Sprintf("%.0f m", metres) }
func formatFloat(value float64) string   { return fmt.Sprintf("%.4f", value) }

// TestTimelineShowsWhereAndWhenRainFalls is the criterion in its plainest
// shape: dry, then ten minutes at 3 mm/h, then dry again. Three stretches,
// in the order the traveler meets them, each carrying the depth and peak of
// its own minutes and the distance along the route where it starts.
func TestTimelineShowsWhereAndWhenRainFalls(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	weather := intervalSteps{
		from:  departure,
		step:  10 * time.Minute,
		rates: []float64{0, 3, 0},
	}

	result := evaluateTimeline(t, weather, departure, forecast.Options{Timeline: true})
	stretches := result.Timeline
	if len(stretches) != 3 {
		t.Fatalf("got %d stretches, want 3:\n%s", len(stretches), describeTimeline(stretches))
	}
	want := []struct {
		from, to time.Duration
		state    forecast.StretchState
		rainMM   float64
		peak     float64
	}{
		{0, 10 * time.Minute, forecast.StretchDry, 0, 0},
		{10 * time.Minute, 20 * time.Minute, forecast.StretchWet, 3 * 10.0 / 60, 3},
		{20 * time.Minute, 30 * time.Minute, forecast.StretchDry, 0, 0},
	}
	for index, one := range want {
		got := stretches[index]
		if got.From != one.from || got.To != one.to {
			t.Errorf("stretch %d runs %v..%v, want %v..%v", index, got.From, got.To, one.from, one.to)
		}
		if got.State != one.state {
			t.Errorf("stretch %d is %s, want %s", index, got.State, one.state)
		}
		if diff := math.Abs(got.RainMM - one.rainMM); diff > 1e-12 {
			t.Errorf("stretch %d holds %v mm, want %v", index, got.RainMM, one.rainMM)
		}
		if diff := math.Abs(got.PeakRateMMPerHour - one.peak); diff > 1e-12 {
			t.Errorf("stretch %d peaks at %v mm/h, want %v", index, got.PeakRateMMPerHour, one.peak)
		}
	}

	// Where: the timeline's distances are the route's own. The leg is one
	// straight line, so the stretches must run from the start to the end of
	// it, each picking up where the last left off.
	whole := geo.GreatCircleMetres(eastStart.Latitude, eastStart.Longitude, eastEnd.Latitude, eastEnd.Longitude)
	if stretches[0].FromMetres != 0 {
		t.Errorf("the first stretch starts %v m along, want the start of the route", stretches[0].FromMetres)
	}
	if diff := math.Abs(stretches[2].ToMetres - whole); diff > whole*1e-9 {
		t.Errorf("the last stretch ends %v m along, want the route's own length %v", stretches[2].ToMetres, whole)
	}
	for index := 1; index < len(stretches); index++ {
		if stretches[index].FromMetres != stretches[index-1].ToMetres {
			t.Errorf("stretch %d starts %v m along where the previous ended at %v m",
				index, stretches[index].FromMetres, stretches[index-1].ToMetres)
		}
		// A steady speed across a straight leg puts the boundary between two
		// states a third of the way along the trip, once per state.
		share := whole * float64(stretches[index].From) / float64(30*time.Minute)
		if diff := math.Abs(stretches[index].FromMetres - share); diff > whole*0.01 {
			t.Errorf("the boundary at %v sits %v m along, want %v m ±1%% for a steady speed on a straight leg",
				stretches[index].From, stretches[index].FromMetres, share)
		}
	}
}

// TestTimelineCallsUnknownTimeUnknown: a forecast that speaks only for the
// middle ten minutes must show the minutes it cannot speak for as unknown,
// before and after, rather than as dry ground the traveler rode over.
func TestTimelineCallsUnknownTimeUnknown(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	weather := knownWindow{from: departure.Add(10 * time.Minute), horizon: 10 * time.Minute, rate: 3}

	result := evaluateTimeline(t, weather, departure, forecast.Options{Timeline: true})
	stretches := result.Timeline
	if len(stretches) != 3 {
		t.Fatalf("got %d stretches, want 3:\n%s", len(stretches), describeTimeline(stretches))
	}
	if stretches[0].State != forecast.StretchUnknown || stretches[2].State != forecast.StretchUnknown {
		t.Errorf("the minutes outside the window read %s and %s, want unknown both times",
			stretches[0].State, stretches[2].State)
	}
	if stretches[1].State != forecast.StretchWet {
		t.Errorf("the covered ten minutes read %s, want wet", stretches[1].State)
	}
	for _, index := range []int{0, 2} {
		if stretches[index].RainMM != 0 || stretches[index].PeakRateMMPerHour != 0 {
			t.Errorf("an unknown stretch claims rain=%v peak=%v, which no forecast said",
				stretches[index].RainMM, stretches[index].PeakRateMMPerHour)
		}
	}
	if result.CoveredDuration != 10*time.Minute || result.Complete {
		t.Errorf("covered=%v complete=%v, want 10 minutes of a 30 minute trip and not complete",
			result.CoveredDuration, result.Complete)
	}
}

// TestTimelineOfATripNothingCanSpeakFor keeps issue #15's second criterion's
// second sentence true on the timeline too: a trip with no coverage at all
// shows one unknown stretch, not a dry one. The metrics stay absent; the
// timeline says why.
func TestTimelineOfATripNothingCanSpeakFor(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	weather := knownWindow{from: departure.Add(time.Hour), horizon: time.Hour, rate: 3}

	result := evaluateTimeline(t, weather, departure, forecast.Options{Timeline: true})
	if result.Estimate {
		t.Fatalf("a wholly unknown trip answered with an estimate: %v", result.Exposure)
	}
	if len(result.Timeline) != 1 {
		t.Fatalf("got %d stretches, want one unknown stretch:\n%s",
			len(result.Timeline), describeTimeline(result.Timeline))
	}
	one := result.Timeline[0]
	if one.State != forecast.StretchUnknown || one.From != 0 || one.To != 30*time.Minute {
		t.Errorf("the whole trip read as %s %v..%v, want unknown for all 30 minutes",
			one.State, one.From, one.To)
	}
}

// TestTimelineMergesIntervalsThatSayTheSameThing: the list is a description of
// the weather, not of the forecast's own grid. Two five-minute steps that
// both say 2 mm/h are one wet stretch, or a two-hour horizon would print
// twenty-four lines of the same rain.
func TestTimelineMergesIntervalsThatSayTheSameThing(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	weather := intervalSteps{
		from:  departure,
		step:  10 * time.Minute,
		rates: []float64{2, 2, 0},
	}

	result := evaluateTimeline(t, weather, departure, forecast.Options{Timeline: true})
	if len(result.Timeline) != 2 {
		t.Fatalf("got %d stretches, want one wet run and one dry one:\n%s",
			len(result.Timeline), describeTimeline(result.Timeline))
	}
	wet := result.Timeline[0]
	if wet.State != forecast.StretchWet || wet.From != 0 || wet.To != 20*time.Minute {
		t.Errorf("the merged stretch is %s %v..%v, want wet for the first 20 minutes",
			wet.State, wet.From, wet.To)
	}
	if want := 2 * 20.0 / 60; math.Abs(wet.RainMM-want) > 1e-12 {
		t.Errorf("the merged stretch holds %v mm, want %v", wet.RainMM, want)
	}
	// The trip's own depth is a compensated sum; a stretch adds up its
	// subintervals naively, so the two may differ by a rounding, never by
	// rain that one of them failed to count.
	if listed := wet.RainMM + result.Timeline[1].RainMM; math.Abs(listed-result.RainMM) > 1e-12 {
		t.Errorf("the stretch depths (%v + %v) do not add up to the trip's %v",
			wet.RainMM, result.Timeline[1].RainMM, result.RainMM)
	}
}

// TestTimelineSplitsWetFromRainBelowTheThreshold pins the vocabulary: rain
// short of the wet threshold is neither dry nor wet, and the timeline has to
// say which of the three it is.
func TestTimelineSplitsWetFromRainBelowTheThreshold(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	weather := intervalSteps{
		from:  departure,
		step:  10 * time.Minute,
		rates: []float64{0, 0.5, 1},
	}

	result := evaluateTimeline(t, weather, departure, forecast.Options{WetThresholdMMPerHour: 1, Timeline: true})
	want := []forecast.StretchState{
		forecast.StretchDry, forecast.StretchBelowWetThreshold, forecast.StretchWet,
	}
	if len(result.Timeline) != len(want) {
		t.Fatalf("got %d stretches, want %d:\n%s", len(result.Timeline), len(want), describeTimeline(result.Timeline))
	}
	for index, state := range want {
		if result.Timeline[index].State != state {
			t.Errorf("stretch %d is %s, want %s", index, result.Timeline[index].State, state)
		}
	}
	if result.WetDuration != 10*time.Minute {
		t.Errorf("wet duration = %v, want the 1 mm/h third only", result.WetDuration)
	}
}

// TestTimelineIsCollectedOnlyWhenAsked is the cost rule behind the comparison:
// a thousand candidates share one trip's worth of integration, and none of
// them pays for a list of stretches nobody prints. The metrics must not move
// when the option does.
func TestTimelineIsCollectedOnlyWhenAsked(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	weather := intervalSteps{from: departure, step: 10 * time.Minute, rates: []float64{0, 3, 0}}

	quiet := evaluateTimeline(t, weather, departure, forecast.Options{})
	if len(quiet.Timeline) != 0 {
		t.Fatalf("an answer nobody asked a timeline for carries %d stretches", len(quiet.Timeline))
	}
	if quiet.WetDuration != 10*time.Minute || math.Abs(quiet.RainMM-0.5) > 1e-12 {
		t.Errorf("asking or not asking changed the metrics: wet=%v rain=%v", quiet.WetDuration, quiet.RainMM)
	}
	if quiet.TimelineTruncated {
		t.Error("an empty timeline reports itself truncated")
	}
}

// TestTimelineTruncationLeavesTheMetricsAlone: the list is bounded so that one
// answer cannot grow without limit, and the bound has to be an honest
// statement about the list only. A day of five-minute on/off rain exceeds the
// bound; the totals it was measured from must not notice.
func TestTimelineTruncationLeavesTheMetricsAlone(t *testing.T) {
	departure := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	// A stress fixture, not a plausible ride: rain flipping every five
	// minutes for two days is 576 state changes, past any bound a list of
	// stretches could sensibly carry, and half of the intervals are at
	// 2 mm/h, which is 48 mm and a day wet. The positions do not move, so
	// nothing but the clock takes part and the totals are exact.
	rates := make([]float64, 576)
	for index := range rates {
		if index%2 == 0 {
			rates[index] = 2
		}
	}
	weather := intervalSteps{from: departure, step: 5 * time.Minute, rates: rates}
	route := forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastStart, Offset: 48 * time.Hour},
	}}

	measure := func(t *testing.T, timeline bool) forecast.Result {
		t.Helper()
		result, err := forecast.Evaluate(context.Background(), route, departure, weather, forecast.Options{
			WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Timeline: timeline,
		})
		if err != nil {
			t.Fatalf("evaluate: %v", err)
		}
		return result
	}

	quiet := measure(t, false)
	if quiet.WetDuration != 24*time.Hour || math.Abs(quiet.RainMM-48) > 1e-9 {
		t.Fatalf("the fixture itself is wrong: wet=%v rain=%v, want 24h and 48 mm", quiet.WetDuration, quiet.RainMM)
	}
	listed := measure(t, true)
	if !listed.TimelineTruncated {
		t.Fatalf("two days of on/off rain filled the timeline without saying so: %d stretches", len(listed.Timeline))
	}
	if len(listed.Timeline) >= len(rates) {
		t.Errorf("a truncated timeline lists %d stretches against %d state changes; the bound is the point",
			len(listed.Timeline), len(rates))
	}
	if listed.WetDuration != quiet.WetDuration || listed.RainMM != quiet.RainMM {
		t.Errorf("truncation moved the metrics: wet=%v rain=%v against %v %v",
			listed.WetDuration, listed.RainMM, quiet.WetDuration, quiet.RainMM)
	}
}
