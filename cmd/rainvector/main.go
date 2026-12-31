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
	"strconv"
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
	// The answer time is what every relative time in the answer is measured from
	// as well as what ages the forecast, so the help names both jobs and the forms
	// that carry them (issue #41).
	Now string `default:"now" help:"The answer time: the instant this answer is given at, which forecast age is measured from and which every relative time here is measured from too. An RFC 3339 instant such as 2026-12-13T06:00:00Z, or now with an optional offset of whole minutes, hours and days (now+5m, now-2h, now+1d12h), where a d is exactly 24 hours."`
}

// options builds the measuring rules an answer runs under. Its answer time is
// the one reading of the clock this command took, unless --now names an instant:
// a named one then ages the forecast and anchors every relative time in the
// arguments, which is the difference between the clock and the answer time.
func (flags evaluationFlags) options(wall time.Time) (forecast.Options, error) {
	now, err := parseTime(flags.Now, wall)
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

	Depart string `default:"now" help:"When the traveler leaves. An RFC 3339 instant such as 2026-12-13T06:00:00Z, or now with an optional offset of whole minutes, hours and days (now+5m, now-2h, now+1d12h), measured from the answer time --now; a d is exactly 24 hours."`
}

func (cmd *tripCmd) Run(host runContext) error {
	stdout := host.stdout
	// One instant behind the whole answer: the answer time the traveler named,
	// or the clock when none was named. Every relative time in the arguments is
	// measured from it, so a replay against a named answer time reproduces the
	// departure rather than drifting by whatever the clock reads later.
	options, err := cmd.evaluationFlags.options(wallClock())
	if err != nil {
		return err
	}
	answer := options.Now
	departure, err := parseTime(cmd.Depart, answer)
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
		set.products.ForAnswer(answer), options)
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

// wallClock is what the answer time is when the answer names none: the one
// reading of the clock a run takes, so that every "now" in the arguments names
// this instant and an answer cannot compare a candidate two microseconds apart
// with its neighbour. Naming --now replaces it for the whole answer, which is
// what makes a replayed answer repeat (GLOSSARY "Answer time").
func wallClock() time.Time { return time.Now() }

// formatTime prints an instant with every nanosecond the input carried: an
// off-grid latest departure a fraction of a second from a grid candidate must
// not print as the same departure, and RFC 3339 accepts sub-second input.
// For a whole second it is identical to time.RFC3339.
func formatTime(at time.Time) string {
	return at.Format(time.RFC3339Nano)
}

// parseTime reads the instant a time argument names: an RFC 3339 timestamp read
// as written, or the word `now` — with or without an offset — measured from
// answer, the one instant behind the whole answer. Two arguments that both say
// `now` therefore name one moment, and an answer given against a named answer
// time reproduces the departure it printed (issue #41, GLOSSARY "Answer time").
func parseTime(value string, answer time.Time) (time.Time, error) {
	if offset, relative, err := parseRelative(value); relative {
		if err != nil {
			return time.Time{}, err
		}
		return answer.Add(offset), nil
	}
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, notATime(value)
	}
	return at, nil
}

// timeForms are the two ways a time argument accepts an instant, spelled out in
// every refusal of one, so a mistyped form sends the traveler to the grammar
// rather than to the source (issue #41).
const timeForms = "an RFC 3339 instant such as 2026-12-13T06:00:00Z, or the word now with an " +
	"optional offset of whole minutes, hours and days such as now+5m, now-2h, now+1d or " +
	"now+1d12h, where a d is exactly 24 hours"

func notATime(value string) error {
	return fmt.Errorf("%q is not a time: expected %s", value, timeForms)
}

// parseRelative reads the `now` form: the word, then an optional `+` or `-` and
// a duration, with no spaces anywhere in it. Anything else starting with these
// four letters is not a relative time and says so rather than reaching for the
// clock.
func parseRelative(value string) (time.Duration, bool, error) {
	rest, isNow := strings.CutPrefix(value, "now")
	if !isNow {
		return 0, false, nil
	}
	if rest == "" {
		return 0, true, nil
	}
	sign := time.Duration(1)
	if rest[0] != '+' && rest[0] != '-' {
		return 0, true, notATime(value)
	}
	if rest[0] == '-' {
		sign = -1
	}
	offset, err := parseOffset(rest[1:])
	if err != nil {
		return 0, true, notATime(value)
	}
	return sign * offset, true, nil
}

// parseOffset reads the length of time a relative form names: whole counts of
// minutes and hours, written the way this tool's other duration flags write them
// and without spaces, plus the day — the one unit Go's grammar has never carried.
// Nothing finer and nothing fractional: an answer samples by the minute, and half
// an hour is `30m`, half a day `12h`. A day is twenty-four hours exactly, never a
// date, so `now+1d` across a change to winter time is still twenty-four hours,
// which is why an offset moves an instant rather than a calendar (issue #41).
func parseOffset(value string) (time.Duration, error) {
	if value == "" {
		return 0, errOffset
	}
	var total time.Duration
	for value != "" {
		digits := 0
		for digits < len(value) && isDigit(value[digits]) {
			digits++
		}
		if digits == 0 {
			return 0, errOffset
		}
		number := value[:digits]
		value = value[digits:]
		unit, width := offsetUnit(value)
		if unit == "" {
			return 0, errOffset
		}
		value = value[width:]
		piece, err := offsetPiece(number, unit)
		if err != nil {
			return 0, err
		}
		if total += piece; total < 0 && piece > 0 {
			return 0, errOffset
		}
	}
	return total, nil
}

// offsetPiece weighs one whole figure against one unit. Everything but the day is
// Go's own duration read the way Go reads it, so `20m` here means what `--spacing
// 20m` means; the day is multiplied out, in whole days because a fraction of one
// is already hours. Floating-point arithmetic was the other way to write that: it
// made `1.2d` name a departure one nanosecond short of the instant `1d4h48m`
// names, which is a difference a comparison reads as a window closing before it
// opens.
func offsetPiece(number, unit string) (time.Duration, error) {
	if unit != "d" {
		piece, err := time.ParseDuration(number + unit)
		if err != nil {
			return 0, errOffset
		}
		return piece, nil
	}
	days, err := strconv.ParseInt(number, 10, 64)
	if err != nil || days > math.MaxInt64/int64(day) {
		return 0, errOffset
	}
	return time.Duration(days) * day, nil
}

// day is what the extra unit is worth: twenty-four hours, and the only unit a
// duration argument elsewhere in this tool would not itself accept.
const day = 24 * time.Hour

// offsetUnits are the units an offset is written in: minute, hour, and the day
// as the extra one. Nothing finer than a minute, because nothing in an answer is
// — a trip is sampled by the minute and candidates are spaced by the minute, so
// an offset in seconds would promise a precision the answer never had.
var offsetUnits = []string{"m", "h", "d"}

func offsetUnit(value string) (string, int) {
	for _, name := range offsetUnits {
		if strings.HasPrefix(value, name) {
			return name, len(name)
		}
	}
	return "", 0
}

func isDigit(at byte) bool { return at >= '0' && at <= '9' }

// errOffset is one refusal shared by the pieces of the offset grammar, so a
// malformed offset and a malformed time tell the traveler the same truth.
var errOffset = errors.New("not a duration")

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
