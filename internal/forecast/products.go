// SPDX-License-Identifier: MIT

package forecast

import (
	"errors"
	"fmt"
	"time"
)

// A combined forecast answers one question from more than one weather product
// (issue #48, GLOSSARY "Combined forecast"). The rules that decide which
// product an answer's minute belongs to are calculation, so they sit here
// beside the integration they feed rather than in whichever surface happens to
// ask: the CLI, the Android binding and a third-party user cannot disagree
// about the priority of a nowcast against a longer-range forecast, because
// there is one function that implements it.

// Product is one weather product of a combined forecast.
type Product struct {
	// Name is the word an answer uses for this product — "nowcast",
	// "longer-range" — on every minute the product answered and in every
	// coverage figure credited to it. It is stated once here so no surface
	// has to keep its own name for the same product, and it must not be a
	// provider or dataset name: those belong to Provenance, which says where
	// the numbers came from, not which question they answer.
	Name string

	// Forecast samples the product, or is nil when the product is not
	// installed. An absent product is a product an answer can name rather
	// than a product an answer has to hide: the report says it was not there
	// instead of leaving a reader to read zero coverage as dry weather.
	Forecast Forecast

	// StaleAfter is this product's own freshness limit, measured from its own
	// reference time. The products age on different clocks — the nowcast
	// publishes five-minute steps every few minutes, a numerical model
	// publishes hourly steps every run — so one limit cannot judge both, and
	// a longer-range forecast that is older in reference time than the
	// nowcast is not therefore stale (GLOSSARY "Longer-range forecast").
	// Zero never counts as current rather than quietly counting as always
	// current, so a caller has to state a limit, as in CompareOptions.
	StaleAfter time.Duration
}

// Combined is the set of products an answer may be built from, in the order
// they are preferred: the nowcast first, the longer-range forecast behind it.
// Order alone decides between two products that are both current; a product
// that cannot speak for the minute hands it on, which is why a coarser
// forecast fills the hours the nowcast cannot reach instead of leaving them
// unanswered (issue #48 criterion 2).
//
// A Combined says nothing about *when* the answer is given, and so cannot
// sample weather by itself: freshness is a property of the answer, not of the
// products. Bind it to an answer time with ForAnswer.
type Combined []Product

// ForAnswer is the weather input of one answer: the same products, read at one
// answer time, so every minute of every candidate of a comparison is judged
// current or stale against the same instant. It keeps its own copy of the list,
// so what an answer reads are the products that were there when it was bound:
// a refresh that swaps a product in afterwards cannot reach into an answer
// already under way (issue #48 criterion 6).
func (products Combined) ForAnswer(now time.Time) Forecast {
	bound := make(Combined, len(products))
	copy(bound, products)
	return boundForecast{products: bound, now: now}
}

// boundForecast is a combined forecast bound to one answer time.
type boundForecast struct {
	products Combined
	now      time.Time
}

var _ Forecast = boundForecast{}

// At chooses the one rate that speaks for this position at this instant, in
// the order current nowcast, current longer-range forecast, stale nowcast,
// stale longer-range forecast. The two passes are the whole of the priority
// rule: a product is tried before a newer one of lower preference only when
// nothing current can answer, and the answer's minute is credited to exactly
// one of them, so overlapping products are never counted twice.
//
// A product that has no value here — a masked cell, a missing sample, a
// position outside its own domain, an instant outside its validity — hands the
// minute to the next product rather than discarding the coverage the other one
// has (issue #48 criterion 3). So does a product that cannot be read at all: its
// error is no reason to lose what the other product established, so the minute
// passes and the error travels with the sample, to be stated in the report that
// says which product's evidence is missing. Only an answer's own broken invariant
// stops an evaluation; a product's inability to be read never does.
//
// Where a product answers, it does so for its own interval narrowed by any
// boundary the silent products drew inside it: a model's hour must not be
// applied across the minute where the preferred product's steps ended, because
// the minutes before that boundary belong to the product that was asked there,
// not to the one that was asked at the midpoint. The core splits each piece at
// the interval returned here, so the part outside it is sampled again — at the
// product that was silent at the midpoint and not silent there. Inside one
// sampling step the midpoint still decides, as it does for a single forecast,
// and every piece is credited exactly once, so the coverage figures add up.
func (a boundForecast) At(position Coordinate, at time.Time) (Sample, error) {
	sample, failed, err := a.answer(position, at)
	if err != nil {
		return Sample{}, err
	}
	if !sample.Available && len(failed) > 0 {
		// Nothing answered here and at least one product could not be read. The
		// Forecast face has one error slot and no per-product channel, so it
		// says so as an error; an evaluation reports the same thing per product,
		// where it belongs.
		return Sample{}, failed[0].error()
	}
	return sample, nil
}

// productFailure is a product that could not be read at all at one position and
// instant, as opposed to one that can say nothing about that minute — a payload
// that would not decode, a read that failed. An evaluation keeps the first
// failure of each product so the report can name which product's evidence is
// missing, instead of leaving a short coverage figure to be read as a dry
// forecast (issue #48 criterion 3).
type productFailure struct {
	product string
	err     error
}

func (f productFailure) error() error {
	return fmt.Errorf("forecast: the %s forecast cannot answer: %w", f.product, f.err)
}

// answer is the priority rule, and the place where a product's failure is kept
// apart from its silence: the minute passes to the next product either way, and
// the failures travel with the sample so an answer can report them (issue #48
// criterion 3). An error is fatal only for the answer's own invariants, named
// with err, never for a product's own inability.
func (a boundForecast) answer(position Coordinate, at time.Time) (Sample, []productFailure, error) {
	// The products that could not answer still said where their own steps lie.
	// Their intersection — not the widest or narrowest of them, because a
	// combined forecast can hold more than two products and every one of them
	// draws a boundary — is what the core splits a trip at when nothing can
	// answer, and how far an answering product may speak when something can.
	var statedFrom, statedTo time.Time
	var stating bool
	// silent records an interval stated by a product that did not answer, whether
	// it was silent about the minute or could not be read at all: either way the
	// step it named is a boundary the answer splits at, and neither claims that
	// product said anything about the weather there.
	silent := func(from, to time.Time) {
		if from.After(at) || !to.After(at) {
			return
		}
		if !stating {
			statedFrom, statedTo, stating = from, to, true
			return
		}
		if from.After(statedFrom) {
			statedFrom = from
		}
		if to.Before(statedTo) {
			statedTo = to
		}
	}
	var failed []productFailure
	// A product that failed once is not asked again on the second pass: the
	// payload is no more readable a moment later, and the second pass exists to
	// reach products that were skipped for being stale, not to retry reads.
	var unreadable []bool
	// Two passes over the same products: the first takes anything current, the
	// second anything left, so a current low-preference product always beats a
	// stale preferred one.
	for pass := range 2 {
		for index, product := range a.products {
			if product.Forecast == nil {
				continue
			}
			if (pass == 0) != a.current(product) {
				continue
			}
			if unreadable != nil && unreadable[index] {
				continue
			}
			sample, err := product.Forecast.At(position, at)
			if err != nil {
				if unreadable == nil {
					unreadable = make([]bool, len(a.products))
				}
				unreadable[index] = true
				failed = append(failed, productFailure{product: product.Name, err: err})
				// A product that could not be read may still state where its
				// steps lie — a reader that can see the step table can say where
				// the minute it could not read lay — and that boundary keeps an
				// answering product from speaking across it. A failed read that
				// stated nothing contributes nothing, the same silence as before.
				silent(sample.IntervalFrom, sample.IntervalTo)
				continue
			}
			if sample.Available {
				from, to := sample.IntervalFrom, sample.IntervalTo
				if stating {
					if statedFrom.After(from) {
						from = statedFrom
					}
					if statedTo.Before(to) {
						to = statedTo
					}
					// Intersecting intervals that each hold the instant holds
					// the instant, so this only declines to narrow what the
					// silent products said nothing about: an answering product
					// that does not cover the instant it was asked about is
					// reported as it stands, and the core treats it as it
					// treats any sample from outside its own interval.
					if !from.After(at) && at.Before(to) {
						sample.IntervalFrom, sample.IntervalTo = from, to
					}
				}
				sample.Product = product.Name
				return sample, failed, nil
			}
			silent(sample.IntervalFrom, sample.IntervalTo)
		}
	}
	if !stating {
		return Sample{}, failed, nil
	}
	return Sample{IntervalFrom: statedFrom, IntervalTo: statedTo}, failed, nil
}

// current reports whether a product is recent enough to be preferred over one
// of lower preference. A product with no reference time says nothing about its
// own age, which is treated as not current rather than as brand new.
func (a boundForecast) current(product Product) bool {
	reference := product.Forecast.ReferenceTime()
	if reference.IsZero() {
		return false
	}
	return a.now.Sub(reference) <= product.StaleAfter
}

// ReferenceTime is the newest of the products an answer is built from, which
// is what a single age line can honestly state: every product's own reference,
// age and freshness sits in the report. The absent products are excluded, so a
// product nobody installed cannot make an answer look newer than it is.
func (a boundForecast) ReferenceTime() time.Time { return a.products.newestReference() }

// newestReference is the newest reference time among the products that are
// actually there; a report names each product's own.
func (products Combined) newestReference() time.Time {
	newest := time.Time{}
	for _, product := range products {
		if product.Forecast == nil {
			continue
		}
		if reference := product.Forecast.ReferenceTime(); reference.After(newest) {
			newest = reference
		}
	}
	return newest
}

// Provenance is every product's provenance in the order the products are
// preferred. The lines are quoted unchanged: attribution travels with the
// numbers it belongs to, and prefixing them would put one product's words in
// another's mouth. Use Report to say which lines came from which product.
func (a boundForecast) Provenance() []string { return a.products.provenanceLines() }

// provenanceLines is every present product's provenance, concatenated in the
// order the products are preferred.
func (products Combined) provenanceLines() []string {
	var lines []string
	for _, product := range products {
		if product.Forecast == nil {
			continue
		}
		lines = append(lines, product.Forecast.Provenance()...)
	}
	return lines
}

// ProductDetails is what a product says about its own make-up, which an answer
// has to state because the two products do not share it: a longer-range model
// answers once an hour across a coarser grid than the nowcast, and an answer
// that quoted the nowcast's five-minute interval for a minute the model
// answered would claim a precision the forecast does not have
// (issue #48 criterion 5).
//
// A field is zero when the product does not state it. An answer says "not
// stated" rather than assuming the interval of whichever product answered
// first.
type ProductDetails struct {
	// Interval is the product's own forecast interval: the span one of its
	// samples speaks for.
	Interval time.Duration

	// CellSize is one cell's east-west width and north-south height in the
	// units CellUnits names, and CellUnits is the grid's own word for those two
	// axes — "KM,KM" for the verified radar product, and
	// "degrees_east,degrees_north" for the verified longer-range grid, whose
	// cells are 0.029 degrees wide and 0.018 high. Both are stated because the
	// two products do not measure in the same units: a metre figure would have
	// to be calculated from degrees at some latitude the answer does not have,
	// since those degrees are 2115.6 m wide at 49°N and 1803.2 m at 56°N
	// (docs/feasibility/knmi-longer-range-forecast.md). Zero CellUnits means the
	// product said nothing about its resolution at all.
	CellSize  [2]float64
	CellUnits string

	// ValidFrom and ValidTo are the span the product makes predictions over.
	// Being inside them is not the same as covering a position at a time
	// (GLOSSARY "Forecast validity").
	ValidFrom time.Time
	ValidTo   time.Time

	// MeasuredFrom and MeasuredTo bound the span the product reports as
	// measured rather than predicted — a nowcast's first step, which holds the
	// rain of the minutes before its reference time. A product with no such
	// step leaves both zero, so the longer-range forecast cannot be credited
	// with measurements it never made (GLOSSARY "Coverage").
	MeasuredFrom time.Time
	MeasuredTo   time.Time
}

// Described is the optional face of a Forecast that can say what kind of
// forecast it is. A product that does not implement it is reported with empty
// details, never with details invented from its behaviour.
type Described interface {
	Forecast
	Details() ProductDetails
}

// detailsOf is what a product says about itself, or nothing.
func detailsOf(product Product) ProductDetails {
	if described, ok := product.Forecast.(Described); ok {
		return described.Details()
	}
	return ProductDetails{}
}

// ProductReport is one product's half of an answer: what it is, how old it
// was when the answer was given, and how much of the trip it spoke for.
type ProductReport struct {
	// Product is the name the answer credits minutes to.
	Product string

	// Absent says the product was named but not installed, so a report can
	// say "no longer-range forecast" instead of a coverage figure that would
	// read as a dry forecast (issue #48 criterion 1).
	Absent bool

	// ReferenceTime is when this product's provider measured it, Age is how
	// old that made it at the answer time, StaleAfter is the limit the product
	// itself named, and Stale is the verdict against that limit — this
	// product's verdict, not the answer's, because a combined answer can be
	// current in one product and stale in the other at the same instant.
	ReferenceTime time.Time
	Age           time.Duration
	StaleAfter    time.Duration
	Stale         bool

	// Covered is the travel time this product answered; Measured is the part
	// of it that was measured rain rather than a prediction. Covered times of
	// the products add up to the trip's coverage, which is what makes
	// double-counting two products checkable. They are zero for an answer
	// about products rather than about a trip — see Combined.Report.
	Covered  time.Duration
	Measured time.Duration

	// Failure is why this product could not be read during the trip, or empty.
	// A product that could not be read is neither absent nor silent: its
	// minutes went to the products that could be read, so the figure alone
	// would not say that anything was missing, and the answer names the reason
	// here instead of refusing to answer from the rest (issue #48 criterion 3).
	Failure string

	ProductDetails

	// Provenance is this product's own attribution lines, unchanged.
	Provenance []string
}

// Report is what the products are at the given answer time: names, reference
// times, freshness, intervals, validity and provenance, with no coverage in it
// because no trip has been asked about. Every candidate of a comparison is
// judged against these same products at this same instant, so one table serves
// a whole window — Compare carries it on Comparison.Products — and the minutes
// each product contributed to one trip arrive with that trip's Result.
func (products Combined) Report(now time.Time) []ProductReport {
	reports := make([]ProductReport, 0, len(products))
	for _, product := range products {
		reports = append(reports, products.report(product, now, 0, 0))
	}
	return reports
}

// report is one product's report, with the minutes an evaluation credited to
// it.
func (products Combined) report(product Product, now time.Time, covered, measured time.Duration) ProductReport {
	report := ProductReport{
		Product:    product.Name,
		Covered:    covered,
		Measured:   measured,
		StaleAfter: product.StaleAfter,
	}
	if product.Forecast == nil {
		// Not installed is a different fact from too old: an absent product is
		// absent, and saying it was stale would hide which of the two an answer
		// is missing.
		report.Absent = true
		return report
	}
	report.Provenance = product.Forecast.Provenance()
	report.ReferenceTime = product.Forecast.ReferenceTime()
	if !report.ReferenceTime.IsZero() {
		report.Age = now.Sub(report.ReferenceTime)
		report.Stale = report.Age > product.StaleAfter
	} else {
		// A product that cannot say when it was measured cannot be current
		// either, which is the same rule At applies when it chooses.
		report.Stale = true
	}
	report.ProductDetails = detailsOf(product)
	return report
}

// maxCombinedProducts is how many products one answer may choose between. The
// limit keeps the work bound of an evaluation what it has always been: one
// weather lookup of a combined forecast consults each product at most once, so an
// unbounded set would turn the budget of maxWeatherLookups lookups into
// lookups-times-products sampler reads. Eight is far past the two products this
// project installs and is a supported configuration rather than a guess at a
// future one.
const maxCombinedProducts = 8

// validate refuses a product set that could not be reported honestly or
// answered from within the work budget: no products at all, more products than
// this seam supports, a product with no name to credit, or two products with the
// same name. A product that is installed may name no freshness limit of its own
// only to be refused, the same way CompareOptions.FreshnessLimit refuses to
// guess; a product nobody installed has no limit to state.
func (products Combined) validate() error {
	if len(products) == 0 {
		return errors.New("forecast: a combined forecast names no products to answer from")
	}
	if len(products) > maxCombinedProducts {
		return fmt.Errorf("forecast: a combined forecast names %d products, and an answer chooses between at most %d; install fewer",
			len(products), maxCombinedProducts)
	}
	seen := make(map[string]bool, len(products))
	for _, product := range products {
		if product.Name == "" {
			return errors.New("forecast: a combined forecast has a product with no name to credit an answer to")
		}
		if seen[product.Name] {
			return fmt.Errorf("forecast: a combined forecast names %q twice, so its coverage could not be credited to one product", product.Name)
		}
		seen[product.Name] = true
		if product.Forecast == nil {
			// A product that is not installed has no freshness to state, and
			// demanding a limit of it would assume it was there — which is the
			// assumption issue #48 criterion 1 forbids. Its report says it was
			// absent, and the products that are there answer with their own
			// limits (issue #48 criterion 1).
			continue
		}
		if product.StaleAfter <= 0 {
			return fmt.Errorf("forecast: the %s product names no freshness limit; state the age at which that product stops counting as current", product.Name)
		}
	}
	return nil
}

// askPosition puts one question to a weather input and, for a combined forecast,
// also reports which products could not answer it at all. Handing the minute to
// the next product is what keeps one product's unreadable payload from discarding
// another's valid coverage (issue #48 criterion 3); a single forecast has no
// other product to hand anything to, so its failure is the answer's failure, as
// it has always been.
func askPosition(weather Forecast, position Coordinate, at time.Time) (Sample, []productFailure, error) {
	if bound, ok := weather.(boundForecast); ok {
		return bound.answer(position, at)
	}
	sample, err := weather.At(position, at)
	return sample, nil, err
}

// productsOf is the combined forecast behind a weather input, if it has one,
// with the answer time it was bound to. A zero answer time says it was bound to
// no instant at all, which is a refusal rather than a default: Options.Now
// cannot stand in for it, because the sampling would then read one clock and
// the report another.
func productsOf(weather Forecast) (Combined, time.Time, bool) {
	if bound, ok := weather.(boundForecast); ok {
		return bound.products, bound.now, true
	}
	return nil, time.Time{}, false
}

// productTally is one trip's per-product bookkeeping: how much travel time
// each product spoke for, and how much of that was measured rain rather than a
// prediction. It is fed exactly the pieces the integration credits as covered,
// so the figures add up to the answer's coverage by construction — a minute is
// added once, to the one product that answered it, which is what makes
// double-counting an overlapping pair of products a checkable claim rather than
// a hope (issue #48 criterion 2).
type productTally struct {
	products Combined
	now      time.Time
	byName   map[string]int
	covered  []time.Duration
	measured []time.Duration
	// statedFrom and statedTo are the span each product says it measured
	// rather than predicted, and stated marks the products that said anything
	// at all.
	statedFrom []time.Time
	statedTo   []time.Time
	stated     []bool
	// failure is the first reason each product could not be read during this
	// trip, and empty means it was readable. The first and only one is kept:
	// a trip of twenty thousand samples against a payload that will not decode
	// produces twenty thousand of the same sentence, and a report states an
	// answer's reason, not a transcript of its attempts.
	failure []string
}

func newProductTally(products Combined, now time.Time) *productTally {
	tally := &productTally{
		products:   products,
		now:        now,
		byName:     make(map[string]int, len(products)),
		covered:    make([]time.Duration, len(products)),
		measured:   make([]time.Duration, len(products)),
		statedFrom: make([]time.Time, len(products)),
		statedTo:   make([]time.Time, len(products)),
		stated:     make([]bool, len(products)),
		failure:    make([]string, len(products)),
	}
	for index, product := range products {
		tally.byName[product.Name] = index
		if product.Forecast == nil {
			continue
		}
		details := detailsOf(product)
		if !details.MeasuredFrom.IsZero() || !details.MeasuredTo.IsZero() {
			tally.statedFrom[index], tally.statedTo[index], tally.stated[index] =
				details.MeasuredFrom, details.MeasuredTo, true
		}
	}
	return tally
}

// add credits one covered piece of travel time to the product that answered
// it, and the part of it that was measured rain rather than a prediction
// (GLOSSARY "Coverage").
//
// Which minutes a product measured is its own statement and nothing else, not an
// arithmetic on its clock. The piece credited here may have been clipped at
// another product's boundary, and a trip may end before the answering product's
// reference time, so a piece can end at or before that reference while the step it
// came from ran past it: a shortened prediction is still a prediction, and a clock
// that reads "before the run time" is not evidence that anyone measured anything. A
// product that states no measured span is therefore credited with no measured
// minutes — which is what makes the figures a claim about that product rather than
// an inference from its behaviour, in the same spirit as its interval and cells.
func (t *productTally) add(sample Sample, from, to time.Time) {
	index, named := t.byName[sample.Product]
	if !named {
		// A sampler that credits minutes to a product nobody named is a
		// broken adapter, not a state an answer can report; the combined
		// forecast's own sampler never produces one.
		return
	}
	t.covered[index] += to.Sub(from)
	if !t.stated[index] {
		return
	}
	start, end := from, to
	if t.statedFrom[index].After(start) {
		start = t.statedFrom[index]
	}
	if t.statedTo[index].Before(end) {
		end = t.statedTo[index]
	}
	if start.Before(end) {
		t.measured[index] += end.Sub(start)
	}
}

// fail records that a product could not be read, the first time it happens in
// this trip. Products that answer with an error every thirty seconds are the
// common case of a broken payload, so only the first of their sentences is kept.
func (t *productTally) fail(failures []productFailure) {
	for _, failure := range failures {
		index, named := t.byName[failure.product]
		if !named || t.failure[index] != "" {
			continue
		}
		t.failure[index] = failure.err.Error()
	}
}

// reports is the trip's answer: one report per product, in the order the
// products are preferred, each stating the first error its product answered with
// during the trip if it answered with one.
func (t *productTally) reports() []ProductReport {
	reports := make([]ProductReport, len(t.products))
	for index, product := range t.products {
		reports[index] = t.products.report(product, t.now, t.covered[index], t.measured[index])
		reports[index].Failure = t.failure[index]
	}
	return reports
}
