// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestCompareRecommendsAFullyCoveredDeparture: a window whose candidates all
// sit inside the forecast's horizon yields a recommendation, and the window
// is enumerated from the earliest departure with the requested spacing right
// up to the latest — including the last one when it falls off the grid
// (story 17). One snapshot answers the whole comparison, so one reference
// time and one age appear in the answer.
func TestCompareRecommendsAFullyCoveredDeparture(t *testing.T) {
	var stdout bytes.Buffer
	if err := run(compare(t, compareFlags{
		earliest: "2026-12-13T06:00:00Z",
		latest:   "2026-12-13T07:47:30Z",
		spacing:  "15m",
		now:      "2026-12-13T06:00:00Z",
	}), &stdout); err != nil {
		t.Fatalf("compare: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"window=2026-12-13T06:00:00Z..2026-12-13T07:47:30Z spacing=15m0s",
		"candidates=9",
		"reference=2026-12-13T06:00:00Z", "age=0s", "fresh",
		// Predictions only: the first step of the reference time is the
		// measured five minutes before it, so validity starts at 06:00.
		"valid=2026-12-13T06:00:00Z..2026-12-13T08:00:00Z",
		"measured=2026-12-13T05:55:00Z..2026-12-13T06:00:00Z",
		"departure=2026-12-13T07:47:30Z",
		"coverage=100.0%", "complete",
		"recommend departure=",
		"RAD_NL25_RAC_FM_202612130600.h5",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output misses %q:\n%s", want, out)
		}
	}
	// Every candidate is listed, and no candidate is cut short of the
	// latest departure the traveler asked about.
	if got := strings.Count(out, "\n  departure="); got != 9 {
		t.Errorf("listed %d candidates, want 9:\n%s", got, out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "  departure=") && !strings.Contains(line, "complete") {
			t.Errorf("a candidate was not fully covered, so the window cannot recommend one:\n%s", out)
		}
	}
}

// TestCompareMarksAStaleButCoveringSnapshot (story 25): age is measured from
// the provider's forecast reference time, and passing the freshness limit
// marks the answer stale without withdrawing a recommendation the snapshot
// still earns — every candidate here ends well inside the two-hour horizon.
func TestCompareMarksAStaleButCoveringSnapshot(t *testing.T) {
	var stdout bytes.Buffer
	if err := run(compare(t, compareFlags{
		earliest: "2026-12-13T06:00:00Z",
		latest:   "2026-12-13T06:30:00Z",
		spacing:  "15m",
		now:      "2026-12-13T08:00:00Z",
		stale:    "1h",
	}), &stdout); err != nil {
		t.Fatalf("compare: %v\n%s", err, stdout.String())
	}
	stale := stdout.String()
	for _, want := range []string{"age=2h0m0s", "stale: older than the 1h0m0s freshness limit", "recommend departure="} {
		if !strings.Contains(stale, want) {
			t.Errorf("stale answer misses %q:\n%s", want, stale)
		}
	}
	if strings.Contains(stale, " fresh\n") {
		t.Errorf("a snapshot two hours old was called current:\n%s", stale)
	}

	// The same comparison inside its freshness limit says fresh instead, so
	// the stale mark belongs to the age, not to the comparison.
	stdout.Reset()
	if err := run(compare(t, compareFlags{
		earliest: "2026-12-13T06:00:00Z",
		latest:   "2026-12-13T06:30:00Z",
		spacing:  "15m",
		now:      "2026-12-13T08:00:00Z",
		stale:    "3h",
	}), &stdout); err != nil {
		t.Fatalf("compare: %v\n%s", err, stdout.String())
	}
	fresh := stdout.String()
	if !strings.Contains(fresh, "age=2h0m0s fresh\n") || !strings.Contains(fresh, "recommend departure=") {
		t.Errorf("inside the freshness limit the answer should read fresh and recommend:\n%s", fresh)
	}
}

// TestCompareRecommendsNothingWithoutFullCoverage (stories 23 and 24): the
// forecast falls silent at 08:00Z, so a window that starts at 07:55Z has no
// candidate whose whole trip the snapshot can speak for. The straddling rows
// keep their numbers with the partial label, the rows beyond the horizon say
// no-estimate, and nothing is offered as the best departure.
func TestCompareRecommendsNothingWithoutFullCoverage(t *testing.T) {
	var stdout bytes.Buffer
	if err := run(compare(t, compareFlags{
		earliest: "2026-12-13T07:55:00Z",
		latest:   "2026-12-13T08:25:00Z",
		spacing:  "15m",
		now:      "2026-12-13T06:00:00Z",
	}), &stdout); err != nil {
		t.Fatalf("compare: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "no-recommendation covered=0/3") {
		t.Errorf("answer offers no verdict:\n%s", out)
	}
	if strings.Contains(out, "recommend departure=") {
		t.Errorf("a window without a fully covered candidate recommended one:\n%s", out)
	}
	if !strings.Contains(out, "partial: metrics describe the covered portion only") {
		t.Errorf("a straddling candidate lost its partial qualification:\n%s", out)
	}
	if !strings.Contains(out, "no-estimate") || strings.Contains(out, "rain=0.00mm wet=0s peak=0.0mm/h coverage=0.0%") {
		t.Errorf("a candidate with no coverage at all read as dry instead of unknown:\n%s", out)
	}
}

// TestCompareDefaultsToFiveMinuteSpacing: the default candidate interval is
// the design's five minutes (DESIGN.md 6.4), anchored at the earliest
// departure and reaching the latest one exactly.
func TestCompareDefaultsToFiveMinuteSpacing(t *testing.T) {
	var stdout bytes.Buffer
	if err := run(compare(t, compareFlags{
		earliest: "2026-12-13T06:00:00Z",
		latest:   "2026-12-13T06:20:00Z",
		now:      "2026-12-13T06:00:00Z",
	}), &stdout); err != nil {
		t.Fatalf("compare: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{"spacing=5m0s", "candidates=5", "departure=2026-12-13T06:20:00Z"} {
		if !strings.Contains(out, want) {
			t.Errorf("default spacing answer misses %q:\n%s", want, out)
		}
	}
}

// TestCompareResolvesNowOnce: a window whose endpoints both name the same form
// names one instant twice, never two readings a hairline apart. Where no answer
// time is named, that instant is the one reading the run takes from the clock;
// where --now names one, it is that instant and not the clock, which is what
// makes a replayed answer repeat (issue #41) — and an offset written at both
// ends lands on the same answer time the same way.
func TestCompareResolvesNowOnce(t *testing.T) {
	for _, answers := range []struct {
		label    string
		flags    compareFlags
		endpoint string
	}{
		{"the clock", compareFlags{earliest: "now", latest: "now"}, ""},
		{"an explicit --now",
			compareFlags{earliest: "now", latest: "now", now: "2026-12-13T06:00:00Z"},
			"2026-12-13T06:00:00Z"},
		{"the same offset at both ends",
			compareFlags{earliest: "now+30m", latest: "now+30m", now: "2026-12-13T06:00:00Z"},
			"2026-12-13T06:30:00Z"},
	} {
		before := time.Now()
		var stdout bytes.Buffer
		if err := run(compare(t, answers.flags), &stdout); err != nil {
			t.Fatalf("%s: compare: %v\n%s", answers.label, err, stdout.String())
		}
		after := time.Now()
		out := stdout.String()
		if !strings.Contains(out, "candidates=1") {
			t.Errorf("%s: two clock readings made two candidates:\n%s", answers.label, out)
		}
		earliest, latest := windowEndpoints(t, out)
		if !earliest.Equal(latest) {
			t.Errorf("%s: the window opened between %s and %s, so the endpoints are different answers",
				answers.label, earliest.UTC(), latest.UTC())
		}
		if answers.endpoint == "" {
			// Nothing named an answer time, so the only instant in play is the one
			// reading this run took from the clock.
			if earliest.Before(before.Add(-time.Second)) || earliest.After(after.Add(time.Second)) {
				t.Errorf("%s: window at %s, outside the run from %s to %s",
					answers.label, earliest.UTC(), before.UTC(), after.UTC())
			}
			continue
		}
		named, err := time.Parse(time.RFC3339Nano, answers.endpoint)
		if err != nil {
			t.Fatalf("%s: endpoint %q: %v", answers.label, answers.endpoint, err)
		}
		if !earliest.Equal(named) {
			t.Errorf("%s: the window opens at %s, not the %s its flags name",
				answers.label, earliest.UTC(), named.UTC())
		}
	}
}

// windowEndpoints reads back the two instants the answer says it compared.
func windowEndpoints(t *testing.T, out string) (earliest, latest time.Time) {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		rest, ok := strings.CutPrefix(line, "window=")
		if !ok {
			continue
		}
		span, _, _ := strings.Cut(rest, " spacing=")
		first, second, ok := strings.Cut(span, "..")
		if !ok {
			break
		}
		for i, printed := range []string{first, second} {
			at, err := time.Parse(time.RFC3339Nano, printed)
			if err != nil {
				t.Fatalf("window endpoint %q: %v", printed, err)
			}
			if i == 0 {
				earliest = at
			} else {
				latest = at
			}
		}
		return earliest, latest
	}
	t.Fatalf("no window line in:\n%s", out)
	return time.Time{}, time.Time{}
}

// TestCompareIsRepeatableAgainstOneSnapshot: the same window, route and
// snapshot must produce the same answer twice, listing the same recommendation
// from the same single reference time — a comparison that re-resolved the
// weather per candidate could not promise that.
func TestCompareIsRepeatableAgainstOneSnapshot(t *testing.T) {
	window := compareFlags{
		earliest: "2026-12-13T06:00:00Z",
		latest:   "2026-12-13T07:20:00Z",
		spacing:  "25m",
		now:      "2026-12-13T06:00:00Z",
	}
	var first, second bytes.Buffer
	for _, stdout := range []*bytes.Buffer{&first, &second} {
		if err := run(compare(t, window), stdout); err != nil {
			t.Fatalf("compare: %v\n%s", err, stdout.String())
		}
	}
	if first.String() != second.String() {
		t.Errorf("the same comparison answered twice differently:\n%s\n---\n%s", first.String(), second.String())
	}
	// One reference line for the whole answer: the candidates share the
	// snapshot's age rather than each carrying a freshly resolved one.
	if got := strings.Count(first.String(), "\nreference="); got != 1 {
		t.Errorf("answer carries %d reference lines, want one snapshot behind the comparison:\n%s", got, first.String())
	}
}

// TestCompareMakesNoWeatherRequest: comparing departures reads the snapshot
// that was already on disk. The default transport is watched while the
// command runs, so an evaluation path that reached for the network would
// register here as well as failing the import scan in main_test.go.
func TestCompareMakesNoWeatherRequest(t *testing.T) {
	var requests int
	original := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		return nil, fmt.Errorf("unexpected request for %s", request.URL)
	})
	defer func() { http.DefaultTransport = original }()

	var stdout bytes.Buffer
	if err := run(compare(t, compareFlags{
		earliest: "2026-12-13T06:00:00Z",
		latest:   "2026-12-13T06:30:00Z",
		spacing:  "15m",
		now:      "2026-12-13T06:00:00Z",
	}), &stdout); err != nil {
		t.Fatalf("compare: %v\n%s", err, stdout.String())
	}
	if requests != 0 {
		t.Errorf("comparing departures made %d weather requests", requests)
	}
}

func TestCompareAcceptsPositiveSubminuteSpacing(t *testing.T) {
	var stdout bytes.Buffer
	if err := run(compare(t, compareFlags{
		earliest: "2026-12-13T06:00:00Z",
		latest:   "2026-12-13T06:02:00Z",
		spacing:  "30s",
		now:      "2026-12-13T06:00:00Z",
	}), &stdout); err != nil {
		t.Fatalf("compare: %v\n%s", err, stdout.String())
	}
	for _, want := range []string{"spacing=30s", "candidates=5"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("comparison output omits %q:\n%s", want, stdout.String())
		}
	}
}

// TestCompareRefusesWindowsItWillNotGuessAt: an impossible or oversized
// window is an error that names the fix, never a shorter candidate list, a
// coarser spacing, or a silently narrower window.
func TestCompareRefusesWindowsItWillNotGuessAt(t *testing.T) {
	cases := [][]string{
		{"--earliest", "2026-12-13T08:00:00Z", "--latest", "2026-12-13T06:00:00Z"},
		{"--earliest", "half past six", "--latest", "2026-12-13T06:30:00Z"},
		{"--earliest", "1970-01-01T00:00:00Z", "--latest", "2262-04-11T23:47:16.854775807Z", "--spacing", "1ns"},
		{"--earliest", "2026-12-13T06:00:00Z", "--latest", "2026-12-13T06:30:00Z", "--spacing", "0s"},
		{"--earliest", "2026-12-13T06:00:00Z", "--latest", "2026-12-14T06:00:00Z", "--spacing", "1m"},
		{"--earliest", "2026-12-13T06:00:00Z", "--latest", "2026-12-13T06:30:00Z", "--stale-after", "-5m"},
	}
	for _, window := range cases {
		flags := compareFlags{
			earliest: "2026-12-13T06:00:00Z",
			latest:   "2026-12-13T06:30:00Z",
		}
		for i := 0; i < len(window); i += 2 {
			switch window[i] {
			case "--earliest":
				flags.earliest = window[i+1]
			case "--latest":
				flags.latest = window[i+1]
			case "--spacing":
				flags.spacing = window[i+1]
			case "--stale-after":
				flags.stale = window[i+1]
			}
		}
		var stdout bytes.Buffer
		if err := run(compare(t, flags), &stdout); err == nil {
			t.Errorf("%v was accepted:\n%s", window, stdout.String())
		}
	}
}

// roundTripFunc watches the default transport for requests.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// compareFlags holds the window and clock flags of a comparison, so each
// test states only what its verdict depends on.
type compareFlags struct {
	earliest, latest, spacing, now string
	stale                          string
}

// compare builds a comparison of the straight route at 15 km/h against the
// 06:00Z fixture pair: a 2.8 km trip, so every departure up to 07:49:05Z is
// entirely inside the forecast's two-hour horizon.
func compare(t *testing.T, flags compareFlags) []string {
	t.Helper()
	return append([]string{
		"compare",
		"--gpx", writeStraightGPX(t),
		"--speed", "15",
		"--snapshot", publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5"),
	}, compareArguments(flags)...)
}

// compareArguments are a comparison's own flags, apart from which forecast it
// reads: two runs built with them differ only in where the forecast came from.
func compareArguments(flags compareFlags) []string {
	var args []string
	if flags.earliest != "" {
		args = append(args, "--earliest", flags.earliest)
	}
	if flags.latest != "" {
		args = append(args, "--latest", flags.latest)
	}
	if flags.spacing != "" {
		args = append(args, "--spacing", flags.spacing)
	}
	if flags.now != "" {
		args = append(args, "--now", flags.now)
	}
	if flags.stale != "" {
		args = append(args, "--stale-after", flags.stale)
	}
	return args
}
