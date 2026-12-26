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
		Base                  string          `json:"base"`
		Departure             string          `json:"departure"`
		Now                   string          `json:"now"`
		WetThresholdMMPerHour float64         `json:"wetThresholdMMPerHour"`
		SampleIntervalSeconds int64           `json:"sampleIntervalSeconds"`
		StaleAfterSeconds     int64           `json:"staleAfterSeconds"`
		Timeline              bool            `json:"timeline"`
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
	// The answer is read from the selected source's record alone: a trip
	// evaluated after switching caches describes the weather the selected
	// cache delivered, or it says there is none — never whichever snapshot
	// a previous source happened to have left in the same directory
	// (issue #1 story 40; issue #17 criterion 3).
	base, err := canonicalBase(req.Base)
	if err != nil {
		return "", fmt.Errorf("base: %w", err)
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
	// The stretches are opt-in for the same reason they are opt-in in the
	// core: a comparison asks this question a thousand times and prints the
	// list for one departure only.
	options.Timeline = req.Timeline
	staleAfter, err := staleAfterDuration(req.StaleAfterSeconds)
	if err != nil {
		return "", err
	}
	timed, travel, err := decodeTimedRoute(string(req.TimedRoute))
	if err != nil {
		return "", err
	}

	book, _ := cacheclient.ReadBook(req.Dir)
	state := book.Record(base)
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
		"travelSeconds": int64(result.TotalDuration / time.Second),
	}
	for key, value := range tripObject(departure, result) {
		out[key] = value
	}
	if travel != "" {
		out["travel"] = travel
	}
	if req.Timeline {
		out["timeline"] = timelineObject(result.Timeline)
		if result.TimelineTruncated {
			out["timelineTruncated"] = true
		}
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
