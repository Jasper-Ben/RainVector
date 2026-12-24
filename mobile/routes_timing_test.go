// SPDX-License-Identifier: MIT

package mobile

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const twoSegmentGPX = `<?xml version="1.0"?>
<gpx version="1.1" creator="test">
  <trk><trkseg>
    <trkpt lat="52.10" lon="5.18"><time>2026-12-13T06:00:00Z</time></trkpt>
    <trkpt lat="52.10" lon="5.22"><time>2026-12-13T06:11:00Z</time></trkpt>
  </trkseg><trkseg>
    <trkpt lat="52.00" lon="4.30"/>
    <trkpt lat="52.02" lon="4.32"/>
  </trkseg></trk>
</gpx>`

type builtRoute struct {
	Travel        string  `json:"travel"`
	SpeedKMH      float64 `json:"speedKMH"`
	DurationNanos int64   `json:"durationNanos"`
	Points        []struct {
		Latitude     float64 `json:"lat"`
		Longitude    float64 `json:"lon"`
		ElapsedNanos int64   `json:"elapsedNanos"`
	} `json:"points"`
}

func buildTimed(t *testing.T, gpx string, segment int64, speedKMH float64, recorded bool) builtRoute {
	t.Helper()
	out, err := BuildTimedRoute([]byte(gpx), segment, speedKMH, recorded)
	if err != nil {
		t.Fatalf("BuildTimedRoute(segment=%d speed=%v recorded=%v): %v", segment, speedKMH, recorded, err)
	}
	var route builtRoute
	if err := json.Unmarshal([]byte(out), &route); err != nil {
		t.Fatalf("the timed route is not the JSON the binding promises (%v):\n%s", err, out)
	}
	return route
}

// TestSpeedTimingPlacesEveryPositionOnTheRouteClock: with --speed semantics,
// every point is reached when the distance says so, the clock starts at zero,
// and the recording's date stays in the file.
func TestSpeedTimingPlacesEveryPositionOnTheRouteClock(t *testing.T) {
	route := buildTimed(t, twoSegmentGPX, 2, 15, false)
	if route.Travel != "speed" {
		t.Errorf("the answer must say which model timed it, got %q", route.Travel)
	}
	if route.SpeedKMH != 15 {
		t.Errorf("the answer must name the speed it assumed, got %v", route.SpeedKMH)
	}
	if len(route.Points) != 2 {
		t.Fatalf("the timed route lost points of the segment: %+v", route.Points)
	}
	if route.Points[0].ElapsedNanos != 0 {
		t.Errorf("the clock must start at elapsed zero, got %d", route.Points[0].ElapsedNanos)
	}
	if route.Points[0].ElapsedNanos >= route.DurationNanos || route.DurationNanos <= 0 {
		t.Errorf("the trip's duration must be its last position's offset: %d vs %d", route.DurationNanos, route.Points[0].ElapsedNanos)
	}
	// 2.61 km at 15 km/h is between ten minutes and an hour, and the
	// endpoints are the file's own coordinates.
	if d := time.Duration(route.DurationNanos); d < 5*time.Minute || d > time.Hour {
		t.Errorf("a 2.61 km segment at 15 km/h timed as %v", d)
	}
	if route.Points[1].Latitude != 52.02 || route.Points[1].Longitude != 4.32 {
		t.Errorf("timing moved the traveler off the file's geometry: %+v", route.Points[1])
	}
}

// TestRecordedTimingReusesTheRecordingAndNothingElse: an opted-in recording
// contributes its elapsed times and not its date — eleven minutes apart at
// 06:00 and 06:11 on any day is an eleven-minute ride.
func TestRecordedTimingReusesTheRecordingAndNothingElse(t *testing.T) {
	route := buildTimed(t, twoSegmentGPX, 1, 0, true)
	if route.Travel != "recorded" {
		t.Errorf("the answer must say the clock came from the recording, got %q", route.Travel)
	}
	if route.DurationNanos != int64(11*time.Minute) {
		t.Errorf("11 recorded minutes timed as %d ns", route.DurationNanos)
	}
	for _, point := range route.Points {
		if point.ElapsedNanos < 0 || point.ElapsedNanos > route.DurationNanos {
			t.Errorf("a recorded offset left its own segment's clock: %d", point.ElapsedNanos)
		}
	}
}

// TestTimingChoiceIsARealChoice mirrors the CLI's exactly-one rule: naming
// both clocks or neither is a refusal, and a recording that cannot time
// itself is refused rather than quietly timed by speed (issue #7).
func TestTimingChoiceIsARealChoice(t *testing.T) {
	cases := []struct {
		name     string
		segment  int64
		speed    float64
		recorded bool
		want     string
	}{
		{"both clocks at once", 1, 15, true, "one timing"},
		{"neither clock named", 1, 0, false, "one timing"},
		{"no timestamps to reuse", 2, 0, true, "speed"},
		{"segment zero", 0, 15, false, "numbered from 1"},
		{"segment past the file", 9, 15, false, "9"},
	}
	for _, one := range cases {
		_, err := BuildTimedRoute([]byte(twoSegmentGPX), one.segment, one.speed, one.recorded)
		if err == nil {
			t.Errorf("%s: asked nothing honest and refused nothing", one.name)
			continue
		}
		if !strings.Contains(err.Error(), one.want) {
			t.Errorf("%s: error = %v, want it to say %q", one.name, err, one.want)
		}
	}
}
