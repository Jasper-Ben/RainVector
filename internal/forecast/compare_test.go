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
		Options:        forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: now},
		Spacing:        spacing,
		FreshnessLimit: 24 * time.Hour,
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
		window := forecast.DepartureWindow{Earliest: earliest, Latest: testCase.latest}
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
			// 0.1 mm/h for one five-minute interval is 0.0083 mm: nothing wet
			// at this test's 1 mm/h threshold, and eight million ranking quanta
			// away from dry: five whole minutes of it, so the grid's picometre
			// cannot call it dry whichever candidate leaves first.
			name:    "rain below the wet threshold still ranks below dry",
			rates:   []float64{0.1, 0, 0, 0},
			spacing: 10 * time.Minute,
			latest:  reference.Add(10 * time.Minute),
			want:    reference.Add(10 * time.Minute),
			why:     "08:00 trickles at 0.1 mm/h for five minutes and 08:10 stays dry: the dry candidate ranks first although it leaves later",
		},
		{
			// The shallower-wet candidate leaves later on purpose: were the
			// wet-duration key ever dropped, the earliest-departure key would
			// silently answer here and this case would still pass.
			name:    "wet duration breaks a depth tie",
			rates:   []float64{1, 1, 2, 0},
			spacing: 10 * time.Minute,
			latest:  reference.Add(10 * time.Minute),
			want:    reference.Add(10 * time.Minute),
			why:     "08:00 takes 1 mm/h throughout and 08:10 takes 2 then 0 mm/h: both 0.167 mm, but 10 wet minutes against 5",
		},
		{
			name:    "a one-picometre depth gap still ranks",
			rates:   []float64{2.4e-8, 0, 1.2e-8, 0},
			spacing: 10 * time.Minute,
			latest:  reference.Add(10 * time.Minute),
			want:    reference.Add(10 * time.Minute),
			why:     "two picometres of rain against one, neither reaching the wet threshold: the shallower candidate wins although it leaves later",
		},
		{
			// Depths 1.8, 1.2 and 0.6 picometres of rain: half a quantum apart
			// between neighbours, 1.2 quanta between the first and the last. A
			// tolerance of one quantum would call the first two equal and the
			// last shallower than the first, so a scan would recommend 08:10,
			// which its own comparator ranks below the 08:05 it passed over.
			// On a fixed grid the last two share a key, the tie breaks to the
			// earlier of them, and the answer agrees with the comparator.
			name:    "a chain of sub-quantum gaps stays consistent",
			rates:   []float64{10.8e-9, 10.8e-9, 3.6e-9, 3.6e-9},
			spacing: 5 * time.Minute,
			latest:  reference.Add(10 * time.Minute),
			want:    reference.Add(5 * time.Minute),
			why:     "the two shallowest candidates share a ranking key, so the earlier of them recommends",
		},
	}
	for _, testCase := range cases {
		weather := intervalSteps{from: reference, step: 5 * time.Minute, rates: testCase.rates}
		window := forecast.DepartureWindow{Earliest: reference, Latest: testCase.latest}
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

	straddling := forecast.DepartureWindow{Earliest: reference, Latest: reference.Add(15 * time.Minute)}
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

	beyond := forecast.DepartureWindow{Earliest: reference.Add(20 * time.Minute), Latest: reference.Add(35 * time.Minute)}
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

// stamped reports the reference time and provenance of a real snapshot,
// which the bare synthetic forecasts leave at zero.
type stamped struct {
	forecast.Forecast
	reference time.Time
	sources   []string
}

func (s stamped) ReferenceTime() time.Time { return s.reference }
func (s stamped) Provenance() []string     { return s.sources }

// TestCompareJudgesEveryCandidateAgainstOneSnapshot (story 18): the reference
// time, the age and the provenance belong to the comparison, not to the
// candidates, so no candidate can be measured against newer weather or a
// different answer time than its neighbour.
func TestCompareJudgesEveryCandidateAgainstOneSnapshot(t *testing.T) {
	reference := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	answer := reference.Add(20 * time.Minute)
	steps := stamped{
		Forecast:  intervalSteps{from: reference, step: 5 * time.Minute, rates: []float64{2, 0, 1, 1, 0, 0, 0, 0}},
		reference: reference,
		sources:   []string{"synthetic fixture"},
	}
	options := compareOptions(answer, 5*time.Minute)
	comparison, err := forecast.Compare(context.Background(), tenMinutesOnTheSpot(),
		forecast.DepartureWindow{Earliest: reference, Latest: reference.Add(15 * time.Minute)}, steps, options)
	if err != nil {
		t.Fatalf("compare: %v", err)
	}
	if comparison.ForecastAge != 20*time.Minute || !comparison.ReferenceTime.Equal(reference) {
		t.Fatalf("comparison age %v from reference %s, want 20m from %s",
			comparison.ForecastAge, comparison.ReferenceTime.UTC(), reference.UTC())
	}
	if strings.Join(comparison.Provenance, ",") != "synthetic fixture" {
		t.Errorf("provenance = %v, want the one snapshot's", comparison.Provenance)
	}
	if len(comparison.Candidates) != 4 {
		t.Fatalf("%d candidates, want 4", len(comparison.Candidates))
	}
	for _, candidate := range comparison.Candidates {
		if !candidate.Result.ReferenceTime.Equal(reference) || candidate.Result.ForecastAge != comparison.ForecastAge {
			t.Errorf("%s was judged against reference %s at age %v, want the comparison's %s at %v",
				candidate.Departure.UTC(), candidate.Result.ReferenceTime.UTC(),
				candidate.Result.ForecastAge, reference.UTC(), comparison.ForecastAge)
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
		window  forecast.DepartureWindow
		options forecast.CompareOptions
		want    string
	}{
		{
			name:   "no earliest",
			window: forecast.DepartureWindow{Latest: reference},
			options: forecast.CompareOptions{
				Options: forecast.Options{Now: reference}, Spacing: time.Minute,
			},
			want: "earliest",
		},
		{
			name:   "latest before earliest",
			window: forecast.DepartureWindow{Earliest: reference, Latest: reference.Add(-time.Minute)},
			options: forecast.CompareOptions{
				Options: forecast.Options{Now: reference}, Spacing: time.Minute,
			},
			want: "precedes",
		},
		{
			name:   "no positive spacing",
			window: forecast.DepartureWindow{Earliest: reference, Latest: reference.Add(time.Hour)},
			options: forecast.CompareOptions{
				Options: forecast.Options{Now: reference}, Spacing: 0,
			},
			want: "positive",
		},
		{
			name: "candidate count exceeds the limit at maximum duration span",
			window: forecast.DepartureWindow{
				Earliest: time.Unix(0, 0),
				Latest:   time.Unix(0, 0).Add(time.Duration(1<<63 - 1)),
			},
			options: compareOptions(reference, time.Nanosecond),
			want:    "over the 1000 limit",
		},
		{
			name:   "no answer time",
			window: forecast.DepartureWindow{Earliest: reference, Latest: reference.Add(time.Hour)},
			options: forecast.CompareOptions{
				Options: forecast.Options{}, Spacing: time.Minute,
			},
			want: "Options.Now",
		},
		{
			name:   "more candidates than one comparison may do",
			window: forecast.DepartureWindow{Earliest: reference, Latest: reference.Add(24 * time.Hour)},
			options: forecast.CompareOptions{
				Options: forecast.Options{Now: reference}, Spacing: time.Minute,
			},
			want: "ask for at least",
		},
		{
			// Two thousand years apart: the span no longer fits a Duration,
			// and a saturated one would let the enumeration step out to the
			// spacing's ceiling and stop, never visiting the years between.
			// The earliest is not midnight of the year 1, which Go reads as no
			// time at all.
			name: "a window wider than a Duration",
			window: forecast.DepartureWindow{
				Earliest: time.Date(1, 6, 1, 12, 0, 0, 0, time.UTC),
				Latest:   time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
			},
			options: forecast.CompareOptions{
				Options: forecast.Options{Now: reference},
				Spacing: 100 * 365 * 24 * time.Hour,
			},
			want: "narrow the window",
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

// TestCompareRefusalNamesASpacingThatFits: a limit is only guidance if the
// traveler can act on it, so the spacing the refusal prints must bring the
// same window under the limit rather than refuse again — and must not ask for
// a departure lost for nothing, which is why the boundary below divides by the
// limit exactly.
func TestCompareAcceptsPositiveSubminuteSpacing(t *testing.T) {
	reference := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	comparison, err := forecast.Compare(
		context.Background(),
		tenMinutesOnTheSpot(),
		forecast.DepartureWindow{Earliest: reference, Latest: reference.Add(2 * time.Minute)},
		steadyRate{rate: 0},
		compareOptions(reference, 30*time.Second),
	)
	if err != nil {
		t.Fatalf("positive subminute spacing: %v", err)
	}
	if len(comparison.Candidates) != 5 {
		t.Errorf("candidate count = %d, want five at 30-second spacing", len(comparison.Candidates))
	}
}

func TestCompareRefusalNamesASpacingThatFits(t *testing.T) {
	reference := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	cases := []struct {
		span time.Duration
		want int
	}{
		{span: 24 * time.Hour, want: 1000},
		{span: 16*time.Hour + 55*time.Minute + 39*time.Second, want: 1000},
		// The same span and one nanosecond more no longer divides by 999, so
		// the extra off-grid visit is due and the suggestion must be a second
		// coarser; rounding the quotient down would ask for 1001 candidates.
		{span: 16*time.Hour + 55*time.Minute + 39*time.Second + time.Nanosecond, want: 1000},
	}
	for _, testCase := range cases {
		day := intervalSteps{from: reference, step: 5 * time.Minute, rates: make([]float64, 24*12)}
		window := forecast.DepartureWindow{Earliest: reference, Latest: reference.Add(testCase.span)}
		options := compareOptions(reference, time.Minute)

		_, refused := forecast.Compare(context.Background(), tenMinutesOnTheSpot(), window, day, options)
		if refused == nil {
			t.Fatalf("%s at one minute spacing returned no refusal", testCase.span)
		}
		const marker = "ask for at least "
		at := strings.Index(refused.Error(), marker)
		if at < 0 {
			t.Fatalf("refusal names no spacing: %v", refused)
		}
		named := refused.Error()[at+len(marker):]
		if space := strings.IndexByte(named, ' '); space >= 0 {
			named = named[:space]
		}
		suggested, err := time.ParseDuration(named)
		if err != nil {
			t.Fatalf("refusal names %q, which is no duration: %v", named, err)
		}
		options.Spacing = suggested
		comparison, err := forecast.Compare(context.Background(), tenMinutesOnTheSpot(), window, day, options)
		if err != nil {
			t.Errorf("%s: the suggested spacing %s is refused too: %v", testCase.span, suggested, err)
			continue
		}
		if len(comparison.Candidates) > testCase.want {
			t.Errorf("%s: the suggested spacing %s gives %d candidates, over the %d limit",
				testCase.span, suggested, len(comparison.Candidates), testCase.want)
		}
	}
}

// TestCompareRanksDepthsThatOverflowItsGrid: ranking scales a depth onto a
// picometre grid, and past about 10^303 mm that scaling overflows to infinity
// for every candidate. No forecast can come close; an interface implementation
// that did must still rank by depth rather than let a tie fall through to the
// wet-duration key.
func TestCompareRanksDepthsThatOverflowItsGrid(t *testing.T) {
	reference := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	// Both candidates are wet for exactly one interval, so only the depth key
	// can separate them: 10^304 mm against 10^303 mm.
	weather := intervalSteps{from: reference, step: 5 * time.Minute,
		rates: []float64{1.2e305, 0, 1.2e304, 0}}
	window := forecast.DepartureWindow{Earliest: reference, Latest: reference.Add(5 * time.Minute)}

	comparison, err := forecast.Compare(context.Background(), tenMinutesOnTheSpot(), window, weather,
		compareOptions(reference, 5*time.Minute))
	if err != nil {
		t.Fatalf("compare: %v", err)
	}
	best := comparison.Recommendation()
	if best == nil {
		t.Fatal("no recommendation for two candidates with rain")
	}
	if want := reference.Add(5 * time.Minute); !best.Departure.Equal(want) {
		t.Errorf("recommended %s, want %s, the candidate with a thousand times less rain",
			best.Departure.UTC(), want.UTC())
	}
}

// TestCompareIgnoresDepthDifferencesBelowItsGrid: the two candidates differ
// only in a depth below the grid's picometre, which the ranking calls the same
// rain, so the answer comes from the keys after depth. Those are equal here
// too, so the earlier departure wins even though the arithmetic gives it more
// rain. Ranking on raw doubles would recommend the later one: the grid decides
// that a tenth of a picometre of rain is not a difference worth choosing a
// different departure over, whatever the wet threshold says about it.
func TestCompareIgnoresDepthDifferencesBelowItsGrid(t *testing.T) {
	reference := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	// 2.4e-9 mm/h for five minutes is 2e-10 mm of rain, and 1.6e-9 mm/h over
	// the same span is 1.33e-10 mm: 0.2 pm and 0.133 pm, both inside the
	// picometre bucket that dry shares.
	weather := intervalSteps{from: reference, step: 5 * time.Minute,
		rates: []float64{2.4e-9, 0, 1.6e-9, 0}}
	window := forecast.DepartureWindow{Earliest: reference, Latest: reference.Add(5 * time.Minute)}

	comparison, err := forecast.Compare(context.Background(), tenMinutesOnTheSpot(), window, weather,
		compareOptions(reference, 5*time.Minute))
	if err != nil {
		t.Fatalf("compare: %v", err)
	}
	best := comparison.Recommendation()
	if best == nil {
		t.Fatal("no recommendation for two candidates with rain")
	}
	if !best.Departure.Equal(reference) {
		t.Errorf("recommended %s, want the earliest %s: their rain differs by less than a picometre",
			best.Departure.UTC(), reference.UTC())
	}
}

// TestCompareTiesBreakToTheEarliestDeparture: under weather that gives every
// candidate the same numbers, the recommendation must be the earliest
// departure, and it must be that same answer every time the comparison runs.
func TestCompareTiesBreakToTheEarliestDeparture(t *testing.T) {
	reference := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	window := forecast.DepartureWindow{Earliest: reference, Latest: reference.Add(10 * time.Minute)}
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
