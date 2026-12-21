// SPDX-License-Identifier: MIT

// Package weather samples decoded forecast grids for the calculation core.
// It is an adapter: it imports the provider decoders and the core, never
// the network, and it turns stored accumulation depths into the
// interval-aware rates the core integrates.
package weather

import (
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/geo"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
)

// Units says what a step's Calibration decodes to.
type Units uint8

const (
	// AccumulatedMM decodes an accumulation depth in millimetres over the step
	// interval, which is what a provider's precipitation raster stores.
	AccumulatedMM Units = iota
	// IntervalRateMMPerHour decodes the interval-average rate the step already
	// describes, which is what a normalized snapshot stores: dividing it by the
	// interval again would report rain an hour away from where it falls.
	IntervalRateMMPerHour
)

// Step is one interval of the grid: a raster of samples read through Values,
// calibrated to one of the units above, and the half-open interval they
// describe.
type Step struct {
	From        time.Time
	To          time.Time
	Units       Units
	Calibration knmi.Calibration
	Values      func() ([]uint16, error)
}

// Grid samples a regular grid of steps. A Grid is safe for one evaluation at
// a time. A raster is read through its step's Values once and then kept, while
// the cache has room for it: a departure comparison revisits the same steps for
// every candidate, and re-decoding costs about 4 ms per raster, which is what
// turned a 61-candidate comparison into six seconds. The verified product's 25
// steps of 765x700 samples, 25.5 MiB, fit; past the limit below a step is
// decoded again on each visit instead, the behaviour before comparisons made
// the repeat cost visible.
//
// Spatial weights are bilinear between cell centers. A masked, missing or
// off-grid neighbour with positive weight makes the whole sample unknown:
// within a valid snapshot such a sample cannot be called covered
// (docs/feasibility/knmi-domain-mask.md), so a trip touching the edge of
// the measured domain reports partial coverage, not a smoothed-over edge.
// A neighbour at exactly zero weight — a position dead-centre in a known
// cell — does not count.
type Grid struct {
	Geometry   knmi.Geometry
	Projection *geo.PolarStereographic
	Steps      []Step
	Reference  time.Time
	Sources    []string

	// decoded holds each step's samples once read, indexed like Steps;
	// cachedBytes counts what they occupy so the total stays bounded by the
	// limit below rather than by whatever a file declares its grid to be.
	decoded     [][]uint16
	cachedBytes int
}

// maxCachedBytes bounds what a Grid retains. The verified KNMI product needs
// 25.5 MiB of samples for its 25 steps of 765x700 cells, which fits with room
// to spare; a file claiming a far larger grid than it is cannot push the
// process past this ceiling by being read. Past the limit a step is decoded
// again on each visit, which is what the adapter did before a departure
// comparison made the repeat cost visible.
const maxCachedBytes = 48 << 20

func (g *Grid) At(position forecast.Coordinate, at time.Time) (forecast.Sample, error) {
	index := g.stepAt(at)
	if index < 0 {
		// Outside every step: still name the adjacent interval so the
		// core can split a trip exactly at the horizon boundary instead
		// of smearing the last step's covered seconds into the unknown.
		if len(g.Steps) > 0 && !at.Before(g.Steps[len(g.Steps)-1].To) {
			return forecast.Sample{IntervalFrom: g.Steps[len(g.Steps)-1].To, IntervalTo: farTime}, nil
		}
		if len(g.Steps) > 0 {
			return forecast.Sample{IntervalFrom: time.Time{}, IntervalTo: g.Steps[0].From}, nil
		}
		return forecast.Sample{}, nil
	}
	step := &g.Steps[index]
	if g.decoded == nil {
		g.decoded = make([][]uint16, len(g.Steps))
	}
	cells := g.decoded[index]
	if cells == nil {
		read, err := step.Values()
		if err != nil {
			return forecast.Sample{}, err
		}
		cells = read
		if size := len(read) * 2; g.cachedBytes+size <= maxCachedBytes {
			g.decoded[index], g.cachedBytes = read, g.cachedBytes+size
		}
	}

	east, north := g.Projection.Forward(position.Latitude, position.Longitude)
	row, column := g.Geometry.Position(east, north)
	rowLow, rowHigh, rowWeights := weights(row)
	columnLow, columnHigh, columnWeights := weights(column)

	var weight, depth float64
	unknownNeighbour := false
	for _, r := range [2]int{rowLow, rowHigh} {
		for _, c := range [2]int{columnLow, columnHigh} {
			w := rowWeights[r] * columnWeights[c]
			if w == 0 {
				continue
			}
			if r < 0 || r >= g.Geometry.Rows || c < 0 || c >= g.Geometry.Columns {
				unknownNeighbour = true
				continue
			}
			mm, state := step.Calibration.DecodeRaw(cells[r*g.Geometry.Columns+c])
			if state != knmi.Known {
				unknownNeighbour = true
				continue
			}
			weight += w
			depth += w * mm
		}
	}
	if unknownNeighbour || weight == 0 {
		return forecast.Sample{IntervalFrom: step.From, IntervalTo: step.To}, nil
	}
	// Accumulation depth over the step becomes a rate: this is the whole
	// point of interval-aware sampling for accumulated products. A snapshot
	// already states rates, so it is not divided by its interval a second time.
	rate := depth / weight
	if step.Units != IntervalRateMMPerHour {
		rate *= 3600.0 / step.To.Sub(step.From).Seconds()
	}
	return forecast.Sample{
		RateMMPerHour: rate,
		Available:     true,
		IntervalFrom:  step.From,
		IntervalTo:    step.To,
	}, nil
}

// ReferenceTime and Provenance locate the numbers: age is measured from the
// provider's reference time, never from when the file reached the disk.
func (g *Grid) ReferenceTime() time.Time { return g.Reference }
func (g *Grid) Provenance() []string     { return g.Sources }

// stepAt finds the step whose half-open interval contains at.
func (g *Grid) stepAt(at time.Time) int {
	low, high := 0, len(g.Steps)-1
	for low <= high {
		middle := (low + high) / 2
		switch step := &g.Steps[middle]; {
		case at.Before(step.From):
			high = middle - 1
		case !at.Before(step.To):
			low = middle + 1
		default:
			return middle
		}
	}
	return -1
}

// weights splits a fractional cell-center coordinate into its two nearest
// centres and their linear weights. A position within a few centimetres of
// a centre reads that cell alone: projection round-off of a hair should
// not move half the weight of a "right on this cell" point to a neighbour,
// least of all across a mask boundary.
func weights(coordinate float64) (int, int, map[int]float64) {
	nearest := floorHalf(coordinate)
	second, first, secondWeight := nearest+1, nearest, 0.0
	d := coordinate - float64(nearest)
	if d < 0 && d > -centreSnap {
		d = 0
	} else if d > 0 && d < centreSnap {
		d = 0
	}
	if d < 0 {
		second, first, secondWeight = nearest-1, nearest, -d
	} else {
		secondWeight = d
	}
	return first, second, map[int]float64{first: 1 - secondWeight, second: secondWeight}
}

func floorHalf(x float64) int {
	n := int(x)
	if x < float64(n) {
		n--
	}
	if x-float64(n) >= 0.5 {
		n++
	}
	return n
}

// farTime bounds the "everything before the first step" and "everything
// after the last step" intervals reported to the core's splitter.
var farTime = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)

// centreSnap, in cells of 25 m, is well under any real positioning
// tolerance and well over double round-off at grid scale.
const centreSnap = 1e-6

var _ forecast.Forecast = (*Grid)(nil)
