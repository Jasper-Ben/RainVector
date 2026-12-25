// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"fmt"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
)

type compareCmd struct {
	routeFlags
	evaluationFlags
	snapshotFlags

	Earliest string        `required:"" help:"Earliest acceptable departure as RFC 3339, or now."`
	Latest   string        `required:"" help:"Latest acceptable departure as RFC 3339, or now."`
	Spacing  time.Duration `default:"5m" help:"Candidate interval, anchored at the earliest departure; the latest departure is checked too."`
	// The product publishes five-minute steps, which is what a snapshot ages
	// against; no measured skill curve says how many of them may pass before
	// the answer should say stale, so the default is stated as provisional
	// rather than dressed up as a derivation (DESIGN.md 13, spec "Further
	// Notes": no defaults resting on unverified properties).
	StaleAfter time.Duration `default:"15m" help:"Age from the forecast reference time past which the answer says stale; provisional, three 5-minute forecast steps, no measured freshness threshold yet."`
}

func (cmd *compareCmd) Run(host runContext) error {
	stdout := host.stdout
	// One reading of the clock for the whole answer: two endpoints that both
	// say now name the same instant, so the window cannot open a hairline
	// between them and offer two departures that are the same moment.
	wall := wallClock()
	options, err := cmd.evaluationFlags.options(wall)
	if err != nil {
		return err
	}
	if cmd.StaleAfter <= 0 {
		return fmt.Errorf("--stale-after %v is not a positive duration", cmd.StaleAfter)
	}
	earliest, err := parseTime(cmd.Earliest, wall)
	if err != nil {
		return fmt.Errorf("--earliest: %w", err)
	}
	latest, err := parseTime(cmd.Latest, wall)
	if err != nil {
		return fmt.Errorf("--latest: %w", err)
	}
	timed, err := cmd.routeFlags.timedRoute()
	if err != nil {
		return err
	}
	snap, err := cmd.snapshotFlags.open()
	if err != nil {
		return err
	}

	comparison, err := forecast.Compare(context.Background(), timed.route,
		forecast.DepartureWindow{Earliest: earliest, Latest: latest}, snap.grid,
		forecast.CompareOptions{Options: options, Spacing: cmd.Spacing, FreshnessLimit: cmd.StaleAfter})
	if err != nil {
		return err
	}

	travel := timed.route.Duration()
	fmt.Fprintf(stdout, "window=%s..%s spacing=%s travel=%s candidates=%d\n",
		formatTime(earliest), formatTime(latest), cmd.Spacing, travel, len(comparison.Candidates))
	fmt.Fprintln(stdout, timed.line())
	current := "fresh"
	if comparison.Stale {
		current = fmt.Sprintf("stale: older than the %s freshness limit", cmd.StaleAfter)
	}
	fmt.Fprintf(stdout, "reference=%s age=%s %s\n",
		formatTime(comparison.ReferenceTime), comparison.ForecastAge, current)
	snap.printDigest(stdout)
	validFrom, validTo := snap.validity()
	fmt.Fprintf(stdout, "valid=%s..%s\n", formatTime(validFrom), formatTime(validTo))
	measuredFrom, measuredTo := snap.measured()
	fmt.Fprintf(stdout, "measured=%s..%s\n", formatTime(measuredFrom), formatTime(measuredTo))
	for _, candidate := range comparison.Candidates {
		fmt.Fprintln(stdout, candidateLine(candidate, travel))
	}
	if best := comparison.Recommendation(); best != nil {
		fmt.Fprintf(stdout, "recommend departure=%s covered=%d/%d best of the fully covered candidates by rain depth, then wet duration, then earliest departure; not a promise of a dry ride\n",
			formatTime(best.Departure), comparison.Covered(), len(comparison.Candidates))
	} else {
		fmt.Fprintf(stdout, "no-recommendation covered=0/%d every candidate has travel time the forecast cannot speak for, which is not evidence of a dry ride; shorten the window or wait for a newer forecast\n",
			len(comparison.Candidates))
	}
	for _, line := range comparison.Provenance {
		fmt.Fprintf(stdout, "  %s\n", line)
	}
	return nil
}

// candidateLine is one row of the comparison. Every candidate stays visible:
// a partially covered one shows its numbers with the qualification they
// need, and a wholly uncovered one says so instead of printing dry zeros.
func candidateLine(candidate forecast.CandidateDeparture, travel time.Duration) string {
	result := candidate.Result
	line := "  departure=" + formatTime(candidate.Departure)
	switch {
	case !result.Estimate:
		return fmt.Sprintf("%s coverage=0.0%% no-estimate: no rate anywhere on this trip", line)
	case result.Complete:
		// The travel time is the window line's travel=; repeating it on a
		// row that says complete coverage would only widen the table.
		return fmt.Sprintf("%s rain=%.2fmm wet=%s peak=%.1fmm/h coverage=100.0%% complete",
			line, result.RainMM, result.WetDuration, result.PeakRateMMPerHour)
	default:
		return fmt.Sprintf("%s rain=%.2fmm wet=%s peak=%.1fmm/h coverage=%.1f%% covered=%s of %s partial: metrics describe the covered portion only",
			line, result.RainMM, result.WetDuration, result.PeakRateMMPerHour,
			float64(result.CoveredDuration)/float64(result.TotalDuration)*100, result.CoveredDuration, travel)
	}
}
