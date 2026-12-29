// SPDX-License-Identifier: MIT

package forecast_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
)

// The seam these tests stand on is the offline evaluation of issue #48: a timed
// route, a departure or a window, and a fixed set of forecast products, with no
// provider, cache or network between the question and the answer. The fixtures
// here are analytical — a rate written out per step, so every expected figure
// is one a reader can work out from the rules in the ticket. The attributed
// fixture, the verified KNMI nowcast snapshot with its real provenance, stands
// beside them in products_snapshot_test.go.

// analytical is a forecast product as the core sees it: a rate for each of its
// steps, no rate where a step holds nothing, positions it cannot speak for, and
// its own interval, resolution and reference time. Both products in a combined
// answer are this shape, and neither pretends to be a provider's file.
type analytical struct {
	name      string
	reference time.Time
	from      time.Time
	interval  time.Duration
	steps     []*float64
	cellSize  [2]float64
	cellUnits string

	// provenance replaces the fixture's own attribution lines, which is how a
	// fixture whose shape was read out of a verified record says so.
	provenance []string

	// blind is the set of positions the product cannot speak for, which is
	// what a domain mask or a missing sample looks like from this side: no
	// value, not a zero (ADR 0008).
	blind func(forecast.Coordinate) bool
}

func (p *analytical) At(position forecast.Coordinate, at time.Time) (forecast.Sample, error) {
	step, inside := p.stepAt(at)
	if inside && (p.blind == nil || !p.blind(position)) {
		if rate := p.steps[step]; rate != nil {
			return forecast.Sample{
				RateMMPerHour: *rate,
				Available:     true,
				IntervalFrom:  p.stepFrom(step),
				IntervalTo:    p.stepFrom(step + 1),
			}, nil
		}
	}
	if !inside {
		// Outside every step: name the adjacent interval, as a real grid does,
		// so the core splits at the horizon instead of smearing the last known
		// minutes across the unknown ones.
		if !at.Before(p.end()) {
			return forecast.Sample{IntervalFrom: p.end(), IntervalTo: farFuture}, nil
		}
		return forecast.Sample{IntervalTo: p.from}, nil
	}
	return forecast.Sample{IntervalFrom: p.stepFrom(step), IntervalTo: p.stepFrom(step + 1)}, nil
}

func (p *analytical) ReferenceTime() time.Time { return p.reference }

func (p *analytical) Provenance() []string {
	if len(p.provenance) > 0 {
		return p.provenance
	}
	return []string{"fixture: analytical " + p.name + " product, no provider data"}
}

// Details says what the product is made of, which is the half of an answer
// issue #48 criterion 5 asks for and cannot be inferred from the rates.
func (p *analytical) Details() forecast.ProductDetails {
	details := forecast.ProductDetails{
		Interval:  p.interval,
		CellSize:  p.cellSize,
		CellUnits: p.cellUnits,
		ValidFrom: p.from,
		ValidTo:   p.end(),
	}
	// A first step that ends at or before the reference time reports rain that
	// already fell, which is what a nowcast's first interval is (DESIGN.md 4.1).
	if !p.stepFrom(1).After(p.reference) {
		details.MeasuredFrom, details.MeasuredTo = p.from, p.stepFrom(1)
	}
	return details
}

func (p *analytical) stepAt(at time.Time) (int, bool) {
	if at.Before(p.from) || !at.Before(p.end()) || len(p.steps) == 0 {
		return 0, false
	}
	return int(at.Sub(p.from) / p.interval), true
}

func (p *analytical) stepFrom(index int) time.Time {
	return p.from.Add(time.Duration(index) * p.interval)
}

func (p *analytical) end() time.Time { return p.stepFrom(len(p.steps)) }

// every is the same rate in every step. A nil rate is a step with nothing in
// it, which the core must report as unknown rather than dry, so a test names
// its rates as new(2.0) for a rate and nil for a gap.
func every(steps int, rate *float64) []*float64 {
	rates := make([]*float64, steps)
	for index := range rates {
		rates[index] = rate
	}
	return rates
}

// nowcastProduct is the analytical shape of the verified radar nowcast:
// five-minute steps over the two hours past its reference time, preceded by the
// five minutes of rain it measured rather than predicted (DESIGN.md 4.1).
func nowcastProduct(reference time.Time, rates []*float64) *analytical {
	return &analytical{
		name:      "nowcast",
		reference: reference,
		from:      reference.Add(-5 * time.Minute),
		interval:  5 * time.Minute,
		steps:     rates,
		// The radar product's own axes: one kilometre each
		// (docs/feasibility/knmi-longer-range-forecast.md).
		cellSize:  [2]float64{1, 1},
		cellUnits: "KM,KM",
	}
}

// modelProduct is the analytical shape of a longer-range forecast: hourly steps
// across a coarser grid. A step covers the hour *ending* at its valid time,
// which is what the verified reading of the HARMONIE product says — a run at
// reference T covers [T, T+60h) in 60 steps whose first interval is [T, T+1h)
// (docs/feasibility/knmi-longer-range-forecast.md §7). So a run published four
// hours ago still covers the hour being travelled through, and only its
// reference time says it was published earlier: an older reference is not the
// same as a stale one (GLOSSARY "Longer-range forecast").
func modelProduct(reference time.Time, rates []*float64) *analytical {
	return &analytical{
		name:      "longer-range",
		reference: reference,
		from:      reference,
		interval:  time.Hour,
		steps:     rates,
		// The longer-range grid's own axes, as the verified reading of the
		// HARMONIE file states them: 390 by 390 cells, 0.029 degrees_east wide
		// and 0.018 degrees_north high. Their ground width varies with latitude,
		// so they are not a metre figure at all.
		cellSize:  [2]float64{0.029, 0.018},
		cellUnits: "degrees_east,degrees_north",
	}
}

var (
	// nowcastLimits and modelLimits are the two freshness limits of the pair:
	// three five-minute nowcast steps, provisional as the CLI's flag says it
	// is, and the five hours the longer-range product's measured arrival
	// distribution suggests (docs/feasibility/knmi-longer-range-forecast.md).
	nowcastLimits = 15 * time.Minute
	modelLimits   = 5 * time.Hour
)

// failing is a product whose every answer fails, which is what a payload that
// cannot be decoded looks like from the calculation core's side. It still states
// its reference time and provenance, because a product that cannot answer a
// question can still say what it is.
type failing struct{ name string }

func (f failing) At(forecast.Coordinate, time.Time) (forecast.Sample, error) {
	return forecast.Sample{}, errors.New("fixture: this product cannot be decoded")
}

func (f failing) ReferenceTime() time.Time { return answerTime }

func (f failing) Provenance() []string { return []string{"fixture: failing " + f.name} }

// refreshing is a nowcast-shaped product that calls back on its Nth weather
// lookup, which is how a test makes an installation land in the middle of an
// answer rather than before or after it (issue #48 criterion 6). It stays a
// product that can describe itself, because an installation is not a downgrade of
// what the answer can report.
type refreshing struct {
	*analytical
	after   int
	swap    func()
	calls   int
	swapped bool
}

func (r *refreshing) At(position forecast.Coordinate, at time.Time) (forecast.Sample, error) {
	r.calls++
	if r.swap != nil && r.calls == r.after {
		r.swap()
		r.swapped = true
	}
	return r.analytical.At(position, at)
}

// undetailed is a forecast that can answer and say when it was run, and nothing
// else: the shape of an adapter that has not implemented Described. It is here to
// show that an answer cannot infer a product's make-up from its behaviour, which
// is what the per-product measured figure would otherwise do.
type undetailed struct {
	reference time.Time
	from      time.Time
	interval  time.Duration
	steps     int
	rate      float64
}

func (u undetailed) At(_ forecast.Coordinate, at time.Time) (forecast.Sample, error) {
	if at.Before(u.from) {
		return forecast.Sample{}, nil
	}
	index := int(at.Sub(u.from) / u.interval)
	if index >= u.steps {
		return forecast.Sample{}, nil
	}
	start := u.from.Add(time.Duration(index) * u.interval)
	return forecast.Sample{
		Available:     true,
		RateMMPerHour: u.rate,
		IntervalFrom:  start,
		IntervalTo:    start.Add(u.interval),
	}, nil
}

func (u undetailed) ReferenceTime() time.Time { return u.reference }

func (u undetailed) Provenance() []string {
	return []string{"fixture: a forecast that states nothing about itself"}
}

// errRotting is what a payload says when one of its rasters will not decode.
var errRotting = errors.New("fixture: this step of the payload will not decode")

// rotting is a product whose early steps read and whose later ones do not, while
// its step table stays known — the shape of a payload whose newest raster is
// corrupt. It states the interval of the step it tried to read even as it fails,
// because a reader that can see the step table can say where the minute it could
// not read lay.
type rotting struct {
	from      time.Time
	interval  time.Duration
	steps     int
	readable  int
	rate      float64
	reference time.Time
}

func (r rotting) At(_ forecast.Coordinate, at time.Time) (forecast.Sample, error) {
	if at.Before(r.from) {
		return forecast.Sample{IntervalTo: r.from}, nil
	}
	end := r.from.Add(time.Duration(r.steps) * r.interval)
	if !at.Before(end) {
		return forecast.Sample{IntervalFrom: end, IntervalTo: farFuture}, nil
	}
	start := r.from.Add(time.Duration(int(at.Sub(r.from)/r.interval)) * r.interval)
	sample := forecast.Sample{IntervalFrom: start, IntervalTo: start.Add(r.interval)}
	if int(at.Sub(r.from)/r.interval) < r.readable {
		sample.Available, sample.RateMMPerHour = true, r.rate
		return sample, nil
	}
	return sample, errRotting
}

func (r rotting) ReferenceTime() time.Time { return r.reference }

func (r rotting) Provenance() []string { return []string{"fixture: a payload with a corrupt step"} }

func pair(nowcast, model forecast.Forecast) forecast.Combined {
	return forecast.Combined{
		{Name: "nowcast", Forecast: nowcast, StaleAfter: nowcastLimits},
		{Name: "longer-range", Forecast: model, StaleAfter: modelLimits},
	}
}

func onTheSpot(elapsed time.Duration) forecast.TimedRoute {
	return forecast.TimedRoute{Points: []forecast.RoutePoint{
		{Position: eastStart, Offset: 0},
		{Position: eastStart, Offset: elapsed},
	}}
}

func evaluateProducts(t *testing.T, products forecast.Combined, departure, now time.Time,
	route forecast.TimedRoute) forecast.Result {
	t.Helper()
	result, err := forecast.Evaluate(context.Background(), route, departure, products.ForAnswer(now),
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: now, Timeline: true})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	return result
}

// reports names the products by the name the answer credits minutes to, so a
// test can assert about the pair without depending on its order twice over.
func reports(t *testing.T, result forecast.Result, want ...string) map[string]forecast.ProductReport {
	t.Helper()
	if len(result.Products) != len(want) {
		t.Fatalf("%d products reported, want %d", len(result.Products), len(want))
	}
	byName := make(map[string]forecast.ProductReport, len(want))
	for index, report := range result.Products {
		if report.Product != want[index] {
			t.Errorf("product %d is %q, want %q", index, report.Product, want[index])
		}
		byName[report.Product] = report
	}
	return byName
}

// TestCombinedAnswersBeyondTheNowcastHorizon is the reason the pair exists
// (issue #48 criteria 1, 2 and 5): a three-hour trip leaves the two-hour
// nowcast halfway into the model's horizon, and the answer says so — one rate
// per minute, credited to exactly one product, with each product's own interval
// and resolution beside it.
func TestCombinedAnswersBeyondTheNowcastHorizon(t *testing.T) {
	reference := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	// The nowcast is dry for the two hours it can see; the model, from a run
	// four hours older but still current on its own five-hour limit, says
	// 3 mm/h for every hour of its run. All the rain in the answer therefore
	// came from the model, and all of it from the minutes the nowcast could not
	// speak for: the nowcast is preferred wherever it can answer, so its dry
	// hours keep the model's rain out of the first two hours of the trip even
	// though both products had an opinion about them.
	nowcastFixture := nowcastProduct(reference, every(25, new(0.0)))
	modelFixture := modelProduct(reference.Add(-4*time.Hour), every(60, new(3.0)))

	result := evaluateProducts(t, pair(nowcastFixture, modelFixture), reference, reference, onTheSpot(3*time.Hour))

	if !result.Estimate || !result.Complete {
		t.Fatalf("Estimate=%v Complete=%v, want a complete estimate: coverage %v of %v",
			result.Estimate, result.Complete, result.CoveredDuration, result.TotalDuration)
	}
	if result.CoveredDuration != 3*time.Hour {
		t.Errorf("covered = %v, want 3h", result.CoveredDuration)
	}
	if result.WetDuration != time.Hour {
		t.Errorf("wet duration = %v, want the hour past the nowcast horizon", result.WetDuration)
	}
	if math.Abs(result.RainMM-3) > 1e-9 {
		t.Errorf("rain = %v mm, want 3 mm, all of it from the model", result.RainMM)
	}

	byName := reports(t, result, "nowcast", "longer-range")
	// Two hours of the trip are the nowcast's, one is the model's, and the two
	// add up to the coverage rather than to more than it: overlap between the
	// products is never counted twice.
	if got := byName["nowcast"].Covered + byName["longer-range"].Covered; got != result.CoveredDuration {
		t.Errorf("the products credit %v of coverage against the answer's %v, so a minute was counted twice",
			got, result.CoveredDuration)
	}
	if got := byName["nowcast"].Covered; got != 2*time.Hour {
		t.Errorf("nowcast coverage = %v, want 2h", got)
	}
	if got := byName["longer-range"].Covered; got != time.Hour {
		t.Errorf("longer-range coverage = %v, want 1h", got)
	}
	// The nowcast's five minutes of measured rain sit before the departure, so
	// this trip's coverage is all prediction, for both products.
	for name, report := range byName {
		if report.Measured != 0 {
			t.Errorf("%s measured coverage = %v, want 0: the trip began at the reference time", name, report.Measured)
		}
	}

	nowcast := byName["nowcast"]
	if nowcast.Stale {
		t.Errorf("the nowcast is reported stale at age %v against its %v limit", nowcast.Age, nowcast.StaleAfter)
	}
	if nowcast.Interval != 5*time.Minute || nowcast.CellSize != [2]float64{1, 1} || nowcast.CellUnits != "KM,KM" {
		t.Errorf("nowcast details = %v over %v %v cells, want 5m over one kilometre cells",
			nowcast.Interval, nowcast.CellSize, nowcast.CellUnits)
	}
	if from, to := nowcast.MeasuredFrom, nowcast.MeasuredTo; !from.Equal(reference.Add(-5*time.Minute)) || !to.Equal(reference) {
		t.Errorf("nowcast measured span = %s..%s, want the five minutes before its reference time",
			from.UTC(), to.UTC())
	}

	model := byName["longer-range"]
	if model.Stale {
		t.Errorf("a run four hours old is reported stale against its own %v limit", model.StaleAfter)
	}
	if model.Age != 4*time.Hour {
		t.Errorf("longer-range age = %v, want 4h", model.Age)
	}
	// The model's resolution is stated in the units its own grid uses, because a
	// metre figure would be an invention: those degrees are 2115.6 m wide at
	// 49°N and 1803.2 m at 56°N, so no single metre width describes the grid.
	if model.Interval != time.Hour || model.CellSize != [2]float64{0.029, 0.018} ||
		model.CellUnits != "degrees_east,degrees_north" {
		t.Errorf("longer-range details = %v over %v %v cells, want 1h over the grid's own degree cells",
			model.Interval, model.CellSize, model.CellUnits)
	}
	if model.CellUnits == nowcast.CellUnits && model.CellSize == nowcast.CellSize {
		t.Errorf("both products state the same cells (%v %v), so neither grid is stated", model.CellSize, model.CellUnits)
	}
	// The model's own span of measured rain stays empty: it never measured
	// anything, and an answer must not borrow the nowcast's measurements for it
	// (GLOSSARY "Coverage").
	if !model.MeasuredFrom.IsZero() || !model.MeasuredTo.IsZero() {
		t.Errorf("longer-range measured span = %s..%s, want none", model.MeasuredFrom.UTC(), model.MeasuredTo.UTC())
	}
	if model.ValidTo.Sub(model.ValidFrom) != 60*time.Hour {
		t.Errorf("longer-range validity = %s..%s, want 60h of hourly steps", model.ValidFrom.UTC(), model.ValidTo.UTC())
	}

	// The headline age names the newest product the answer read, which is why
	// the per-product reports are the honest statement of freshness.
	if !result.ReferenceTime.Equal(reference) {
		t.Errorf("reference = %s, want the newer of the two, %s", result.ReferenceTime.UTC(), reference.UTC())
	}
	if result.ForecastAge != 0 {
		t.Errorf("age = %v, want 0 against the answer time", result.ForecastAge)
	}
	for _, name := range []string{"nowcast", "longer-range"} {
		found := false
		for _, line := range result.Provenance {
			if strings.Contains(line, name) {
				found = true
			}
		}
		if !found {
			t.Errorf("the answer's provenance names no %s product: %v", name, result.Provenance)
		}
	}

	// The timeline is the same trip seen by minute rather than in total, so it
	// cannot disagree with the coverage figures above.
	for _, stretch := range result.Timeline {
		if stretch.State == forecast.StretchUnknown {
			t.Errorf("stretch %s..%s is unknown, so the trip was not fully covered", stretch.From, stretch.To)
		}
	}
}
