// SPDX-License-Identifier: MIT

package mobile

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
)

// defaultSpacing is the candidate interval a comparison uses when the request
// names none: the design's five minutes, anchored at the earliest departure,
// which is also the coarsest use the forecast's own steps leave to a
// departure plan (DESIGN.md 6.4, issue #6).
const defaultSpacing = 5 * time.Minute

// CompareDepartures places one timed route at every candidate departure of a
// window and answers all of them from the combined forecast installed on the
// machine — one bound set at one answer time, so no candidate can move to
// newer weather between one row and the next (issue #15 criterion 1 and 4,
// issue #50 criterion 5) — read with no network access of any kind. It is
// the binding's face of forecast.Compare, which is what the CLI's compare
// command calls, so the ranking is the same rule on the same keys on both
// surfaces: both endpoints of the window, spacing anchored at the earliest
// departure, and the latest departure too when the spacing does not land on
// it.
//
// A window is refused rather than shortened, so no answer can be missing the
// departure the traveler was still weighing. A candidate whose whole trip the
// forecast could not speak for is listed with its numbers labelled partial,
// or with no estimate at all, and is never among those ranked: the answer
// states how many candidates were fully covered and, when that is none, why
// nothing can be recommended (issue #15 criterion 3).
// A window over the work limit returns an error token "candidate-limit" and
// suggestedSpacingSeconds, a whole-second interval to try instead, with a
// one-minute minimum even where a shorter interval would fit.
//
// The recommendation also carries its trip's timeline, which costs one more
// integration of one departure: a comparison of a thousand candidates should
// not pay for a thousand lists nobody reads. Any other candidate's timeline is
// available from EvaluateTrip with timeline=true, which is the same snapshot
// and the same rule asked about one departure.
func CompareDepartures(request string) (string, error) {
	var req struct {
		TimedRoute json.RawMessage `json:"timedRoute"`
		Dir        string          `json:"dir"`
		Base       string          `json:"base"`
		Earliest   string          `json:"earliest"`
		Latest     string          `json:"latest"`
		Now        string          `json:"now"`
		// A pointer because the two answers mean different things: nobody
		// named an interval, which takes the proposed default, and somebody
		// named none, which the core refuses the way the CLI's --spacing 0 is
		// refused. Substituting a default there would rank a window the CLI
		// declines to rank at all.
		SpacingSeconds        *int64  `json:"spacingSeconds"`
		WetThresholdMMPerHour float64 `json:"wetThresholdMMPerHour"`
		SampleIntervalSeconds int64   `json:"sampleIntervalSeconds"`
		StaleAfterSeconds     int64   `json:"staleAfterSeconds"`
	}
	if err := decodeRequest(request, &req); err != nil {
		return "", err
	}
	if len(req.TimedRoute) == 0 {
		return "", errors.New("a comparison names the timed route to place in time")
	}
	if req.Dir == "" {
		return "", errors.New("a comparison names the directory holding the installed forecast")
	}
	if req.Earliest == "" {
		return "", errors.New("earliest: a comparison names the first departure to weigh")
	}
	if req.Latest == "" {
		return "", errors.New("latest: a comparison names the last departure to weigh")
	}
	earliest, err := time.Parse(time.RFC3339Nano, req.Earliest)
	if err != nil {
		return "", fmt.Errorf("earliest: %q is not an RFC 3339 instant", req.Earliest)
	}
	latest, err := time.Parse(time.RFC3339Nano, req.Latest)
	if err != nil {
		return "", fmt.Errorf("latest: %q is not an RFC 3339 instant", req.Latest)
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
	spacing := defaultSpacing
	if req.SpacingSeconds != nil {
		// Refused here rather than at the ranking so that the answer does not
		// depend on whether a snapshot happens to be installed: a request
		// nobody would rank is refused the same way with an empty cache as
		// with a full one, not answered as "nothing installed".
		const maxSpacingSeconds = int64((1<<63 - 1) / int64(time.Second))
		if *req.SpacingSeconds <= 0 || *req.SpacingSeconds > maxSpacingSeconds {
			return "", fmt.Errorf("spacingSeconds %d is not a duration", *req.SpacingSeconds)
		}
		spacing = time.Duration(*req.SpacingSeconds) * time.Second
	}
	timed, travel, err := decodeTimedRoute(string(req.TimedRoute))
	if err != nil {
		return "", err
	}

	base, err := canonicalBase(req.Base)
	if err != nil {
		return "", fmt.Errorf("base: %w", err)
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

	// Every candidate is judged against one bound set at one answer time:
	// a refresh cannot move the basis of comparison partway through a
	// window, and no candidate can be current weather while its neighbour
	// answers from old (issue #48 criterion 6, issue #50 criterion 5).
	comparison, err := forecast.Compare(context.Background(), timed,
		forecast.DepartureWindow{Earliest: earliest, Latest: latest},
		products.combined().ForAnswer(now),
		forecast.CompareOptions{Options: options, Spacing: spacing})
	if err != nil {
		var limit *forecast.CandidateLimitError
		if errors.As(err, &limit) {
			return answer(map[string]any{
				"error":                   "candidate-limit",
				"suggestedSpacingSeconds": int64(limit.Suggested / time.Second),
			}), nil
		}
		return "", err
	}

	// A product counts as having spoken for the window if any candidate's
	// minutes were answered with it — the rows carry their own per-product
	// account, and the folded table says what the window rested on
	// (issue #49 criterion 6).
	folded := foldProducts(comparison.Candidates)
	candidates := make([]map[string]any, 0, len(comparison.Candidates))
	for _, candidate := range comparison.Candidates {
		one := tripObject(candidate.Departure, candidate.Result)
		one["products"] = products.answers(candidate.Result.Products)
		candidates = append(candidates, one)
	}
	out := map[string]any{
		"installed":      true,
		"earliest":       formatInstant(earliest),
		"latest":         formatInstant(latest),
		"spacingSeconds": int64(spacing / time.Second),
		"travelSeconds":  int64(timed.Duration() / time.Second),
		"candidates":     candidates,
		"covered":        int64(comparison.Covered()),
	}
	if travel != "" {
		out["travel"] = travel
	}
	out["products"] = products.answers(folded)
	out["reference"] = formatInstant(comparison.ReferenceTime)
	out["ageSeconds"] = int64(comparison.ForecastAge / time.Second)
	out["stale"] = leanedOnStale(folded)
	out["provenance"] = comparison.Provenance
	out["provenanceParts"] = products.provenanceParts()
	if digest := products.digests(); digest != "" {
		out["digest"] = digest
	}
	if best := comparison.Recommendation(); best != nil {
		recommendation := tripObject(best.Departure, best.Result)
		// Where and when, for the one departure an answer recommends: the same
		// snapshot, the same options, asked once more for the trip's stretches
		// instead of only its totals. The comparison's own numbers above are
		// untouched, because the same question asked twice of one snapshot
		// gives the same numbers (issue #15 criterion 2).
		stretches, err := forecast.Evaluate(context.Background(), timed, best.Departure,
			products.combined().ForAnswer(now),
			forecast.Options{
				WetThresholdMMPerHour: options.WetThresholdMMPerHour,
				SampleInterval:        options.SampleInterval,
				Now:                   options.Now,
				Timeline:              true,
			})
		if err != nil {
			return "", err
		}
		recommendation["timeline"] = timelineObject(stretches.Timeline)
		if stretches.TimelineTruncated {
			recommendation["timelineTruncated"] = true
		}
		// The recommendation is the one departure a traveler might act on,
		// so it names its own products: which of them carried the late
		// hours, and whether either of them had to be leaned on while
		// stale (issue #49 criterion 6, issue #50 criterion 4).
		recommendation["products"] = products.answers(stretches.Products)
		out["recommendation"] = recommendation
	} else {
		out["noRecommendationReason"] = "no-fully-covered-candidate"
	}
	appendNotes(out, notes)
	appendNotices(out, notices)
	return answer(out), nil
}

// tripObject is one departure and what the snapshot said about the trip begun
// at it — the same keys for a candidate row and for a single evaluated trip,
// because they are the same answer about one trip. Metrics appear only when
// there is something to measure: an absent one says the forecast never spoke
// for that trip, which is a different claim from a zero (issue #1 stories 21
// and 23).
func tripObject(departure time.Time, result forecast.Result) map[string]any {
	out := map[string]any{
		"departure":      formatInstant(departure),
		"coveredSeconds": int64(result.CoveredDuration / time.Second),
		"totalSeconds":   int64(result.TotalDuration / time.Second),
	}
	if !result.Estimate {
		out["estimate"] = false
		out["complete"] = false
		out["coveragePercent"] = 0.0
		out["noEstimateReason"] = "no-trip-coverage"
		return out
	}
	out["estimate"] = true
	out["complete"] = result.Complete
	out["rainMM"] = result.RainMM
	out["wetSeconds"] = int64(result.WetDuration / time.Second)
	out["peakMMPerHour"] = result.PeakRateMMPerHour
	out["coveragePercent"] = float64(result.CoveredDuration) / float64(result.TotalDuration) * 100
	return out
}

// timelineObject is a trip's stretches as data, in the order the traveler meets
// them. Their ends are whole nanoseconds, like every duration this binding
// carries, so a list that describes a trip adds up to the trip and not to
// something within a second of it. An unknown stretch carries neither depth
// nor peak, because a forecast silent for those minutes cannot report what
// fell through the silence.
func timelineObject(stretches []forecast.Stretch) []map[string]any {
	out := make([]map[string]any, 0, len(stretches))
	for _, stretch := range stretches {
		one := map[string]any{
			"fromNanos":  int64(stretch.From),
			"toNanos":    int64(stretch.To),
			"fromMetres": stretch.FromMetres,
			"toMetres":   stretch.ToMetres,
			"state":      stretch.State.String(),
		}
		// Which forecast answered these minutes: a dry hour of radar and a
		// dry hour of model run are two different qualities of evidence,
		// and the run that said them is part of what they mean (issue #48
		// criterion 5, issue #50 criterion 3).
		if stretch.Product != "" {
			one["product"] = stretch.Product
		}
		if stretch.State != forecast.StretchUnknown {
			one["rainMM"] = stretch.RainMM
			one["peakMMPerHour"] = stretch.PeakRateMMPerHour
		}
		out = append(out, one)
	}
	return out
}
