// SPDX-License-Identifier: MIT

package route_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/route"
)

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

// TestSpeedTimingFromGPX times one degree of equator at a steady 10 m/s
// against the literal great-circle distance, so the expectation is the
// sphere's geometry, not a second copy of the implementation.
func TestSpeedTimingFromGPX(t *testing.T) {
	geometry, err := route.FromGPX([]byte(equatorGPX))
	if err != nil {
		t.Fatalf("parse GPX: %v", err)
	}
	timed, err := geometry.AtSpeed(36) // km/h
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
	geometry := route.Geometry{Points: []forecast.Coordinate{
		{Latitude: 52, Longitude: 5},
		{Latitude: 52, Longitude: 5.1},
		{Latitude: 52, Longitude: 5.1}, // same place: a stop
		{Latitude: 52, Longitude: 5.2},
	}}
	timed, err := geometry.AtDurations([]time.Duration{10 * time.Minute, 15 * time.Minute, 10 * time.Minute})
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

// TestMultiSegmentGPXRefused: a recording with a gap is not one journey.
func TestMultiSegmentGPXRefused(t *testing.T) {
	_, err := route.FromGPX([]byte(`<?xml version="1.0"?>
<gpx version="1.1" creator="test">
  <trk><trkseg>
    <trkpt lat="52" lon="5"/><trkpt lat="52" lon="5.1"/>
  </trkseg><trkseg>
    <trkpt lat="51" lon="4"/><trkpt lat="51" lon="4.1"/>
  </trkseg></trk>
</gpx>`))
	if err == nil {
		t.Fatal("two track segments were accepted as one route")
	}
}

// TestRouteInputFailures pins that broken input is an error, not a
// silently shortened or smoothed route.
func TestRouteInputFailures(t *testing.T) {
	twoPoints := route.Geometry{Points: []forecast.Coordinate{{Latitude: 52, Longitude: 5}, {Latitude: 52, Longitude: 5.1}}}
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
			_, err := route.FromGPX([]byte(`<gpx><trk><trkseg><trkpt lat="52" lon="5"/></trkseg></trk></gpx>`))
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
