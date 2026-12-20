// SPDX-License-Identifier: MIT

// Command rainvector evaluates one planned trip against a locally available
// forecast snapshot. It performs no network requests: weather arrives
// through explicit refresh commands (issue #7+), and everything from GPX
// parsing to exposure metrics happens on this machine (ADR 0001).
package main

import (
	"context"
	"encoding/json"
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

type tripCmd struct {
	GPX            string        `type:"existingfile" required:"" help:"GPX track or route file."`
	Speed          float64       `required:"" help:"Average ground speed in km/h."`
	Depart         string        `default:"now" help:"Departure time as RFC 3339, or now."`
	Now            string        `default:"now" help:"Time the answer is given at, for forecast age."`
	Forecast       string        `arg:"" type:"existingfile" help:"KNMI radar_forecast HDF5 file."`
	Accumulation   string        `type:"existingfile" help:"Exact-time precipitation accumulation carrying the domain mask (ADR 0008)."`
	Revisions      string        `type:"existingfile" help:"JSON map of KNMI Open Data revision records, required with --accumulation."`
	WetThreshold   float64       `default:"0.1" help:"mm/h at or above which travel counts as wet."`
	SampleInterval time.Duration `default:"30s" help:"Midpoint integration step; split automatically at forecast interval boundaries."`
}

func (cmd *tripCmd) Run(host runContext) error {
	stdout := host.stdout
	now, err := parseTime(cmd.Now)
	if err != nil {
		return fmt.Errorf("--now: %w", err)
	}
	departure, err := parseTime(cmd.Depart)
	if err != nil {
		return fmt.Errorf("--depart: %w", err)
	}
	if cmd.SampleInterval <= 0 {
		return fmt.Errorf("--sample-interval %v is not a positive duration", cmd.SampleInterval)
	}
	if math.IsNaN(cmd.WetThreshold) || math.IsInf(cmd.WetThreshold, 0) || cmd.WetThreshold < 0 {
		return fmt.Errorf("--wet-threshold %v is not a rate", cmd.WetThreshold)
	}
	gpx, err := readLimited(cmd.GPX, maxRouteBytes)
	if err != nil {
		return err
	}
	geometry, err := route.FromGPX(gpx)
	if err != nil {
		return err
	}
	timed, err := geometry.AtSpeed(cmd.Speed)
	if err != nil {
		return err
	}

	product, err := openForecast(cmd.Forecast)
	if err != nil {
		return err
	}
	defer product.Close()
	if cmd.Accumulation == "" {
		companion, _ := product.DomainMaskFilename()
		return fmt.Errorf("%s requires its domain mask: pass --accumulation with %s (ADR 0008)", product.Source.Name, companion)
	}
	observation, err := openForecast(cmd.Accumulation)
	if err != nil {
		return err
	}
	defer observation.Close()
	if cmd.Revisions == "" {
		return fmt.Errorf("pairing requires --revisions with KNMI Open Data file records")
	}
	raw, err := readLimited(cmd.Revisions, maxRevisionsBytes)
	if err != nil {
		return err
	}
	var revisions map[string]knmi.FileRevision
	if err := json.Unmarshal(raw, &revisions); err != nil {
		return fmt.Errorf("read KNMI file revisions: %w", err)
	}
	masked, err := product.WithDomainMask(observation,
		revisions[product.Source.Name], revisions[observation.Source.Name])
	if err != nil {
		return err
	}
	grid, err := weather.KNMI(product, masked)
	if err != nil {
		return err
	}

	result, err := forecast.Evaluate(context.Background(), timed, departure, grid, forecast.Options{
		WetThresholdMMPerHour: cmd.WetThreshold,
		SampleInterval:        cmd.SampleInterval,
		Now:                   now,
	})
	if err != nil {
		return err
	}

	fmt.Fprintf(stdout, "departure=%s travel=%s\n", departure.Format(time.RFC3339), result.TotalDuration)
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
	fmt.Fprintf(stdout, "forecast reference=%s age=%s\n", result.ReferenceTime.Format(time.RFC3339), result.ForecastAge)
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

// parseTime reads an RFC 3339 instant; "now" resolves to the clock.
func parseTime(value string) (time.Time, error) {
	if value == "now" {
		return time.Now(), nil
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
		Trip tripCmd `cmd:"" help:"Evaluate one GPX route and departure against a local forecast snapshot."`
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
