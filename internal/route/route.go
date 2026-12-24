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
	points := make([]forecast.RoutePoint, 0, len(s.Points))
	var start, previous time.Time
	var before Point
	for i, point := range s.Points {
		if point.At.IsZero() {
			if point.unreadable != "" {
				return forecast.TimedRoute{}, fmt.Errorf("route: point %d records %q, which is not an instant", i+1, point.unreadable)
			}
			return forecast.TimedRoute{}, fmt.Errorf("route: point %d records no time", i+1)
		}
		if i > 0 {
			if point.At.Before(previous) {
				return forecast.TimedRoute{}, fmt.Errorf("route: point %d is %s before the point before it; a clock running backwards times nothing",
					i+1, previous.Sub(point.At))
			}
			if point.At.Equal(previous) && point.Position != before.Position {
				return forecast.TimedRoute{}, fmt.Errorf("route: point %d is %.0f m away from point %d with no time between them",
					i+1, metresFrom(before, point), i)
			}
		}
		if i == 0 {
			start = point.At
		}
		previous, before = point.At, point
		points = append(points, forecast.RoutePoint{Position: point.Position, Offset: point.At.Sub(start)})
	}
	// Elapsed time saturates rather than failing, so a recording spanning more
	// than the ~292 years a Duration holds would answer with a trip that ends
	// earlier than it was recorded. Adding the span back must give the last
	// timestamp; when it does not, the span says nothing about the trip.
	if last := len(points) - 1; last >= 0 && !start.Add(points[last].Offset).Equal(s.Points[last].At) {
		return forecast.TimedRoute{}, errors.New("route: the recorded span is wider than any travel time can be")
	}
	return timedRoute(points)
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

// Summary describes a segment in the terms a traveler chooses between: how
// many positions, how far, and what the recording says about the clock. It is
// for showing the choices a file offers, not for computing anything, which is
// why an unreadable timestamp is reported as one rather than as no timestamp:
// the traveler choosing between segments cannot be told the file was silent
// when it only mumbled.
func (s Segment) Summary() string {
	var (
		metres     float64
		timed      int
		unreadable int
		backwards  bool
		motionless bool
		first      time.Time
		last       time.Time
		before     Point
	)
	for i, point := range s.Points {
		if i > 0 {
			metres += metresFrom(s.Points[i-1], point)
		}
		if point.At.IsZero() {
			if point.unreadable != "" {
				unreadable++
			}
			continue
		}
		if timed > 0 {
			switch {
			case point.At.Before(last):
				backwards = true
			case point.At.Equal(last) && point.Position != before.Position:
				motionless = true
			}
		} else {
			first = point.At
		}
		timed++
		last, before = point.At, point
	}
	text := fmt.Sprintf("%d points, %.2f km", len(s.Points), metres/1000)
	// The span is the difference the timing would take, saturating rather than
	// overflowing. Anything the timing would refuse — a clock that went
	// backwards, a position that moved while the clock stood still, a span no
	// travel time can hold — is named rather than shown as a duration, because
	// the listing is a promise that the choice it offers works.
	span := last.Sub(first)
	switch {
	case backwards:
		text += ", clock runs backwards"
	case motionless:
		text += ", movement without elapsed time"
	case timed == 0:
		if unreadable > 0 {
			text += fmt.Sprintf(", %d unreadable timestamps", unreadable)
		} else {
			text += ", no timestamps"
		}
	case !first.Add(span).Equal(last):
		text += ", clock spans more than a travel time can hold"
	case timed < len(s.Points):
		text += fmt.Sprintf(", recorded %s across %d of %d points", span, timed, len(s.Points))
	default:
		text += fmt.Sprintf(", recorded %s", span)
	}
	// A broken clock does not explain away the timestamps that could not be
	// read: a file that mumbled and a file that stayed silent would otherwise
	// print alike, and only one of them can be fixed by a recorder update.
	if unreadable > 0 && timed > 0 {
		text += fmt.Sprintf(", %d unreadable", unreadable)
	}
	return text
}
