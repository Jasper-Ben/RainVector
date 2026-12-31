// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestTripDepartureIsMeasuredFromTheAnswerTime (issue #41): "leave in five
// minutes" is `now+5m`, and the minutes are counted from the instant the answer
// is given at — so an answer replayed against a named answer time prints the
// same departure tomorrow that it prints today, with no clock hook in the code
// to arrange it. The answer time named here is also what ages the forecast, so
// one instant does both, exactly as the glossary defines it.
func TestTripDepartureIsMeasuredFromTheAnswerTime(t *testing.T) {
	var stdout bytes.Buffer
	err := run([]string{
		"trip",
		"--gpx", writeStraightGPX(t),
		"--speed", "15",
		"--now", "2026-12-13T06:00:00Z",
		"--depart", "now+5m",
		"--snapshot", publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5"),
	}, &stdout)
	if err != nil {
		t.Fatalf("trip: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "departure=2026-12-13T06:05:00Z") {
		t.Errorf("a departure of now+5m did not name 06:05:00Z, five minutes after the answer:\n%s", out)
	}
	if !strings.Contains(out, "age=0s") {
		t.Errorf("--now stopped ageing the forecast at the instant it names:\n%s", out)
	}
}

// TestCompareWindowIsWrittenInRelativeTime (issue #41): a departure window reads
// as `now+30m` to `now+2h` in the same place absolute times are written, and both
// ends are measured from the answer time the answer was given at — so the window
// the answer names is a property of that instant and not of whenever the traveler
// happened to type the command.
func TestCompareWindowIsWrittenInRelativeTime(t *testing.T) {
	var stdout bytes.Buffer
	err := run(compare(t, compareFlags{
		earliest: "now+30m",
		latest:   "now+2h",
		spacing:  "15m",
		now:      "2026-12-13T06:00:00Z",
	}), &stdout)
	if err != nil {
		t.Fatalf("compare: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "window=2026-12-13T06:30:00Z..2026-12-13T08:00:00Z") {
		t.Errorf("a window of now+30m to now+2h did not name 06:30 to 08:00 of the answer time:\n%s", out)
	}
}

// TestRelativeOffsetCountsDaysAndCombinations (issue #41): the offset an argument
// carries is written in whole minutes, hours and days, so an hour and a half is
// `1h30m` and an offset behind the answer is `now-2h`; the day is the one unit
// this tool's own duration flags do not carry, and it is worth exactly
// twenty-four hours, because a relative time counts elapsed time, not dates.
func TestRelativeOffsetCountsDaysAndCombinations(t *testing.T) {
	cases := []struct{ offset, departure string }{
		{"now", "2026-12-13T06:00:00Z"},
		{"now+45m", "2026-12-13T06:45:00Z"},
		{"now+1h30m", "2026-12-13T07:30:00Z"},
		{"now-2h", "2026-12-13T04:00:00Z"},
		{"now+1d", "2026-12-14T06:00:00Z"},
		{"now-1d", "2026-12-12T06:00:00Z"},
		{"now+1d12h", "2026-12-14T18:00:00Z"},
		{"now+2d", "2026-12-15T06:00:00Z"},
	}
	route, snapshot := writeStraightGPX(t), published(t)
	for _, testCase := range cases {
		var stdout bytes.Buffer
		err := run([]string{
			"trip", "--gpx", route, "--speed", "15",
			"--now", "2026-12-13T06:00:00Z",
			"--depart", testCase.offset,
			"--snapshot", snapshot,
		}, &stdout)
		if err != nil {
			t.Errorf("%s: trip: %v", testCase.offset, err)
			continue
		}
		if !strings.Contains(stdout.String(), "departure="+testCase.departure) {
			t.Errorf("%s did not name %s:\n%s", testCase.offset, testCase.departure, stdout.String())
		}
	}
}

// TestRefusesTimeFormsItDoesNotAccept (issue #41): a form the time grammar does
// not hold is refused with the accepted forms named, and never read as a
// departure. A duration with no `now`, a space inside the offset, and an offset
// stuck onto an absolute timestamp are the three ways a traveler can mean
// `now+5m` without writing it; none of them may become a departure by guessing.
// The units stop at the minute, because no answer in this tool is finer than
// that: an offset in seconds would promise a precision the answer never had.
func TestRefusesTimeFormsItDoesNotAccept(t *testing.T) {
	route, snapshot := writeStraightGPX(t), published(t)
	for _, value := range []string{
		"5m",
		"now +5m",
		"now+ 5m",
		"now + 5m",
		"now+5x",
		"now+",
		"now+30s",
		"now+100ms",
		"now+0.5m",
		"now+1.5d",
		"2026-12-13T06:00:00Z+5m",
	} {
		var stdout bytes.Buffer
		err := run([]string{
			"trip", "--gpx", route, "--speed", "15",
			"--depart", value,
			"--snapshot", snapshot,
		}, &stdout)
		if err == nil {
			t.Errorf("--depart %s became a departure:\n%s", value, stdout.String())
			continue
		}
		if stdout.Len() != 0 {
			t.Errorf("--depart %s was refused after the answer was already printed:\n%s", value, stdout.String())
		}
		// The refusal has to say which flag, which value, and what would have
		// worked: both the absolute form and the relative one with an example.
		message := err.Error()
		for _, named := range []string{"--depart", strconv.Quote(value), "RFC 3339", "now+"} {
			if !strings.Contains(message, named) {
				t.Errorf("--depart %s refused without naming %s in %q", value, named, message)
			}
		}
	}
}

// TestRelativeAnswerTimeMovesTheWholeAnswer (issue #41 criteria 1 and 3): the
// answer time accepts the very form it anchors everything else on. An answer given
// at `--now now+1h` is given an hour after the clock, and its departure rides
// exactly half an hour on from that instant. Time tests here reach the clock
// through --now rather than the test's own clock, and that holds for everything
// this test checks except the hour itself: the claim "an hour after whatever the
// machine was doing" has no other subject, so the clock appears once, as a bound,
// the way compare_test.go's "the clock" case has always used it. Everything else
// is measured against the answer's own words, exactly and clock-free.
func TestRelativeAnswerTimeMovesTheWholeAnswer(t *testing.T) {
	route, snapshot := writeStraightGPX(t), published(t)
	before := time.Now()
	var stdout bytes.Buffer
	err := run([]string{
		"trip", "--gpx", route, "--speed", "15",
		"--now", "now+1h",
		"--depart", "now+30m",
		"--snapshot", snapshot,
	}, &stdout)
	after := time.Now()
	if err != nil {
		t.Fatalf("trip: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	given := answerGivenAt(t, out)
	if given.Before(before.Add(time.Hour-time.Second)) || given.After(after.Add(time.Hour+time.Second)) {
		t.Errorf("--now now+1h gave the answer at %s, not an hour after a run from %s to %s",
			given.UTC(), before.UTC(), after.UTC())
	}
	if from := printedDeparture(t, out).Sub(given); from != 30*time.Minute {
		t.Errorf("the departure sits %v after the answer time, not the half hour it asked for:\n%s", from, out)
	}
}

// TestCompareWindowOnARelativeAnswerTimeNamesOneInstant (issue #41 criteria 1 and
// 4): both ends of a window written the same way name one instant twice — here an
// hour and a half after an answer time that is itself an hour ahead of the clock
// — rather than two readings a hairline apart.
func TestCompareWindowOnARelativeAnswerTimeNamesOneInstant(t *testing.T) {
	var stdout bytes.Buffer
	if err := run(compare(t, compareFlags{
		earliest: "now+1h30m",
		latest:   "now+1h30m",
		now:      "now+1h",
	}), &stdout); err != nil {
		t.Fatalf("compare: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	earliest, latest := windowEndpoints(t, out)
	if !earliest.Equal(latest) {
		t.Errorf("two ends written now+1h30m named %s and %s, so they are different answers",
			earliest.UTC(), latest.UTC())
	}
	if from := earliest.Sub(answerGivenAt(t, out)); from != 90*time.Minute {
		t.Errorf("the window sits %v after the answer time, not the hour and a half it asked for:\n%s",
			from, out)
	}
}

// published is the pair of payloads this package's fixtures are published from:
// a nowcast and its domain mask, both answering from 2026-12-13T06:00:00Z.
func published(t *testing.T) string {
	t.Helper()
	return publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
}

// printedDeparture reads back the instant a trip answer says it evaluated.
func printedDeparture(t *testing.T, out string) time.Time {
	t.Helper()
	for _, printed := range strings.Fields(strings.SplitN(out, "\n", 2)[0]) {
		if value, ok := strings.CutPrefix(printed, "departure="); ok {
			at, err := time.Parse(time.RFC3339Nano, value)
			if err != nil {
				t.Fatalf("departure %q: %v", value, err)
			}
			return at
		}
	}
	t.Fatalf("no departure on the first line of:\n%s", out)
	return time.Time{}
}

// answerGivenAt reads the instant an answer says it was given at, which is the
// forecast's own reference time plus the age the answer measured against it. A
// relative time is checked against that rather than against the test's clock, so
// the assertion holds whenever it runs (issue #41).
func answerGivenAt(t *testing.T, out string) time.Time {
	t.Helper()
	var reference time.Time
	var age time.Duration
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "reference=") && !strings.HasPrefix(line, "forecast reference=") {
			continue
		}
		for _, field := range strings.Fields(line) {
			value, ok := strings.CutPrefix(field, "reference=")
			if !ok {
				value, ok = strings.CutPrefix(field, "age=")
				if !ok {
					continue
				}
				if measured, err := time.ParseDuration(value); err != nil {
					t.Fatalf("age %q: %v", value, err)
				} else {
					age = measured
				}
				continue
			}
			at, err := time.Parse(time.RFC3339Nano, value)
			if err != nil {
				t.Fatalf("reference %q: %v", value, err)
			}
			reference = at
		}
	}
	if reference.IsZero() {
		t.Fatalf("no reference time in:\n%s", out)
	}
	return reference.Add(age)
}
