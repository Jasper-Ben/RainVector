// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// TestInstalledSnapshotAnswersAsTheProviderFilesDo (issue #9): a forecast
// published as a payload and a forecast read from the provider's own pair are
// two ways of holding the same weather, so the answer must be the same weather
// twice — same reference time, same spans, same candidates — and not an answer
// that merely runs.
func TestInstalledSnapshotAnswersAsTheProviderFilesDo(t *testing.T) {
	payload := publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")

	var fromFiles, fromPayload bytes.Buffer
	if err := run(compare(t, compareFlags{
		earliest: "2026-12-13T06:00:00Z", latest: "2026-12-13T07:47:30Z",
		spacing: "15m", now: "2026-12-13T06:00:00Z",
	}), &fromFiles); err != nil {
		t.Fatalf("compare from provider files: %v\n%s", err, fromFiles.String())
	}
	if err := run(compareFromSnapshot(t, payload, compareFlags{
		earliest: "2026-12-13T06:00:00Z", latest: "2026-12-13T07:47:30Z",
		spacing: "15m", now: "2026-12-13T06:00:00Z",
	}), &fromPayload); err != nil {
		t.Fatalf("compare from a snapshot: %v\n%s", err, fromPayload.String())
	}

	out := fromPayload.String()
	for _, want := range []string{
		"candidates=9",
		"reference=2026-12-13T06:00:00Z", "age=0s", "fresh",
		"valid=2026-12-13T06:00:00Z..2026-12-13T08:00:00Z",
		"measured=2026-12-13T05:55:00Z..2026-12-13T06:00:00Z",
		"coverage=100.0%",
		"recommend departure=",
		// Attribution travels inside the payload rather than being invented by
		// whoever read it last (ADR 0001, README's provenance claim).
		"RAD_NL25_RAC_FM_202612130600.h5",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the snapshot answer misses %q:\n%s", want, out)
		}
	}
	if got := strings.Count(out, "\n  departure="); got != 9 {
		t.Errorf("the snapshot listed %d candidates, want 9:\n%s", got, out)
	}

	// The two tellings agree where agreement means something: the numbers a
	// traveller would act on, line by line.
	if a, b := wetLines(fromFiles.String()), wetLines(out); strings.Join(a, "\n") != strings.Join(b, "\n") {
		t.Errorf("the same forecast answered two ways differs:\nprovider files:\n%s\nsnapshot:\n%s",
			strings.Join(a, "\n"), strings.Join(b, "\n"))
	}
}

// TestTripAcceptsAnInstalledSnapshot covers the same input on the command that
// answers one departure rather than a window.
func TestTripAcceptsAnInstalledSnapshot(t *testing.T) {
	payload := publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	args := []string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--snapshot", payload, "--depart", "2026-12-13T06:30:00Z", "--now", "2026-12-13T06:00:00Z"}
	var stdout bytes.Buffer
	if err := run(args, &stdout); err != nil {
		t.Fatalf("trip from a snapshot: %v\n%s", err, stdout.String())
	}
	for _, want := range []string{
		"reference=2026-12-13T06:00:00Z",
		"valid=2026-12-13T06:00:00Z..2026-12-13T08:00:00Z",
		"departure=2026-12-13T06:30:00Z",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("trip misses %q:\n%s", want, stdout.String())
		}
	}
}

func TestOneForecastSourcePerCommand(t *testing.T) {
	payload := publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "provider files and a payload",
			args: []string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
				testdata + "RAD_NL25_RAC_FM_202612130600.h5",
				"--accumulation", testdata + "RAD_NL25_RAC_RT_202612130600.h5",
				"--revisions", testdata + "domain-mask-revisions.json",
				"--snapshot", payload},
			want: "one forecast source",
		},
		{
			name: "neither",
			args: []string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15"},
			want: "name a forecast",
		},
	} {
		var stdout bytes.Buffer
		err := run(test.args, &stdout)
		if err == nil {
			t.Errorf("%s: asked nothing and refused nothing:\n%s", test.name, stdout.String())
			continue
		}
		if !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: error = %v, want it to say %q", test.name, err, test.want)
		}
	}
}

// publishedPair writes what a cache would have published for one KNMI pair, so
// the CLI is tested against a real payload and not an invented one.
func publishedPair(t *testing.T, forecastName, accumulationName string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), snapshot.Format+".bin.zz")
	if err := os.WriteFile(path, payloadOfPair(t, forecastName, accumulationName), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// payloadOfPair encodes one KNMI pair into the payload a cache would publish.
func payloadOfPair(t *testing.T, forecastName, accumulationName string) []byte {
	t.Helper()
	normalized := normalizedOfPair(t, forecastName, accumulationName)
	payload, err := snapshot.Encode(normalized)
	if err != nil {
		t.Fatalf("encode the pair: %v", err)
	}
	return payload
}

// normalizedOfPair is what a cache ingestion would hold before writing it down:
// one pair, paired and normalized, with nothing added.
func normalizedOfPair(t *testing.T, forecastName, accumulationName string) *snapshot.Forecast {
	t.Helper()
	name := func(one string) string { return filepath.Join(testdata, one) }
	product, err := knmi.Open(name(forecastName))
	if err != nil {
		t.Fatalf("open the forecast fixture: %v", err)
	}
	observation, err := knmi.Open(name(accumulationName))
	if err != nil {
		t.Fatalf("open the accumulation fixture: %v", err)
	}
	raw, err := os.ReadFile(name("domain-mask-revisions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var revisions map[string]knmi.FileRevision
	if err := json.Unmarshal(raw, &revisions); err != nil {
		t.Fatal(err)
	}
	masked, err := product.WithDomainMask(observation,
		revisions[product.Source.Name], revisions[observation.Source.Name])
	if err != nil {
		t.Fatalf("pair the fixtures: %v", err)
	}
	normalized, err := snapshot.KNMI(product, masked)
	if err != nil {
		t.Fatalf("normalize the pair: %v", err)
	}
	return normalized
}

func compareFromSnapshot(t *testing.T, payload string, flags compareFlags) []string {
	t.Helper()
	args := []string{"compare", "--gpx", writeStraightGPX(t), "--speed", "15", "--snapshot", payload}
	return append(args, compareArguments(flags)...)
}

// wetLines are the parts of an answer that state weather rather than bookkeeping:
// a comparison that disagrees about any of them disagrees about the trip.
func wetLines(answer string) []string {
	var kept []string
	for _, line := range strings.Split(answer, "\n") {
		if strings.HasPrefix(line, "  departure=") || strings.HasPrefix(line, "recommend ") ||
			strings.HasPrefix(line, "valid=") || strings.HasPrefix(line, "reference=") {
			kept = append(kept, line)
		}
	}
	return kept
}
