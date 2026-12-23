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
	Memory  bool   `name:"memory" help:"Also print the live heap at each stage of the sweep, which is how the peak a snapshot read reaches becomes reproducible rather than an inference (issue #26). Taking those readings costs a collection the timed sweep would never do, so the sweep-ms of such a run is not the number the harness reports."`
}

func (cmd *measureSnapshotCmd) Run() error { return cmd.report(os.Stdout) }

// unknownRate stands for a position the sweep could not sample, so a position
// that answered zero reads differently from one that answered nothing.
const unknownRate = "-"

// report prints the measurement in two parts, and a third on request: what the
// payload is and what it said at every position of the sweep, which has to come out
// identical on every platform, and how long reading it took, which is the only part
// that differs by machine. The harness diffs the first before it repeats the second,
// because a device timing for bytes nobody checked is not a measurement (issue #24).
// The third part, the live-heap curve of --memory, differs by machine too and is
// printed after the timings so that it falls outside that diff.
func (cmd *measureSnapshotCmd) report(out io.Writer) error {
	payload, err := readPayload(cmd.Payload)
	if err != nil {
		return err
	}
	curve := &heapCurve{wanted: cmd.Memory}

	start := time.Now()
	opened, err := snapshot.Open(payload)
	if err != nil {
		return fmt.Errorf("open %s: %w", cmd.Payload, err)
	}
	openedAt := time.Since(start)
	curve.note("open")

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
	sweeps, err := sweepSteps(opened, probes, func(index int) {
		curve.note(fmt.Sprintf("step-%d", index+1))
	})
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
	if _, err = fmt.Fprintf(out, "open-ms=%.3f sweep-ms=%.3f peak-rss-kib=%d gomaxprocs=%d\n",
		openedAt.Seconds()*1e3, swept.Seconds()*1e3, rss, runtime.GOMAXPROCS(0)); err != nil {
		return err
	}
	return curve.write(out)
}

// heapCurve collects what the process still holds at each stage of a measurement,
// for the one question the timings cannot answer: a payload of 0.83 MB inflates to
// a whole body, which is then assembled into the samples of every step, so how much
// is resident at the worst moment? It collects rather than prints because its
// stages fall inside the sweep — lines written there would land in the middle of the
// evidence a harness diffs between machines, and no two machines agree on a heap.
// So the curve is written after the timings line, which keeps every line before it
// the diffable evidence of issue #24 and keeps this run's own timings out of anyone's
// report.
type heapCurve struct {
	wanted bool
	stages []heapStage
}

// heapStage is one point on that curve, named for what had just happened to the
// payload. The second-to-last stage of a whole-horizon sweep is the one to read
// against the peak: its step was assembled while the planes it came from were still
// held, and the next one lets them go, so between them the horizon stood in the
// reader twice (issue #26).
type heapStage struct {
	stage     string
	mebibytes float64
}

// note takes one reading, or does nothing at all when no curve was asked for: the
// timed path must not pay a collection for numbers nobody prints. The collection is
// part of the reading — a heap count without one would report what is merely waiting
// to be collected as though it were retained.
func (c *heapCurve) note(stage string) {
	if !c.wanted {
		return
	}
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	c.stages = append(c.stages, heapStage{stage: stage, mebibytes: float64(stats.HeapAlloc) / (1 << 20)})
}

// write puts the curve below the line a reader who wants the kernel's answer already
// stands at: `peak-rss-kib` above is the high-water mark of the whole process, and
// these stages say what was resident when each part of the read finished.
func (c *heapCurve) write(out io.Writer) error {
	if !c.wanted {
		return nil
	}
	if _, err := fmt.Fprintf(out, "heap-live %d stages, MiB still held after a collection:\n", len(c.stages)); err != nil {
		return err
	}
	for _, one := range c.stages {
		if _, err := fmt.Fprintf(out, "heap stage=%s mib=%.2f\n", one.stage, one.mebibytes); err != nil {
			return err
		}
	}
	return nil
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
// step's own line rather than somewhere inside an aggregate. `afterStep`, when the
// caller gave one, is called once the step's answers are in hand, which is where
// the memory curve takes its reading — inside the timed span, because the moment it
// wants to describe is inside that span.
func sweepSteps(opened *snapshot.Snapshot, probes []probe, afterStep func(index int)) ([]stepSweep, error) {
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
		if afterStep != nil {
			afterStep(index)
		}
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
