// SPDX-License-Identifier: MIT

package forecast_test

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
)

// The two products speak only where their own domains reach: the nowcast is
// blind east of the start, the longer-range forecast is blind nowhere, and the
// pair is asked about trips that sit entirely on one side or the other, so the
// split between them is exact rather than somewhere inside a sampling step
// (issue #48 criterion 3).
func TestCombinedKeepsSpatialGapsUnknownInOneProductOnly(t *testing.T) {
	blindNowcast := func(position forecast.Coordinate) bool {
		return position.Longitude > eastStart.Longitude
	}
	nowcast := nowcastProduct(answerTime, every(25, new(0.0)))
	nowcast.blind = blindNowcast
	// The model's run is an hour old, so one of its hourly steps is the hour
	// these trips happen in.
	wetModel := modelProduct(answerTime.Add(-time.Hour), every(60, new(6.0)))

	t.Run("the product that can see a place answers for it", func(t *testing.T) {
		// The whole trip sits where the nowcast cannot speak — a cell outside
		// its domain mask, in the product's own words — and the model speaks
		// for every minute of it.
		result := evaluateProducts(t, pair(nowcast, wetModel), answerTime, answerTime,
			forecast.TimedRoute{Points: []forecast.RoutePoint{
				{Position: eastEnd, Offset: 0},
				{Position: eastEnd, Offset: 30 * time.Minute},
			}})
		if !result.Complete {
			t.Fatalf("Complete = %v with coverage %v of %v, want the model to cover the trip",
				result.Complete, result.CoveredDuration, result.TotalDuration)
		}
		byName := reports(t, result, "nowcast", "longer-range")
		if byName["nowcast"].Covered != 0 {
			t.Errorf("nowcast coverage = %v, want none: it has no value at this position", byName["nowcast"].Covered)
		}
		if byName["longer-range"].Covered != 30*time.Minute {
			t.Errorf("longer-range coverage = %v, want the whole half hour", byName["longer-range"].Covered)
		}
		if math.Abs(result.RainMM-3) > 1e-9 {
			t.Errorf("rain = %v mm, want 3 mm at 6 mm/h for half an hour", result.RainMM)
		}
	})

	t.Run("the preferred product keeps the place it can see", func(t *testing.T) {
		result := evaluateProducts(t, pair(nowcast, wetModel), answerTime, answerTime,
			onTheSpot(30*time.Minute))
		byName := reports(t, result, "nowcast", "longer-range")
		if byName["nowcast"].Covered != 30*time.Minute {
			t.Errorf("nowcast coverage = %v, want the whole half hour", byName["nowcast"].Covered)
		}
		if byName["longer-range"].Covered != 0 {
			t.Errorf("longer-range coverage = %v, want none where the nowcast answers", byName["longer-range"].Covered)
		}
	})

	t.Run("a gap in both products is unknown, not dry", func(t *testing.T) {
		// The same position with nothing behind either product: an answer with
		// no rate anywhere says so, and does not report dry zeros (issue #48
		// criterion 3).
		blindModel := modelProduct(answerTime.Add(-time.Hour), every(60, new(6.0)))
		blindModel.blind = blindNowcast
		result := evaluateProducts(t, pair(nowcast, blindModel), answerTime, answerTime,
			forecast.TimedRoute{Points: []forecast.RoutePoint{
				{Position: eastEnd, Offset: 0},
				{Position: eastEnd, Offset: 30 * time.Minute},
			}})
		if result.Estimate || result.Complete || result.CoveredDuration != 0 {
			t.Fatalf("Estimate=%v Complete=%v covered=%v, want no estimate at all",
				result.Estimate, result.Complete, result.CoveredDuration)
		}
		if result.RainMM != 0 || result.WetDuration != 0 || result.PeakRateMMPerHour != 0 {
			t.Errorf("metrics = %v mm, %v wet, %v mm/h peak, want zeros that an answer never prints as dry",
				result.RainMM, result.WetDuration, result.PeakRateMMPerHour)
		}
		for _, report := range reports(t, result, "nowcast", "longer-range") {
			if report.Covered != 0 {
				t.Errorf("%s coverage = %v, want none", report.Product, report.Covered)
			}
		}
		if len(result.Timeline) != 1 || result.Timeline[0].State != forecast.StretchUnknown {
			t.Errorf("timeline = %v, want one unknown stretch naming the whole trip", result.Timeline)
		}
	})
}

// TestCombinedSplitsExactlyAtTheNowcastHorizon is the boundary case of issue #48
// criterion 2 with the boundary *inside* one sampling step rather than on its
// edge: the trip starts 15 seconds before the nowcast's horizon, so the first
// step's midpoint asks the model alone, and the answer has to draw the line at
// the horizon anyway — re-sampling the earlier half of the step at the nowcast
// rather than smearing the model's rate over the whole of it, and crediting the
// straddle to neither product twice.
func TestCombinedSplitsExactlyAtTheNowcastHorizon(t *testing.T) {
	cases := []struct {
		name  string
		model *analytical
	}{
		// The nowcast's last step ends at answerTime+2h, and here the model's
		// step begins at exactly that instant.
		{name: "the model's step begins where the nowcast ends",
			model: modelProduct(answerTime, every(60, new(6.0)))},
		// A run published 55 minutes ago begins its hourly steps at 11:05, so the
		// hour it answers for at 14:00 is [13:05, 14:05): the nowcast's horizon
		// falls *inside* the model's own interval, which is where the model's
		// rate could be made to speak across a boundary that is not its own. The
		// products' rates differ — the nowcast's dry zero against the model's
		// 6 mm/h — so an answer that smeared the boundary either way shows up in
		// the depth as well as in the coverage.
		{name: "the nowcast ends inside the model's hour",
			model: modelProduct(answerTime.Add(-55*time.Minute), every(60, new(6.0)))},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			departure := answerTime.Add(2*time.Hour - 15*time.Second)
			result := evaluateProducts(t, pair(nowcastProduct(answerTime, every(25, new(0.0))), testCase.model),
				departure, answerTime, onTheSpot(time.Minute))

			byName := reports(t, result, "nowcast", "longer-range")
			if got := byName["nowcast"].Covered; got != 15*time.Second {
				t.Errorf("nowcast coverage = %v, want the 15 s before the horizon, not the whole straddling step", got)
			}
			if got := byName["longer-range"].Covered; got != 45*time.Second {
				t.Errorf("longer-range coverage = %v, want the 15 s the nowcast could not reach plus the 30 s past it", got)
			}
			if !result.Complete {
				t.Errorf("Complete = %v, want a trip the pair covers end to end", result.Complete)
			}
			if want := 6 * 45 / 3600.0; math.Abs(result.RainMM-want) > 1e-9 {
				t.Errorf("rain = %v mm, want %v: only the 45 s past the horizon were wet", result.RainMM, want)
			}
		})
	}
}

// TestCombinedKeepsEveryProductsBoundary is the case a pair of products cannot
// show, because it needs three: at 14:00 the nowcast has run out and states the
// span [14:00, onward); the mid-range product's own step, [13:50, 14:10), is
// masked at this place; and only the coarse model can answer, for [13:30, 14:30).
// The two silent products disagree about where the line lies, and the answer has
// to respect *both* — the latest place either of them says anything still
// happens, which is 14:00 — rather than trusting whichever statement is
// narrower (issue #48 criterion 2, ADR 0014).
func TestCombinedKeepsEveryProductsBoundary(t *testing.T) {
	masked := func(forecast.Coordinate) bool { return true }
	nowcast := nowcastProduct(answerTime, every(25, new(0.0)))
	midRange := &analytical{
		name:      "mid-range",
		reference: answerTime,
		from:      answerTime.Add(110 * time.Minute),
		interval:  20 * time.Minute,
		steps:     []*float64{new(0.0), new(0.0)},
		blind:     masked,
	}
	model := modelProduct(answerTime.Add(-30*time.Minute), every(3, new(6.0)))
	products := forecast.Combined{
		{Name: "nowcast", Forecast: nowcast, StaleAfter: nowcastLimits},
		{Name: "mid-range", Forecast: midRange, StaleAfter: nowcastLimits},
		{Name: "longer-range", Forecast: model, StaleAfter: modelLimits},
	}

	result := evaluateProducts(t, products, answerTime.Add(2*time.Hour-15*time.Second), answerTime,
		onTheSpot(time.Minute))

	byName := reports(t, result, "nowcast", "mid-range", "longer-range")
	if got := byName["nowcast"].Covered; got != 15*time.Second {
		t.Errorf("nowcast coverage = %v, want the 15 s before its horizon, which the masked product's wider step must not erase", got)
	}
	if got := byName["mid-range"].Covered; got != 0 {
		t.Errorf("the masked product answered %v, want 0: a cell it excludes is not its minute to report", got)
	}
	if got := byName["longer-range"].Covered; got != 45*time.Second {
		t.Errorf("model coverage = %v, want the 45 s past the nowcast's horizon", got)
	}
	if !result.Complete {
		t.Errorf("Complete = %v, want the pair to cover the minute between them", result.Complete)
	}
	if got := byName["nowcast"].Covered + byName["mid-range"].Covered + byName["longer-range"].Covered; got != result.CoveredDuration {
		t.Errorf("the products credit %v of coverage against the answer's %v", got, result.CoveredDuration)
	}
	if want := 6 * 45 / 3600.0; math.Abs(result.RainMM-want) > 1e-9 {
		t.Errorf("rain = %v mm, want %v: the nowcast's dry 15 s must not take the model's rate", result.RainMM, want)
	}
}

// TestCombinedTimelineNamesTheProductOfEveryMinute is issue #48 criterion 5 at
// the seam a screen reads: the trip split into runs, each run saying which
// product spoke for it, so a reader can see that the dry second hour is the
// model's dry rather than the nowcast's.
func TestCombinedTimelineNamesTheProductOfEveryMinute(t *testing.T) {
	// Both products are dry here, which is the case that tempts a recorder to
	// merge: one dry run reads better than two, and hides that half of it came
	// from a coarser forecast.
	result := evaluateProducts(t, pair(nowcastProduct(answerTime, every(25, new(0.0))),
		modelProduct(answerTime, every(60, new(0.0)))), answerTime, answerTime, onTheSpot(3*time.Hour))

	var total time.Duration
	seen := map[string]time.Duration{}
	for _, stretch := range result.Timeline {
		total += stretch.To - stretch.From
		if stretch.State == forecast.StretchUnknown {
			t.Errorf("stretch %s..%s is unknown in a fully covered trip", stretch.From, stretch.To)
		}
		if stretch.Product == "" {
			t.Errorf("stretch %s..%s names no product", stretch.From, stretch.To)
		}
		seen[stretch.Product] += stretch.To - stretch.From
	}
	if total != 3*time.Hour {
		t.Errorf("the timeline adds up to %v, want the whole three-hour trip", total)
	}
	if len(result.Timeline) != 2 {
		t.Fatalf("%d stretches, want two: %v", len(result.Timeline), describeProducts(result.Timeline))
	}
	if first, second := result.Timeline[0], result.Timeline[1]; first.Product != "nowcast" || second.Product != "longer-range" {
		t.Errorf("the timeline runs %s then %s, want the nowcast's two hours then the model's hour",
			first.Product, second.Product)
	}
	if seen["nowcast"] != 2*time.Hour || seen["longer-range"] != time.Hour {
		t.Errorf("the timeline credits %v, want the nowcast 2h and the model 1h, as the coverage figures do", seen)
	}
	// The same trip cannot be described two ways: the timeline's credit and the
	// report's coverage are the same numbers.
	byName := reports(t, result, "nowcast", "longer-range")
	for name, report := range byName {
		if report.Covered != seen[name] {
			t.Errorf("%s: coverage %v against the timeline's %v", name, report.Covered, seen[name])
		}
	}
}

func describeProducts(stretches []forecast.Stretch) string {
	var out strings.Builder
	for _, stretch := range stretches {
		out.WriteString(stretch.Product + ":" + stretch.State.String() + " ")
	}
	return out.String()
}

// TestCombinedReportsWhatIsInstalled is the table a surface prints before it
// asks about any trip: what the products are, how old each one is at the instant
// the answer is given, and what each can reach — with no coverage in it, because
// no trip has been answered yet (issue #48 criterion 5).
func TestCombinedReportsWhatIsInstalled(t *testing.T) {
	products := forecast.Combined{
		{Name: "nowcast", Forecast: nowcastProduct(answerTime, every(25, new(0.0))), StaleAfter: nowcastLimits},
		{Name: "longer-range", StaleAfter: modelLimits},
	}
	table := products.Report(answerTime.Add(20 * time.Minute))
	if len(table) != 2 {
		t.Fatalf("%d products reported, want the two named", len(table))
	}
	first, second := table[0], table[1]
	if first.Product != "nowcast" || first.Absent {
		t.Errorf("the first report is %q absent=%v, want the installed nowcast", first.Product, first.Absent)
	}
	if first.Age != 20*time.Minute || !first.Stale {
		t.Errorf("the nowcast is %v old, stale=%v, want 20 minutes and stale against its %v limit",
			first.Age, first.Stale, first.StaleAfter)
	}
	if first.Covered != 0 || first.Measured != 0 {
		t.Errorf("the nowcast reports %v covered and %v measured before any trip was asked, want neither claim",
			first.Covered, first.Measured)
	}
	if first.Interval != 5*time.Minute || first.CellSize != [2]float64{1, 1} || first.CellUnits != "KM,KM" ||
		!first.ValidTo.Equal(answerTime.Add(2*time.Hour)) {
		t.Errorf("the nowcast states %v over %v %v cells until %s, want its own five minutes and reach",
			first.Interval, first.CellSize, first.CellUnits, first.ValidTo.UTC())
	}
	if !second.Absent {
		t.Error("the second report is not marked absent, want a product named but not installed")
	}
	if second.Stale || second.Covered != 0 || !second.ReferenceTime.IsZero() {
		t.Errorf("the absent product reports stale=%v covered=%v reference=%s, want a report that says only that it is not there",
			second.Stale, second.Covered, second.ReferenceTime.UTC())
	}
	if len(second.Provenance) != 0 {
		t.Errorf("the absent product claims provenance %v", second.Provenance)
	}
}

// TestCombinedRefusesAnAnswerItCannotReport keeps the two ways a combined
// forecast can be assembled wrongly from ending in an answer that reads as
// ordinary: no products at all, two products credited to one name, a product
// whose freshness nobody stated, and a set bound to a different answer time
// than the one being answered (issue #48 criterion 6).
func TestCombinedRefusesAnAnswerItCannotReport(t *testing.T) {
	nowcast := nowcastProduct(answerTime, every(25, new(0.0)))
	model := modelProduct(answerTime, every(60, new(0.0)))
	route := onTheSpot(10 * time.Minute)

	cases := []struct {
		name    string
		weather forecast.Combined
		now     time.Time
		want    string
	}{
		{
			name:    "no products at all",
			weather: forecast.Combined{},
			want:    "names no products",
		},
		{
			name: "two products with one name",
			weather: forecast.Combined{
				{Name: "nowcast", Forecast: nowcast, StaleAfter: nowcastLimits},
				{Name: "nowcast", Forecast: model, StaleAfter: modelLimits},
			},
			want: "names \"nowcast\" twice",
		},
		{
			name: "a product with no freshness limit",
			weather: forecast.Combined{
				{Name: "nowcast", Forecast: nowcast},
			},
			want: "nowcast product names no freshness limit",
		},
		{
			name: "a product with no name",
			weather: forecast.Combined{
				{Forecast: nowcast, StaleAfter: nowcastLimits},
			},
			want: "no name to credit",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := forecast.Evaluate(context.Background(), route, answerTime,
				testCase.weather.ForAnswer(answerTime),
				forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: answerTime})
			if err == nil {
				t.Fatal("an answer the set cannot report was accepted")
			}
			if !strings.Contains(err.Error(), testCase.want) {
				t.Errorf("error %q does not say %q", err, testCase.want)
			}
		})
	}

	t.Run("products bound to no answer time", func(t *testing.T) {
		// Judged against the zero time, a product's age is negative — every
		// product current, the stale pass never run, the priority reduced to
		// list order — while the report prints ages from the instant the caller
		// named. An answer is given at one instant or it is not given.
		products := forecast.Combined{
			{Name: "nowcast", Forecast: nowcast, StaleAfter: nowcastLimits},
		}
		_, err := forecast.Evaluate(context.Background(), route, answerTime,
			products.ForAnswer(time.Time{}),
			forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: answerTime})
		if err == nil {
			t.Fatal("an answer guessed which instant it was given at")
		}
		if !strings.Contains(err.Error(), "ForAnswer must name") {
			t.Errorf("error %q does not say that the binding is missing", err)
		}
	})

	t.Run("one answer judged at two instants", func(t *testing.T) {
		bound := forecast.Combined{
			{Name: "nowcast", Forecast: nowcast, StaleAfter: nowcastLimits},
		}.ForAnswer(answerTime.Add(time.Hour))
		_, err := forecast.Evaluate(context.Background(), route, answerTime, bound,
			forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: answerTime})
		if err == nil {
			t.Fatal("a set bound to one answer time answered at another")
		}
		if !strings.Contains(err.Error(), "one answer cannot judge freshness at two instants") {
			t.Errorf("error %q does not name the two answer times", err)
		}
	})
}

// TestAnAnswerReadsTheProductsItWasBoundTo is issue #48 criterion 6 seen from the
// other side: a refresh that installs a wetter nowcast after an answer was bound
// must not reach into the answer already under way. The bound set is what the
// answer reads, not whatever the caller is holding now (ADR 0014).
func TestAnAnswerReadsTheProductsItWasBoundTo(t *testing.T) {
	dry, wet := new(0.0), new(9.0)
	products := pair(nowcastProduct(answerTime, every(25, dry)), modelProduct(answerTime, every(60, dry)))
	bound := products.ForAnswer(answerTime)
	products[0].Forecast = nowcastProduct(answerTime, every(25, wet))

	result, err := forecast.Evaluate(context.Background(), onTheSpot(time.Hour), answerTime, bound,
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: answerTime})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if result.RainMM != 0 {
		t.Errorf("rain = %v mm, want 0: the answer was bound before the refresh, so it reads the dry nowcast it was given",
			result.RainMM)
	}
}

// TestAFailingProductSaysSoAndTheOtherStillAnswers is issue #48 criterion 3 read
// literally: data that cannot be used from one product cannot discard valid
// coverage from the other. An unreadable payload is such data, so its minutes go
// to the products that could be read and its error is stated against it — the
// answer does not refuse, and it does not go quiet about the gap either. A
// product with nothing to say about a minute (a mask, a hole, an instant past its
// horizon) takes the same route, for the same reason.
func TestAFailingProductSaysSoAndTheOtherStillAnswers(t *testing.T) {
	dry := new(0.0)
	products := forecast.Combined{
		{Name: "nowcast", Forecast: failing{name: "nowcast"}, StaleAfter: nowcastLimits},
		{Name: "longer-range", Forecast: modelProduct(answerTime, every(25, dry)), StaleAfter: modelLimits},
	}
	result, err := forecast.Evaluate(context.Background(), onTheSpot(time.Hour), answerTime,
		products.ForAnswer(answerTime),
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: answerTime})
	if err != nil {
		t.Fatalf("a product that could not be read stopped the answer: %v", err)
	}
	byName := reports(t, result, "nowcast", "longer-range")
	if got := byName["longer-range"].Covered; got != time.Hour {
		t.Errorf("the readable product answered %v of a 1h trip, want the whole of it", got)
	}
	if got := byName["nowcast"].Covered; got != 0 {
		t.Errorf("the unreadable product is credited with %v, want nothing", got)
	}
	if byName["nowcast"].Absent {
		t.Error("an installed product that could not be read is reported absent, which is a different fact")
	}
	if failure := byName["nowcast"].Failure; failure == "" || !strings.Contains(failure, "decoded") {
		t.Errorf("the unreadable product's report states %q, want the reason it could not answer", failure)
	}
	if failure := byName["longer-range"].Failure; failure != "" {
		t.Errorf("the readable product's report carries a failure %q it never had", failure)
	}
	if !result.Complete || result.CoveredDuration != time.Hour {
		t.Errorf("complete=%v covered=%v, want the trip fully answered by the product that could be read",
			result.Complete, result.CoveredDuration)
	}

	// When nothing can be read there is no coverage to preserve, and the answer
	// says so twice over: no minutes covered, and both products' reasons.
	broken := forecast.Combined{
		{Name: "nowcast", Forecast: failing{name: "nowcast"}, StaleAfter: nowcastLimits},
		{Name: "longer-range", Forecast: failing{name: "longer-range"}, StaleAfter: modelLimits},
	}
	unknown, err := forecast.Evaluate(context.Background(), onTheSpot(time.Hour), answerTime,
		broken.ForAnswer(answerTime),
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: answerTime})
	if err != nil {
		t.Fatalf("evaluate with every product broken: %v", err)
	}
	for name, report := range reports(t, unknown, "nowcast", "longer-range") {
		if report.Failure == "" {
			t.Errorf("the %s report states no failure, want the reason it could not be read", name)
		}
	}
	if unknown.CoveredDuration != 0 || unknown.Complete {
		t.Errorf("covered=%v complete=%v, want an answer that knows nothing and says so",
			unknown.CoveredDuration, unknown.Complete)
	}
}

// TestAProductIsCreditedWithOnlyTheMeasurementsItStates draws the line where a
// product's own statement ends: which minutes fell as measured rain rather than as
// a prediction is a claim about one product, not an arithmetic on its clock, so a
// product that says nothing about itself is credited with nothing — the same rule
// that keeps its interval and resolution from being invented from its behaviour.
func TestAProductIsCreditedWithOnlyTheMeasurementsItStates(t *testing.T) {
	wet := new(6.0)
	stated := forecast.Combined{
		{Name: "nowcast", Forecast: nowcastProduct(answerTime, every(13, wet)), StaleAfter: nowcastLimits},
	}
	result := evaluateProducts(t, stated, answerTime.Add(-5*time.Minute), answerTime, onTheSpot(10*time.Minute))
	if got := reports(t, result, "nowcast")["nowcast"].Measured; got != 5*time.Minute {
		t.Errorf("the nowcast is credited with %v of measured rain, want the five minutes before its reference time", got)
	}

	// The same shape from an adapter that states nothing about its own steps: this
	// trip fell entirely before the product's reference time, so an arithmetic on
	// that clock would call the whole of it measured. It was a prediction, and the
	// only honest statement is that nobody says which it was.
	quiet := forecast.Combined{
		{Name: "unstated", Forecast: undetailed{
			reference: answerTime,
			from:      answerTime.Add(-30 * time.Minute),
			interval:  time.Hour,
			steps:     1,
			rate:      6.0,
		}, StaleAfter: nowcastLimits},
	}
	silent := evaluateProducts(t, quiet, answerTime.Add(-20*time.Minute), answerTime, onTheSpot(10*time.Minute))
	byName := reports(t, silent, "unstated")
	if got := byName["unstated"].Covered; got != 10*time.Minute {
		t.Errorf("the trip was answered for %v, want the ten minutes the product covers", got)
	}
	if got := byName["unstated"].Measured; got != 0 {
		t.Errorf("a product that states nothing is credited with %v of measurements, want none", got)
	}
	if got := byName["unstated"].Interval; got != 0 {
		t.Errorf("a product that states nothing is credited with a %v interval, want the silence stated as silence", got)
	}
}

// TestAFailedReadStillDrawsTheBoundaryItStates is the half of issue #48 criterion 3
// that the failure path would otherwise undo: a product whose newest raster will not
// decode still states where its steps lie, and a piece of the trip that straddles one
// of those steps must not be handed whole to the coarser product. The minutes the
// readable steps covered stay credited to them, at their own rate.
func TestAFailedReadStillDrawsTheBoundaryItStates(t *testing.T) {
	wet, dry := 20.0, 0.0
	// The nowcast's readable step ends seventy seconds into the trip; the first
	// fifty seconds of the trip therefore fall in a piece asked at a midpoint the
	// readable step can answer, and the piece that straddles the boundary is asked
	// at a midpoint inside the step that will not decode. Those last twenty seconds
	// are the ones the failure could quietly hand to the coarser product whole.
	departure := answerTime
	products := forecast.Combined{
		{Name: "nowcast", Forecast: rotting{
			from:      departure.Add(-4*time.Minute + 10*time.Second),
			interval:  5 * time.Minute,
			steps:     8,
			readable:  1,
			rate:      wet,
			reference: departure,
		}, StaleAfter: nowcastLimits},
		{Name: "longer-range", Forecast: modelProduct(departure, every(6, new(dry))), StaleAfter: modelLimits},
	}
	result, err := forecast.Evaluate(context.Background(), onTheSpot(30*time.Minute), departure,
		products.ForAnswer(departure),
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: departure})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	byName := reports(t, result, "nowcast", "longer-range")
	if got := byName["nowcast"].Covered; got != 70*time.Second {
		t.Errorf("the readable nowcast step answered %v, want the seventy seconds of the trip it covers", got)
	}
	if got := byName["longer-range"].Covered; got != 30*time.Minute-70*time.Second {
		t.Errorf("the longer-range forecast answered %v, want the trip's other twenty-eight minutes and fifty seconds", got)
	}
	if want := wet * 70 / 3600; math.Abs(result.RainMM-want) > 1e-9 {
		t.Errorf("rain = %v mm, want %v mm: the nowcast's own seventy seconds at 20 mm/h, not the dry model's rate across them",
			result.RainMM, want)
	}
	if failure := byName["nowcast"].Failure; failure == "" {
		t.Error("the nowcast states no failure, want the corrupt step named")
	}
}

// TestCombinedRefusesMoreProductsThanItCanChooseBetween keeps the work bound of an
// evaluation a stated figure: one lookup consults each product at most once, so an
// unbounded product set would turn the lookup budget into a much larger number of
// reads. Ten products is a wiring mistake, not a configuration.
func TestCombinedRefusesMoreProductsThanItCanChooseBetween(t *testing.T) {
	var products forecast.Combined
	for index := range 9 {
		products = append(products, forecast.Product{
			Name:       fmt.Sprintf("product-%d", index),
			Forecast:   modelProduct(answerTime, every(3, new(0.0))),
			StaleAfter: modelLimits,
		})
	}
	if _, err := forecast.Evaluate(context.Background(), onTheSpot(time.Hour), answerTime,
		products.ForAnswer(answerTime),
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: answerTime}); err == nil {
		t.Fatal("nine products were accepted, want a refusal that keeps the read budget a stated figure")
	}
}

// TestAnAbsentProductNeedsNoFreshnessLimit is issue #48 criterion 1's other half:
// naming a product that is not installed is how an answer comes to say so, and it
// must not then be asked for the freshness limit of a forecast that is not there.
// The products that are installed still state theirs.
func TestAnAbsentProductNeedsNoFreshnessLimit(t *testing.T) {
	products := forecast.Combined{
		{Name: "nowcast"},
		{Name: "longer-range", Forecast: modelProduct(answerTime, every(3, new(6.0))), StaleAfter: modelLimits},
	}
	result, err := forecast.Evaluate(context.Background(), onTheSpot(time.Hour), answerTime,
		products.ForAnswer(answerTime),
		forecast.Options{WetThresholdMMPerHour: 1, SampleInterval: 30 * time.Second, Now: answerTime})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	byName := reports(t, result, "nowcast", "longer-range")
	if !byName["nowcast"].Absent {
		t.Error("the nowcast is not reported absent, want a report that says it was not installed")
	}
	if got := byName["longer-range"].Covered; got != time.Hour {
		t.Errorf("the model answered %v of a 1h trip, want the whole of it", got)
	}
	if got := result.CoveredDuration; got != time.Hour {
		t.Errorf("covered = %v, want 1h", got)
	}
}
