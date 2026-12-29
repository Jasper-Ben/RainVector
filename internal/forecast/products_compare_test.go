// SPDX-License-Identifier: MIT

package forecast_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
)

// compareProducts is the comparison's measurement rule: the same wet threshold
// and sampling step for every candidate, five-minute departures because that is
// the cadence a traveller thinks in, and no window-level freshness limit, which
// a combined forecast states per product instead (issue #48 criterion 5).
func compareProducts(now time.Time, spacing time.Duration) forecast.CompareOptions {
	return forecast.CompareOptions{
		Options: forecast.Options{
			WetThresholdMMPerHour: 1,
			SampleInterval:        30 * time.Second,
			Now:                   now,
		},
		Spacing: spacing,
	}
}

func compareWith(t *testing.T, products forecast.Combined, route forecast.TimedRoute,
	window forecast.DepartureWindow, now time.Time, spacing time.Duration) forecast.Comparison {
	t.Helper()
	comparison, err := forecast.Compare(context.Background(), route, window, products.ForAnswer(now),
		compareProducts(now, spacing))
	if err != nil {
		t.Fatalf("compare: %v", err)
	}
	return comparison
}

// TestCombinedComparisonRanksTheTripsThePairCovers is issue #48 criteria 4 and
// 5 at the comparison seam: a rain band the nowcast cannot reach, four hourly
// departures, and the ranking the single-product comparison already performs —
// less rain, then less time wet, then the earlier departure — now over trips
// partly answered by the model.
func TestCombinedComparisonRanksTheTripsThePairCovers(t *testing.T) {
	// One hour of rain, 14:00 to 15:00, in the model's steps. The nowcast is
	// dry and sees only until 14:00, so the rain is the model's to report, and
	// every three-hour trip from 12:00, 13:00 or 14:00 crosses it while a 15:00
	// one leaves it behind.
	rainyHour := every(60, new(0.0))
	rainyHour[2] = new(6.0) // index 2 is the model's interval [14:00, 15:00)
	products := pair(nowcastProduct(answerTime, every(25, new(0.0))), modelProduct(answerTime, rainyHour))

	comparison := compareWith(t, products, onTheSpot(3*time.Hour),
		forecast.DepartureWindow{Earliest: answerTime, Latest: answerTime.Add(3 * time.Hour)},
		answerTime, time.Hour)

	if len(comparison.Candidates) != 4 {
		t.Fatalf("%d candidates, want the window's earliest, two between, and its latest", len(comparison.Candidates))
	}
	if got := comparison.Covered(); got != 4 {
		t.Errorf("%d candidates fully covered, want 4: the pair reaches past every trip", got)
	}
	best := comparison.Recommendation()
	if best == nil {
		t.Fatal("no recommendation, want the 15:00 departure that misses the rain band")
	}
	if !best.Departure.Equal(answerTime.Add(3 * time.Hour)) {
		t.Errorf("recommended %s, want the later 15:00 departure", best.Departure.UTC())
	}
	if best.Result.RainMM != 0 || best.Result.WetDuration != 0 {
		t.Errorf("the recommendation reports %v mm over %v wet, want a dry trip", best.Result.RainMM, best.Result.WetDuration)
	}
	for _, candidate := range comparison.Candidates {
		if candidate.Departure.Equal(best.Departure) {
			continue
		}
		if candidate.Result.RainMM < 5.9 || !candidate.Result.Complete {
			t.Errorf("%s reports %v mm, complete=%v, want a wet trip the ranking ranks below the dry one",
				candidate.Departure.UTC(), candidate.Result.RainMM, candidate.Result.Complete)
		}
	}
	// The candidate that crossed into the rain band partly by nowcast and
	// partly by model still credits each minute once.
	first := comparison.Candidates[0].Result
	byName := reports(t, comparison.Candidates[0].Result, "nowcast", "longer-range")
	if byName["nowcast"].Covered+byName["longer-range"].Covered != first.CoveredDuration {
		t.Errorf("the first candidate's products credit %v against covered %v",
			byName["nowcast"].Covered+byName["longer-range"].Covered, first.CoveredDuration)
	}
	if got := byName["nowcast"].Covered + byName["longer-range"].Covered; got != 3*time.Hour {
		t.Errorf("the first candidate's coverage is %v, want the whole trip", got)
	}

	// What the window is made of is stated once for all four candidates, at the
	// answer time they were all judged at: the model's own hour rather than the
	// five-minute spacing the candidates are offered at, the coarser grid rather
	// than the nowcast's, and the nowcast current because the answer is given
	// now (issue #48 criterion 5).
	window := reports(t, forecast.Result{Products: comparison.Products}, "nowcast", "longer-range")
	if window["nowcast"].Stale || window["longer-range"].Stale {
		t.Errorf("the window reports stale products at the answer time its candidates were judged at: %+v", comparison.Products)
	}
	if got := window["longer-range"].Interval; got != time.Hour {
		t.Errorf("the window states the model's interval as %v, want 1h: five-minute departures are not five-minute forecast precision", got)
	}
	model, radar := window["longer-range"], window["nowcast"]
	if model.CellUnits == "" || radar.CellUnits != "KM,KM" {
		t.Errorf("cells stated as %q and %q, want each product's own axis units", model.CellUnits, radar.CellUnits)
	}
	if model.CellUnits == radar.CellUnits && model.CellSize == radar.CellSize {
		t.Errorf("the window reports the same cells for both products (%v %v), want each grid stated",
			model.CellSize, model.CellUnits)
	}
}

// TestCombinedComparisonWithOneCoveredCandidateNamesItAsTheOnlyOne is issue #48
// criterion 4's other half: a longer trip than the pair can reach from most
// departures, so only one candidate is fully covered and the comparison says so
// rather than ranking a partly answered trip beside it as though both were dry.
func TestCombinedComparisonWithOneCoveredCandidateNamesItAsTheOnlyOne(t *testing.T) {
	// The model here runs four hourly steps from its reference at noon, to
	// 16:00, and the nowcast two hours from 12:00: only a 13:00 departure's
	// three-hour trip ends inside what either product can say.
	products := forecast.Combined{
		{Name: "nowcast", Forecast: nowcastProduct(answerTime, every(25, new(0.0))), StaleAfter: nowcastLimits},
		{Name: "longer-range", Forecast: modelProduct(answerTime, every(4, new(0.0))), StaleAfter: modelLimits},
	}
	comparison := compareWith(t, products, onTheSpot(3*time.Hour),
		forecast.DepartureWindow{Earliest: answerTime.Add(time.Hour), Latest: answerTime.Add(3 * time.Hour)},
		answerTime, 2*time.Hour)

	if len(comparison.Candidates) != 2 {
		t.Fatalf("%d candidates, want 13:00 and 15:00", len(comparison.Candidates))
	}
	if got := comparison.Covered(); got != 1 {
		t.Fatalf("%d candidates fully covered, want exactly one: that count is what tells a surface to say the recommended departure was the only fully covered one", got)
	}
	best := comparison.Recommendation()
	if best == nil {
		t.Fatal("no recommendation, want the sole fully covered departure")
	}
	if !best.Departure.Equal(answerTime.Add(time.Hour)) {
		t.Errorf("recommended %s, want the 13:00 departure", best.Departure.UTC())
	}
	for _, candidate := range comparison.Candidates {
		if candidate.Departure.Equal(best.Departure) == candidate.Result.Complete {
			continue
		}
		t.Errorf("%s complete=%v with coverage %v of %v, want only the recommendation covered",
			candidate.Departure.UTC(), candidate.Result.Complete, candidate.Result.CoveredDuration, candidate.Result.TotalDuration)
	}
	// The partly answered candidate is dry where the forecasts can see and is
	// still not eligible: partial coverage is never evidence of a dry ride.
	partial := comparison.Candidates[1].Result
	if partial.RainMM != 0 || partial.Complete {
		t.Errorf("the uncovered candidate reports %v mm and complete=%v, want dry-but-ineligible",
			partial.RainMM, partial.Complete)
	}
}

// TestCombinedComparisonJudgesEveryCandidateByTheSameWeather is issue #48
// criterion 6: one answer time and the same fixed products for a whole window,
// so the ranking cannot compare a candidate measured against a refresh with one
// measured before it.
func TestCombinedComparisonJudgesEveryCandidateByTheSameWeather(t *testing.T) {
	products := pair(nowcastProduct(answerTime, every(25, new(0.0))),
		modelProduct(answerTime.Add(-4*time.Hour), every(60, new(0.0))))
	comparison := compareWith(t, products, onTheSpot(3*time.Hour),
		forecast.DepartureWindow{Earliest: answerTime, Latest: answerTime.Add(50 * time.Minute)},
		answerTime, 10*time.Minute)

	if len(comparison.Candidates) < 5 {
		t.Fatalf("%d candidates, want the window filled at ten minutes", len(comparison.Candidates))
	}
	first := comparison.Candidates[0].Result.Products
	for index, candidate := range comparison.Candidates {
		if len(candidate.Result.Products) != len(first) {
			t.Fatalf("candidate %d reports %d products, want the same %d", index, len(candidate.Result.Products), len(first))
		}
		for product, report := range candidate.Result.Products {
			if report.ReferenceTime != first[product].ReferenceTime || report.Age != first[product].Age ||
				report.Stale != first[product].Stale || report.Interval != first[product].Interval {
				t.Errorf("candidate %d's %s is judged differently from the first candidate's: age %v against %v",
					index, report.Product, report.Age, first[product].Age)
			}
		}
	}
	// The window's own headline numbers: the newest reference the answer drew
	// on, and its age against the single answer time.
	if !comparison.ReferenceTime.Equal(answerTime) {
		t.Errorf("comparison reference = %s, want the nowcast's %s, the newer of the two",
			comparison.ReferenceTime.UTC(), answerTime.UTC())
	}
	if comparison.ForecastAge != 0 {
		t.Errorf("comparison age = %v, want 0 against the answer time", comparison.ForecastAge)
	}
	if comparison.Stale {
		t.Error("the comparison is stale, want current: the model's four-hour-old run is inside its own limit")
	}
	for _, name := range []string{"nowcast", "longer-range"} {
		if !strings.Contains(strings.Join(comparison.Provenance, "\n"), name) {
			t.Errorf("the comparison's provenance names no %s: %v", name, comparison.Provenance)
		}
	}
}

// TestCombinedComparisonSaysStaleOnlyWhenTheTripNeededIt keeps the window's
// stale flag honest: a product too old to count as current is one thing, an
// answer that had to fall back on it is another.
func TestCombinedComparisonSaysStaleOnlyWhenTheTripNeededIt(t *testing.T) {
	staleModel := modelProduct(answerTime.Add(-6*time.Hour), every(60, new(0.0)))

	// Every trip fits inside the two-hour nowcast, so the stale model is never
	// consulted and cannot make the answer stale.
	fitted := compareWith(t, pair(nowcastProduct(answerTime, every(25, new(0.0))), staleModel),
		onTheSpot(time.Hour),
		forecast.DepartureWindow{Earliest: answerTime, Latest: answerTime.Add(30 * time.Minute)},
		answerTime, time.Minute)
	if fitted.Stale {
		t.Error("a comparison answered wholly by the current nowcast is reported stale")
	}

	// The same pair, now answering trips that run past the nowcast's horizon,
	// where the stale model is the only thing left.
	beyond := compareWith(t, pair(nowcastProduct(answerTime, every(25, new(0.0))), staleModel),
		onTheSpot(3*time.Hour),
		forecast.DepartureWindow{Earliest: answerTime, Latest: answerTime.Add(30 * time.Minute)},
		answerTime, time.Minute)
	if !beyond.Stale {
		t.Error("a comparison whose trips needed the stale model is reported current")
	}
	// The same trips answered by a model still inside its own five-hour limit
	// are not stale, which is what makes the verdict above the model's own age
	// rather than a coincidence of the window.
	current := compareWith(t, pair(nowcastProduct(answerTime, every(25, new(0.0))),
		modelProduct(answerTime.Add(-time.Hour), every(60, new(0.0)))),
		onTheSpot(3*time.Hour),
		forecast.DepartureWindow{Earliest: answerTime, Latest: answerTime.Add(30 * time.Minute)},
		answerTime, time.Minute)
	if current.Stale {
		t.Error("a comparison answered by a current model is reported stale")
	}
}

// TestCombinedComparisonIgnoresARefreshHalfwayThrough is issue #48 criterion 6 at
// its worst moment: the installation does not happen before the window or after
// it but during a candidate, on the strength of a weather lookup. The products an
// answer reads are the ones it was bound to, so the candidates after the swap are
// judged on the weather before it, and the ranking never mixes two weathers.
func TestCombinedComparisonIgnoresARefreshHalfwayThrough(t *testing.T) {
	dry, wet := new(0.0), new(9.0)
	refresh := &refreshing{
		analytical: nowcastProduct(answerTime, every(25, dry)),
		// The swap happens on the first lookup of the first candidate, so every
		// candidate after it would see the wet nowcast if the binding shared the
		// caller's list rather than holding its own.
		after: 1,
	}
	products := forecast.Combined{
		{Name: "nowcast", Forecast: refresh, StaleAfter: nowcastLimits},
		{Name: "longer-range", Forecast: modelProduct(answerTime, every(60, dry)), StaleAfter: modelLimits},
	}
	refresh.swap = func() { products[0].Forecast = nowcastProduct(answerTime, every(25, wet)) }

	comparison := compareWith(t, products, onTheSpot(2*time.Hour),
		forecast.DepartureWindow{Earliest: answerTime, Latest: answerTime.Add(20 * time.Minute)},
		answerTime, 10*time.Minute)

	if !refresh.swapped {
		t.Fatal("the refresh never happened, so this comparison proved nothing about fixed inputs")
	}
	if len(comparison.Candidates) != 3 {
		t.Fatalf("%d candidates, want the window's three", len(comparison.Candidates))
	}
	for index, candidate := range comparison.Candidates {
		if candidate.Result.RainMM != 0 {
			t.Errorf("candidate %d reports %v mm, want 0: the answer reads the products it was bound to, not the one installed since",
				index, candidate.Result.RainMM)
		}
	}
	// The swap was real, and it would have been visible: an answer bound *after*
	// it reads the wet nowcast, so the only thing that kept this window dry was
	// the binding.
	after, err := forecast.Evaluate(context.Background(), onTheSpot(2*time.Hour), answerTime,
		products.ForAnswer(answerTime),
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: answerTime})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if after.RainMM == 0 {
		t.Error("the installed nowcast reports no rain either, so the swap proved nothing")
	}
}

// TestCombinedComparisonRefusesAnUnboundAnswerTime is the window's share of the
// same rule: candidates are spread over an hour, so if the products carried no
// answer time, every product's age would be measured from year one — a negative
// age, so every product would count as current, the stale pass would never run,
// and a genuinely stale product would outrank a current one lower down the list
// — while the report printed ages taken from the instant the caller named.
func TestCombinedComparisonRefusesAnUnboundAnswerTime(t *testing.T) {
	products := pair(nowcastProduct(answerTime, every(25, new(0.0))), modelProduct(answerTime, every(60, new(0.0))))
	_, err := forecast.Compare(context.Background(), onTheSpot(time.Hour),
		forecast.DepartureWindow{Earliest: answerTime, Latest: answerTime.Add(10 * time.Minute)},
		products.ForAnswer(time.Time{}),
		forecast.CompareOptions{
			Spacing: 5 * time.Minute,
			Options: forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: answerTime},
		})
	if err == nil {
		t.Fatal("Compare judged a window from products bound to no answer time")
	}
	if !strings.Contains(err.Error(), "bound") {
		t.Errorf("error %q refuses something other than the unbound products", err)
	}
}

// TestCombinedComparisonRefusesTwoFreshnessLimits keeps one answer from holding
// two answers to the same question: how old is too old. Each product states its
// own, so a window-level limit beside a combined forecast is refused rather than
// quietly preferred or ignored.
func TestCombinedComparisonRefusesTwoFreshnessLimits(t *testing.T) {
	products := pair(nowcastProduct(answerTime, every(25, new(0.0))), modelProduct(answerTime, every(60, new(0.0))))
	_, err := forecast.Compare(context.Background(), onTheSpot(time.Hour),
		forecast.DepartureWindow{Earliest: answerTime, Latest: answerTime.Add(10 * time.Minute)},
		products.ForAnswer(answerTime),
		forecast.CompareOptions{
			Options:        forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: answerTime},
			Spacing:        time.Minute,
			FreshnessLimit: 15 * time.Minute,
		})
	if err == nil {
		t.Fatal("a comparison accepted a window-level freshness limit beside per-product limits")
	}
	if !strings.Contains(err.Error(), "one product by the other's clock") {
		t.Errorf("error %q does not say why two limits cannot both stand", err)
	}

	// A set bound to another answer time cannot answer this window either.
	_, err = forecast.Compare(context.Background(), onTheSpot(time.Hour),
		forecast.DepartureWindow{Earliest: answerTime, Latest: answerTime.Add(10 * time.Minute)},
		products.ForAnswer(answerTime.Add(time.Minute)),
		compareProducts(answerTime, time.Minute))
	if err == nil {
		t.Fatal("a comparison accepted products bound to another answer time")
	}
	if !strings.Contains(err.Error(), "one answer time") {
		t.Errorf("error %q does not name the two answer times", err)
	}
}

// TestCombinedComparisonKeepsFiveMinuteDepartures checks that pairing the
// products does not coarsen the choices a traveller is offered, and does not
// pretend the coarser product is finer than it is: five-minute candidates,
// hourly answers, both stated in the same report (issue #48 criterion 5).
func TestCombinedComparisonKeepsFiveMinuteDepartures(t *testing.T) {
	products := pair(nowcastProduct(answerTime, every(25, new(0.0))), modelProduct(answerTime, every(60, new(0.0))))
	comparison := compareWith(t, products, onTheSpot(3*time.Hour),
		forecast.DepartureWindow{Earliest: answerTime, Latest: answerTime.Add(30 * time.Minute)},
		answerTime, 5*time.Minute)

	if len(comparison.Candidates) != 7 {
		t.Fatalf("%d candidates, want the window's every fifth minute including both endpoints", len(comparison.Candidates))
	}
	for index := 1; index < len(comparison.Candidates); index++ {
		previous, next := comparison.Candidates[index-1].Departure, comparison.Candidates[index].Departure
		if step := next.Sub(previous); step != 5*time.Minute {
			t.Fatalf("candidate %d is %v after the one before, want five minutes", index, step)
		}
	}
	byName := reports(t, comparison.Candidates[0].Result, "nowcast", "longer-range")
	if byName["nowcast"].Interval != 5*time.Minute {
		t.Errorf("the nowcast's interval is %v, want the five minutes it publishes", byName["nowcast"].Interval)
	}
	if byName["longer-range"].Interval != time.Hour {
		t.Errorf("the longer-range interval is %v, want the hour its steps span, not the candidate spacing",
			byName["longer-range"].Interval)
	}
}
