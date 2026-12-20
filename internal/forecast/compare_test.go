// SPDX-License-Identifier: MIT

package forecast_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
)

// tenMinutesOnTheSpot is the shortest route that can carry a comparison:
// timing is identical for every candidate, so what differs between
// candidates is only the weather they meet.
func tenMinutesOnTheSpot() forecast.TimedRoute {
	return forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastStart, Offset: 10 * time.Minute},
	}}
}

// compareOptions are the options of a comparison: the shared measurement
// rules of every candidate, and a freshness limit of a day so that tests
// about the window need not also state a staleness verdict.
func compareOptions(now time.Time, spacing time.Duration) forecast.CompareOptions {
	return forecast.CompareOptions{
		Options:   forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: now},
		Spacing:   spacing,
		Freshness: 24 * time.Hour,
	}
}

// TestCompareAnchorsCandidatesAtTheEarliestDeparture: the candidate grid
// starts where the traveler starts, and the latest departure joins it even
// when the spacing does not land on it (story 17). A window whose end is on
// the grid must not list that departure twice.
func TestCompareAnchorsCandidatesAtTheEarliestDeparture(t *testing.T) {
	earliest := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		latest time.Time
		want   []time.Time
	}{
		{
			latest: earliest.Add(12*time.Minute + 30*time.Second),
			want: []time.Time{
				earliest,
				earliest.Add(time.Minute),
				earliest.Add(2 * time.Minute),
				earliest.Add(3 * time.Minute),
				earliest.Add(4 * time.Minute),
				earliest.Add(5 * time.Minute),
				earliest.Add(6 * time.Minute),
				earliest.Add(7 * time.Minute),
				earliest.Add(8 * time.Minute),
				earliest.Add(9 * time.Minute),
				earliest.Add(10 * time.Minute),
				earliest.Add(11 * time.Minute),
				earliest.Add(12 * time.Minute),
				earliest.Add(12*time.Minute + 30*time.Second),
			},
		},
		{
			latest: earliest.Add(3 * time.Minute),
			want: []time.Time{
				earliest,
				earliest.Add(time.Minute),
				earliest.Add(2 * time.Minute),
				earliest.Add(3 * time.Minute),
			},
		},
		{
			latest: earliest,
			want:   []time.Time{earliest},
		},
	}
	for _, testCase := range cases {
		window := forecast.Window{Earliest: earliest, Latest: testCase.latest}
		comparison, err := forecast.Compare(context.Background(), tenMinutesOnTheSpot(), window,
			steadyRate{rate: 0}, compareOptions(earliest, time.Minute))
		if err != nil {
			t.Fatalf("window %s: compare: %v", window.Latest, err)
		}
		if len(comparison.Candidates) != len(testCase.want) {
			t.Fatalf("window to %s: %d candidates, want %d", testCase.latest, len(comparison.Candidates), len(testCase.want))
		}
		for i, candidate := range comparison.Candidates {
			if !candidate.Departure.Equal(testCase.want[i]) {
				t.Errorf("window to %s: candidate %d is %s, want %s",
					testCase.latest, i, candidate.Departure, testCase.want[i])
			}
		}
	}
}

// TestCompareRanksByDepthThenWetDurationThenDeparture (story 19): rain depth
// first, then the time spent wet, then the earlier departure. The forecasts
// below are staircases of five-minute steps, so a ten-minute trip meets the
// pair of rates named under "why", at or above the 1 mm/h wet threshold
// wherever the rate is not zero.
func TestCompareRanksByDepthThenWetDurationThenDeparture(t *testing.T) {
	reference := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		rates   []float64
		spacing time.Duration
		latest  time.Time
		want    time.Time
		why     string
	}{
		{
			name:    "depth beats a shorter wet spell",
			rates:   []float64{3, 0, 1, 1},
			spacing: 10 * time.Minute,
			latest:  reference.Add(10 * time.Minute),
			want:    reference.Add(10 * time.Minute),
			why:     "08:00 takes 3 then 0 mm/h for 0.25 mm in 5 wet minutes; 08:10 takes 1 mm/h throughout for 0.167 mm in 10 wet minutes",
		},
		{
			name:    "wet duration breaks a depth tie",
			rates:   []float64{2, 0, 1, 1},
			spacing: 10 * time.Minute,
			latest:  reference.Add(10 * time.Minute),
			want:    reference,
			why:     "08:00 takes 2 then 0 mm/h and 08:10 takes 1 mm/h throughout: both 0.167 mm, but 5 wet minutes against 10",
		},
	}
	for _, testCase := range cases {
		weather := intervalSteps{from: reference, step: 5 * time.Minute, rates: testCase.rates}
		window := forecast.Window{Earliest: reference, Latest: testCase.latest}
		comparison, err := forecast.Compare(context.Background(), tenMinutesOnTheSpot(), window,
			weather, compareOptions(reference, testCase.spacing))
		if err != nil {
			t.Fatalf("%s: compare: %v", testCase.name, err)
		}
		if got, want := comparison.Covered(), len(comparison.Candidates); got != want {
			t.Errorf("%s: Covered = %d of %d candidates, want all fully covered", testCase.name, got, want)
		}
		best := comparison.Recommendation()
		if best == nil {
			t.Fatalf("%s: no recommendation among fully covered candidates", testCase.name)
		}
		if !best.Departure.Equal(testCase.want) {
			t.Errorf("%s: recommended %s, want %s (%s)", testCase.name,
				best.Departure.UTC(), testCase.want.UTC(), testCase.why)
		}
	}
}

// TestCompareRanksOnlyFullyCoveredCandidates (stories 22 and 24): the
// forecast speaks until 08:20 only, so with a ten-minute trip the later
// candidates lose coverage. A candidate that is dry merely where the forecast
// can see must not outrank one the forecast covers entirely, and a window
// with no fully covered candidate has no recommendation at all.
func TestCompareRanksOnlyFullyCoveredCandidates(t *testing.T) {
	reference := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	steps := intervalSteps{from: reference, step: 5 * time.Minute, rates: []float64{1, 1, 1, 1}}

	straddling := forecast.Window{Earliest: reference, Latest: reference.Add(15 * time.Minute)}
	comparison, err := forecast.Compare(context.Background(), tenMinutesOnTheSpot(), straddling, steps,
		compareOptions(reference, 5*time.Minute))
	if err != nil {
		t.Fatalf("compare: %v", err)
	}
	if got := comparison.Covered(); got != 3 {
		t.Errorf("Covered = %d, want the three candidates that end by 08:20", got)
	}
	best := comparison.Recommendation()
	if best == nil {
		t.Fatalf("no recommendation although three candidates are fully covered")
	}
	if !best.Departure.Equal(reference) {
		t.Errorf("recommended %s, want the earliest fully covered 08:00", best.Departure.UTC())
	}
	// The 08:15 candidate accumulated less rain than any of them because
	// half its trip is unknown: it stays listed, and unranked.
	if len(comparison.Candidates) != 4 {
		t.Fatalf("%d candidates, want 4", len(comparison.Candidates))
	}
	partial := comparison.Candidates[3]
	if partial.Result.Complete {
		t.Errorf("the 08:15 candidate reported complete coverage past the horizon")
	}
	if !partial.Result.Estimate {
		t.Errorf("the 08:15 candidate reported no estimate although its first five minutes are covered")
	}
	if best.Result.RainMM <= partial.Result.RainMM {
		t.Errorf("the recommendation's %v mm is no shallower than the partial candidate's %v mm, so this case tests nothing",
			best.Result.RainMM, partial.Result.RainMM)
	}

	beyond := forecast.Window{Earliest: reference.Add(20 * time.Minute), Latest: reference.Add(35 * time.Minute)}
	comparison, err = forecast.Compare(context.Background(), tenMinutesOnTheSpot(), beyond, steps,
		compareOptions(reference, 5*time.Minute))
	if err != nil {
		t.Fatalf("compare past the horizon: %v", err)
	}
	if comparison.Recommendation() != nil {
		t.Errorf("recommended %s from a window no candidate of the forecast covers", comparison.Recommendation().Departure.UTC())
	}
	if got := comparison.Covered(); got != 0 {
		t.Errorf("Covered = %d, want none", got)
	}
	for _, candidate := range comparison.Candidates {
		if candidate.Result.Estimate {
			t.Errorf("%s reported metrics with no covered travel time", candidate.Departure.UTC())
		}
	}
}

// TestCompareRefusesWindowsItCannotAnswerHonestly: a window the comparison
// cannot enumerate exactly is an error, never a shorter list of candidates, a
// coarser spacing, or an answer whose age was never asked for.
func TestCompareRefusesWindowsItCannotAnswerHonestly(t *testing.T) {
	reference := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	day := intervalSteps{from: reference, step: 5 * time.Minute, rates: make([]float64, 24*12)}
	route := tenMinutesOnTheSpot()
	cases := []struct {
		name    string
		window  forecast.Window
		options forecast.CompareOptions
		want    string
	}{
		{
			name:   "no earliest",
			window: forecast.Window{Latest: reference},
			options: forecast.CompareOptions{
				Options: forecast.Options{Now: reference}, Spacing: time.Minute,
			},
			want: "earliest",
		},
		{
			name:   "latest before earliest",
			window: forecast.Window{Earliest: reference, Latest: reference.Add(-time.Minute)},
			options: forecast.CompareOptions{
				Options: forecast.Options{Now: reference}, Spacing: time.Minute,
			},
			want: "precedes",
		},
		{
			name:   "spacing finer than the forecast resolves",
			window: forecast.Window{Earliest: reference, Latest: reference.Add(time.Hour)},
			options: forecast.CompareOptions{
				Options: forecast.Options{Now: reference}, Spacing: 30 * time.Second,
			},
			want: "spacing",
		},
		{
			name:   "no answer time",
			window: forecast.Window{Earliest: reference, Latest: reference.Add(time.Hour)},
			options: forecast.CompareOptions{
				Options: forecast.Options{}, Spacing: time.Minute,
			},
			want: "Options.Now",
		},
		{
			name:   "more candidates than one comparison may do",
			window: forecast.Window{Earliest: reference, Latest: reference.Add(24 * time.Hour)},
			options: forecast.CompareOptions{
				Options: forecast.Options{Now: reference}, Spacing: time.Minute,
			},
			want: "coarsen the spacing",
		},
	}
	for _, testCase := range cases {
		comparison, err := forecast.Compare(context.Background(), route, testCase.window, day, testCase.options)
		if err == nil {
			t.Errorf("%s: compare returned %d candidates, want an error", testCase.name, len(comparison.Candidates))
			continue
		}
		if !strings.Contains(err.Error(), testCase.want) {
			t.Errorf("%s: err = %v, want it to mention %q", testCase.name, err, testCase.want)
		}
		if len(comparison.Candidates) != 0 {
			t.Errorf("%s: err = %v, and still got %d candidates", testCase.name, err, len(comparison.Candidates))
		}
	}
}

// TestCompareTiesBreakToTheEarliestDeparture: under weather that gives every
// candidate the same numbers, the recommendation must be the earliest
// departure, and it must be that same answer every time the comparison runs.
func TestCompareTiesBreakToTheEarliestDeparture(t *testing.T) {
	reference := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	window := forecast.Window{Earliest: reference, Latest: reference.Add(10 * time.Minute)}
	for run := range 2 {
		comparison, err := forecast.Compare(context.Background(), tenMinutesOnTheSpot(), window,
			steadyRate{rate: 0}, compareOptions(reference, 5*time.Minute))
		if err != nil {
			t.Fatalf("run %d: compare: %v", run, err)
		}
		best := comparison.Recommendation()
		if best == nil {
			t.Fatalf("run %d: no recommendation", run)
		}
		if !best.Departure.Equal(reference) {
			t.Errorf("run %d: recommended %s, want the earliest %s", run, best.Departure.UTC(), reference.UTC())
		}
	}
}
