// SPDX-License-Identifier: MIT

package mobile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/forecast"
)

// EvaluateTrip places one timed route at one departure and integrates the
// weather along it — from the one snapshot installed on the machine, read
// with no network access of any kind (DESIGN.md 4.3; issue #14 criteria 1
// and 3). It is the binding's only trip answer, and the same code answers it
// as the CLI's trip command: same coverage rule, same refusal of unknowns.
//
// The answer carries everything criterion 3 asks to show: the metrics, the
// coverage both as fraction and as covered-over-total, the age and stale
// status against the freshness limit, the predicted and measured spans, the
// provenance, and — when the forecast says nothing anywhere on the trip — an
// explicit no-estimate instead of metrics that would read as dry.
func EvaluateTrip(request string) (string, error) {
	var req struct {
		TimedRoute            json.RawMessage `json:"timedRoute"`
		Dir                   string          `json:"dir"`
		Departure             string          `json:"departure"`
		Now                   string          `json:"now"`
		WetThresholdMMPerHour float64         `json:"wetThresholdMMPerHour"`
		SampleIntervalSeconds int64           `json:"sampleIntervalSeconds"`
		StaleAfterSeconds     int64           `json:"staleAfterSeconds"`
	}
	if err := decodeRequest(request, &req); err != nil {
		return "", err
	}
	if len(req.TimedRoute) == 0 {
		return "", errors.New("an evaluation names the timed route to place in time")
	}
	if req.Dir == "" {
		return "", errors.New("an evaluation names the directory holding the installed forecast")
	}
	if req.Departure == "" {
		return "", errors.New("departure: an evaluation names when the trip starts")
	}
	departure, err := time.Parse(time.RFC3339Nano, req.Departure)
	if err != nil {
		return "", fmt.Errorf("departure: %q is not an RFC 3339 instant", req.Departure)
	}
	now, err := parseInstant(req.Now, time.Now())
	if err != nil {
		return "", fmt.Errorf("now: %w", err)
	}
	options, err := evaluationOptions(req.WetThresholdMMPerHour, req.SampleIntervalSeconds)
	if err != nil {
		return "", err
	}
	options.Now = now
	staleAfter, err := staleAfterDuration(req.StaleAfterSeconds)
	if err != nil {
		return "", err
	}
	timed, travel, err := decodeTimedRoute(string(req.TimedRoute))
	if err != nil {
		return "", err
	}

	book, _ := cacheclient.ReadBook(req.Dir)
	state := book.Answer()
	if state.File == "" {
		return answer(map[string]any{"installed": false}), nil
	}
	opened, err := openInstalled(req.Dir, state)
	if err != nil {
		return "", fmt.Errorf("the installed snapshot cannot be read; refresh before evaluating: %w", err)
	}

	result, err := forecast.Evaluate(context.Background(), timed, departure, opened, options)
	if err != nil {
		return "", err
	}

	out := map[string]any{
		"installed":     true,
		"departure":     formatInstant(departure),
		"travelSeconds": int64(result.TotalDuration / time.Second),
	}
	if travel != "" {
		out["travel"] = travel
	}
	if !result.Estimate {
		out["estimate"] = false
		out["complete"] = false
		out["coveredSeconds"] = int64(0)
		out["totalSeconds"] = int64(result.TotalDuration / time.Second)
		out["coveragePercent"] = 0.0
		out["noEstimateReason"] = "the forecast gives no rate anywhere on this trip; that is not evidence of a dry ride"
	} else {
		out["estimate"] = true
		out["complete"] = result.Complete
		out["rainMM"] = result.RainMM
		out["wetSeconds"] = int64(result.WetDuration / time.Second)
		out["peakMMPerHour"] = result.PeakRateMMPerHour
		out["coveredSeconds"] = int64(result.CoveredDuration / time.Second)
		out["totalSeconds"] = int64(result.TotalDuration / time.Second)
		out["coveragePercent"] = float64(result.CoveredDuration) / float64(result.TotalDuration) * 100
	}
	fillSnapshot(out, opened, state, now, staleAfter)
	return answer(out), nil
}

// evaluationOptions applies the CLI's defaults and the CLI's refusals: a
// missing rule takes the documented default, a nonsensical one ends the
// request rather than measuring the trip differently from every other answer.
func evaluationOptions(wetThreshold float64, sampleIntervalSeconds int64) (forecast.Options, error) {
	options := forecast.Options{WetThresholdMMPerHour: 0.1}
	if wetThreshold != 0 {
		if math.IsNaN(wetThreshold) || math.IsInf(wetThreshold, 0) || wetThreshold < 0 {
			return forecast.Options{}, fmt.Errorf("wetThresholdMMPerHour %v is not a rate", wetThreshold)
		}
		options.WetThresholdMMPerHour = wetThreshold
	}
	if sampleIntervalSeconds < 0 {
		return forecast.Options{}, fmt.Errorf("sampleIntervalSeconds %d is not a positive duration", sampleIntervalSeconds)
	}
	options.SampleInterval = time.Duration(sampleIntervalSeconds) * time.Second
	return options, nil
}
