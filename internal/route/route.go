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
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/geo"
)

// Geometry is the ordered path, without any timing.
type Geometry struct {
	Points []forecast.Coordinate
}

// gpxDocument is the subset of GPX 1.0/1.1 this slice reads: one track or
// one route. Recorded <time> values are parsed but deliberately unused:
// reusing another day's timings needs an explicit opt-in, tracked as its own
// ticket (#6), so silence here can never invent tomorrow's departure.
type gpxDocument struct {
	XMLName xml.Name `xml:"gpx"`
	Tracks  []struct {
		XMLName  xml.Name `xml:"trk"`
		Segments []struct {
			XMLName xml.Name   `xml:"trkseg"`
			Points  []gpxPoint `xml:"trkpt"`
		} `xml:"trkseg"`
	} `xml:"trk"`
	Routes []struct {
		XMLName xml.Name   `xml:"rte"`
		Points  []gpxPoint `xml:"rtept"`
	} `xml:"rte"`
}

// gpxPoint reads the attributes as pointers: a point without lat or lon is
// a broken file, not a trip through the Gulf of Guinea.
type gpxPoint struct {
	Lat *float64 `xml:"lat,attr"`
	Lon *float64 `xml:"lon,attr"`
}

// FromGPX reads track or route geometry from GPX bytes. A file holding more
// than one track segment is refused: joining unrelated segments is a
// decision for the traveler, not a default (issue #6 gives the choice).
func FromGPX(data []byte) (Geometry, error) {
	var doc gpxDocument
	decoder := xml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&doc); err != nil {
		return Geometry{}, fmt.Errorf("route: not readable as GPX: %w", err)
	}
	if err := refuseTrailingContent(decoder); err != nil {
		return Geometry{}, err
	}
	var points []forecast.Coordinate
	switch segments := countSegments(&doc); {
	case segments > 1:
		return Geometry{}, fmt.Errorf("route: %d separate track segments in one file; select one continuous segment", segments)
	case segments == 1 && len(doc.Routes) == 0:
		for _, track := range doc.Tracks {
			for _, segment := range track.Segments {
				p, err := appendPoints(points, segment.Points)
				if err != nil {
					return Geometry{}, err
				}
				points = p
			}
		}
	case segments == 0 && len(doc.Routes) == 1:
		p, err := appendPoints(points, doc.Routes[0].Points)
		if err != nil {
			return Geometry{}, err
		}
		points = p
	case segments == 0 && len(doc.Routes) > 1:
		return Geometry{}, errors.New("route: more than one planned route in one file; select one")
	default:
		return Geometry{}, errors.New("route: no track or route in the GPX file")
	}
	if len(points) < 2 {
		return Geometry{}, fmt.Errorf("route: %d track points, need at least two", len(points))
	}
	return Geometry{Points: points}, nil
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

func appendPoints(points []forecast.Coordinate, found []gpxPoint) ([]forecast.Coordinate, error) {
	for _, point := range found {
		if point.Lat == nil || point.Lon == nil {
			return nil, errors.New("route: a track point has no lat or lon attribute")
		}
		if math.IsNaN(*point.Lat) || math.IsNaN(*point.Lon) || math.IsInf(*point.Lat, 0) || math.IsInf(*point.Lon, 0) ||
			*point.Lat < -90 || *point.Lat > 90 || *point.Lon < -180 || *point.Lon > 180 {
			return nil, errors.New("route: a track point is not a position on earth")
		}
		points = append(points, forecast.Coordinate{Latitude: *point.Lat, Longitude: *point.Lon})
	}
	return points, nil
}

func countSegments(doc *gpxDocument) int {
	var count int
	for _, track := range doc.Tracks {
		count += len(track.Segments)
	}
	return count
}

// AtSpeed times the geometry at a steady ground speed in km/h: every vertex
// is reached when the cumulative great-circle distance says so.
func (g Geometry) AtSpeed(kmh float64) (forecast.TimedRoute, error) {
	if !(kmh > 0) || math.IsInf(kmh, 0) {
		return forecast.TimedRoute{}, fmt.Errorf("route: speed %v km/h is not a positive ground speed", kmh)
	}
	metresPerSecond := kmh * 1000 / 3600
	route := forecast.TimedRoute{Points: make([]forecast.RoutePoint, 0, len(g.Points))}
	var travelled float64
	for i, point := range g.Points {
		if i > 0 {
			previous := g.Points[i-1]
			travelled += geo.GreatCircleMetres(previous.Latitude, previous.Longitude, point.Latitude, point.Longitude)
		}
		route.Points = append(route.Points, forecast.RoutePoint{
			Position: point,
			Offset:   time.Duration(travelled / metresPerSecond * float64(time.Second)),
		})
	}
	return route, nil
}

// AtDurations times the geometry with an explicit elapsed time per segment,
// for travelers whose climbs and stops the flat-speed model would misjudge:
// durations[i] is the time from point i to point i+1.
func (g Geometry) AtDurations(durations []time.Duration) (forecast.TimedRoute, error) {
	if len(durations) != len(g.Points)-1 {
		return forecast.TimedRoute{}, fmt.Errorf("route: %d durations for %d points", len(durations), len(g.Points))
	}
	timed := forecast.TimedRoute{Points: make([]forecast.RoutePoint, 0, len(g.Points))}
	var elapsed time.Duration
	for i, point := range g.Points {
		if i > 0 {
			if durations[i-1] < 0 {
				return forecast.TimedRoute{}, fmt.Errorf("route: segment %d takes negative time", i-1)
			}
			elapsed += durations[i-1]
		}
		timed.Points = append(timed.Points, forecast.RoutePoint{Position: point, Offset: elapsed})
	}
	return timed, nil
}
