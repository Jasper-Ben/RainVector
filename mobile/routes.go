// SPDX-License-Identifier: MIT

package mobile

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/route"
)

// maxGPXBytes bounds a picked file before it is parsed, the same bound the
// CLI puts on route files: a silently truncated route would evaluate a trip
// the traveler did not choose (DESIGN.md 8).
const maxGPXBytes = 32 << 20

// segmentReport is one continuous segment as the picker shows it: what the
// file says about it, and whether each of the two clocks can time it. The
// traveler selects a segment and a timing method; nothing here chooses for
// them (issue #7).
type segmentReport struct {
	// Index is the segment's 1-based position in the file, the number
	// BuildTimedRoute asks for.
	Index          int64  `json:"index"`
	Summary        string `json:"summary"`
	SpeedUsable    bool   `json:"speedUsable"`
	RecordedUsable bool   `json:"recordedUsable"`
}

// InspectGPX reports the continuous segments a GPX file holds, in the file's
// order, never joined. Each segment comes back with the summary a traveler
// chooses between and with what the two timing methods make of it: speed
// timing works for any segment that is a journey, recorded timing only for
// one whose own timestamps say so.
func InspectGPX(gpx []byte) (string, error) {
	if len(gpx) > maxGPXBytes {
		return "", fmt.Errorf("the GPX file is %d bytes, larger than the %d byte limit", len(gpx), maxGPXBytes)
	}
	segments, err := route.FromGPX(gpx)
	if err != nil {
		return "", err
	}
	report := struct {
		Segments []segmentReport `json:"segments"`
	}{Segments: make([]segmentReport, 0, len(segments))}
	for index, segment := range segments {
		_, speedErr := segment.AtSpeed(1)
		_, recordedErr := segment.AtRecordedTimes()
		report.Segments = append(report.Segments, segmentReport{
			Index:          int64(index + 1),
			Summary:        segment.Summary(),
			SpeedUsable:    speedErr == nil,
			RecordedUsable: recordedErr == nil,
		})
	}
	raw, err := json.Marshal(report)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// timedRoutePoint is one position at its elapsed time from departure, the
// shape the app hands back to EvaluateTrip. Nanoseconds, so nothing the file
// said about a fraction of a second is lost at the boundary.
type timedRoutePoint struct {
	Latitude     float64 `json:"lat"`
	Longitude    float64 `json:"lon"`
	ElapsedNanos int64   `json:"elapsedNanos"`
}

// timedRouteJSON is a timed route as data: positions on their own clock, no
// absolute departure, and a statement of whose clock it is — a model at a
// stated speed or the traveler's own recording, never a guess (issue #7).
type timedRouteJSON struct {
	Travel        string            `json:"travel"`
	SpeedKMH      float64           `json:"speedKMH,omitempty"`
	DurationNanos int64             `json:"durationNanos"`
	Points        []timedRoutePoint `json:"points"`
}

// BuildTimedRoute times one numbered segment of a GPX file. Exactly one of
// the two clocks must be named: a positive average speed, or recorded=true to
// reuse the travel times the file's own timestamps give, measured from the
// segment's first timestamp so the day it was recorded cannot return as a
// departure. A recording that cannot time its own segment is refused with
// the speed option named, never silently timed by it.
func BuildTimedRoute(gpx []byte, segment int64, speedKMH float64, recorded bool) (string, error) {
	if len(gpx) > maxGPXBytes {
		return "", fmt.Errorf("the GPX file is %d bytes, larger than the %d byte limit", len(gpx), maxGPXBytes)
	}
	if speedKMH > 0 && recorded {
		return "", fmt.Errorf("speed and recorded timings are one timing each: name one, not both")
	}
	if speedKMH <= 0 && !recorded {
		return "", fmt.Errorf("name one timing: a speed in km/h, or recorded=true to reuse the travel times the file records")
	}
	segments, err := route.FromGPX(gpx)
	if err != nil {
		return "", err
	}
	if segment < 1 {
		return "", fmt.Errorf("segment %d: segments are numbered from 1", segment)
	}
	if int(segment) > len(segments) {
		return "", fmt.Errorf("segment %d names a segment the file does not hold: it has %d", segment, len(segments))
	}
	one := segments[segment-1]
	var (
		timed  forecast.TimedRoute
		travel string
	)
	if recorded {
		timed, err = one.AtRecordedTimes()
		if err != nil {
			return "", fmt.Errorf("the recorded timings cannot time this segment; time it by speed instead: %w", err)
		}
		travel = "recorded"
	} else {
		timed, err = one.AtSpeed(speedKMH)
		if err != nil {
			return "", err
		}
		travel = "speed"
	}
	out := timedRouteJSON{Travel: travel, DurationNanos: int64(timed.Duration())}
	if !recorded {
		out.SpeedKMH = speedKMH
	}
	for _, point := range timed.Points {
		out.Points = append(out.Points, timedRoutePoint{
			Latitude:     point.Position.Latitude,
			Longitude:    point.Position.Longitude,
			ElapsedNanos: int64(point.Offset),
		})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// decodeTimedRoute reads back what BuildTimedRoute produced.
func decodeTimedRoute(raw string) (forecast.TimedRoute, string, error) {
	var encoded timedRouteJSON
	if err := json.Unmarshal([]byte(raw), &encoded); err != nil {
		return forecast.TimedRoute{}, "", fmt.Errorf("the timed route is not what this module built: %w", err)
	}
	timed := forecast.TimedRoute{Points: make([]forecast.RoutePoint, 0, len(encoded.Points))}
	for _, point := range encoded.Points {
		timed.Points = append(timed.Points, forecast.RoutePoint{
			Position: forecast.Coordinate{Latitude: point.Latitude, Longitude: point.Longitude},
			Offset:   time.Duration(point.ElapsedNanos),
		})
	}
	return timed, encoded.Travel, nil
}
