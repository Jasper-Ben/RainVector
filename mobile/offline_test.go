// SPDX-License-Identifier: MIT

package mobile

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The variables the network-disabled child is handed: the directory holding
// the installed snapshot, the GPX to pick, and an address it must not be able
// to reach.
const (
	offlineDirectoryEnv = "RAINVECTOR_MOBILE_OFFLINE_DIRECTORY"
	offlineGPXEnv       = "RAINVECTOR_MOBILE_OFFLINE_GPX"
	offlineAddressEnv   = "RAINVECTOR_MOBILE_OFFLINE_ADDRESS"
)

// TestImportEvaluateAndCompareMakeNoRequests is issue #14 criterion 4 and
// issue #15 criterion 4 in the shape Go can prove on this machine: after an
// explicit refresh, importing the GPX, choosing its segment and timing,
// evaluating one trip and comparing a whole departure window all run to a
// full answer in a process with no route to anywhere — the same claim that
// will later be repeated on a Google-free device with the network switched
// off (#21), verified here where no device can be blamed for a failure.
func TestImportEvaluateAndCompareMakeNoRequests(t *testing.T) {
	if dir := os.Getenv(offlineDirectoryEnv); dir != "" {
		// The child reads an installed longer-range payload whose grid is
		// the synthetic stand-in's, so it narrows the pin exactly as the
		// parent did when it installed it.
		narrowerLongerRangeGrid(t)
		workWithoutANetwork(t, dir, os.Getenv(offlineGPXEnv), os.Getenv(offlineAddressEnv))
		return
	}
	if out, err := exec.Command("unshare", "--map-root-user", "--net", "--", "true").CombinedOutput(); err != nil {
		t.Skipf("this system forbids the network namespace this test runs in (%v), so the claim rests on the closed cache server in TestEvaluateTripAnswersFromTheInstalledSnapshotAlone alone: %s",
			err, strings.TrimSpace(string(out)))
	}

	// Everything the child will do, the parent first does with the network
	// available, so the child is met with exactly the state a traveler is in:
	// a picked file and a snapshot somebody already refreshed.
	// Both products, so the child proves the offline claim for the
	// combined forecast and not just the radar: an answer with no route
	// to anywhere is assembled from both installed payloads (issue #50
	// criterion 1).
	narrowerLongerRangeGrid(t)
	cache := serveProducts(t,
		servedPublication{payload: published(t), at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
		servedPublication{payload: decemberModelPayload(t), at: time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC)},
	)
	dir := t.TempDir()
	if answer := refresh(t, cache.address(), dir); !installedNowcast(t, answer) {
		t.Fatalf("installing the fixture: %v", answer)
	} else if productOf(t, answer, "longer-range")["status"] != "refreshed" {
		t.Fatalf("the offline fixture installed without the model: %v", answer)
	}
	gpx := filepath.Join(t.TempDir(), "route.gpx")
	if err := os.WriteFile(gpx, []byte(straightGPX), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("unshare", "--map-root-user", "--net", "--", os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(),
		offlineDirectoryEnv+"="+dir, offlineGPXEnv+"="+gpx, offlineAddressEnv+"="+cache.address())
	out, err := cmd.CombinedOutput()
	t.Log("the network-disabled half:\n" + string(out))
	if err != nil {
		t.Errorf("importing or evaluating with no network failed: %v\n%s", err, out)
	}
}

// workWithoutANetwork is what the child does: prove it really has no way out,
// then pick the file, time it, evaluate the trip and compare a window of
// departures — an answer each time, never an error, and no request that could
// have left.
func workWithoutANetwork(t *testing.T, dir, gpxPath, address string) {
	t.Helper()
	assertNoWayOut(t, address)

	gpx, err := os.ReadFile(gpxPath)
	if err != nil {
		t.Fatal(err)
	}
	if report, err := InspectGPX(gpx); err != nil || !strings.Contains(report, `"index":1`) {
		t.Fatalf("importing a GPX with no network: %v\n%s", err, report)
	}
	// The slow walk's pace, so this offline trip reaches past the nowcast's
	// two-hour horizon: the answer is only the combined forecast's offline
	// proof if the installed model really contributed its tail (issue #50
	// criterion 1).
	route, err := BuildTimedRoute(gpx, 1, 1, false)
	if err != nil {
		t.Fatalf("timing the segment with no network: %v", err)
	}
	out, err := EvaluateTrip(requestJSON(t, map[string]any{
		"timedRoute": json.RawMessage(route),
		"dir":        dir,
		"base":       address,
		"departure":  "2026-12-13T06:00:00Z",
		"now":        "2026-12-13T06:00:00Z",
	}))
	if err != nil {
		t.Fatalf("evaluating the trip with no network: %v\n%s", err, out)
	}
	trip := answerJSON(t, out)
	if trip["estimate"] != true || trip["complete"] != true {
		t.Fatalf("the offline answer is not the online answer: %v", trip)
	}
	spokeNames(t, trip, "nowcast")
	spokeNames(t, trip, "longer-range")
	// A comparison is the same claim times many: every candidate of a window
	// is answered from the bytes already on the disk, and the ranking is
	// computed, not fetched.
	comparison, err := CompareDepartures(requestJSON(t, map[string]any{
		"timedRoute": json.RawMessage(route),
		"dir":        dir,
		"base":       address,
		"earliest":   "2026-12-13T06:00:00Z",
		"latest":     "2026-12-13T06:20:00Z",
		"now":        "2026-12-13T06:00:00Z",
	}))
	if err != nil {
		t.Fatalf("comparing departures with no network: %v\n%s", err, comparison)
	}
	answer := answerJSON(t, comparison)
	if answer["installed"] != true {
		t.Fatalf("the offline comparison denies there is a snapshot: %v", answer)
	}
	if candidates, ok := answer["candidates"].([]any); !ok || len(candidates) != 5 {
		t.Fatalf("the offline comparison listed %v candidates, want 5: %v", answer["candidates"], answer)
	}
	if _, covered := answer["recommendation"]; !covered {
		t.Fatalf("the offline comparison recommended nothing: %v", answer)
	}
}

// assertNoWayOut is the proof every networkless re-exec runs on: no
// interface beyond loopback, and a listener the parent bound on every
// address unreachable when dialed at the closest address there is. Reaching
// it would need a route, and this namespace has none.
func assertNoWayOut(t *testing.T, address string) {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("this process cannot see which network interfaces it has, so it cannot claim to have none: %v", err)
	}
	for _, one := range interfaces {
		if one.Flags&net.FlagLoopback == 0 {
			t.Fatalf("a process meant to have no network holds the interface %s", one.Name)
		}
	}
	if _, err := net.DialTimeout("tcp", strings.TrimPrefix(strings.TrimPrefix(address, "https://"), "http://"), 2*time.Second); err == nil {
		t.Fatalf("the cache at %s was reachable from a process meant to have no network", address)
	}
}
