// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testdata = "../../testdata/knmi/"

func TestTripEndToEnd(t *testing.T) {
	gpx := writeStraightGPX(t)
	var stdout bytes.Buffer
	err := run([]string{
		"trip",
		"--gpx", gpx,
		"--speed", "15",
		"--depart", "2026-12-13T06:00:00Z",
		"--now", "2026-12-13T06:00:00Z",
		testdata + "RAD_NL25_RAC_FM_202612130600.h5",
		"--accumulation", testdata + "RAD_NL25_RAC_RT_202612130600.h5",
		"--revisions", testdata + "domain-mask-revisions.json",
	}, &stdout)
	if err != nil {
		t.Fatalf("trip: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"departure=2026-12-13T06:00:00Z",
		"rain=", "wet=", "peak=",
		"coverage=100.0%", "complete",
		"reference=2026-12-13T06:00:00Z", "age=0s",
		"valid=2026-12-13T06:00:00Z..2026-12-13T08:00:00Z",
		"measured=2026-12-13T05:55:00Z..2026-12-13T06:00:00Z",
		"RAD_NL25_RAC_FM_202612130600.h5",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output misses %q:\n%s", want, out)
		}
	}
}

// TestTripNowAgesTheForecastWithoutMovingTheDeparture: --now is the freshness
// reference, not a departure. A traveler who replays an answer against a
// stated instant must still be asked where they are going.
func TestTripNowAgesTheForecastWithoutMovingTheDeparture(t *testing.T) {
	var stdout bytes.Buffer
	before := time.Now()
	err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--now", "2026-12-13T06:00:00Z",
		testdata + "RAD_NL25_RAC_FM_202612130600.h5",
		"--accumulation", testdata + "RAD_NL25_RAC_RT_202612130600.h5",
		"--revisions", testdata + "domain-mask-revisions.json",
	}, &stdout)
	if err != nil {
		t.Fatalf("trip: %v\n%s", err, stdout.String())
	}
	after := time.Now()
	out := stdout.String()
	first := strings.SplitN(out, "\n", 2)[0]
	if len(strings.Fields(first)) == 0 || !strings.HasPrefix(strings.Fields(first)[0], "departure=") {
		t.Fatalf("no departure on the first line:\n%s", out)
	}
	printed := strings.TrimPrefix(strings.Fields(first)[0], "departure=")
	departed, err := time.Parse(time.RFC3339Nano, printed)
	if err != nil {
		t.Fatalf("departure %q: %v", printed, err)
	}
	// The departure has to be the instant the answer was given, wherever the
	// fixture's own reference time sits: that is what --depart now means, and
	// what --now must not steal.
	if departed.Before(before.Add(-time.Second)) || departed.After(after.Add(time.Second)) {
		t.Errorf("departure %s is outside the run from %s to %s; --now moved it:\n%s",
			printed, before.UTC(), after.UTC(), out)
	}
	if !strings.Contains(out, "age=0s") {
		t.Errorf("--now stopped ageing the forecast:\n%s", out)
	}
}

// TestTripRequiresTheDomainMask: ADR 0008 has no opt-out; a forecast without
// its mask is not usable evidence, and the tool must say so instead of
// quietly reading the dry zeros outside the composite.
func TestTripRequiresTheDomainMask(t *testing.T) {
	var stdout bytes.Buffer
	err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z",
		testdata + "RAD_NL25_RAC_FM_202612130600.h5",
	}, &stdout)
	if err == nil || !strings.Contains(err.Error(), "accumulation") {
		t.Fatalf("err = %v, want a demand for the accumulation companion", err)
	}
}

// TestTripRefusesMissingRevisions keeps provenance verification off the
// table only by explicit choice — and there is no such choice.
func TestTripRefusesMissingRevisions(t *testing.T) {
	var stdout bytes.Buffer
	err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z",
		testdata + "RAD_NL25_RAC_FM_202612130600.h5",
		"--accumulation", testdata + "RAD_NL25_RAC_RT_202612130600.h5",
	}, &stdout)
	if err == nil || !strings.Contains(err.Error(), "revisions") {
		t.Fatalf("err = %v, want a demand for revision records", err)
	}
}

// TestTripReportsNoEstimateWithoutCoverage: a trip entirely outside the
// forecast's horizon must read as "no estimate", never as dry.
func TestTripReportsNoEstimateWithoutCoverage(t *testing.T) {
	var stdout bytes.Buffer
	if err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-14T06:00:00Z",
		testdata + "RAD_NL25_RAC_FM_202612130600.h5",
		"--accumulation", testdata + "RAD_NL25_RAC_RT_202612130600.h5",
		"--revisions", testdata + "domain-mask-revisions.json",
	}, &stdout); err != nil {
		t.Fatalf("trip: %v", err)
	}
	out := stdout.String()
	if !strings.Contains(out, "no-estimate") {
		t.Errorf("output has no no-estimate verdict:\n%s", out)
	}
	if strings.Contains(out, "complete") {
		t.Errorf("an uncovered trip reported as complete:\n%s", out)
	}
}

// TestTripRefusesInvalidOptions: explicit nonsense must not quietly fall
// back to defaults that change the answer.
func TestTripRefusesInvalidOptions(t *testing.T) {
	cases := [][]string{
		{"--sample-interval", "0s"},
		{"--wet-threshold", "nan"},
		{"--wet-threshold", "-1"},
		{"--wet-threshold", "+Inf"},
	}
	for _, option := range cases {
		args := []string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
			"--depart", "2026-12-13T06:00:00Z",
			testdata + "RAD_NL25_RAC_FM_202612130600.h5",
			"--accumulation", testdata + "RAD_NL25_RAC_RT_202612130600.h5",
			"--revisions", testdata + "domain-mask-revisions.json",
			option[0], option[1]}
		var stdout bytes.Buffer
		if err := run(args, &stdout); err == nil {
			t.Errorf("%v was accepted", option)
		}
	}
}

// TestTripRefusesTrailingGPX: two documents glued together are not one route.
func TestTripRefusesTrailingGPX(t *testing.T) {
	path := filepath.Join(t.TempDir(), "glued.gpx")
	if err := os.WriteFile(path, []byte(writeStraightGPXContent+writeStraightGPXContent), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	err := run([]string{"trip", "--gpx", path, "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z",
		testdata + "RAD_NL25_RAC_FM_202612130600.h5",
		"--accumulation", testdata + "RAD_NL25_RAC_RT_202612130600.h5",
		"--revisions", testdata + "domain-mask-revisions.json",
	}, &stdout)
	if err == nil || !strings.Contains(err.Error(), "more than one document") {
		t.Fatalf("err = %v, want the glued file refused", err)
	}
}

// TestRefusedPairingLeaksNoDescriptor: opening a product takes its bytes and
// gives the file back, so a command that refuses eight files in a row holds no
// descriptor from any of them. Were a decoder ever to keep a file open and read
// from it lazily again, this is where the creeping count would show up.
func TestRefusedPairingLeaksNoDescriptor(t *testing.T) {
	before := openDescriptors(t)
	for range 8 {
		var stdout bytes.Buffer
		err := run([]string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
			"--depart", "2026-12-13T06:00:00Z",
			testdata + "RAD_NL25_RAC_FM_202612130600.h5"}, &stdout)
		if err == nil || !strings.Contains(err.Error(), "accumulation") {
			t.Fatalf("err = %v, want the missing-mask refusal", err)
		}
	}
	if after := openDescriptors(t); after != before {
		t.Errorf("descriptors went from %d to %d across refusals", before, after)
	}
}

func openDescriptors(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("this system offers no /proc/self/fd: %v", err)
	}
	return len(entries)
}

// TestEvaluationPackagesNeverImportNet backs the offline promise with an
// import scan: the whole evaluation path — route, core, weather adapter,
// decoder, projection — must not reach for net/* at all.
func TestEvaluationPackagesNeverImportNet(t *testing.T) {
	directories := []string{
		".", "../../internal/route", "../../internal/forecast", "../../internal/weather",
		"../../internal/geo", "../../internal/provider/knmi",
		// A snapshot is the offline artifact a cache hands over: reading one has
		// to be as network-free as reading a provider file (issue #9).
		"../../internal/snapshot",
	}
	fset := token.NewFileSet()
	for _, dir := range directories {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
				continue
			}
			file, err := parser.ParseFile(fset, filepath.Join(dir, entry.Name()), nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, spec := range file.Imports {
				path, _ := strconv.Unquote(spec.Path.Value)
				if strings.HasPrefix(path, "net/") {
					t.Errorf("%s imports %s", entry.Name(), path)
				}
			}
		}
	}
}

const writeStraightGPXContent = `<?xml version="1.0"?>
<gpx version="1.1" creator="test">
  <trk><trkseg>
    <trkpt lat="52.10" lon="5.18"/><trkpt lat="52.10" lon="5.22"/>
  </trkseg></trk>
</gpx>`

func writeStraightGPX(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "straight.gpx")
	if err := os.WriteFile(path, []byte(writeStraightGPXContent), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
