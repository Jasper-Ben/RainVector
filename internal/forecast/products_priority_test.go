// SPDX-License-Identifier: MIT

package forecast_test

import (
	"math"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
)

// answerTime is the instant every combined-forecast test gives its answer at:
// midday, so a shift of hours stays on the same day and an age can be read off
// the case without a calendar.
var answerTime = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

// TestCombinedChoosesOneProductPerMinute is the priority rule of issue #48
// criterion 2 stated as cases: current before stale, preferred before coarser,
// and a product that cannot speak for a minute handing it on rather than taking
// it away from the other one. The rates are chosen so the answer itself says
// which product spoke — 0 mm/h from the nowcast against 6 mm/h from the model
// makes the rain depth the evidence, not an internal choice a reader cannot
// see.
func TestCombinedChoosesOneProductPerMinute(t *testing.T) {
	var dry, wet = new(0.0), new(6.0)
	// nowcastAt and modelAt shift each product to the age a case wants,
	// measured from answerTime: the nowcast's steps reach two hours past its
	// reference time, the model's begin at their own and run for 60 hours.
	nowcastAt := func(age time.Duration, rates []*float64) *analytical {
		return nowcastProduct(answerTime.Add(-age), rates)
	}
	modelAt := func(age time.Duration, rates []*float64) *analytical {
		return modelProduct(answerTime.Add(-age), rates)
	}
	// gap is a product with nothing in one of its steps.
	gap := func(rates []*float64, step int) []*float64 {
		cut := append([]*float64(nil), rates...)
		cut[step] = nil
		return cut
	}

	cases := []struct {
		// name says which rule the case is about, and why its numbers prove it.
		name string
		// products builds what the case answers from; a nil Forecast is a
		// product that is not installed.
		products func() forecast.Combined
		names    []string
		travel   time.Duration
		// wantNowcast and wantModel are the travel times credited to each
		// product, and wantUnknown the rest of the trip.
		wantNowcast time.Duration
		wantModel   time.Duration
		wantUnknown time.Duration
		wantRainMM  float64
		staleNow    bool
		staleModel  bool
		absentModel bool
	}{
		{
			name:   "a current nowcast answers the minutes both products cover",
			names:  []string{"nowcast", "longer-range"},
			travel: time.Hour,
			products: func() forecast.Combined {
				return pair(nowcastAt(0, every(25, dry)), modelAt(time.Hour, every(60, wet)))
			},
			wantNowcast: time.Hour,
			wantRainMM:  0,
		},
		{
			name:   "a current model fills the nowcast's missing step",
			names:  []string{"nowcast", "longer-range"},
			travel: 30 * time.Minute,
			products: func() forecast.Combined {
				// A hole in one nowcast step costs coverage for those five
				// minutes and not for the trip (issue #48 criterion 3).
				return pair(nowcastAt(0, gap(every(25, dry), 2)), modelAt(time.Hour, every(60, wet)))
			},
			wantNowcast: 25 * time.Minute,
			wantModel:   5 * time.Minute,
			wantRainMM:  0.5,
		},
		{
			name:   "a current model outranks a stale nowcast where both speak",
			names:  []string{"nowcast", "longer-range"},
			travel: time.Hour,
			products: func() forecast.Combined {
				// Thirty minutes is past the nowcast's own limit and nowhere
				// near the model's, so the model is the only current product and
				// takes the overlap even though the nowcast is preferred.
				return pair(nowcastAt(30*time.Minute, every(25, dry)), modelAt(time.Hour, every(60, wet)))
			},
			wantModel:  time.Hour,
			wantRainMM: 6,
			staleNow:   true,
		},
		{
			name:   "both stale, the preferred product still answers",
			names:  []string{"nowcast", "longer-range"},
			travel: time.Hour,
			products: func() forecast.Combined {
				// Nothing is current, so the order among the stale products
				// decides, and it is the same order as always.
				return pair(nowcastAt(30*time.Minute, every(25, dry)), modelAt(6*time.Hour, every(60, wet)))
			},
			wantNowcast: time.Hour,
			wantRainMM:  0,
			staleNow:    true,
			staleModel:  true,
		},
		{
			name:   "a stale nowcast answers the minutes a current model cannot",
			names:  []string{"nowcast", "longer-range"},
			travel: 3 * time.Hour,
			products: func() forecast.Combined {
				// Index 2 is the model's interval [13:00, 14:00), the trip's
				// second hour, and it holds nothing. The stale nowcast's horizon
				// is 13:30, so it takes the first half of that hour and the
				// second half belongs to neither product, which no ordering can
				// fix.
				return pair(nowcastAt(30*time.Minute, every(25, dry)),
					modelAt(time.Hour, gap(every(60, wet), 2)))
			},
			wantNowcast: 30 * time.Minute,
			wantModel:   2 * time.Hour,
			wantUnknown: 30 * time.Minute,
			wantRainMM:  12,
			staleNow:    true,
		},
		{
			name:   "both stale, the minutes the preferred one cannot reach fall to the other",
			names:  []string{"nowcast", "longer-range"},
			travel: 3 * time.Hour,
			products: func() forecast.Combined {
				// Preference among the stale products decides where the nowcast
				// can speak, and decides nothing where it cannot: its horizon is
				// 13:30, so the last half of the trip falls to the stale model,
				// whose 6 mm/h is then the rain of those minutes.
				return pair(nowcastAt(30*time.Minute, every(25, dry)), modelAt(6*time.Hour, every(60, wet)))
			},
			wantNowcast: 90 * time.Minute,
			wantModel:   90 * time.Minute,
			wantRainMM:  9,
			staleNow:    true,
			staleModel:  true,
		},

		{
			name:   "a missing product costs its own coverage and nothing else",
			names:  []string{"nowcast", "longer-range"},
			travel: 3 * time.Hour,
			products: func() forecast.Combined {
				return forecast.Combined{
					{Name: "nowcast", Forecast: nowcastAt(0, every(25, wet)), StaleAfter: nowcastLimits},
					{Name: "longer-range", StaleAfter: modelLimits},
				}
			},
			wantNowcast: 2 * time.Hour,
			wantUnknown: time.Hour,
			wantRainMM:  12,
			absentModel: true,
		},
		{
			name:   "the longer-range forecast alone answers the whole trip",
			names:  []string{"longer-range"},
			travel: 3 * time.Hour,
			products: func() forecast.Combined {
				return forecast.Combined{
					{Name: "longer-range", Forecast: modelAt(2*time.Hour, every(60, wet)), StaleAfter: modelLimits},
				}
			},
			wantModel:  3 * time.Hour,
			wantRainMM: 18,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			result := evaluateProducts(t, testCase.products(), answerTime, answerTime, onTheSpot(testCase.travel))

			byName := reports(t, result, testCase.names...)
			if got := byName["nowcast"].Covered; got != testCase.wantNowcast {
				t.Errorf("nowcast coverage = %v, want %v", got, testCase.wantNowcast)
			}
			if got := byName["longer-range"].Covered; got != testCase.wantModel {
				t.Errorf("longer-range coverage = %v, want %v", got, testCase.wantModel)
			}
			if got := result.TotalDuration - result.CoveredDuration; got != testCase.wantUnknown {
				t.Errorf("unknown travel time = %v, want %v", got, testCase.wantUnknown)
			}
			// Every minute is credited once, to one product or to nobody: the
			// two statements above and this one cannot all be true unless the
			// overlap between the products was counted exactly once.
			if want := testCase.wantNowcast + testCase.wantModel; want != result.CoveredDuration {
				t.Errorf("the products credit %v against the answer's covered %v: a minute was counted twice or lost",
					want, result.CoveredDuration)
			}
			if result.Complete != (testCase.wantUnknown == 0) {
				t.Errorf("Complete = %v, want %v", result.Complete, testCase.wantUnknown == 0)
			}
			if result.Estimate != (result.CoveredDuration > 0) {
				t.Errorf("Estimate = %v, want %v", result.Estimate, result.CoveredDuration > 0)
			}
			if math.Abs(result.RainMM-testCase.wantRainMM) > 1e-9 {
				t.Errorf("rain = %v mm, want %v, which is the signature of the product that answered",
					result.RainMM, testCase.wantRainMM)
			}
			if got := byName["nowcast"].Stale; got != testCase.staleNow {
				t.Errorf("nowcast stale = %v, want %v at age %v against its %v limit",
					got, testCase.staleNow, byName["nowcast"].Age, byName["nowcast"].StaleAfter)
			}
			if got := byName["longer-range"].Stale; got != testCase.staleModel {
				t.Errorf("longer-range stale = %v, want %v at age %v against its %v limit",
					got, testCase.staleModel, byName["longer-range"].Age, byName["longer-range"].StaleAfter)
			}
			if got := byName["longer-range"].Absent; got != testCase.absentModel {
				t.Errorf("longer-range absent = %v, want %v", got, testCase.absentModel)
			}
		})
	}
}
