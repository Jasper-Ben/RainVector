// SPDX-License-Identifier: MIT

package forecast

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"
)

// DepartureWindow is the range of departures a traveler will accept. Both
// endpoints belong to it, so the last departure one could possibly take is
// always among the candidates, whether the spacing lands on it or not.
type DepartureWindow struct {
	Earliest time.Time
	Latest   time.Time
}

// CompareOptions controls one comparison. Options apply unchanged to every
// candidate: candidates ranked against each other must have been measured
// with the same wet threshold and the same sampling step, or the order
// compares numbers that were never comparable.
type CompareOptions struct {
	Options

	// Spacing is the candidate interval, anchored at the earliest
	// departure so that a candidate always exists at the time the traveler
	// named first. It is never coarsened to fit a window: a window too
	// large for the work limit is refused instead.
	Spacing time.Duration

	// FreshnessLimit is the age up to which the snapshot still counts as
	// current, measured from the provider's forecast reference time. A
	// staler snapshot can still support a recommendation when it covers
	// every candidate, but the comparison then says it is stale. Zero
	// marks every snapshot stale rather than quietly call it current, so
	// callers have to state a limit.
	FreshnessLimit time.Duration
}

// CandidateDeparture is one departure and what the one snapshot says about
// the trip begun at it.
type CandidateDeparture struct {
	Departure time.Time
	Result    Result
}

// Comparison is a candidate set evaluated against one immutable snapshot.
// The snapshot fields sit on the comparison, not on the candidates, because
// they are what the candidates have in common: one reference time, one age,
// one provenance for the whole answer.
type Comparison struct {
	Candidates    []CandidateDeparture
	ReferenceTime time.Time
	ForecastAge   time.Duration
	Stale         bool
	Provenance    []string

	// best indexes the highest-ranked fully covered candidate, or is -1
	// when none exists. A plain index keeps a copied Comparison valid.
	best int
}

// minSpacing is the finest candidate interval this package offers: the
// forecast itself speaks in five-minute steps, so a finer grid evaluates the
// same weather more often rather than learning more about it (DESIGN.md 6.4).
const minSpacing = time.Minute

// maxCandidates bounds the work of one comparison. It is a refusal limit,
// not a truncation: a larger count is an error that names the spacing the
// traveler should ask for instead.
const maxCandidates = 1000

// depthQuantumMM is a picometre of rain, and comparing depths on a grid rather
// than bit for bit is a decision about what "less rain first" means. It has to
// sit between two scales: seven orders under the 0.01 mm the source quantizes a
// cell to, so that any difference the radar itself could report spans hundreds
// of buckets; and above the round-off of summing a trip's subintervals, about
// 5e-11 mm for a hundred millimetres of rain integrated in thirty-second steps,
// which puts equal depths far inside one bucket's width. That makes a tie
// likely rather than certain: round-off near a bucket edge can still split two
// candidates whose rain is equal, as can two depths either side of an edge. The
// grid promises only the rule stated below, and it is what a raw comparison
// would not. Ranking on a grid rather than on a tolerance window is also what
// keeps the order transitive: under a window a chain of near-equal candidates
// can end in a recommendation the comparator itself ranks below a candidate it
// passed over.
//
// The rule therefore says that depths in one bucket are the same rain, and that
// the answer between them comes from the keys after depth. A raw comparison
// would instead let any difference in the last bits decide, so a candidate that
// accumulated a tenth of a picometre more would rank below one that saw the same
// weather summed in a different order.
const depthQuantumMM = 1e-9

// Compare evaluates the same timed route at every candidate departure of a
// window against one snapshot, and ranks the candidates the forecast covered
// entirely. The snapshot is used as given and read only: the comparison has
// no way to refresh it, and every candidate is judged with the same clock
// reading, so no candidate can be measured against newer weather than its
// neighbour.
//
// A window is refused, never shortened, when its latest departure precedes
// its earliest, when its spacing is finer than one minute, when no answer time
// is given, when its span no longer fits a Duration, or when the candidate
// count passes maxCandidates.
func Compare(ctx context.Context, route TimedRoute, window DepartureWindow, weather Forecast,
	opts CompareOptions) (Comparison, error) {
	if window.Earliest.IsZero() || window.Latest.IsZero() {
		return Comparison{}, errors.New("forecast: the departure window needs both an earliest and a latest time")
	}
	if window.Latest.Before(window.Earliest) {
		return Comparison{}, fmt.Errorf("forecast: the latest departure %s precedes the earliest %s",
			window.Latest.Format(time.RFC3339Nano), window.Earliest.Format(time.RFC3339Nano))
	}
	if opts.Spacing < minSpacing {
		return Comparison{}, fmt.Errorf("forecast: candidate spacing %v is finer than the %v the forecast resolves", opts.Spacing, minSpacing)
	}
	if opts.Now.IsZero() {
		return Comparison{}, errors.New("forecast: a comparison needs Options.Now, so the forecast age the recommendation is judged at is known")
	}
	if span := window.Latest.Sub(window.Earliest); !window.Earliest.Add(span).Equal(window.Latest) {
		// A span wider than a Duration cannot be measured, and a saturated
		// one would leave the enumeration below skipping over departures it
		// never visited.
		return Comparison{}, fmt.Errorf("forecast: the window %s to %s spans more than one duration can count; narrow the window",
			window.Earliest.Format(time.RFC3339Nano), window.Latest.Format(time.RFC3339Nano))
	}

	departures, err := candidates(window, opts.Spacing)
	if err != nil {
		return Comparison{}, err
	}

	reference := weather.ReferenceTime()
	comparison := Comparison{
		ReferenceTime: reference,
		ForecastAge:   opts.Now.Sub(reference),
		Stale:         opts.Now.Sub(reference) > opts.FreshnessLimit,
		Provenance:    weather.Provenance(),
		best:          -1,
	}

	for _, departure := range departures {
		result, err := Evaluate(ctx, route, departure, weather, opts.Options)
		if err != nil {
			return Comparison{}, err
		}
		candidate := CandidateDeparture{Departure: departure, Result: result}
		ranked := len(comparison.Candidates)
		comparison.Candidates = append(comparison.Candidates, candidate)
		if candidate.Result.Complete && (comparison.best < 0 || better(candidate, comparison.Candidates[comparison.best])) {
			comparison.best = ranked
		}
	}
	return comparison, nil
}

// Recommendation returns the best fully covered candidate, or nil when none
// is fully covered. Only a candidate whose whole trip the forecast speaks
// for can be recommended; a candidate that is dry where the forecast can see
// is not evidence of a dry ride.
func (c Comparison) Recommendation() *CandidateDeparture {
	if c.best < 0 {
		return nil
	}
	return &c.Candidates[c.best]
}

// Covered counts the candidates whose whole trip the forecast covered, which
// is how many of them the ranking had to choose among.
func (c Comparison) Covered() int {
	covered := 0
	for _, candidate := range c.Candidates {
		if candidate.Result.Complete {
			covered++
		}
	}
	return covered
}

// candidates lists the departures a comparison evaluates: the earliest, each
// whole spacing after it, and the latest departure too when the spacing does
// not land on it.
func candidates(window DepartureWindow, spacing time.Duration) ([]time.Time, error) {
	span := window.Latest.Sub(window.Earliest)
	steps := span / spacing
	count := int64(steps) + 1
	if span%spacing != 0 {
		count++
	}
	if count > maxCandidates {
		// The finest whole-second spacing that fits. Dividing by one fewer
		// than the limit leaves room for the extra off-grid visit, which is
		// only due when the spacing does not divide the span, and rounding up
		// the quotient is what makes the nanosecond case work: 16h55m39s
		// divides by 999 exactly, so 1m1s answers it with 1000 candidates,
		// while 16h55m39s and a nanosecond needs 1m2s or it asks for 1001.
		fit := time.Duration(maxCandidates - 1)
		suggested := span / fit
		if span%fit != 0 {
			suggested++
		}
		if rest := suggested % time.Second; rest != 0 {
			suggested += time.Second - rest
		}
		if suggested < minSpacing {
			suggested = minSpacing
		}
		return nil, fmt.Errorf("forecast: %s at %s spacing needs %d candidates, over the %d limit; ask for at least %s and decide what that skips",
			span, spacing, count, maxCandidates, suggested)
	}
	departures := make([]time.Time, 0, count)
	for step := int64(0); step <= int64(steps); step++ {
		departures = append(departures, window.Earliest.Add(time.Duration(step)*spacing))
	}
	if span%spacing != 0 {
		departures = append(departures, window.Latest)
	}
	return departures, nil
}

// better reports whether candidate a outranks candidate b: less rain first,
// then less time spent wet, then the earlier departure. The last key makes
// the order total, so the same inputs always recommend the same instant.
func better(a, b CandidateDeparture) bool {
	aDepth, bDepth := depthKey(a.Result.RainMM), depthKey(b.Result.RainMM)
	if aDepth != bDepth {
		return aDepth < bDepth
	}
	if math.IsInf(aDepth, 0) && a.Result.RainMM != b.Result.RainMM {
		// Scaling to the grid overflowed for both, so the grid carries no
		// information here and the depths speak for themselves: 10^303 mm
		// does not tie with 10^304 mm just because both are a flood.
		return a.Result.RainMM < b.Result.RainMM
	}
	if a.Result.WetDuration != b.Result.WetDuration {
		return a.Result.WetDuration < b.Result.WetDuration
	}
	return a.Departure.Before(b.Departure)
}

// depthKey turns a depth into its place on that grid. The place stays a
// float64: an integer key would need a ceiling to convert to, and two depths
// past that ceiling would tie. Past 2^53 quanta adjacent places stop resolving
// and past about 10^303 mm the scaling overflows outright, both of which are
// depths no forecast describes; better falls back to the raw numbers there.
//
// Sharing a bucket is the only equality this grid defines. A depth rounds to the
// nearest place, so a candidate that saw rain shares dry's key exactly when that
// rain is under half a picometre; any larger difference has a key of its own,
// wherever it then falls relative to another candidate.
func depthKey(rainMM float64) float64 {
	return math.Round(rainMM / depthQuantumMM)
}
