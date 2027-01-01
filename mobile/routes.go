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
type segmentDescription struct {
	route.SegmentDescription
	SpeedUsable    bool `json:"speedUsable"`
	RecordedUsable bool `json:"recordedUsable"`
}

func describeSegment(segment route.Segment) segmentDescription {
	description := segment.Describe()
	return segmentDescription{
		SegmentDescription: description,
		SpeedUsable:        description.Metres > 0,
		RecordedUsable:     segment.RecordedTimeUsable(),
	}
}

type segmentReport struct {
	// Index is the segment's 1-based position in the file, the number
	// BuildTimedRoute asks for.
	Index          int64              `json:"index"`
	Summary        string             `json:"summary"`
	Description    segmentDescription `json:"description"`
	SpeedUsable    bool               `json:"speedUsable"`
	RecordedUsable bool               `json:"recordedUsable"`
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
		recordedUsable := segment.RecordedTimeUsable()
		facts := segment.Describe()
		description := segmentDescription{
			SegmentDescription: facts,
			SpeedUsable:        facts.Metres > 0,
			RecordedUsable:     recordedUsable,
		}
		report.Segments = append(report.Segments, segmentReport{
			Index:          int64(index + 1),
			Summary:        facts.Summary(),
			Description:    description,
			SpeedUsable:    description.SpeedUsable,
			RecordedUsable: description.RecordedUsable,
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
	encoded, _, err := timeSegment(gpx, segment, speedKMH, recorded)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(encoded)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// chosenSegment returns the segment whose 1-based number the traveler
// named, and tells why there is no such segment if there is none.
func chosenSegment(gpx []byte, segment int64) (route.Segment, error) {
	if len(gpx) > maxGPXBytes {
		return route.Segment{}, fmt.Errorf("the GPX file is %d bytes, larger than the %d byte limit", len(gpx), maxGPXBytes)
	}
	segments, err := route.FromGPX(gpx)
	if err != nil {
		return route.Segment{}, err
	}
	if segment < 1 {
		return route.Segment{}, fmt.Errorf("segment %d: segments are numbered from 1", segment)
	}
	if int(segment) > len(segments) {
		return route.Segment{}, fmt.Errorf("segment %d names a segment the file does not hold: it has %d", segment, len(segments))
	}
	return segments[segment-1], nil
}

// timeSegment is BuildTimedRoute's rule in one place: the picked file, one
// chosen segment, and exactly one named clock, answered with the timed route
// it builds and the summary of the segment it was read from. Saving a route
// asks the same question — can this choice time this segment at all — so a
// save cannot accept what a timing call would refuse, and cannot state a
// segment in words different from the listing it came from (issue #7's rule,
// that nothing chooses or repairs for the traveler).
func timeSegment(gpx []byte, segment int64, speedKMH float64, recorded bool) (timedRouteJSON, route.Segment, error) {
	if speedKMH > 0 && recorded {
		return timedRouteJSON{}, route.Segment{}, fmt.Errorf("speed and recorded timings are one timing each: name one, not both")
	}
	if speedKMH <= 0 && !recorded {
		return timedRouteJSON{}, route.Segment{}, fmt.Errorf("name one timing: a speed in km/h, or recorded=true to reuse the travel times the file records")
	}
	one, err := chosenSegment(gpx, segment)
	if err != nil {
		return timedRouteJSON{}, route.Segment{}, err
	}
	var (
		timed  forecast.TimedRoute
		travel string
	)
	if recorded {
		timed, err = one.AtRecordedTimes()
		if err != nil {
			return timedRouteJSON{}, route.Segment{}, fmt.Errorf("the recorded timings cannot time this segment; time it by speed instead: %w", err)
		}
		travel = "recorded"
	} else {
		timed, err = one.AtSpeed(speedKMH)
		if err != nil {
			return timedRouteJSON{}, route.Segment{}, err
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
	return out, one, nil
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
