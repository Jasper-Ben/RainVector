// SPDX-License-Identifier: MIT

// Command rainvector evaluates planned trips against a locally available
// forecast snapshot. It performs no network requests: weather arrives
// through explicit refresh commands (issue #7+), and everything from GPX
// parsing to departure ranking happens on this machine (ADR 0001).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"time"

	"github.com/alecthomas/kong"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/route"
	"github.com/Jasper-Ben/RainVector/internal/weather"
)

// routeFlags locate the path a command times and evaluates.
type routeFlags struct {
	GPX   string  `type:"existingfile" required:"" help:"GPX track or route file."`
	Speed float64 `required:"" help:"Average ground speed in km/h."`
}

// timedRoute reads the geometry whole and times it at a steady speed.
func (flags routeFlags) timedRoute() (forecast.TimedRoute, error) {
	gpx, err := readLimited(flags.GPX, maxRouteBytes)
	if err != nil {
		return forecast.TimedRoute{}, err
	}
	geometry, err := route.FromGPX(gpx)
	if err != nil {
		return forecast.TimedRoute{}, err
	}
	return geometry.AtSpeed(flags.Speed)
}

// evaluationFlags are the measuring rules. They are shared because a
// comparison that ranked candidates measured under different rules would be
// ranking arithmetic, not weather.
type evaluationFlags struct {
	WetThreshold   float64       `default:"0.1" help:"mm/h at or above which travel counts as wet."`
	SampleInterval time.Duration `default:"30s" help:"Midpoint integration step; split automatically at forecast interval boundaries."`
	Now            string        `default:"now" help:"Time the answer is given at, for forecast age."`
}

func (flags evaluationFlags) options(answer time.Time) (forecast.Options, error) {
	now, err := parseTime(flags.Now, answer)
	if err != nil {
		return forecast.Options{}, fmt.Errorf("--now: %w", err)
	}
	if flags.SampleInterval <= 0 {
		return forecast.Options{}, fmt.Errorf("--sample-interval %v is not a positive duration", flags.SampleInterval)
	}
	if math.IsNaN(flags.WetThreshold) || math.IsInf(flags.WetThreshold, 0) || flags.WetThreshold < 0 {
		return forecast.Options{}, fmt.Errorf("--wet-threshold %v is not a rate", flags.WetThreshold)
	}
	return forecast.Options{
		WetThresholdMMPerHour: flags.WetThreshold,
		SampleInterval:        flags.SampleInterval,
		Now:                   now,
	}, nil
}

// snapshotFlags name the files of one forecast. Nothing here fetches
// anything: the files are already on this machine, placed there by an
// explicit refresh (issue #7+).
type snapshotFlags struct {
	Forecast     string `arg:"" type:"existingfile" help:"KNMI radar_forecast HDF5 file."`
	Accumulation string `type:"existingfile" help:"Exact-time precipitation accumulation carrying the domain mask (ADR 0008)."`
	Revisions    string `type:"existingfile" help:"JSON map of KNMI Open Data revision records, required with --accumulation."`
}

// snapshot is a forecast decoded once and then only read. Every candidate of
// a comparison reads this one object, so a refresh cannot move the basis of
// comparison partway through (DESIGN.md 6.4).
type snapshot struct {
	grid        *weather.Grid
	product     *knmi.File
	observation *knmi.File
}

// open decodes the forecast and the mask it must be paired with. Ownership of
// both files passes to the returned snapshot; every path that gives up closes
// what it already opened, so a refused pairing leaks no descriptor.
func (flags snapshotFlags) open() (*snapshot, error) {
	product, err := openForecast(flags.Forecast)
	if err != nil {
		return nil, err
	}
	ownProduct := true // until the snapshot takes it over
	defer func() {
		if ownProduct {
			product.Close()
		}
	}()
	if flags.Accumulation == "" {
		companion, _ := product.DomainMaskFilename()
		return nil, fmt.Errorf("%s requires its domain mask: pass --accumulation with %s (ADR 0008)", product.Source.Name, companion)
	}
	observation, err := openForecast(flags.Accumulation)
	if err != nil {
		return nil, err
	}
	ownObservation := true // until the snapshot takes it over
	defer func() {
		if ownObservation {
			observation.Close()
		}
	}()
	if flags.Revisions == "" {
		return nil, errors.New("pairing requires --revisions with KNMI Open Data file records")
	}
	raw, err := readLimited(flags.Revisions, maxRevisionsBytes)
	if err != nil {
		return nil, err
	}
	var revisions map[string]knmi.FileRevision
	if err := json.Unmarshal(raw, &revisions); err != nil {
		return nil, fmt.Errorf("read KNMI file revisions: %w", err)
	}
	masked, err := product.WithDomainMask(observation,
		revisions[product.Source.Name], revisions[observation.Source.Name])
	if err != nil {
		return nil, err
	}
	grid, err := weather.KNMI(product, masked)
	if err != nil {
		return nil, err
	}
	ownProduct, ownObservation = false, false
	return &snapshot{grid: grid, product: product, observation: observation}, nil
}

func (s *snapshot) Close() error {
	first := s.product.Close()
	second := s.observation.Close()
	return errors.Join(first, second)
}

// validity is the span of predictions in the snapshot, which the answer
// reports next to the age: a candidate departure whose trip runs past the end
// of it is not dry out there, it is uncovered. It starts at the reference time
// and not at the first step, because the first step of reference time T holds
// the observed 5 minutes before T — real rain, already fallen, and not a
// prediction (knmi.StepInterval).
func (s *snapshot) validity() (from, to time.Time) {
	return s.grid.Reference, s.grid.Steps[len(s.grid.Steps)-1].To
}

type tripCmd struct {
	routeFlags
	evaluationFlags
	snapshotFlags

	Depart string `default:"now" help:"Departure time as RFC 3339, or now."`
}

func (cmd *tripCmd) Run(host runContext) error {
	stdout := host.stdout
	wall := wallClock()
	options, err := cmd.evaluationFlags.options(wall)
	if err != nil {
		return err
	}
	departure, err := parseTime(cmd.Depart, wall)
	if err != nil {
		return fmt.Errorf("--depart: %w", err)
	}
	timed, err := cmd.routeFlags.timedRoute()
	if err != nil {
		return err
	}
	snap, err := cmd.snapshotFlags.open()
	if err != nil {
		return err
	}
	defer snap.Close()

	result, err := forecast.Evaluate(context.Background(), timed, departure, snap.grid, options)
	if err != nil {
		return err
	}

	fmt.Fprintf(stdout, "departure=%s travel=%s\n", formatTime(departure), result.TotalDuration)
	switch {
	case !result.Estimate:
		fmt.Fprintf(stdout, "no-estimate coverage=0.0%% covered=0s total=%s\n  the forecast gives no rate anywhere on this trip; that is not evidence of a dry ride\n", result.TotalDuration)
	case result.Complete:
		fmt.Fprintf(stdout, "rain=%.2fmm wet=%s peak=%.1fmm/h\ncoverage=100.0%% covered=%s total=%s complete\n",
			result.RainMM, result.WetDuration, result.PeakRateMMPerHour, result.CoveredDuration, result.TotalDuration)
	default:
		coverage := float64(result.CoveredDuration) / float64(result.TotalDuration) * 100
		fmt.Fprintf(stdout, "rain=%.2fmm wet=%s peak=%.1fmm/h\ncoverage=%.1f%% covered=%s total=%s partial: every metric describes the covered portion only\n",
			result.RainMM, result.WetDuration, result.PeakRateMMPerHour, coverage, result.CoveredDuration, result.TotalDuration)
	}
	fmt.Fprintf(stdout, "forecast reference=%s age=%s\n", formatTime(result.ReferenceTime), result.ForecastAge)
	for _, line := range result.Provenance {
		fmt.Fprintf(stdout, "  %s\n", line)
	}
	return nil
}

// Input size limits: the files are read whole, so they must be bounded
// before they are read (DESIGN.md 8).
const (
	maxRouteBytes     = 32 << 20
	maxRevisionsBytes = 1 << 20
)

// readLimited reads a file whole or refuses it for being oversized; a
// silently truncated route or revision record would corrupt the answer.
func readLimited(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than the %d byte limit", path, limit)
	}
	return data, nil
}

// wallClock is the one reading of the clock behind an answer: every "now" in
// the arguments — a departure, a window endpoint — names this instant, so an
// answer cannot compare a candidate two microseconds apart with its neighbour.
// --now does not move it; that flag says what to measure the forecast age
// against, which is a different question from when the traveler leaves.
func wallClock() time.Time { return time.Now() }

// formatTime prints an instant with every nanosecond the input carried: an
// off-grid latest departure a fraction of a second from a grid candidate must
// not print as the same departure, and RFC 3339 accepts sub-second input.
// For a whole second it is identical to time.RFC3339.
func formatTime(at time.Time) string {
	return at.Format(time.RFC3339Nano)
}

// parseTime reads an RFC 3339 instant; "now" resolves to the given clock.
func parseTime(value string, now time.Time) (time.Time, error) {
	if value == "now" {
		return now, nil
	}
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is not an RFC 3339 time", value)
	}
	return at, nil
}

// runContext carries the host's stdout to commands: Kong binds it by its
// concrete type, keeping main() honest about where output goes.
type runContext struct{ stdout io.Writer }

// run wires argv through Kong to the command, with stdout injected so the
// whole tool is testable without touching os.Stdout or the exit code.
func run(args []string, stdout io.Writer) error {
	var cli struct {
		Trip    tripCmd    `cmd:"" help:"Evaluate one GPX route and departure against a local forecast snapshot."`
		Compare compareCmd `cmd:"" help:"Compare candidate departures in a window against one local forecast snapshot."`
	}
	parser, err := kong.New(&cli,
		kong.Name("rainvector"),
		kong.Description("Offline rain exposure for planned trips."),
		kong.UsageOnError(),
	)
	if err != nil {
		return err
	}
	context, err := parser.Parse(args)
	if err != nil {
		return err
	}
	return context.Run(runContext{stdout: stdout})
}

// maxForecastBytes bounds an HDF5 file before its bytes are decoded and
// hashed: real KNMI radar files are well under a megabyte, so anything
// past the limit is a wrong file, not a forecast.
const maxForecastBytes = 64 << 20

func openForecast(path string) (*knmi.File, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxForecastBytes {
		return nil, fmt.Errorf("%s is %d bytes, far beyond any KNMI radar file; refusing to decode it", path, info.Size())
	}
	return knmi.Open(path)
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "rainvector:", err)
		os.Exit(1)
	}
}
