// SPDX-License-Identifier: MIT

// Command rainvector evaluates planned trips against a locally available
// forecast snapshot. trip and compare perform no network requests; refresh
// is the one command that reaches out, and it reaches exactly one place — the
// RainVector cache the machine names, hosted or self-hosted, with no
// credential of the weather provider's anywhere in it (DESIGN.md 4.3,
// issue #52). Everything from GPX parsing to departure ranking happens on this
// machine (ADR 0001).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alecthomas/kong"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/fsutil"
	"github.com/Jasper-Ben/RainVector/internal/route"
	"github.com/Jasper-Ben/RainVector/internal/version"
)

// routeFlags locate the path a command times and evaluates. Which segment of
// the file it is, and whose clock it rides on, are the traveler's decisions
// rather than something a tool may infer: --segment picks one continuous
// segment out of a recording with gaps in it, and exactly one of --speed or
// --recorded-timings says where the travel times come from (issue #7).
type routeFlags struct {
	GPX      string   `type:"existingfile" required:"" help:"GPX track or route file."`
	Segment  *int     `help:"Which continuous segment of the file to evaluate, numbered from 1 in the file's own order; required when the file holds more than one."`
	Speed    *float64 `help:"Average ground speed in km/h, for a path whose recorded times are not used. Name this or --recorded-timings, never both."`
	Recorded bool     `name:"recorded-timings" help:"Time the trip from the timestamps recorded in the file, as elapsed time only: the date of the recording is never the departure. Name this or --speed, never both."`
}

// timedAnswer is a timed route together with what the answer has to say about
// how it was timed. A travel= that could be a model or could be someone's
// actual ride is not evidence a traveler can act on.
type timedAnswer struct {
	route  forecast.TimedRoute
	path   string
	chosen int // which segment of the file, numbered the way the refusal lists them
	total  int
	timing string
}

func (answer timedAnswer) line() string {
	return fmt.Sprintf("route=%s segment=%d/%d timing=%s",
		filepath.Base(answer.path), answer.chosen, answer.total, answer.timing)
}

// timedRoute reads the file, hands the choice of segment to the flags, and
// times the one segment that was chosen.
func (flags routeFlags) timedRoute() (timedAnswer, error) {
	switch {
	case flags.Speed != nil && flags.Recorded:
		return timedAnswer{}, errors.New("name one timing: --speed, or --recorded-timings to take the travel times from the file, not both")
	case flags.Speed == nil && !flags.Recorded:
		return timedAnswer{}, errors.New("name a timing: --speed in km/h, or --recorded-timings to reuse the travel times the file records")
	}
	gpx, err := fsutil.ReadLimited(flags.GPX, maxRouteBytes)
	if err != nil {
		return timedAnswer{}, err
	}
	segments, err := route.FromGPX(gpx)
	if err != nil {
		return timedAnswer{}, err
	}
	chosen, err := flags.pick(segments)
	if err != nil {
		return timedAnswer{}, err
	}
	answer := timedAnswer{path: flags.GPX, chosen: chosen, total: len(segments)}
	if flags.Recorded {
		timed, err := segments[chosen-1].AtRecordedTimes()
		if err != nil {
			// The file's clock is the one thing this option trusts, so a
			// broken one is refused rather than quietly replaced by a
			// steady-speed guess about the missing minutes.
			return timedAnswer{}, fmt.Errorf("%w; time it at a steady pace with --speed instead", err)
		}
		answer.route, answer.timing = timed, "recorded"
		return answer, nil
	}
	timed, err := segments[chosen-1].AtSpeed(*flags.Speed)
	if err != nil {
		return timedAnswer{}, err
	}
	answer.route, answer.timing = timed, fmt.Sprintf("speed %.1f km/h", *flags.Speed)
	return answer, nil
}

// pick returns the 1-based segment the traveler named. Naming none is a choice
// only where there is nothing to choose between; the refusal then lists the
// segments, because a count alone does not tell a commute from a GPS glitch.
func (flags routeFlags) pick(segments []route.Segment) (int, error) {
	named, chosen := false, 0
	if flags.Segment != nil {
		named, chosen = true, *flags.Segment
		if chosen < 1 {
			return 0, fmt.Errorf("--segment %d: segments are numbered from 1", chosen)
		}
	}
	switch {
	case !named && len(segments) > 1:
		listing := new(strings.Builder)
		fmt.Fprintf(listing, "%s holds %d separate continuous segments, which are not one journey; select one with --segment N:", flags.GPX, len(segments))
		for i, segment := range segments {
			fmt.Fprintf(listing, "\n  %d: %s", i+1, segment.Summary())
		}
		return 0, errors.New(listing.String())
	case !named:
		return 1, nil
	case chosen > len(segments):
		return 0, fmt.Errorf("--segment %d names a segment %s does not hold: it has %d", chosen, flags.GPX, len(segments))
	}
	return chosen, nil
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

type tripCmd struct {
	routeFlags
	evaluationFlags
	installedFlags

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
	set, err := cmd.installedFlags.open()
	if err != nil {
		return err
	}
	result, err := forecast.Evaluate(context.Background(), timed.route, departure,
		set.products.ForAnswer(options.Now), options)
	if err != nil {
		return err
	}

	fmt.Fprintf(stdout, "departure=%s travel=%s\n", formatTime(departure), result.TotalDuration)
	fmt.Fprintln(stdout, timed.line())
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
	// The aggregate verdict beside the age: with one product it is that
	// product's own verdict, and with two it names which of them went past its
	// own bound, because an answer whose newest weather is fresh can still be
	// leaning on a forecast nobody would trust on its own (#49 criterion 5).
	fmt.Fprintf(stdout, "forecast reference=%s age=%s %s\n",
		formatTime(result.ReferenceTime), result.ForecastAge, staleness(result.Products, true))
	set.printNotes(stdout)
	if len(result.Products) > 1 {
		// More than one product answered, so the headline is an aggregate and the
		// account of who spoke for which minutes has to follow it. Under one
		// product the headline already carries every figure the blocks would say.
		printProducts(stdout, result.Products, set)
	} else if only := set.only(); only != nil {
		only.printDigest(stdout)
		details := only.details()
		fmt.Fprintf(stdout, "valid=%s..%s\n", formatTime(details.ValidFrom), formatTime(details.ValidTo))
		fmt.Fprintf(stdout, "measured=%s..%s\n", formatTime(details.MeasuredFrom), formatTime(details.MeasuredTo))
		for _, line := range result.Provenance {
			fmt.Fprintf(stdout, "  %s\n", line)
		}
	}
	return nil
}

// Input size limits: the files are read whole, so they must be bounded
// before they are read (DESIGN.md 8).
const maxRouteBytes = 32 << 20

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
		Version bool       `help:"Print the version and exit."`
		Trip    tripCmd    `cmd:"" help:"Evaluate one GPX route and departure against a local forecast snapshot."`
		Compare compareCmd `cmd:"" help:"Compare candidate departures in a window against a local forecast snapshot."`
		Refresh refreshCmd `cmd:"" help:"Fetch the newest forecast from a RainVector cache, for offline evaluation."`
		Cache   cacheCmd   `cmd:"" help:"Ask a cache endpoint about itself, without refreshing anything from it."`
	}
	parser, err := kong.New(&cli,
		kong.Name("rainvector"),
		kong.Description("Offline rain exposure for planned trips."),
		kong.UsageOnError(),
	)
	if err != nil {
		return err
	}
	// --version alone names no command, which is everything this program
	// requires of it: Kong's refusal of a command-less grammar arrives as a
	// parse error after the flag itself has been read, and a version answer
	// must not wait on the command the traveler never meant to run.
	context, err := parser.Parse(args)
	if cli.Version {
		fmt.Fprintf(stdout, "rainvector %s\n", version.String())
		return nil
	}
	if err != nil {
		return err
	}
	return context.Run(runContext{stdout: stdout})
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "rainvector:", err)
		os.Exit(1)
	}
}
