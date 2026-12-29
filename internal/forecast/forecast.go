// SPDX-License-Identifier: MIT

// Package forecast evaluates a timed route against a forecast: it is the
// calculation core, so it imports no network, storage, server or mobile code,
// and everything weather-shaped reaches it through the Forecast interface.
package forecast

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/geo"
)

// Coordinate is a WGS84 position in degrees.
type Coordinate struct {
	Latitude  float64
	Longitude float64
}

// RoutePoint is a position on the route at a fixed elapsed time from departure.
type RoutePoint struct {
	Position Coordinate
	Offset   time.Duration
}

// TimedRoute is a route placed on its own clock: positions with elapsed
// times, including any stops, but with no absolute departure time.
type TimedRoute struct {
	Points []RoutePoint
}

// Duration is how long the trip takes: the elapsed time of its last position.
func (route TimedRoute) Duration() time.Duration {
	return route.Points[len(route.Points)-1].Offset
}

// Sample is what a forecast says about one position at one instant. Rate
// values between IntervalFrom (inclusive) and IntervalTo (exclusive) describe
// the same interval; the core splits its integration steps at those boundaries.
type Sample struct {
	RateMMPerHour float64
	Available     bool
	IntervalFrom  time.Time
	IntervalTo    time.Time

	// Product names which product of a combined forecast answered, so an
	// answer can credit this minute to one product and not to two. It is
	// empty for a single forecast, which has no sibling to distinguish
	// itself from, and for a minute nobody answered.
	Product string
}

// Forecast is the weather input of an evaluation. A sample that is not
// Available is unknown, never dry.
type Forecast interface {
	At(position Coordinate, at time.Time) (Sample, error)

	// ReferenceTime is when the provider measured the forecast; age is
	// measured from it, not from download or publication time.
	ReferenceTime() time.Time

	// Provenance identifies the sources behind the numbers.
	Provenance() []string
}

// Options controls integration. A zero SampleInterval means 30 seconds.
type Options struct {
	WetThresholdMMPerHour float64
	SampleInterval        time.Duration
	Now                   time.Time // the time the answer is given at, for age

	// Timeline asks for the trip's stretches as well as its totals: where and
	// when along the trip rain is predicted, and which minutes no forecast
	// could speak for. It is opt-in because it is per-trip work a comparison
	// of a thousand departures has no reason to pay for a thousand times; the
	// metrics do not depend on it.
	Timeline bool
}

// Exposure holds the measured metrics. They describe the covered portion of
// the trip; the Coverage fields say how much of the trip that was.
type Exposure struct {
	RainMM            float64
	WetDuration       time.Duration
	PeakRateMMPerHour float64
	CoveredDuration   time.Duration
	TotalDuration     time.Duration
}

// Result is an evaluation's answer. Estimate is false when no part of the
// trip was covered, in which case the metrics say nothing about the trip.
// Complete is true only when every moment of travel was covered.
type Result struct {
	Exposure
	Estimate      bool
	Complete      bool
	ForecastAge   time.Duration
	ReferenceTime time.Time
	Provenance    []string

	// Timeline lists the trip's stretches in the order the traveler meets
	// them, when Options.Timeline asked for them; otherwise it is empty.
	// TimelineTruncated says the list ran out of room, which is a statement
	// about the list alone: the totals above counted every minute anyway.
	Timeline          []Stretch
	TimelineTruncated bool

	// Products reports each product of a combined forecast: what it is, how
	// old it was at the answer time, and how much of this trip it spoke for.
	// Empty for a single forecast, which needs no report to distinguish itself
	// from. For a combined one the three fields above still stand, but as
	// aggregates — the newest reference, its age, and every product's
	// attribution quoted in order — so the per-product detail is here rather
	// than nowhere (issue #48 criterion 5).
	Products []ProductReport
}

// A stretch is one run of travel time in one weather state. Splitting a trip
// into stretches is what keeps a summary honest: an hour at 0.2 mm/h and an
// hour that is dry for fifty minutes and pouring for ten have the same depth,
// and the traveler deciding between them is deciding about the ten minutes.
type Stretch struct {
	// From and To are elapsed times from departure, and FromMetres and
	// ToMetres how far along the route the traveler is at each of them, so
	// the same run can be named by when or by where. A stop moves neither.
	From       time.Duration
	To         time.Duration
	FromMetres float64
	ToMetres   float64

	State StretchState

	// RainMM and PeakRateMMPerHour describe these minutes only. An unknown
	// stretch carries neither, because a forecast that cannot speak for the
	// time also cannot say how much fell during it.
	RainMM            float64
	PeakRateMMPerHour float64

	// Product names the product that answered these minutes, and is empty
	// for a single forecast or for an unknown stretch. A run of dry minutes
	// answered by the nowcast and the next run answered by the model are two
	// stretches, because they are two different qualities of evidence even
	// though the weather state is the same (issue #48 criterion 5).
	Product string
}

// StretchState is what the forecast can say about a run of travel time.
type StretchState uint8

const (
	// StretchUnknown is travel time the forecast cannot speak for: no value,
	// a masked cell, or a time outside the snapshot. It is never dry.
	StretchUnknown StretchState = iota
	// StretchDry is covered travel time with no rain predicted at all.
	StretchDry
	// StretchBelowWetThreshold is covered travel time with rain predicted,
	// short of the wet threshold: wetter than dry, and not counted wet.
	StretchBelowWetThreshold
	// StretchWet is covered travel time at or above the wet threshold.
	StretchWet
)

// String names a state the way an answer states it, so no surface has to keep
// its own vocabulary for the same four facts.
func (s StretchState) String() string {
	switch s {
	case StretchDry:
		return "dry"
	case StretchBelowWetThreshold:
		return "below-wet-threshold"
	case StretchWet:
		return "wet"
	default:
		return "unknown"
	}
}

// maxTimelineStretches bounds the list one answer may carry. The bound is
// generous next to real weather, which changes state at forecast-interval
// boundaries and not every thirty seconds; a trip that does exceed it says so
// rather than growing the list without limit or losing its totals.
const maxTimelineStretches = 512

// maxWeatherLookups bounds the total number of weather lookups of one
// evaluation, including all subdivisions, so pathological trips end in an
// explicit refusal instead of a slow grind.
//
// One lookup is one question — this place at this instant — not one grid read.
// A combined forecast asks several forecasts that question, at most once each, so
// the reads behind one evaluation are bounded by this budget times
// maxCombinedProducts rather than by this budget alone — and
// Combined.validate refuses a set larger than that cap precisely so that the
// product of the two stays a figure the code states instead of one the caller
// discovers. Each product's own reads are bounded by their own cache and decode
// limits (DEPENDENCIES.md), which is what keeps an added product from turning a
// refusal into a long wait.
const maxWeatherLookups = maxSampleSteps * 64

// maxMoveMetres bounds how far the traveler may move inside one integration
// step before it is subdivided (DESIGN.md 6.2): at 30 s that caps the model
// at 30 km/h, and faster trips sample space more finely instead of skipping
// coverage changes.
const maxMoveMetres = 250

// maxSampleSteps bounds one evaluation: a request needing more midpoints
// than this is refused instead of being answered by quietly coarser
// sampling or a shortened trip. At the default 30-second interval the cap
// is a week of travel.
const maxSampleSteps = 20_000

// Evaluate integrates the weather along the trip at sampled midpoints.
// A TimedRoute must start at elapsed zero with nondecreasing offsets; equal
// offsets must share a position (a stop with no elapsed time is one point).
// Zero travel time, out-of-order offsets, teleports, missing points and
// requests above maxSampleSteps are errors, never a shorter or drier answer.
func Evaluate(ctx context.Context, route TimedRoute, departure time.Time,
	weather Forecast, opts Options) (Result, error) {
	interval := opts.SampleInterval
	if interval == 0 {
		interval = 30 * time.Second
	}
	if err := validate(route, interval); err != nil {
		return Result{}, err
	}
	end := departure.Add(route.Duration())

	// The instant an answer is given at is the instant its freshness is judged
	// at. Options.Now states it; a combined forecast can state the same thing
	// by being bound to one, which is how a thousand candidates are kept off a
	// clock change (issue #48 criterion 6). The two spellings must agree, and
	// what they agree on is what the age and every product report are measured
	// from, so no part of an answer can age against a different instant than
	// another part.
	answerTime := opts.Now
	var credited *productTally
	if products, bound, combined := productsOf(weather); combined {
		if err := products.validate(); err != nil {
			return Result{}, err
		}
		switch {
		case bound.IsZero():
			return Result{}, errors.New("forecast: a combined forecast answers at the instant it was bound to; ForAnswer must name one, or no product's freshness can be judged")
		case answerTime.IsZero():
			answerTime = bound
		case !answerTime.Equal(bound):
			return Result{}, fmt.Errorf("forecast: the answer is given at %s, but these products were bound to %s; one answer cannot judge freshness at two instants",
				answerTime.Format(time.RFC3339Nano), bound.Format(time.RFC3339Nano))
		}
		credited = newProductTally(products, answerTime)
	}

	result := Result{ReferenceTime: weather.ReferenceTime(), Provenance: weather.Provenance()}
	if !answerTime.IsZero() {
		result.ForecastAge = answerTime.Sub(result.ReferenceTime)
	}

	sum, compensation, lookups := 0.0, 0.0, 0

	var timeline *timelineRecorder
	if opts.Timeline {
		timeline = newTimelineRecorder(route, opts.WetThresholdMMPerHour)
	}

	// apply adds one subinterval's rate to the metrics, and its state to the
	// timeline if one is being kept. Every minute of the trip reaches apply
	// exactly once, so the stretches describe the whole trip and not just the
	// part of it a forecast spoke for.
	apply := func(from, to time.Time, sample Sample) {
		if timeline != nil {
			timeline.record(from.Sub(departure), to.Sub(departure), sample)
		}
		if !sample.Available {
			return
		}
		step := to.Sub(from)
		result.CoveredDuration += step
		if credited != nil {
			credited.add(sample, from, to)
		}
		addend := sample.RateMMPerHour * step.Hours()
		sum, compensation = accumulate(sum, compensation, addend)
		if sample.RateMMPerHour >= opts.WetThresholdMMPerHour {
			result.WetDuration += step
		}
		if sample.RateMMPerHour > result.PeakRateMMPerHour {
			result.PeakRateMMPerHour = sample.RateMMPerHour
		}
	}

	// integrate integrates one piece chronologically: a sample names the
	// interval its rate applies to, so pieces outside that interval are
	// re-sampled at their own midpoints rather than smeared with its rate.
	// Interval boundaries are always honoured — each split piece strictly
	// shrinks, and the lookup budget bounds the depth. Spatial halving
	// stops at one second: crossing the 250 m bound within a shorter
	// piece would take more than 250 m/s, no route the CLI evaluates.
	var integrate func(from, to time.Time) error
	integrate = func(from, to time.Time) error {
		if !from.Before(to) {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		lookups++
		if lookups >= maxWeatherLookups {
			return fmt.Errorf("forecast: this request needed more than %d weather lookups; coarsen the sampling interval deliberately", maxWeatherLookups)
		}
		mid := from.Add(to.Sub(from) / 2)
		// Subdivide when anything fixed inside the piece — an endpoint,
		// the midpoint, or a route vertex — lies farther than the bound
		// from where the piece began. Between vertices the traveler moves
		// linearly in time, so once every fixed point obeys the bound the
		// whole piece does, including turnarounds at route corners.
		if to.Sub(from) > time.Second &&
			maxMoveFrom(route, from.Sub(departure), to.Sub(departure)) > maxMoveMetres {
			if err := integrate(from, mid); err != nil {
				return err
			}
			return integrate(mid, to)
		}
		sample, failures, err := askPosition(weather, positionAt(route, mid.Sub(departure)), mid)
		if err != nil {
			return err
		}
		// A product that could not be read is kept by the per-product tally,
		// which states one reason per product and no more; it is per evaluation,
		// never per answer, so a comparison's next candidate reads the products
		// again rather than inheriting this candidate's misfortune.
		if credited != nil {
			credited.fail(failures)
		}
		contains := !sample.IntervalFrom.After(mid) && mid.Before(sample.IntervalTo)
		if !contains {
			apply(from, to, sample)
			return nil
		}
		start := sample.IntervalFrom
		if start.Before(from) {
			start = from
		}
		// The piece inside the sampled interval needs no further split of its
		// own: its rate holds for all of it, and its midpoint was just asked.
		pieceEnd := minOf(to, sample.IntervalTo)
		if start.Equal(from) && pieceEnd.Equal(to) {
			apply(from, to, sample)
			return nil
		}
		// Every part of the piece the sampled interval does not cover is
		// integrated on its own terms rather than given this sample's rate.
		// A rate is only ever applied across the interval it was stated for, so
		// a part that asks a different question — a moment before this step, a
		// position on the other side of a product's mask — is put to whichever
		// product answers *it*, which is also what credits such a part to the
		// right product. Each part is smaller than the piece, so this recurses
		// only as far as the forecasts' interval boundaries reach.
		if from.Before(start) {
			if err := integrate(from, start); err != nil {
				return err
			}
		}
		if start.Before(pieceEnd) {
			if err := integrate(start, pieceEnd); err != nil {
				return err
			}
		}
		if pieceEnd.Before(to) {
			if err := integrate(pieceEnd, to); err != nil {
				return err
			}
		}
		return nil
	}

	from := departure
	for from.Before(end) {
		to := from.Add(interval)
		if to.After(end) {
			to = end
		}
		if err := integrate(from, to); err != nil {
			return Result{}, err
		}
		from = to
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	result.RainMM = sum + compensation
	result.TotalDuration = end.Sub(departure)
	result.Estimate = result.CoveredDuration > 0
	result.Complete = result.CoveredDuration == result.TotalDuration
	if timeline != nil {
		result.Timeline = timeline.stretches
		result.TimelineTruncated = timeline.truncated
	}
	if credited != nil {
		result.Products = credited.reports()
	}
	return result, nil
}

// timelineRecorder turns the pieces an integration walks, each already inside
// one sampled interval, into the runs of same-state travel time a screen
// shows. It is fed the pieces in order, so a stretch closes the moment a
// piece says something different, and two forecast steps that both say
// 2 mm/h are the one wet run the traveler would describe.
type timelineRecorder struct {
	route      TimedRoute
	threshold  float64
	cumulative []float64
	stretches  []Stretch
	truncated  bool
}

func newTimelineRecorder(route TimedRoute, threshold float64) *timelineRecorder {
	recorder := &timelineRecorder{route: route, threshold: threshold, cumulative: make([]float64, len(route.Points))}
	for index := 1; index < len(route.Points); index++ {
		from, to := route.Points[index-1].Position, route.Points[index].Position
		recorder.cumulative[index] = recorder.cumulative[index-1] +
			geo.GreatCircleMetres(from.Latitude, from.Longitude, to.Latitude, to.Longitude)
	}
	return recorder
}

// record adds one piece of travel time, closed into the stretch before it when
// they are contiguous and the forecast said the same thing across both.
func (r *timelineRecorder) record(from, to time.Duration, sample Sample) {
	state, rain, peak := StretchUnknown, 0.0, 0.0
	if sample.Available {
		switch {
		case sample.RateMMPerHour >= r.threshold:
			state = StretchWet
		case sample.RateMMPerHour > 0:
			state = StretchBelowWetThreshold
		default:
			state = StretchDry
		}
		rain = sample.RateMMPerHour * (to - from).Hours()
		peak = sample.RateMMPerHour
	}
	// The product is part of what makes two runs the same run: dry minutes the
	// nowcast measured and dry minutes a model predicted are one dry spell to
	// a traveller and two different claims in an answer, and the timeline is
	// the answer.
	if last := len(r.stretches) - 1; last >= 0 && r.stretches[last].State == state &&
		r.stretches[last].Product == sample.Product && r.stretches[last].To == from {
		stretch := &r.stretches[last]
		stretch.To = to
		stretch.ToMetres = r.metresAt(to)
		stretch.RainMM += rain
		if peak > stretch.PeakRateMMPerHour {
			stretch.PeakRateMMPerHour = peak
		}
		return
	}
	if len(r.stretches) >= maxTimelineStretches {
		r.truncated = true
		return
	}
	r.stretches = append(r.stretches, Stretch{
		From: from, To: to,
		FromMetres: r.metresAt(from), ToMetres: r.metresAt(to),
		State: state, RainMM: rain, PeakRateMMPerHour: peak,
		Product: sample.Product,
	})
}

// metresAt says how far along the route the traveler is at an elapsed time:
// the sum of the legs behind them, plus the distance from the vertex they
// left. positionAt interpolates positions linearly in time, so the leg's own
// great circle is the distance actually travelled along it.
func (r *timelineRecorder) metresAt(elapsed time.Duration) float64 {
	points := r.route.Points
	if len(points) < 2 {
		return 0
	}
	// The last vertex whose elapsed time has passed. Equal offsets (a stop)
	// resolve to the first of them, which is the vertex the traveler is at.
	vertex := sort.Search(len(points), func(i int) bool { return points[i].Offset > elapsed }) - 1
	if vertex < 0 {
		vertex = 0
	}
	if vertex > len(points)-2 {
		vertex = len(points) - 2
	}
	at := positionAt(r.route, elapsed)
	from := points[vertex].Position
	return r.cumulative[vertex] +
		geo.GreatCircleMetres(from.Latitude, from.Longitude, at.Latitude, at.Longitude)
}

// maxMoveFrom returns how far the traveler strays, in metres, from the
// piece's starting position at its endpoints, its midpoint, and every route
// vertex strictly inside [a, b].
func maxMoveFrom(route TimedRoute, a, b time.Duration) float64 {
	start := positionAt(route, a)
	stray := func(at Coordinate) float64 {
		return geo.GreatCircleMetres(start.Latitude, start.Longitude, at.Latitude, at.Longitude)
	}
	wide := math.Max(stray(positionAt(route, b)), stray(positionAt(route, a+(b-a)/2)))
	for _, point := range route.Points {
		if point.Offset > a && point.Offset < b {
			if d := stray(point.Position); d > wide {
				wide = d
			}
		}
	}
	return wide
}

func minOf(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// validate refuses routes that cannot describe one journey, and requests
// whose midpoint count would exceed the honesty limit.
func validate(route TimedRoute, interval time.Duration) error {
	if len(route.Points) == 0 {
		return errors.New("forecast: route has no points")
	}
	if route.Points[0].Offset != 0 {
		return errors.New("forecast: route must start at elapsed zero")
	}
	for i, point := range route.Points {
		if math.IsNaN(point.Position.Latitude) || math.IsNaN(point.Position.Longitude) ||
			math.IsInf(point.Position.Latitude, 0) || math.IsInf(point.Position.Longitude, 0) ||
			point.Position.Latitude < -90 || point.Position.Latitude > 90 ||
			point.Position.Longitude < -180 || point.Position.Longitude > 180 {
			return fmt.Errorf("forecast: route point %d is not a usable position", i)
		}
		if i == 0 {
			continue
		}
		previous := route.Points[i-1]
		switch {
		case point.Offset < previous.Offset:
			return fmt.Errorf("forecast: route point %d is earlier than point %d", i, i-1)
		case point.Offset == previous.Offset && point.Position != previous.Position:
			return fmt.Errorf("forecast: route point %d teleports at the same instant as point %d", i, i-1)
		}
	}
	total := route.Duration()
	if total <= 0 {
		return errors.New("forecast: route has no travel time")
	}
	if interval <= 0 {
		return fmt.Errorf("forecast: sample interval %v is not a positive duration", interval)
	}
	if steps := total / interval; steps >= maxSampleSteps {
		return fmt.Errorf("forecast: this request needs %d samples, at least the %d limit; coarsen the sampling interval deliberately", steps, maxSampleSteps)
	}
	return nil
}

// accumulate is Neumaier's compensated sum: the depths of thousands of
// subintervals stay analytical to one rounding instead of drifting with the
// trip length.
func accumulate(sum, compensation, addend float64) (float64, float64) {
	total := sum + addend
	if math.Abs(sum) >= math.Abs(addend) {
		compensation += (sum - total) + addend
	} else {
		compensation += (addend - total) + sum
	}
	return total, compensation
}

// positionAt interpolates the route linearly by elapsed time.
func positionAt(route TimedRoute, elapsed time.Duration) Coordinate {
	last := len(route.Points) - 1
	for i := 1; i <= last; i++ {
		if elapsed <= route.Points[i].Offset {
			span := route.Points[i].Offset - route.Points[i-1].Offset
			if span == 0 {
				return route.Points[i].Position
			}
			f := float64(elapsed-route.Points[i-1].Offset) / float64(span)
			a, b := route.Points[i-1].Position, route.Points[i].Position
			drag := b.Longitude - a.Longitude
			if drag > 180 {
				drag -= 360
			} else if drag < -180 {
				drag += 360
			}
			lon := a.Longitude + f*drag
			if lon > 180 {
				lon -= 360
			} else if lon < -180 {
				lon += 360
			}
			return Coordinate{
				Latitude:  a.Latitude + f*(b.Latitude-a.Latitude),
				Longitude: lon,
			}
		}
	}
	return route.Points[last].Position
}
