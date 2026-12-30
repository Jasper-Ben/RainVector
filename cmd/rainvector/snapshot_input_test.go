// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// Offline comparison gets the forecast spans and source attribution from
// the payload, not from a second reader of the provider pair (ADR 0005).
func TestInstalledSnapshotAnswersWindowWithCarriedProvenance(t *testing.T) {
	payload := publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")

	var fromPayload bytes.Buffer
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

func TestOfflineEvaluationVerifiesAndReportsPayloadIdentity(t *testing.T) {
	payload := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	digest := hashOf(payload)
	wrongDigest := strings.Repeat("0", 64)
	dir := t.TempDir()
	for _, test := range []struct {
		name      string
		file      string
		wantError bool
	}{
		{name: "wrong install digest", file: "snapshot-" + wrongDigest + ".bin.zz", wantError: true},
		{name: "right install digest", file: "snapshot-" + digest + ".bin.zz"},
		{name: "wrong publisher digest", file: wrongDigest + ".bin.zz", wantError: true},
		{name: "right publisher digest", file: digest + ".bin.zz"},
		{name: "renamed payload", file: "ride.bin.zz"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(dir, test.file)
			if err := os.WriteFile(path, payload, 0o600); err != nil {
				t.Fatal(err)
			}
			flags := compareFlags{
				earliest: "2026-12-13T06:00:00Z", latest: "2026-12-13T06:05:00Z",
				now: "2026-12-13T06:00:00Z",
			}
			for _, args := range [][]string{
				{"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
					"--snapshot", path, "--depart", flags.earliest, "--now", flags.now},
				compareFromSnapshot(t, path, flags),
			} {
				var out bytes.Buffer
				err := run(args, &out)
				switch {
				case test.wantError:
					if err == nil || !strings.Contains(err.Error(), wrongDigest) || !strings.Contains(err.Error(), digest) {
						t.Errorf("%s: want an error naming both digests, got %v\n%s", args[0], err, out.String())
					}
				case err != nil:
					t.Errorf("%s refused a valid payload: %v", args[0], err)
				case !strings.Contains(out.String(), "\ndigest="+digest+"\n"):
					t.Errorf("%s does not report the payload digest:\n%s", args[0], out.String())
				}
			}
		})
	}
}

// TestProviderFilesAreNotAnEvaluationInput is the #26 cutover spelled as
// refusals: offline evaluation has one input, the snapshot payload. The
// provider's own pair is what refresh reads on its way in — it is not
// something trip or compare opens on every trip, because pairing at open
// is the second reader ADR 0005 retires.
func TestProviderFilesAreNotAnEvaluationInput(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "the old spelling",
			args: []string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
				testdata + "RAD_NL25_RAC_FM_202612130600.h5",
				"--accumulation", testdata + "RAD_NL25_RAC_RT_202612130600.h5",
				"--revisions", testdata + "domain-mask-revisions.json"},
			want: "unexpected",
		},
		{
			name: "the mask and revisions flags",
			args: []string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
				"--snapshot", publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5"),
				"--accumulation", testdata + "RAD_NL25_RAC_RT_202612130600.h5",
				"--revisions", testdata + "domain-mask-revisions.json"},
			want: "accumulation",
		},
	} {
		var stdout bytes.Buffer
		err := run(test.args, &stdout)
		if err == nil {
			t.Errorf("%s: a provider file was accepted as an evaluation input:\n%s", test.name, stdout.String())
			continue
		}
		if !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: error = %v, want it to mention %q", test.name, err, test.want)
		}
	}
}

func TestOneForecastSourcePerCommand(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{
			// An empty directory is the machine that has never refreshed: the
			// answer has to name both ways out of it, refresh into a directory
			// and a payload named directly, and it must not go looking in
			// someone's real cache for weather this command was never given.
			name: "nothing named",
			args: []string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15", "--dir", t.TempDir()},
			want: "no forecast to evaluate",
		},
		{
			name: "nothing named, comparing",
			args: []string{"compare", "--gpx", writeStraightGPX(t), "--speed", "15",
				"--earliest", "2026-12-13T06:00:00Z", "--latest", "2026-12-13T07:00:00Z", "--dir", t.TempDir()},
			want: "no forecast to evaluate",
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

// hashOf is the digest a payload is addressed by, computed here rather than by
// the code under test.
func hashOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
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
