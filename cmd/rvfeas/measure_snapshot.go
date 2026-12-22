// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// measureSnapshotCmd answers the half of DESIGN.md 13 that decoding a provider
// file never measured: what a published payload costs to open and to sample, on
// the code that offline evaluation actually runs (ADR 0005). Issue #24 rides it
// along with the provider-decoder measurements, so the two paths are timed on one
// machine in one session rather than in two runs that never overlapped.
//
// It reads no key, contacts no provider and needs no provider file: the payload
// is the whole input, which is what lets the same binary run it on a phone.
type measureSnapshotCmd struct {
	Payload string `arg:"" type:"existingfile" help:"A published snapshot payload, byte for byte what a cache hands out."`
}

func (cmd *measureSnapshotCmd) Run() error { return cmd.report(os.Stdout) }

// unknownRate stands for a position the sweep could not sample, so a position
// that answered zero reads differently from one that answered nothing.
const unknownRate = "-"

// report prints the measurement in two parts: what the payload is and what it
// said at every position of the sweep, which has to come out identical on every
// platform, and how long reading it took, which is the only part that differs by
// machine. The harness diffs the first before it repeats the second, because a
// device timing for bytes nobody checked is not a measurement (issue #24).
func (cmd *measureSnapshotCmd) report(out io.Writer) error {
	payload, err := readPayload(cmd.Payload)
	if err != nil {
		return err
	}

	start := time.Now()
	opened, err := snapshot.Open(payload)
	if err != nil {
		return fmt.Errorf("open %s: %w", cmd.Payload, err)
	}
	openedAt := time.Since(start)

	// The probe positions are the same nine places every run asks about, and
	// they are worked out before the sweep is timed: the sweep is meant to say
	// what reading the samples costs, not what projecting a grid costs.
	probes := probesOf(opened)
	metadata := opened.Metadata()
	cells := metadata.Grid.Rows * metadata.Grid.Columns * len(metadata.Steps)
	if _, err := fmt.Fprintf(out,
		"payload=%d sha256=%s body-sha256=%s format=%s steps=%d cells=%d grid=%dx%d reference=%s\n",
		len(payload), snapshot.PayloadDigest(payload), metadata.Body.SHA256, metadata.Format,
		len(metadata.Steps), cells, metadata.Grid.Rows, metadata.Grid.Columns,
		metadata.ReferenceTime.UTC().Format(time.RFC3339)); err != nil {
		return err
	}

	start = time.Now()
	sweeps, err := sweepSteps(opened, probes)
	swept := time.Since(start)
	if err != nil {
		return err
	}
	// What each position answered is written out after the sweep has been
	// timed: the numbers belong to the measurement, their digits do not.
	for _, one := range sweeps {
		if _, err := fmt.Fprintf(out, "%s\n", one.line()); err != nil {
			return err
		}
	}

	rss, err := peakRSSKiB()
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "open-ms=%.3f sweep-ms=%.3f peak-rss-kib=%d gomaxprocs=%d\n",
		openedAt.Seconds()*1e3, swept.Seconds()*1e3, rss, runtime.GOMAXPROCS(0))
	return err
}

// readPayload reads a whole payload, refusing one a snapshot reader could not
// bound. The bound is applied to what is actually read rather than to a size
// seen at some earlier moment, so a file replaced between the two cannot arrive
// in full where only half of it was promised (DESIGN.md 8).
func readPayload(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	payload, err := io.ReadAll(io.LimitReader(file, snapshot.MaxPayloadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(payload) > snapshot.MaxPayloadBytes {
		return nil, fmt.Errorf("%s holds more than the %d bytes a snapshot reader will bound",
			path, snapshot.MaxPayloadBytes)
	}
	return payload, nil
}

// stepSweep is what one step of the payload said at each position the sweep
// visits, in the order it visited them: the values themselves, because a count
// and a sum cannot tell two rates that traded places from two rates that stayed
// where they were.
type stepSweep struct {
	index    int
	readings []sampledRate
}

// sampledRate is one answer, kept as the number it was rather than as the text
// the evidence prints, so nothing about writing the report costs sweep time.
type sampledRate struct {
	rateMMPerHour float64
	available     bool
}

// line renders one step's evidence: how many positions were asked, how many
// answered, and every rate in the order it was read.
func (s stepSweep) line() string {
	rates := make([]string, 0, len(s.readings))
	known := 0
	for _, one := range s.readings {
		if !one.available {
			rates = append(rates, unknownRate)
			continue
		}
		known++
		rates = append(rates, strconv.FormatFloat(one.rateMMPerHour, 'g', -1, 64))
	}
	return fmt.Sprintf("step=%d samples=%d known=%d unknown=%d rates=%s",
		s.index, len(s.readings), known, len(s.readings)-known, strings.Join(rates, ":"))
}

// sweepSteps samples every step the payload carries at every probe position,
// which is the work an evaluation cannot avoid: each step it reaches has to be
// inflated and assembled once. What each step answered is reported in visit
// order, so a plane that arrived differently on two machines shows up in that
// step's own line rather than somewhere inside an aggregate.
func sweepSteps(opened *snapshot.Snapshot, probes []probe) ([]stepSweep, error) {
	steps := opened.Metadata().Steps
	sweeps := make([]stepSweep, 0, len(steps))
	for index, step := range steps {
		// The middle of a step's interval is the one instant inside it that no
		// reader can assign to a different step: the protocol hands a boundary
		// to the step whose [from, to) holds it, and a midpoint belongs to one
		// step alone.
		at := step.From.Add(step.To.Sub(step.From) / 2)
		one := stepSweep{index: index, readings: make([]sampledRate, 0, len(probes))}
		for _, where := range probes {
			sample, err := opened.At(where.position, at)
			if err != nil {
				return nil, err
			}
			one.readings = append(one.readings,
				sampledRate{rateMMPerHour: sample.RateMMPerHour, available: sample.Available})
		}
		sweeps = append(sweeps, one)
	}
	return sweeps, nil
}

// probe is one position the sweep asks about, named both as a cell, which is how
// the evidence is placed, and as a position, which is what the sampler takes.
type probe struct {
	row, column int
	position    forecast.Coordinate
}

// probesOf picks the 3×3 lattice of the payload's grid — the first, middle and
// last row crossed with the first, middle and last column — so the corners the
// domain mask excludes are read as surely as the middle it covers. The cell
// centres come from the grid itself, the same arithmetic the sampler inverts.
func probesOf(opened *snapshot.Snapshot) []probe {
	geometry, projection := opened.Weather().Geometry, opened.Projection()
	probes := make([]probe, 0, 9)
	for _, row := range lattice(geometry.Rows) {
		for _, column := range lattice(geometry.Columns) {
			east, north := geometry.CellCenter(row, column)
			latitude, longitude := projection.Inverse(east, north)
			probes = append(probes, probe{
				row: row, column: column,
				position: forecast.Coordinate{Latitude: latitude, Longitude: longitude},
			})
		}
	}
	return probes
}

// lattice picks the first, middle and last index of an axis: as many positions
// as reach a grid's corners and its middle, and no more. The sweep is there to
// exercise every step's samples, not to redraw them.
func lattice(length int) []int {
	switch {
	case length <= 1:
		return []int{0}
	case length == 2:
		return []int{0, length - 1}
	default:
		return []int{0, length / 2, length - 1}
	}
}
