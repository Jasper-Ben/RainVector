// SPDX-License-Identifier: MIT

package mobile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
)

// EvaluateTrip places one timed route at one departure and integrates the
// weather along it — from the installed snapshot, each product answering
// from the newest usable payload any record proves and each minute credited
// to the one product that spoke for it (ADR 0014) — read with no network
// access of any kind (DESIGN.md 4.3; issue #14 criteria 1 and 3, issue #50
// criterion 4). Weather an earlier source installed keeps answering after a
// source change, named as coming from there rather than vouched for by the
// selected address (issue #43 criterion 5; ADR 0012 as amended). It is the
// binding's only trip answer, and the same code answers it as the CLI's
// trip command: same product priority, same coverage rule, same refusal of
// unknowns.
//
// The answer carries everything criterion 3 asks to show: the metrics, the
// coverage both as fraction and as covered-over-total, the age and stale
// status against the freshness limit, the predicted and measured spans, the
// provenance, and — when the forecast says nothing anywhere on the trip — an
// explicit no-estimate instead of metrics that would read as dry.
func EvaluateTrip(request string) (string, error) {
	var req struct {
		TimedRoute json.RawMessage `json:"timedRoute"`
		Dir        string          `json:"dir"`
		Base       string          `json:"base"`
		Departure  string          `json:"departure"`
		Now        string          `json:"now"`
		// No staleness limit belongs to a request: each product states its
		// own, and one number cannot age a five-minute nowcast and an
		// hourly model together (ADR 0014).
		WetThresholdMMPerHour float64 `json:"wetThresholdMMPerHour"`
		SampleIntervalSeconds int64   `json:"sampleIntervalSeconds"`
		Timeline              bool    `json:"timeline"`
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
	// The answer is read from the installed snapshot: the newest usable
	// payload any record proves answers, and weather a previous source
	// installed keeps answering until an explicit refresh moves it, named
	// as coming from there rather than vouched for by the selected address
	// (issue #43 criterion 5; ADR 0012 as amended, issue #49 criterion 5).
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
	timed, travel, err := decodeTimedRoute(string(req.TimedRoute))
	if err != nil {
		return "", err
	}

	products, notes, notices := installedForSource(req.Dir, base)
	if !products.anyInstalled() {
		out := map[string]any{"installed": false}
		appendNotices(out, notices)
		return answer(out), nil
	}
	if !products.anyReadable() {
		return answer(map[string]any{"error": "unreadable-payload", "products": products.unreadableProducts()}), nil
	}

	result, err := forecast.Evaluate(context.Background(), timed, departure,
		products.combined().ForAnswer(now), options)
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
	// The headline is the answer's own verdict — the newest reference it
	// read and whether any minute had to lean on stale weather — while the
	// per-product blocks are the account of who spoke for which minutes.
	// Each stretch of the timeline already names its product, so a dry
	// hour of radar and a dry hour of model run are two claims, not one
	// (issue #48 criterion 5, issue #50 criterion 4).
	out["products"] = products.answers(result.Products)
	out["reference"] = formatInstant(result.ReferenceTime)
	out["ageSeconds"] = int64(result.ForecastAge / time.Second)
	out["stale"] = leanedOnStale(result.Products)
	out["provenance"] = result.Provenance
	out["provenanceParts"] = products.provenanceParts()
	if digest := products.digests(); digest != "" {
		out["digest"] = digest
	}
	appendNotes(out, notes)
	appendNotices(out, notices)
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
