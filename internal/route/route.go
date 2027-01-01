// SPDX-License-Identifier: MIT

// Package route turns GPX geometry into timed routes. It imports only the
// calculation core: nothing here talks to a network, a disk owner or a
// provider — GPX bytes come in, elapsed times come out.
package route

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/geo"
)

// Point is one recorded position, with the instant the file says it was
// reached. At is the zero time when the file carried no timestamp, or one too
// garbled to read as an instant; the file's own text is kept in that case, so
// a refusal can quote what was unreadable instead of guessing at the cause.
// The zero time is therefore the absence of a usable timestamp, which reads a
// file stamped at exactly the zero instant as silent — a refusal to time it
// from the clock, never an invented one.
type Point struct {
	Position forecast.Coordinate
	At       time.Time

	unreadable string
}

// Segment is one continuous segment of a GPX file: a track segment, or a
// whole planned route, which has no parts that could be disconnected. A file
// can hold many, and nothing here joins two of them — a gap between segments
// is a decision for the traveler, not a default (issue #7).
type Segment struct {
	Points []Point
}

// gpxPoint is one <trkpt> or <rtept> as the file writes it. The coordinates
// are pointers because a point without one is a broken file, not a trip
// through the Gulf of Guinea.
type gpxPoint struct {
	Lat  *float64 `xml:"lat,attr"`
	Lon  *float64 `xml:"lon,attr"`
	Time string   `xml:"time"`
}

// FromGPX reads the GPX bytes and returns every continuous segment they
// describe, in the order the file gives them: each <trkseg> of each <trk>,
// and each <rte> as a segment of its own. Segments come back side by side
// rather than joined or narrowed to one, because which of them is today's
// journey is something only the traveler knows; the caller selects one. A
// segment is reported even when it cannot be travelled — one position is not
// a journey — so the caller can show what the file holds and refuse the
// choice rather than hide it. An <trkseg> holding nothing at all is not a
// segment and is dropped.
//
// What the timing methods make of a timestamp is always an elapsed time
// measured against the first timestamp of the same segment. The instant
// itself travels in Point.At, but nothing here turns it into a time of day or
// a date: a recording made last Tuesday cannot say when tomorrow's trip
// starts.
func FromGPX(data []byte) ([]Segment, error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var (
		segments []Segment
		path     []string
	)
	// The walk ends at the document's own end rather than at the end of the
	// input, so that what follows belongs to refuseTrailingContent, which
	// refuses a stack of documents instead of importing them as one file.
	for done := false; !done; {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("route: not readable as GPX: %w", err)
		}
		switch token := token.(type) {
		case xml.StartElement:
			if len(path) == 0 && token.Name.Local != "gpx" {
				return nil, fmt.Errorf("route: the root element is %s, not gpx", token.Name.Local)
			}
			switch {
			case enters(token.Name.Local, path, "gpx", "trk", "trkseg") ||
				enters(token.Name.Local, path, "gpx", "rte"):
				segments = append(segments, Segment{})
			case enters(token.Name.Local, path, "gpx", "trk", "trkseg", "trkpt") ||
				enters(token.Name.Local, path, "gpx", "rte", "rtept"):
				point, err := readPoint(decoder, token)
				if err != nil {
					return nil, err
				}
				last := len(segments) - 1
				segments[last].Points = append(segments[last].Points, point)
				continue // readPoint consumed the element's end tag
			}
			path = append(path, token.Name.Local)
		case xml.EndElement:
			if len(path) == 0 {
				return nil, errors.New("route: an end tag with no element open")
			}
			path = path[:len(path)-1]
			done = len(path) == 0 // the document is over; whatever follows is not geometry
		}
	}
	if err := refuseTrailingContent(decoder); err != nil {
		return nil, err
	}
	kept := segments[:0]
	for _, segment := range segments {
		if len(segment.Points) > 0 {
			kept = append(kept, segment)
		}
	}
	if len(kept) == 0 {
		return nil, errors.New("route: no track segment or planned route with points in the GPX file")
	}
	return kept, nil
}

// enters reports whether the element being opened sits directly under the
// named parents, so that a <time> in the file's metadata is never a point's
// timestamp and an <extensions><trkpt> is never a position.
func enters(element string, path []string, parents ...string) bool {
	if len(path)+1 != len(parents) || element != parents[len(parents)-1] {
		return false
	}
	for i, parent := range parents[:len(parents)-1] {
		if path[i] != parent {
			return false
		}
	}
	return true
}

// readPoint reads one point element, which the caller has already matched by
// name and position in the document.
func readPoint(decoder *xml.Decoder, element xml.StartElement) (Point, error) {
	var read gpxPoint
	if err := decoder.DecodeElement(&read, &element); err != nil {
		return Point{}, fmt.Errorf("route: not readable as GPX: %w", err)
	}
	if read.Lat == nil || read.Lon == nil {
		return Point{}, errors.New("route: a track point has no lat or lon attribute")
	}
	latitude, longitude := *read.Lat, *read.Lon
	if math.IsNaN(latitude) || math.IsNaN(longitude) || math.IsInf(latitude, 0) || math.IsInf(longitude, 0) ||
		latitude < -90 || latitude > 90 || longitude < -180 || longitude > 180 {
		return Point{}, errors.New("route: a track point is not a position on earth")
	}
	point := Point{Position: forecast.Coordinate{Latitude: latitude, Longitude: longitude}}
	if read.Time == "" {
		return point, nil
	}
	at, err := parseInstant(read.Time)
	if err != nil {
		point.unreadable = read.Time
		return point, nil
	}
	point.At = at
	return point, nil
}

// parseInstant reads a GPX dateTime: RFC 3339, whose optional fractional
// seconds and UTC offsets Go accepts, plus the lowercase separators and the
// space for the T that recorders write although the schema forbids them.
func parseInstant(text string) (time.Time, error) {
	text = strings.TrimSpace(text)
	at, err := time.Parse(time.RFC3339, text)
	if err == nil {
		return at, nil
	}
	normalized := []rune(text)
	if len(normalized) > 10 && (normalized[10] == 't' || normalized[10] == ' ') {
		normalized[10] = 'T'
	}
	if len(normalized) > 0 && normalized[len(normalized)-1] == 'z' {
		normalized[len(normalized)-1] = 'Z'
	}
	return time.Parse(time.RFC3339, string(normalized))
}

// refuseTrailingContent stops concatenated GPX documents from silently
// evaluating only the first: the traveler chose one file, not a stack.
func refuseTrailingContent(decoder *xml.Decoder) error {
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("route: GPX content after the document: %w", err)
		}
		switch token := token.(type) {
		case xml.CharData:
			if len(bytes.TrimSpace(token)) > 0 {
				return errors.New("route: text after the GPX document")
			}
		case xml.Comment, xml.ProcInst:
		default:
			return errors.New("route: more than one document in the GPX file")
		}
	}
}

// Length is the segment's ground distance in metres: the very steps AtSpeed
// accumulates, so a segment of no length is one no speed moves along, however
// its positions are written — even positions whose difference a float64
// cannot see.
func (s Segment) Length() float64 {
	var travelled float64
	for i := range s.Points {
		if i > 0 {
			travelled += metresFrom(s.Points[i-1], s.Points[i])
		}
	}
	return travelled
}

// AtSpeed times the segment at a steady ground speed in km/h: every position is
// reached when the cumulative great-circle distance says so. This is the
// timing for a file whose own timestamps are missing or unusable, and the one
// a traveler chooses to plan a trip that has not happened.
func (s Segment) AtSpeed(kmh float64) (forecast.TimedRoute, error) {
	if !(kmh > 0) || math.IsInf(kmh, 0) {
		return forecast.TimedRoute{}, fmt.Errorf("route: speed %v km/h is not a positive ground speed", kmh)
	}
	metresPerSecond := kmh * 1000 / 3600
	points := make([]forecast.RoutePoint, 0, len(s.Points))
	var travelled float64
	for i, point := range s.Points {
		if i > 0 {
			travelled += metresFrom(s.Points[i-1], point)
		}
		points = append(points, forecast.RoutePoint{
			Position: point.Position,
			Offset:   time.Duration(travelled / metresPerSecond * float64(time.Second)),
		})
	}
	return timedRoute(points)
}

// AtDurations times the segment with an explicit elapsed time per leg, for
// travelers whose climbs and stops the flat-speed model would misjudge:
// durations[i] is the time from position i to position i+1.
func (s Segment) AtDurations(durations []time.Duration) (forecast.TimedRoute, error) {
	if len(durations) != len(s.Points)-1 {
		return forecast.TimedRoute{}, fmt.Errorf("route: %d durations for %d points", len(durations), len(s.Points))
	}
	points := make([]forecast.RoutePoint, 0, len(s.Points))
	var elapsed time.Duration
	for i, point := range s.Points {
		if i > 0 {
			if durations[i-1] < 0 {
				return forecast.TimedRoute{}, fmt.Errorf("route: leg %d takes negative time", i-1)
			}
			elapsed += durations[i-1]
		}
		points = append(points, forecast.RoutePoint{Position: point.Position, Offset: elapsed})
	}
	return timedRoute(points)
}

// AtRecordedTimes turns a recording's timestamps into elapsed time and nothing
// else: every offset is measured from the first timestamp of the segment, so
// the date the recording was made is dropped and cannot be reused as a
// departure (issue #7). Uneven legs and stops survive exactly as recorded,
// which is the point of the opt-in; a clock that ran backwards, a position
// that moved while no time passed, or a missing or unreadable timestamp is
// refused, because a flat guess about the minute that is missing would be
// presented as something the file said.
func (s Segment) AtRecordedTimes() (forecast.TimedRoute, error) {
	start, failure := s.recordedTimingStart()
	if failure.kind != 0 {
		return forecast.TimedRoute{}, failure.err(s)
	}
	points := make([]forecast.RoutePoint, 0, len(s.Points))
	for _, point := range s.Points {
		points = append(points, forecast.RoutePoint{Position: point.Position, Offset: point.At.Sub(start)})
	}
	return timedRoute(points)
}

// RecordedTimeUsable checks the recorded clock without allocating a timed route.
func (s Segment) RecordedTimeUsable() bool {
	_, failure := s.recordedTimingStart()
	return failure.kind == 0
}

type recordedTimingFailure struct {
	kind  uint8
	point int
}

const (
	recordedMissing uint8 = iota + 1
	recordedUnreadable
	recordedBackwards
	recordedMotionless
	recordedOverflow
	recordedTooFew
	recordedZero
)

func (failure recordedTimingFailure) err(segment Segment) error {
	switch failure.kind {
	case recordedMissing:
		return fmt.Errorf("route: point %d records no time", failure.point+1)
	case recordedUnreadable:
		return fmt.Errorf("route: point %d records %q, which is not an instant", failure.point+1, segment.Points[failure.point].unreadable)
	case recordedBackwards:
		return fmt.Errorf("route: point %d is %s before the point before it; a clock running backwards times nothing",
			failure.point+1, segment.Points[failure.point-1].At.Sub(segment.Points[failure.point].At))
	case recordedMotionless:
		return fmt.Errorf("route: point %d is %.0f m away from point %d with no time between them",
			failure.point+1, metresFrom(segment.Points[failure.point-1], segment.Points[failure.point]), failure.point)
	case recordedOverflow:
		return errors.New("route: the recorded span is wider than any travel time can be")
	case recordedTooFew:
		return fmt.Errorf("route: %d positions, need at least two", len(segment.Points))
	default:
		return errors.New("route: this segment takes no time to travel")
	}
}

func (s Segment) recordedTimingStart() (time.Time, recordedTimingFailure) {
	var start, previous time.Time
	var before Point
	for i, point := range s.Points {
		if point.At.IsZero() {
			if point.unreadable != "" {
				return time.Time{}, recordedTimingFailure{kind: recordedUnreadable, point: i}
			}
			return time.Time{}, recordedTimingFailure{kind: recordedMissing, point: i}
		}
		if i > 0 {
			if point.At.Before(previous) {
				return time.Time{}, recordedTimingFailure{kind: recordedBackwards, point: i}
			}
			if point.At.Equal(previous) && point.Position != before.Position {
				return time.Time{}, recordedTimingFailure{kind: recordedMotionless, point: i}
			}
		} else {
			start = point.At
		}
		previous, before = point.At, point
	}
	if len(s.Points) > 0 && !start.Add(previous.Sub(start)).Equal(previous) {
		return time.Time{}, recordedTimingFailure{kind: recordedOverflow}
	}
	if len(s.Points) < 2 {
		return time.Time{}, recordedTimingFailure{kind: recordedTooFew}
	}
	if previous.Sub(start) <= 0 {
		return time.Time{}, recordedTimingFailure{kind: recordedZero}
	}
	return start, recordedTimingFailure{}
}

// metresFrom is the ground covered between two recorded positions.
func metresFrom(from, to Point) float64 {
	return geo.GreatCircleMetres(from.Position.Latitude, from.Position.Longitude,
		to.Position.Latitude, to.Position.Longitude)
}

// timedRoute hands the elapsed times to the calculation core after refusing a
// segment that cannot be a journey: fewer than two positions, or a whole
// segment over in no time at all, which no forecast could tell apart from not
// travelling.
func timedRoute(points []forecast.RoutePoint) (forecast.TimedRoute, error) {
	if len(points) < 2 {
		return forecast.TimedRoute{}, fmt.Errorf("route: %d positions, need at least two", len(points))
	}
	if points[len(points)-1].Offset <= 0 {
		return forecast.TimedRoute{}, errors.New("route: this segment takes no time to travel")
	}
	return forecast.TimedRoute{Points: points}, nil
}

// SegmentDescription records the facts a traveler uses to choose a segment.
type SegmentDescription struct {
	Points        int     `json:"points"`
	Metres        float64 `json:"metres"`
	Timing        string  `json:"timing"`
	Timed         int     `json:"timed"`
	Unreadable    int     `json:"unreadable"`
	DurationNanos int64   `json:"durationNanos"`
}

// Describe states the facts behind a segment's summary without choosing wording.
func (s Segment) Describe() SegmentDescription {
	var (
		description SegmentDescription
		backwards   bool
		motionless  bool
		first       time.Time
		last        time.Time
		before      Point
	)
	description.Points = len(s.Points)
	for i, point := range s.Points {
		if i > 0 {
			description.Metres += metresFrom(s.Points[i-1], point)
		}
		if point.At.IsZero() {
			if point.unreadable != "" {
				description.Unreadable++
			}
			continue
		}
		if description.Timed > 0 {
			switch {
			case point.At.Before(last):
				backwards = true
			case point.At.Equal(last) && point.Position != before.Position:
				motionless = true
			}
		} else {
			first = point.At
		}
		description.Timed++
		last, before = point.At, point
	}
	span := last.Sub(first)
	description.DurationNanos = int64(span)
	switch {
	case backwards:
		description.Timing = "backwards"
	case motionless:
		description.Timing = "motionless"
	case description.Timed == 0 && description.Unreadable > 0:
		description.Timing = "unreadable"
	case description.Timed == 0:
		description.Timing = "none"
	case !first.Add(span).Equal(last):
		description.Timing = "overflow"
	case description.Timed < description.Points:
		description.Timing = "partial"
	default:
		description.Timing = "recorded"
	}
	return description
}

// Summary retains the command line's established segment wording.
func (s Segment) Summary() string { return s.Describe().Summary() }

// Summary renders the same facts in the command line's established wording.
func (d SegmentDescription) Summary() string {
	text := fmt.Sprintf("%d points, %.2f km", d.Points, d.Metres/1000)
	switch d.Timing {
	case "backwards":
		text += ", clock runs backwards"
	case "motionless":
		text += ", movement without elapsed time"
	case "unreadable":
		text += fmt.Sprintf(", %d unreadable timestamps", d.Unreadable)
	case "none":
		text += ", no timestamps"
	case "overflow":
		text += ", clock spans more than a travel time can hold"
	case "partial":
		text += fmt.Sprintf(", recorded %s across %d of %d points", time.Duration(d.DurationNanos), d.Timed, d.Points)
	case "recorded":
		text += fmt.Sprintf(", recorded %s", time.Duration(d.DurationNanos))
	}
	if d.Unreadable > 0 && d.Timed > 0 {
		text += fmt.Sprintf(", %d unreadable", d.Unreadable)
	}
	return text
}
