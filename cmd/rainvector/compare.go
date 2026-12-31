// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
)

type compareCmd struct {
	routeFlags
	evaluationFlags
	installedFlags

	Earliest string        `required:"" help:"Earliest acceptable departure. An RFC 3339 instant such as 2026-12-13T06:00:00Z, or now with an optional offset of whole minutes, hours and days (now+30m, now-2h, now+1d12h), measured from the answer time --now; a d is exactly 24 hours."`
	Latest   string        `required:"" help:"Latest acceptable departure. An RFC 3339 instant such as 2026-12-13T08:00:00Z, or now with an optional offset of whole minutes, hours and days (now+2h, now+1d12h), measured from the answer time --now; a d is exactly 24 hours."`
	Spacing  time.Duration `default:"5m" help:"Candidate interval, anchored at the earliest departure; the latest departure is checked too."`
	// Each product of the installed set carries its own freshness limit,
	// because the two age on different clocks: the nowcast publishes five-minute
	// steps every few minutes, a model run publishes hourly steps every run, so
	// one number cannot judge both and a longer-range forecast older in
	// reference time than the nowcast is not therefore stale (issue #49
	// criterion 6, GLOSSARY "Longer-range forecast"). This flag overrides every
	// product's limit for one invocation, which is what a comparison asking
	// "what if I had accepted weather this old" is for; it is not a default
	// waiting to be tuned, and the table's own figures are provisional in the
	// same way this flag's was (DESIGN.md 13).
	StaleAfter time.Duration `help:"Judge the answer against this age from the forecast reference time instead of the product's own limit, and only when one product answers: --snapshot with one payload. Two products are judged against their own limits (15m0s for the nowcast, 5h0m0s for the longer-range forecast), because one number cannot age a five-minute nowcast and an hourly model together; those bounds are provisional on the provider's publication delay, not measured skill."`
}

func (cmd *compareCmd) Run(host runContext) error {
	stdout := host.stdout
	// One instant for the whole answer: the answer time the traveler named, or
	// the one reading of the clock when none was named. Two endpoints that both
	// say now are measured from it, so the window cannot open a hairline between
	// them and offer two departures that are the same moment.
	options, err := cmd.evaluationFlags.options(wallClock())
	if err != nil {
		return err
	}
	answer := options.Now
	if cmd.StaleAfter < 0 {
		return fmt.Errorf("--stale-after %v is not a duration to age against; omit the flag to use each product's own limit", cmd.StaleAfter)
	}
	earliest, err := parseTime(cmd.Earliest, answer)
	if err != nil {
		return fmt.Errorf("--earliest: %w", err)
	}
	latest, err := parseTime(cmd.Latest, answer)
	if err != nil {
		return fmt.Errorf("--latest: %w", err)
	}
	timed, err := cmd.routeFlags.timedRoute()
	if err != nil {
		return err
	}
	set, err := cmd.installedFlags.open()
	if err != nil {
		return err
	}
	if cmd.StaleAfter > 0 && len(set.products) > 1 {
		// The window-level limit ADR 0014 refuses rather than prefers: one number
		// cannot age a five-minute nowcast and an hourly model together, and the
		// product table already names each bound. What the flag is left for is one
		// payload named directly, where there is a single product to age.
		return fmt.Errorf("--stale-after cannot judge more than one product: this answer is built from %s, each against its own limit, and one number cannot age a five-minute nowcast and an hourly model together. Drop the flag, or name one --snapshot.",
			productKeys())
	}
	if cmd.StaleAfter > 0 {
		set.overrideStaleness(cmd.StaleAfter)
	}

	comparison, err := forecast.Compare(context.Background(), timed.route,
		forecast.DepartureWindow{Earliest: earliest, Latest: latest},
		set.products.ForAnswer(answer),
		forecast.CompareOptions{Options: options, Spacing: cmd.Spacing})
	if err != nil {
		return err
	}

	travel := timed.route.Duration()
	fmt.Fprintf(stdout, "window=%s..%s spacing=%s travel=%s candidates=%d\n",
		formatTime(earliest), formatTime(latest), cmd.Spacing, travel, len(comparison.Candidates))
	fmt.Fprintln(stdout, timed.line())
	fmt.Fprintf(stdout, "reference=%s age=%s %s\n",
		formatTime(comparison.ReferenceTime), comparison.ForecastAge,
		staleness(foldProducts(comparison.Candidates), cmd.StaleAfter == 0))
	set.printNotes(stdout)
	if folded := foldProducts(comparison.Candidates); len(folded) > 1 {
		// The set-level report states what each product is, never how much it
		// answered — the minutes belong to the candidates — so the window's blocks
		// are written from the candidates themselves, or every product would look
		// as though it had answered nothing at all.
		printProducts(stdout, folded, set)
	} else if only := set.only(); only != nil {
		only.printDigest(stdout)
		details := only.details()
		fmt.Fprintf(stdout, "valid=%s..%s\n", formatTime(details.ValidFrom), formatTime(details.ValidTo))
		fmt.Fprintf(stdout, "measured=%s..%s\n", formatTime(details.MeasuredFrom), formatTime(details.MeasuredTo))
	}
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
	if len(comparison.Products) <= 1 {
		for _, line := range comparison.Provenance {
			fmt.Fprintf(stdout, "  %s\n", line)
		}
	}
	return nil
}

// staleness is the answer's verdict on the weather it used, in the words a reader
// needs when that weather is old.
//
// ADR 0014's rule is that stale describes the trips that had to fall back on an old
// product, not the mere existence of one: a product that answered no minutes of this
// answer is disclosed in its own block and does not make the answer stale, while an
// answer with no coverage at all says no-estimate and states each product's own
// verdict below, so it never needs this word to be honest about weather it could not
// use. Under one product the limit is that product's and the sentence is the one this
// command has always used; under two it names the products that were leaned on,
// because an aggregate cannot be stale when one product is current and the other is
// not (issue #48 criterion 5).
// stateBound is whether the answer has to name the limit it judged itself by: the
// product table's own figure is a claim the reader cannot check any other way, while
// an explicit --stale-after was already typed by the reader and needs no echoing.
func staleness(reports []forecast.ProductReport, stateBound bool) string {
	var stale []string
	var limit time.Duration
	for _, report := range reports {
		if report.Absent || !report.Stale || report.Covered == 0 {
			continue
		}
		stale = append(stale, fmt.Sprintf("%s older than its own %s", report.Product, report.StaleAfter))
		limit = report.StaleAfter
	}
	var bound string
	if stateBound && len(reports) == 1 {
		bound = fmt.Sprintf("limit=%s ", reports[0].StaleAfter)
	}
	if len(stale) == 0 {
		return bound + "fresh"
	}
	if len(reports) <= 1 {
		return fmt.Sprintf("stale: older than the %s freshness limit", limit)
	}
	return "stale: " + strings.Join(stale, ", ")
}

// foldProducts is one view of several answers about the same products, which is what
// a departure window needs to say whether any of its trips had to lean on old
// weather: a product counts as having spoken if any candidate's minutes were
// answered with it.
func foldProducts(candidates []forecast.CandidateDeparture) []forecast.ProductReport {
	var folded []forecast.ProductReport
	at := map[string]int{}
	for _, candidate := range candidates {
		for _, report := range candidate.Result.Products {
			index, seen := at[report.Product]
			if !seen {
				index = len(folded)
				at[report.Product] = index
				folded = append(folded, report)
				continue
			}
			folded[index].Covered += report.Covered
			folded[index].Measured += report.Measured
		}
	}
	return folded
}

// candidateLine is one row of the comparison. Every candidate stays visible:
// a partially covered one shows its numbers with the qualification they
// need, and a wholly uncovered one says so instead of printing dry zeros.
//
// Each row names the products it was answered from, because the totals alone cannot
// say which weather a recommendation rested on: two departures with the same rain can
// differ in one being live radar and one a model run from this morning, and the row
// that says "complete" is the one a reader might act on (issue #49 criterion 6).
func candidateLine(candidate forecast.CandidateDeparture, travel time.Duration) string {
	result := candidate.Result
	line := "  departure=" + formatTime(candidate.Departure) + productSuffix(result.Products)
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

// productSuffix is each product's own state inside one candidate's totals: how old
// the weather it contributed was, how many of this departure's minutes it answered,
// and whether that made them stale. A product that answered nothing says `unused`
// rather than showing an age alone, and one that was not installed says `absent`: an
// age with no duration beside it would let a trip answered wholly by live radar read
// as one that also leaned on this morning's model run.
func productSuffix(reports []forecast.ProductReport) string {
	if len(reports) == 0 {
		return ""
	}
	parts := make([]string, 0, len(reports))
	for _, report := range reports {
		switch {
		case report.Absent:
			parts = append(parts, report.Product+"(absent)")
		case report.Covered == 0:
			// Age without contribution would read as a claim: a product that
			// answered none of this departure's minutes is stated as unused, so
			// that a trip answered wholly by radar does not look like one that
			// leaned on a stale model run too.
			parts = append(parts, fmt.Sprintf("%s(age=%s,unused)", report.Product, report.Age))
		case report.Stale:
			parts = append(parts, fmt.Sprintf("%s(age=%s,answered=%s,stale)", report.Product, report.Age, report.Covered))
		default:
			parts = append(parts, fmt.Sprintf("%s(age=%s,answered=%s,fresh)", report.Product, report.Age, report.Covered))
		}
	}
	return " products=" + strings.Join(parts, ",")
}
