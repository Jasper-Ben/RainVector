// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
)

// The installed-snapshot half of issue #40: after one explicit refresh, trip and
// compare answer from the directory they are working in with no payload named,
// and the answer states which payload and which install record it stands on.
// Every case here goes through the same seam the rest of the command-line suite
// drives — arguments in, standard output out, one call — and no case reaches the
// network: the caches the refreshes talk to are closed before the answers run.

// TestTripAndCompareAnswerFromTheInstalledSnapshot proves the traveler's promise:
// refresh once, then ask with only a route, a timing and a time. The answer names
// the payload it evaluated (path and digest), the forecast's reference time and
// age, and the cache whose install record the payload came from (issue #40
// criteria 1 and 2).
func TestTripAndCompareAnswerFromTheInstalledSnapshot(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	dir := t.TempDir()
	// The cache is a closed book by the time the answers run: one that needed
	// it would fail here rather than quietly ask (ADR 0001).
	refreshed := installOffline(t, cache, dir)
	gpx := writeStraightGPX(t)
	installed, digest := installedFromRefresh(t, refreshed)

	for _, command := range []struct {
		name string
		args []string
	}{
		{"trip", []string{"trip", "--gpx", gpx, "--speed", "15", "--dir", dir,
			"--depart", "2026-12-13T06:30:00Z", "--now", "2026-12-13T06:00:00Z"}},
		{"compare", []string{"compare", "--gpx", gpx, "--speed", "15", "--dir", dir,
			"--earliest", "2026-12-13T06:00:00Z", "--latest", "2026-12-13T06:45:00Z",
			"--spacing", "15m", "--now", "2026-12-13T06:00:00Z"}},
	} {
		var stdout bytes.Buffer
		if err := run(command.args, &stdout); err != nil {
			t.Fatalf("%s from the installed snapshot: %v\n%s", command.name, err, stdout.String())
		}
		answer := stdout.String()
		for _, want := range []string{
			"reference=2026-12-13T06:00:00Z",
			"age=0s",
			"snapshot=" + installed,
			"digest=" + digest,
			"snapshot-record-cache=" + cache.address(),
		} {
			if !strings.Contains(answer, want) {
				t.Errorf("%s from the installed snapshot misses %q:\n%s", command.name, want, answer)
			}
		}
	}
}

// TestAnUnreadableInstallRecordNamesTheRefreshThatFixesIt: a directory whose
// memory is broken is not a directory with nothing installed, and an offline
// answer must not describe it that way or reach past it. The error names the
// directory, the record that could not be read, and the refresh that rewrites
// it (issue #40 criterion 6).
func TestAnUnreadableInstallRecordNamesTheRefreshThatFixesIt(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	dir := t.TempDir()
	installOffline(t, cache, dir)
	if err := os.WriteFile(filepath.Join(dir, cacheclient.StateName), []byte("{not a record"), 0o600); err != nil {
		t.Fatalf("breaking the install record: %v", err)
	}

	var stdout bytes.Buffer
	err := run([]string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15", "--dir", dir,
		"--depart", "2026-12-13T06:30:00Z", "--now", "2026-12-13T06:00:00Z"}, &stdout)
	switch {
	case err == nil:
		t.Errorf("an unreadable install record answered anyway:\n%s", stdout.String())
	case stdout.String() != "":
		t.Errorf("the refusal came with an answer:\n%s", stdout.String())
	}
	failure := fmt.Sprint(err)
	for _, want := range []string{dir, cacheclient.StateName, "rainvector refresh"} {
		if !strings.Contains(failure, want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
	if strings.Contains(failure, "as though nothing were installed") {
		t.Errorf("an offline evaluation described its own answer as asking the cache: %v", err)
	}
}

// TestAPayloadThatDisagreesWithItsNameNamesTheRefreshThatFixesIt: somebody
// left a different valid snapshot under the installed name. The answer refuses
// — it is not answered by evaluating the file anyway, nor by reaching for some
// other file in the directory (issue #40 criterion 6).
func TestAPayloadThatDisagreesWithItsNameNamesTheRefreshThatFixesIt(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	dir := t.TempDir()
	installed, _ := installedFromRefresh(t, installOffline(t, cache, dir))
	other := payloadOfPair(t, "RAD_NL25_RAC_FM_202610151200.h5", "RAD_NL25_RAC_RT_202610151200.h5")
	if err := os.WriteFile(installed, other, 0o600); err != nil {
		t.Fatalf("swapping the installed payload: %v", err)
	}

	var stdout bytes.Buffer
	err := run([]string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15", "--dir", dir,
		"--depart", "2026-12-13T06:30:00Z", "--now", "2026-12-13T06:00:00Z"}, &stdout)
	switch {
	case err == nil:
		t.Errorf("a payload that disagrees with its own name answered anyway:\n%s", stdout.String())
	case stdout.String() != "":
		t.Errorf("the refusal came with an answer:\n%s", stdout.String())
	}
	failure := fmt.Sprint(err)
	for _, want := range []string{dir, "rainvector refresh"} {
		if !strings.Contains(failure, want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
}

// TestARetainedProviderRecordNeverAnswersEvenWhenNewer: before caches there
// were provider install records, and #52 retired the reader without deleting
// the data. A directory that still holds one answers from the selected cache's
// record even where the legacy one claims a newer forecast — and an answer
// never picks weather by which record is newer behind the traveler's back
// (issue #40 criterion 5).
func TestARetainedProviderRecordNeverAnswersEvenWhenNewer(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202610151200.h5", "RAD_NL25_RAC_RT_202610151200.h5")
	dir := t.TempDir()
	_, installedDigest := installedFromRefresh(t, installOffline(t, cache, dir))

	// A retained direct.json from the retired provider access, standing for a
	// newer forecast than the selected cache installed.
	newer := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	name := fmt.Sprintf("snapshot-%s.bin.zz", hashOf(newer))
	if err := os.WriteFile(filepath.Join(dir, name), newer, 0o600); err != nil {
		t.Fatalf("planting the legacy payload: %v", err)
	}
	legacy := map[string]any{
		"snapshot": map[string]any{
			"file":      name,
			"sha256":    hashOf(newer),
			"reference": "2026-12-13T06:00:00Z",
		},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("encoding the legacy record: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "direct.json"), raw, 0o600); err != nil {
		t.Fatalf("planting direct.json: %v", err)
	}

	var stdout bytes.Buffer
	if err := run([]string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15", "--dir", dir,
		"--depart", "2026-10-15T12:30:00Z", "--now", "2026-10-15T12:00:00Z"}, &stdout); err != nil {
		t.Fatalf("trip with a legacy record standing by: %v\n%s", err, stdout.String())
	}
	answer := stdout.String()
	for _, want := range []string{
		"reference=2026-10-15T12:00:00Z",
		"digest=" + installedDigest,
		"snapshot-record-cache=" + cache.address(),
	} {
		if !strings.Contains(answer, want) {
			t.Errorf("the legacy record had a say in the answer, which misses %q:\n%s", want, answer)
		}
	}
}

// installOffline is the standing opening of every case here: one explicit
// refresh into the directory, and then that cache is unreachable, because an
// installed answer that needed it would be the bug under test (ADR 0001).
func installOffline(t *testing.T, cache *fakeCache, dir string) string {
	t.Helper()
	var refreshed bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &refreshed); err != nil {
		t.Fatalf("refresh: %v\n%s", err, refreshed.String())
	}
	cache.close()
	return refreshed.String()
}

// installedFromRefresh takes what one refresh said it installed — the snapshot=
// line of its answer — and says that payload's path and digest. A test's
// expectation is then the CLI's own earlier word rather than a reading of the
// install record, which is what an answer has to stand on (issue #40 criterion 2).
func installedFromRefresh(t *testing.T, refreshed string) (path, digest string) {
	t.Helper()
	for _, line := range strings.Split(refreshed, "\n") {
		if named, ok := strings.CutPrefix(line, "snapshot="); ok {
			raw, err := os.ReadFile(named)
			if err != nil {
				t.Fatalf("the refresh named a payload this test cannot read: %v", err)
			}
			return named, hashOf(raw)
		}
	}
	t.Fatalf("the refresh did not print the payload it installed:\n%s", refreshed)
	return "", ""
}

// TestAProviderRecordAloneIsNotAnInstalledSnapshot: a directory whose only
// memory is a retired provider record holds nothing this build answers from.
// The refusal names the directory and the refresh that would install a
// forecast, and no file in the directory is evaluated (issue #40 criterion 5).
func TestAProviderRecordAloneIsNotAnInstalledSnapshot(t *testing.T) {
	dir := t.TempDir()
	legacy := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	name := fmt.Sprintf("snapshot-%s.bin.zz", hashOf(legacy))
	if err := os.WriteFile(filepath.Join(dir, name), legacy, 0o600); err != nil {
		t.Fatalf("planting the legacy payload: %v", err)
	}
	raw, err := json.Marshal(map[string]any{
		"snapshot": map[string]any{
			"file":      name,
			"sha256":    hashOf(legacy),
			"reference": "2026-12-13T06:00:00Z",
		},
	})
	if err != nil {
		t.Fatalf("encoding the legacy record: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "direct.json"), raw, 0o600); err != nil {
		t.Fatalf("planting direct.json: %v", err)
	}

	var stdout bytes.Buffer
	err = run([]string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15", "--dir", dir,
		"--depart", "2026-12-13T06:30:00Z", "--now", "2026-12-13T06:00:00Z"}, &stdout)
	switch {
	case err == nil:
		t.Errorf("a retired provider record answered as though installed:\n%s", stdout.String())
	case stdout.String() != "":
		t.Errorf("the refusal came with an answer:\n%s", stdout.String())
	}
	failure := fmt.Sprint(err)
	for _, want := range []string{dir, "rainvector refresh", "--cache", "--hosted"} {
		if !strings.Contains(failure, want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
}

// TestTheDirectoryDefaultIsTheOneRefreshWritesTo: refresh, trip and compare
// share one --dir with one default, so a traveler who names no directory at
// all still has trip read what refresh wrote (issue #40 criterion 4). The
// answers run with the cache unreachable, which is also the criterion-1
// promise given without a --dir anywhere.
func TestTheDirectoryDefaultIsTheOneRefreshWritesTo(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", home)
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	var refreshed bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address()}, &refreshed); err != nil {
		t.Fatalf("refresh with no --dir: %v\n%s", err, refreshed.String())
	}
	if want := "cache=" + filepath.Join(home, "rainvector", "knmi", cacheclient.StateName); !strings.Contains(refreshed.String(), want) {
		t.Fatalf("refresh with no --dir did not say it wrote %s:\n%s", want, refreshed.String())
	}
	cache.close()

	gpx := writeStraightGPX(t)
	for _, command := range []struct {
		name string
		args []string
	}{
		{"trip", []string{"trip", "--gpx", gpx, "--speed", "15",
			"--depart", "2026-12-13T06:30:00Z", "--now", "2026-12-13T06:00:00Z"}},
		{"compare", []string{"compare", "--gpx", gpx, "--speed", "15",
			"--earliest", "2026-12-13T06:00:00Z", "--latest", "2026-12-13T06:45:00Z",
			"--spacing", "15m", "--now", "2026-12-13T06:00:00Z"}},
	} {
		var stdout bytes.Buffer
		if err := run(command.args, &stdout); err != nil {
			t.Fatalf("%s with no --dir: %v\n%s", command.name, err, stdout.String())
		}
		if !strings.Contains(stdout.String(), "reference=2026-12-13T06:00:00Z") {
			t.Errorf("%s with no --dir did not answer from the default directory:\n%s", command.name, stdout.String())
		}
	}
}

// TestAStaleInstalledSnapshotAnswersWithItsAgeShown: freshness is reported and
// never enforced. An installed snapshot older than its product's limit answers
// with its age stated, exactly as a named payload would (issue #40 criterion 7).
func TestAStaleInstalledSnapshotAnswersWithItsAgeShown(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	dir := t.TempDir()
	installOffline(t, cache, dir)

	var stdout bytes.Buffer
	if err := run([]string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15", "--dir", dir,
		"--depart", "2026-12-13T07:00:00Z", "--now", "2026-12-13T07:10:00Z"}, &stdout); err != nil {
		t.Fatalf("a stale installed snapshot refused to answer: %v\n%s", err, stdout.String())
	}
	answer := stdout.String()
	for _, want := range []string{"age=1h10m0s", "stale"} {
		if !strings.Contains(answer, want) {
			t.Errorf("the stale answer does not say %q:\n%s", want, answer)
		}
	}
}

// TestResolvingTheInstalledSnapshotSendsNothing proves the criterion-1 promise
// in the style the offline evaluation tests already use: every request the
// process could make is counted, and resolving the installed set plus
// evaluating it makes none — not even the address the install record names,
// which is unreachable here because the cache behind it is closed (issue #40
// criterion 8, ADR 0001).
func TestResolvingTheInstalledSnapshotSendsNothing(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	dir := t.TempDir()
	installOffline(t, cache, dir)

	var requests int
	original := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		requests++
		return nil, fmt.Errorf("unexpected request for %s", request.URL)
	})
	defer func() { http.DefaultTransport = original }()

	gpx := writeStraightGPX(t)
	for _, command := range []struct {
		name string
		args []string
	}{
		{"trip", []string{"trip", "--gpx", gpx, "--speed", "15", "--dir", dir,
			"--depart", "2026-12-13T06:30:00Z", "--now", "2026-12-13T06:00:00Z"}},
		{"compare", []string{"compare", "--gpx", gpx, "--speed", "15", "--dir", dir,
			"--earliest", "2026-12-13T06:00:00Z", "--latest", "2026-12-13T06:45:00Z",
			"--spacing", "15m", "--now", "2026-12-13T06:00:00Z"}},
	} {
		var stdout bytes.Buffer
		if err := run(command.args, &stdout); err != nil {
			t.Fatalf("%s resolving the installed snapshot: %v\n%s", command.name, err, stdout.String())
		}
		if requests != 0 {
			t.Errorf("%s made %d requests while resolving and evaluating the installed snapshot", command.name, requests)
		}
	}
}

// TestANamedSnapshotWinsOverTheInstalledOne: auto-selection is the absence of
// a choice, not a replacement for one. --snapshot still answers from exactly
// the payload named, digest-addressed or not, and names no record it did not
// stand on (issue #40 criterion 3).
func TestANamedSnapshotWinsOverTheInstalledOne(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	dir := t.TempDir()
	installOffline(t, cache, dir)
	named := publishedPair(t, "RAD_NL25_RAC_FM_202610151200.h5", "RAD_NL25_RAC_RT_202610151200.h5")

	var stdout bytes.Buffer
	if err := run([]string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15", "--dir", dir,
		"--snapshot", named,
		"--depart", "2026-10-15T12:30:00Z", "--now", "2026-10-15T12:00:00Z"}, &stdout); err != nil {
		t.Fatalf("trip naming a payload beside an installed directory: %v\n%s", err, stdout.String())
	}
	answer := stdout.String()
	if !strings.Contains(answer, "reference=2026-10-15T12:00:00Z") {
		t.Errorf("the installed snapshot answered over the one named:\n%s", answer)
	}
	if strings.Contains(answer, "snapshot-record-cache=") {
		t.Errorf("an answer built from a named payload claimed an install record it never read:\n%s", answer)
	}
}

// TestANamedSnapshotIsStillWeighedAgainstItsName: naming a payload explicitly
// keeps ADR 0005's verification — bytes that disagree with the digest the name
// states are refused, not evaluated (issue #40 criterion 3).
func TestANamedSnapshotIsStillWeighedAgainstItsName(t *testing.T) {
	payload := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	path := filepath.Join(t.TempDir(), fmt.Sprintf("snapshot-%s.bin.zz", hashOf(payload)))
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatalf("writing the payload: %v", err)
	}
	payload[len(payload)/2] ^= 0x01
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatalf("corrupting the payload: %v", err)
	}

	var stdout bytes.Buffer
	err := run([]string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--snapshot", path, "--depart", "2026-12-13T06:30:00Z", "--now", "2026-12-13T06:00:00Z"}, &stdout)
	switch {
	case err == nil:
		t.Errorf("bytes that disagree with their own name answered:\n%s", stdout.String())
	case !strings.Contains(err.Error(), "digest"):
		t.Errorf("the refusal did not say the digest failed: %v", err)
	}
}
