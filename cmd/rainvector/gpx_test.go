// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// offlineForecast is the forecast every test in this file evaluates: an
// installed snapshot built from files already in testdata, so nothing here
// can reach a network.
func offlineForecast(t *testing.T) []string {
	t.Helper()
	return []string{"--snapshot", publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")}
}

func writeGPX(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "route.gpx")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// twoSegmentsGPX is one recording with a gap in it: a short ride and a long
// one, never one journey. The second segment is five times the first in
// longitude at the same latitude, so their travel times differ by that ratio
// whatever the distance formula underneath.
const twoSegmentsGPX = `<?xml version="1.0"?>
<gpx version="1.1" creator="test">
  <trk><trkseg>
    <trkpt lat="52.10" lon="5.18"/><trkpt lat="52.10" lon="5.22"/>
  </trkseg><trkseg>
    <trkpt lat="52.10" lon="5.18"/><trkpt lat="52.10" lon="5.38"/>
  </trkseg></trk>
</gpx>`

// TestTripRefusesDisconnectedSegments: joining the pieces of a broken
// recording would invent the missing stretch, so the tool stops and shows what
// is there to choose between.
func TestTripRefusesDisconnectedSegments(t *testing.T) {
	var stdout bytes.Buffer
	err := run(append([]string{
		"trip", "--gpx", writeGPX(t, twoSegmentsGPX), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z",
	}, offlineForecast(t)...), &stdout)
	if err == nil {
		t.Fatalf("two disconnected segments were evaluated as one trip:\n%s", stdout.String())
	}
	out := err.Error()
	for _, want := range []string{"--segment", "2", "1:", "2:", "km"} {
		if !strings.Contains(out, want) {
			t.Errorf("refusal does not mention %q:\n%s", want, out)
		}
	}
}

// TestTripSelectsOneSegment: naming the segment is what makes a broken
// recording usable again, and the answer has to say which one it measured. The
// expected ratio comes from the two segments' geometry, not from the code.
func TestTripSelectsOneSegment(t *testing.T) {
	travelOf := func(t *testing.T, arguments []string) (time.Duration, string) {
		t.Helper()
		var stdout bytes.Buffer
		if err := run(append(arguments, offlineForecast(t)...), &stdout); err != nil {
			t.Fatalf("trip %v: %v", arguments, err)
		}
		out := stdout.String()
		first, _, _ := strings.Cut(out, "\n")
		after := first[strings.Index(first, "travel=")+len("travel="):]
		travel, err := time.ParseDuration(strings.Fields(after)[0])
		if err != nil {
			t.Fatalf("travel in %q: %v", first, err)
		}
		return travel, out
	}
	gpx := writeGPX(t, twoSegmentsGPX)
	short, shortOut := travelOf(t, []string{
		"trip", "--gpx", gpx, "--speed", "15", "--segment", "1",
		"--depart", "2026-12-13T06:00:00Z",
	})
	if !strings.Contains(shortOut, "segment=1/2") {
		t.Errorf("answer does not name the segment it measured:\n%s", shortOut)
	}
	long, longOut := travelOf(t, []string{
		"trip", "--gpx", gpx, "--speed", "15", "--segment", "2",
		"--depart", "2026-12-13T06:00:00Z",
	})
	if !strings.Contains(longOut, "segment=2/2") {
		t.Errorf("answer does not name the segment it measured:\n%s", longOut)
	}
	if ratio := float64(long) / float64(short); ratio < 4.8 || ratio > 5.2 {
		t.Errorf("the segments take %v and %v, a ratio of %.2f, want the 5 their longitudes give", short, long, ratio)
	}
}

// TestTripRefusesASegmentTheFileDoesNotHold: --segment 3 of two segments is a
// mistake the answer must not absorb by evaluating one of the two that exist,
// and --segment 0 is a number that does not name anything at all.
func TestTripRefusesASegmentTheFileDoesNotHold(t *testing.T) {
	cases := map[string]string{"3": "2", "0": "numbered from 1"}
	for named, wants := range cases {
		var stdout bytes.Buffer
		err := run(append([]string{
			"trip", "--gpx", writeGPX(t, twoSegmentsGPX), "--speed", "15", "--segment", named,
			"--depart", "2026-12-13T06:00:00Z",
		}, offlineForecast(t)...), &stdout)
		if err == nil || !strings.Contains(err.Error(), wants) {
			t.Errorf("--segment %s of two segments: err = %v, want it to say %q\n%s", named, err, wants, stdout.String())
		}
	}
}

// rideGPX is one continuous ride recorded on a June morning in 2019: ten
// minutes of riding into the rain, half an hour standing still in it, and ten
// more minutes out. Its own date is the point of the fixture — an answer about
// a trip planned for tomorrow must not be timed off 2019.
func rideGPX(start string) string {
	return `<?xml version="1.0"?>
<gpx version="1.1" creator="test">
  <trk><trkseg>
    <trkpt lat="50.80" lon="6.60"><time>` + start + `T08:00:00Z</time></trkpt>
    <trkpt lat="50.80" lon="6.90"><time>` + start + `T08:10:00Z</time></trkpt>
    <trkpt lat="50.80" lon="6.90"><time>` + start + `T08:40:00Z</time></trkpt>
    <trkpt lat="50.80" lon="7.20"><time>` + start + `T08:50:00Z</time></trkpt>
  </trkseg></trk>
</gpx>`
}

// TestTripRecordedTimingsLeaveTheRecordingInThePast is the whole reason the
// option is opt-in: the file's timestamps become elapsed time, so the trip
// takes the 50 minutes that ride took — stop and all — at whatever departure
// the traveler names, and 2019 appears nowhere in the answer.
func TestTripRecordedTimingsLeaveTheRecordingInThePast(t *testing.T) {
	gpx := writeGPX(t, rideGPX("2019-06-01"))
	var stdout bytes.Buffer
	if err := run(append([]string{
		"trip", "--gpx", gpx, "--recorded-timings",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
	}, offlineForecast(t)...), &stdout); err != nil {
		t.Fatalf("trip: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"departure=2026-12-13T06:00:00Z", "travel=50m0s",
		"segment=1/1", "timing=recorded",
		"coverage=100.0%", "complete",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("answer misses %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "2019") {
		t.Errorf("the recording's own year reached the answer:\n%s", out)
	}

	// And with no departure named at all, the departure is the clock of the
	// machine, not the morning the ride happened.
	before := time.Now()
	stdout.Reset()
	err := run(append([]string{
		"trip", "--gpx", gpx, "--recorded-timings", "--now", "2026-12-13T06:00:00Z",
	}, offlineForecast(t)...), &stdout)
	after := time.Now()
	if err != nil {
		t.Fatalf("trip at now: %v\n%s", err, stdout.String())
	}
	printed := strings.Fields(strings.SplitN(stdout.String(), "\n", 2)[0])[0]
	departed, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(printed, "departure="))
	if err != nil {
		t.Fatalf("departure %q: %v", printed, err)
	}
	if departed.Before(before) || departed.After(after) {
		t.Errorf("departure %s is not the instant the answer was given (%s..%s):\n%s",
			printed, before.UTC(), after.UTC(), stdout.String())
	}
}

// TestTripNamesExactlyOneTiming: --speed and --recorded-timings answer the
// same question twice, and answering it twice is not the same as answering it.
func TestTripNamesExactlyOneTiming(t *testing.T) {
	cases := []struct {
		name  string
		about []string
		wants string
	}{
		{"both", []string{"--speed", "20", "--recorded-timings"}, "one timing"},
		{"neither", nil, "name a timing"},
	}
	for _, tc := range cases {
		var stdout bytes.Buffer
		arguments := append([]string{"trip", "--gpx", writeGPX(t, rideGPX("2019-06-01"))}, tc.about...)
		err := run(append(append(arguments, "--depart", "2026-12-13T06:00:00Z"), offlineForecast(t)...), &stdout)
		if err == nil || !strings.Contains(err.Error(), tc.wants) {
			t.Errorf("%s: err = %v, want it to say %q\n%s", tc.name, err, tc.wants, stdout.String())
		}
	}
}

// TestTripTimesAPathWhoseClockIsBrokenAtASpeed: unusable timestamps refuse the
// opt-in and nothing else. The geometry is still a path, and a traveler
// planning tomorrow at 20 km/h has nothing to do with the GPS that failed to
// write a time five years ago.
func TestTripTimesAPathWhoseClockIsBrokenAtASpeed(t *testing.T) {
	broken := writeGPX(t, `<?xml version="1.0"?>
<gpx version="1.1" creator="test">
  <trk><trkseg>
    <trkpt lat="50.80" lon="6.60"><time>last tuesday</time></trkpt>
    <trkpt lat="50.80" lon="6.90"/>
    <trkpt lat="50.80" lon="7.20"><time>2019-06-01T08:50:00</time></trkpt>
  </trkseg></trk>
</gpx>`)
	var refused bytes.Buffer
	err := run(append([]string{
		"trip", "--gpx", broken, "--recorded-timings",
		"--depart", "2026-12-13T06:00:00Z",
	}, offlineForecast(t)...), &refused)
	if err == nil || !strings.Contains(err.Error(), "--speed") {
		t.Fatalf("err = %v, want the refusal to name the timing that is left\n%s", err, refused.String())
	}
	var accepted bytes.Buffer
	if err := run(append([]string{
		"trip", "--gpx", broken, "--speed", "20",
		"--depart", "2026-12-13T06:00:00Z",
	}, offlineForecast(t)...), &accepted); err != nil {
		t.Errorf("--speed on the same file: %v\n%s", err, accepted.String())
	}
}

// TestRecordedStopChangesTheRain: a stop in a recording is half an hour in the
// weather, which a steady-speed model of the same path spends riding. Both
// answers are complete, so the difference is exposure and nothing else, and it
// comes from the forecast rather than from either timing.
func TestRecordedStopChangesTheRain(t *testing.T) {
	metrics := func(t *testing.T, timing []string) (rain float64, wet time.Duration) {
		t.Helper()
		var stdout bytes.Buffer
		arguments := append([]string{"trip", "--gpx", writeGPX(t, rideGPX("2019-06-01"))}, timing...)
		if err := run(append(append(arguments,
			"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z"),
			offlineForecast(t)...), &stdout); err != nil {
			t.Fatalf("trip %v: %v", timing, err)
		}
		out := stdout.String()
		if !strings.Contains(out, "complete") {
			t.Fatalf("the trip was not fully covered, so the metrics do not describe the same minutes:\n%s", out)
		}
		for _, line := range strings.Split(out, "\n") {
			if !strings.HasPrefix(line, "rain=") {
				continue
			}
			for _, word := range strings.Fields(line) {
				switch {
				case strings.HasPrefix(word, "rain="):
					if _, err := fmt.Sscanf(strings.TrimPrefix(word, "rain="), "%f", &rain); err != nil {
						t.Fatalf("rain in %q: %v", line, err)
					}
				case strings.HasPrefix(word, "wet="):
					duration, err := time.ParseDuration(strings.TrimPrefix(word, "wet="))
					if err != nil {
						t.Fatalf("wet in %q: %v", line, err)
					}
					wet = duration
				}
			}
		}
		return rain, wet
	}
	ridingRain, ridingWet := metrics(t, []string{"--speed", "30"})
	stoppingRain, stoppingWet := metrics(t, []string{"--recorded-timings"})
	if stoppingRain <= ridingRain {
		t.Errorf("standing still in the rain gathered %.2f mm and riding gathered %.2f mm", stoppingRain, ridingRain)
	}
	if stoppingWet <= ridingWet {
		t.Errorf("standing still in the rain was wet for %v and riding for %v", stoppingWet, ridingWet)
	}
}
