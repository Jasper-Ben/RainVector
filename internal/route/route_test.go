// SPDX-License-Identifier: MIT

package route_test

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/route"
)

// TestSegmentsStayApart: a file holding several continuous segments yields
// those segments, each whole, because joining them is the traveler's decision.
// The expected positions are the literals the GPX text carries, so the
// assertion does not depend on how the file was walked.
func TestSegmentsStayApart(t *testing.T) {
	segments, err := route.FromGPX([]byte(`<?xml version="1.0"?>
<gpx version="1.1" creator="test">
  <trk><trkseg>
    <trkpt lat="52" lon="5"/><trkpt lat="52" lon="5.1"/>
  </trkseg><trkseg>
    <trkpt lat="51" lon="4"/><trkpt lat="51" lon="4.1"/>
  </trkseg></trk>
  <trk><trkseg>
    <trkpt lat="53" lon="6"/><trkpt lat="53" lon="6.1"/>
  </trkseg></trk>
  <rte><rtept lat="50" lon="3"/><rtept lat="50" lon="3.1"/></rte>
</gpx>`))
	if err != nil {
		t.Fatalf("import a file with four segments: %v", err)
	}
	want := [][]forecast.Coordinate{
		{{Latitude: 52, Longitude: 5}, {Latitude: 52, Longitude: 5.1}},
		{{Latitude: 51, Longitude: 4}, {Latitude: 51, Longitude: 4.1}},
		{{Latitude: 53, Longitude: 6}, {Latitude: 53, Longitude: 6.1}},
		{{Latitude: 50, Longitude: 3}, {Latitude: 50, Longitude: 3.1}},
	}
	if len(segments) != len(want) {
		t.Fatalf("got %d continuous segments, want %d", len(segments), len(want))
	}
	for i, positions := range want {
		if len(segments[i].Points) != len(positions) {
			t.Fatalf("segment %d has %d points, want %d", i+1, len(segments[i].Points), len(positions))
		}
		for j, point := range positions {
			if got := segments[i].Points[j].Position; got != point {
				t.Errorf("segment %d point %d = %+v, want %+v", i+1, j+1, got, point)
			}
		}
	}
}

// equatorDegree is one point per degree of longitude along the equator; the
// great-circle distance is a quarter meridian, 111 194.926 m on the mean
// spherical earth used for timing.
const equatorGPX = `<?xml version="1.0"?>
<gpx xmlns="http://www.topografix.com/GPX/1/1" version="1.1" creator="test">
  <trk><name>equator</name><trkseg>
    <trkpt lat="0" lon="0"/>
    <trkpt lat="0" lon="1"/>
  </trkseg></trk>
</gpx>`

// TestLengthIsTheStepsSpeedTimes pins that Length and AtSpeed measure the
// same journey: a degree of equator has the sphere's length, positions
// written a float64 apart but a great circle short of any metre underflow
// to nothing — and no speed, however slow, moves along nothing.
func TestLengthIsTheStepsSpeedTimes(t *testing.T) {
	segments, err := route.FromGPX([]byte(equatorGPX))
	if err != nil {
		t.Fatalf("FromGPX: %v", err)
	}
	if got := segments[0].Length(); got < 111194 || got > 111196 {
		t.Errorf("one degree of equator measured %v metres, not the sphere's 111 195", got)
	}
	underflow := route.Segment{Points: []route.Point{
		{Position: forecast.Coordinate{Latitude: 0, Longitude: 5.18}},
		{Position: forecast.Coordinate{Latitude: 1e-200, Longitude: 5.18}},
	}}
	if got := underflow.Length(); got != 0 {
		t.Errorf("a step no distance can see measured %v metres", got)
	}
	if _, err := underflow.AtSpeed(0.0000001); err == nil {
		t.Errorf("a speed moved along a segment Length calls nothing")
	}
	if got := (route.Segment{Points: nil}).Length(); got != 0 {
		t.Errorf("an empty segment measured %v metres", got)
	}
}

// TestSpeedTimingFromGPX times one degree of equator at a steady 10 m/s
// against the literal great-circle distance, so the expectation is the
// sphere's geometry, not a second copy of the implementation.
func TestSpeedTimingFromGPX(t *testing.T) {
	segments, err := route.FromGPX([]byte(equatorGPX))
	if err != nil {
		t.Fatalf("parse GPX: %v", err)
	}
	if len(segments) != 1 {
		t.Fatalf("got %d segments from one track segment, want 1", len(segments))
	}
	timed, err := segments[0].AtSpeed(36) // km/h
	if err != nil {
		t.Fatalf("time at 36 km/h: %v", err)
	}
	if len(timed.Points) != 2 {
		t.Fatalf("points = %d, want the two vertices", len(timed.Points))
	}
	if timed.Points[0].Offset != 0 {
		t.Errorf("first offset = %v, want zero", timed.Points[0].Offset)
	}
	want := time.Duration(111194.9259 / 10 * float64(time.Second))
	if got := timed.Points[1].Offset; math.Abs(float64(got-want)) > float64(time.Second) {
		t.Errorf("arrival = %v, want %v (±1 s)", got, want)
	}
	if timed.Points[1].Position.Longitude != 1 {
		t.Errorf("end longitude = %v, want 1", timed.Points[1].Position.Longitude)
	}
}

// TestDurationsWithAStop times a three-vertex path whose middle dwell is a
// repeated position: the stop's elapsed time must be part of the journey,
// and the caller never has to serialize this as GPX.
func TestDurationsWithAStop(t *testing.T) {
	segment := route.Segment{Points: []route.Point{
		{Position: forecast.Coordinate{Latitude: 52, Longitude: 5}},
		{Position: forecast.Coordinate{Latitude: 52, Longitude: 5.1}},
		{Position: forecast.Coordinate{Latitude: 52, Longitude: 5.1}}, // same place: a stop
		{Position: forecast.Coordinate{Latitude: 52, Longitude: 5.2}},
	}}
	timed, err := segment.AtDurations([]time.Duration{10 * time.Minute, 15 * time.Minute, 10 * time.Minute})
	if err != nil {
		t.Fatalf("time with durations: %v", err)
	}
	want := []time.Duration{0, 10 * time.Minute, 25 * time.Minute, 35 * time.Minute}
	for i, offset := range want {
		if timed.Points[i].Offset != offset {
			t.Errorf("point %d offset = %v, want %v", i, timed.Points[i].Offset, offset)
		}
	}
	// The timed route feeds the calculation module directly, without GPX.
	if _, err := forecast.Evaluate(context.Background(), timed,
		time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC), steady{}, forecast.Options{}); err != nil {
		t.Errorf("Evaluate on a hand-built timed route: %v", err)
	}
}

// recordedGPX is one segment with uneven legs, a 15-minute dwell at the second
// position, and a final leg written in a different UTC offset from the rest:
// 12:04:30+02:00 is 10:04:30 in the file's own clock.
func recordedGPX(when string) string {
	return `<?xml version="1.0"?>
<gpx version="1.1" creator="test">
  <trk><trkseg>
    <trkpt lat="52" lon="5"><time>` + when + `T09:00:00Z</time></trkpt>
    <trkpt lat="52" lon="5.1"><time>` + when + `T09:04:30Z</time></trkpt>
    <trkpt lat="52" lon="5.1"><time>` + when + `T09:20:00Z</time></trkpt>
    <trkpt lat="52" lon="5.2"><time>` + when + `T12:04:30+02:00</time></trkpt>
  </trkseg></trk>
</gpx>`
}

// TestRecordedTimingsAreElapsedOnly turns a recording's timestamps into
// elapsed time and nothing else: the uneven legs and the dwell survive, the
// offset on the last one is honoured, and the date the ride happened on makes
// no difference to the answer — the same file recorded four years earlier
// times identically, which is how the absence of a departure is shown.
func TestRecordedTimingsAreElapsedOnly(t *testing.T) {
	for _, when := range []string{"2019-07-04", "2026-12-13"} {
		segments, err := route.FromGPX([]byte(recordedGPX(when)))
		if err != nil {
			t.Fatalf("import a recording made on %s: %v", when, err)
		}
		timed, err := segments[0].AtRecordedTimes()
		if err != nil {
			t.Fatalf("time the recording made on %s: %v", when, err)
		}
		// 12:04:30+02:00 is 10:04:30Z, one hour and four and a half minutes
		// after the start.
		want := []time.Duration{0, 4*time.Minute + 30*time.Second, 20 * time.Minute, time.Hour + 4*time.Minute + 30*time.Second}
		for i, offset := range want {
			if got := timed.Points[i].Offset; got != offset {
				t.Errorf("recording %s point %d offset = %v, want %v", when, i, got, offset)
			}
		}
	}
}

// TestRecordedTimingsRefuseAClockThatCannotTimeTheRide: every case here would
// otherwise put a position on the route at an instant the file did not give
// it, which is a made-up minute presented as evidence.
func TestRecordedTimingsRefuseAClockThatCannotTimeTheRide(t *testing.T) {
	cases := []struct {
		name  string
		gpx   string
		wants string
	}{
		{"backwards", `<?xml version="1.0"?>
<gpx version="1.1"><trk><trkseg>
  <trkpt lat="52" lon="5"><time>2026-12-13T09:00:00Z</time></trkpt>
  <trkpt lat="52" lon="5.1"><time>2026-12-13T08:59:00Z</time></trkpt>
</trkseg></trk></gpx>`, "before the point before it"},
		{"movement without elapsed time", `<?xml version="1.0"?>
<gpx version="1.1"><trk><trkseg>
  <trkpt lat="52" lon="5"><time>2026-12-13T09:00:00Z</time></trkpt>
  <trkpt lat="52.01" lon="5"><time>2026-12-13T09:00:00Z</time></trkpt>
</trkseg></trk></gpx>`, "with no time between them"},
		{"no timestamps at all", equatorGPX, "records no time"},
		{"one point without a time", `<?xml version="1.0"?>
<gpx version="1.1"><trk><trkseg>
  <trkpt lat="52" lon="5"/>
  <trkpt lat="52" lon="5.1"><time>2026-12-13T09:00:00Z</time></trkpt>
</trkseg></trk></gpx>`, "point 1 records no time"},
		{"unreadable timestamp", `<?xml version="1.0"?>
<gpx version="1.1"><trk><trkseg>
  <trkpt lat="52" lon="5"><time>last tuesday</time></trkpt>
  <trkpt lat="52" lon="5.1"><time>2026-12-13T09:00:00Z</time></trkpt>
</trkseg></trk></gpx>`, `records "last tuesday", which is not an instant`},
		{"a whole segment over in no time", `<?xml version="1.0"?>
<gpx version="1.1"><trk><trkseg>
  <trkpt lat="52" lon="5"><time>2026-12-13T09:00:00Z</time></trkpt>
  <trkpt lat="52" lon="5"><time>2026-12-13T09:00:00Z</time></trkpt>
</trkseg></trk></gpx>`, "no time to travel"},
	}
	for _, tc := range cases {
		segments, err := route.FromGPX([]byte(tc.gpx))
		if err != nil {
			t.Errorf("%s: import: %v", tc.name, err)
			continue
		}
		if _, err := segments[0].AtRecordedTimes(); err == nil || !strings.Contains(err.Error(), tc.wants) {
			t.Errorf("%s: err = %v, want it to say %q", tc.name, err, tc.wants)
		}
	}
}

// TestSpeedTimingIgnoresUnusableTimestamps: a file whose clock is broken is
// still a path, and a traveler planning tomorrow's ride at 25 km/h has no
// business being refused because someone's GPS did not write a timestamp.
func TestSpeedTimingIgnoresUnusableTimestamps(t *testing.T) {
	segments, err := route.FromGPX([]byte(`<?xml version="1.0"?>
<gpx version="1.1"><trk><trkseg>
  <trkpt lat="52" lon="5"><time>last tuesday</time></trkpt>
  <trkpt lat="52" lon="5.1"/>
  <trkpt lat="52" lon="5.2"><time>2026-12-13T09:00:00Z</time></trkpt>
</trkseg></trk></gpx>`))
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if _, err := segments[0].AtSpeed(36); err != nil {
		t.Fatalf("time a broken-clock path at a speed: %v", err)
	}
}

// TestSummariesTellTheSegmentsApart is what the traveler reads to choose
// between the segments of one file: distance and clock, no re-reading of the
// GPX. A clock the selection would refuse is said to be broken rather than
// shown as a travel time, since the whole point of the listing is that the
// traveler can pick one and have it work.
func TestSummariesTellTheSegmentsApart(t *testing.T) {
	segments, err := route.FromGPX([]byte(`<?xml version="1.0"?>
<gpx version="1.1" creator="test">
  <trk><trkseg>
    <trkpt lat="52.00" lon="5.00"><time>2026-12-13T09:00:00Z</time></trkpt>
    <trkpt lat="52.01" lon="5.00"><time>2026-12-13T09:10:00Z</time></trkpt>
  </trkseg><trkseg>
    <trkpt lat="52.10" lon="5.00"/>
    <trkpt lat="52.10" lon="5.01"/>
  </trkseg><trkseg>
    <trkpt lat="52.20" lon="5.00"><time>2026-12-13T09:30:00Z</time></trkpt>
    <trkpt lat="52.21" lon="5.00"><time>2026-12-13T09:20:00Z</time></trkpt>
  </trkseg><trkseg>
    <trkpt lat="52.30" lon="5.00"><time>soon</time></trkpt>
    <trkpt lat="52.31" lon="5.00"><time>soon</time></trkpt>
  </trkseg><trkseg>
    <trkpt lat="52.40" lon="5.00"><time>1700-01-01T00:00:00Z</time></trkpt>
    <trkpt lat="52.41" lon="5.00"><time>1900-01-01T00:00:00Z</time></trkpt>
    <trkpt lat="52.42" lon="5.00"><time>2100-01-01T00:00:00Z</time></trkpt>
  </trkseg><trkseg>
    <trkpt lat="52.50" lon="5.00"><time>2026-12-13T09:00:00Z</time></trkpt>
    <trkpt lat="52.51" lon="5.00"><time>soon</time></trkpt>
    <trkpt lat="52.52" lon="5.00"><time>2026-12-13T09:20:00Z</time></trkpt>
  </trkseg><trkseg>
    <trkpt lat="52.60" lon="5.00"><time>2026-12-13T09:00:00Z</time></trkpt>
    <trkpt lat="52.61" lon="5.00"><time>2026-12-13T09:00:00Z</time></trkpt>
  </trkseg><trkseg>
    <trkpt lat="52.70" lon="5.00"><time>2026-12-13T09:00:00Z</time></trkpt>
    <trkpt lat="52.71" lon="5.00"><time>soon</time></trkpt>
    <trkpt lat="52.72" lon="5.00"><time>2026-12-13T09:00:00Z</time></trkpt>
  </trkseg></trk>
</gpx>`))
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if len(segments) != 8 {
		t.Fatalf("got %d segments, want 8", len(segments))
	}
	for i, wants := range [][]string{
		{"2 points", "1.11 km", "recorded 10m0s"},
		{"2 points", "no timestamps"},
		{"2 points", "clock runs backwards"},
		{"2 points", "2 unreadable timestamps"},
		// Each step of this clock fits a Duration; the whole span does not,
		// and a sum of the steps would print a nonsense travel time.
		{"3 points", "clock spans more than a travel time can hold"},
		// Partly readable: the readable span is shown, and so is the
		// timestamp that will make the selection refuse the segment.
		{"3 points", "recorded 20m0s across 2 of 3 points", "1 unreadable"},
		{"2 points", "movement without elapsed time"},
		// Two faults at once: naming one may not hide the other, or the
		// traveler cannot tell a mumbled timestamp from a missing one.
		{"3 points", "movement without elapsed time", "1 unreadable"},
	} {
		summary := segments[i].Summary()
		for _, want := range wants {
			if !strings.Contains(summary, want) {
				t.Errorf("segment %d summary = %q, want it to say %q", i+1, summary, want)
			}
		}
	}
}

// TestRecordedSpanTooWideToTime: elapsed time saturates rather than failing,
// so a recording whose first and last timestamps are centuries apart would
// otherwise be answered with a trip that ends before it was recorded.
func TestRecordedSpanTooWideToTime(t *testing.T) {
	segments, err := route.FromGPX([]byte(`<?xml version="1.0"?>
<gpx version="1.1" creator="test">
  <trk><trkseg>
    <trkpt lat="52" lon="5"><time>0100-01-01T00:00:01Z</time></trkpt>
    <trkpt lat="52.01" lon="5"><time>2400-01-01T00:00:00Z</time></trkpt>
  </trkseg></trk>
</gpx>`))
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if _, err := segments[0].AtRecordedTimes(); err == nil || !strings.Contains(err.Error(), "wider than any travel time") {
		t.Fatalf("err = %v, want the unrepresentable span refused", err)
	}
}

// TestRouteInputFailures pins that broken input is an error, not a silently
// shortened or smoothed route.
func TestRouteInputFailures(t *testing.T) {
	twoPoints := route.Segment{Points: []route.Point{
		{Position: forecast.Coordinate{Latitude: 52, Longitude: 5}},
		{Position: forecast.Coordinate{Latitude: 52, Longitude: 5.1}},
	}}
	cases := []struct {
		name string
		run  func() error
	}{
		{"malformed GPX", func() error { _, err := route.FromGPX([]byte("<gpx><trk>")); return err }},
		{"point without coordinates", func() error {
			_, err := route.FromGPX([]byte(`<gpx><trk><trkseg><trkpt/><trkpt lat="52" lon="5"/></trkseg></trk></gpx>`))
			return err
		}},
		{"point at the null island", func() error {
			_, err := route.FromGPX([]byte(`<gpx><trk><trkseg><trkpt lat="91" lon="5"/><trkpt lat="52" lon="5"/></trkseg></trk></gpx>`))
			return err
		}},
		{"no geometry", func() error { _, err := route.FromGPX([]byte("<gpx/>")); return err }},
		{"one point", func() error {
			segments, err := route.FromGPX([]byte(`<gpx><trk><trkseg><trkpt lat="52" lon="5"/></trkseg></trk></gpx>`))
			if err != nil {
				return err
			}
			_, err = segments[0].AtSpeed(15)
			return err
		}},
		{"zero speed", func() error { _, err := twoPoints.AtSpeed(0); return err }},
		{"negative speed", func() error { _, err := twoPoints.AtSpeed(-5); return err }},
		{"durations count", func() error { _, err := twoPoints.AtDurations(nil); return err }},
		{"negative duration", func() error {
			_, err := twoPoints.AtDurations([]time.Duration{-time.Minute})
			return err
		}},
	}
	for _, tc := range cases {
		if err := tc.run(); err == nil {
			t.Errorf("%s: accepted broken input", tc.name)
		}
	}
}

type steady struct{}

func (steady) At(_ forecast.Coordinate, _ time.Time) (forecast.Sample, error) {
	return forecast.Sample{RateMMPerHour: 1, Available: true}, nil
}

func (steady) ReferenceTime() time.Time { return time.Time{} }
func (steady) Provenance() []string     { return nil }
