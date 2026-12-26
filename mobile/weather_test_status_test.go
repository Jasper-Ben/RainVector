// SPDX-License-Identifier: MIT

package mobile

import (
	"strings"
	"testing"
	"time"
)

// TestRefreshFromCacheInstallsThePublishedForecast is criterion 3's first
// half: an explicit refresh of the hosted-style cache leaves one usable
// snapshot on the machine and says in its own words what arrived — measured
// at, valid until, credited to which provider file.
func TestRefreshFromCacheInstallsThePublishedForecast(t *testing.T) {
	cache := servePublished(t, published(t), time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC))
	dir := t.TempDir()

	answer := refresh(t, cache.address(), dir)
	if answer["status"] != "refreshed" {
		t.Fatalf("the first refresh answered %v, not refreshed", answer["status"])
	}
	snapshot, _ := answer["snapshot"].(map[string]any)
	if snapshot == nil {
		t.Fatalf("a refreshed answer names no snapshot: %v", answer)
	}
	if snapshot["reference"] != referenceTime {
		t.Errorf("the installed forecast claims reference=%v, not %s", snapshot["reference"], referenceTime)
	}
	if snapshot["validTo"] != "2026-12-13T08:00:00Z" {
		t.Errorf("the installed forecast claims validity ending %v", snapshot["validTo"])
	}
	if revision, _ := snapshot["revision"].(string); !strings.Contains(revision, forecastFixture) {
		t.Errorf("the installed forecast credits %q, which does not name %s", revision, forecastFixture)
	}

	// Asking again with nothing new costs nothing and moves no age: the
	// snapshot's age is a property of the weather, not of when it was last
	// asked about.
	second := refresh(t, cache.address(), dir)
	if second["status"] != "current" {
		t.Fatalf("asking a cache with nothing new answered %v, not current", second["status"])
	}

	// A cache that stops answering fails the refresh and changes nothing.
	cache.server.Close()
	failed := refresh(t, cache.address(), dir)
	kind := mustKind(t, failed)
	if kind != "unavailable" {
		t.Errorf("a silent cache failed as %q, not unavailable", kind)
	}
	installed, _ := failed["installed"].(map[string]any)
	if installed == nil || installed["reference"] != referenceTime {
		t.Errorf("a failed refresh did not say what it left in place: %v", failed)
	}
}

// TestRefreshFailureDoesNotChangeTheSelection: the answer to "why could I
// not refresh?" arrives named by its kind, so the app can explain it without
// touching the traveler's chosen source (issue #1 stories 35 and 41).
func TestRefreshFailureDoesNotChangeTheSelection(t *testing.T) {
	dir := t.TempDir()
	// Nothing behind the address: a port nothing listens on.
	dead := "https://127.0.0.1:9"
	answer := refresh(t, dead, dir)
	kind := mustKind(t, answer)
	if kind != "unavailable" && kind != "unknown-host" {
		t.Errorf("a refused connection failed as %q, not a connection kind", kind)
	}
	if _, there := answer["installed"]; there {
		t.Errorf("a machine that never installed anything claims an installed snapshot: %v", answer)
	}
}

// TestSnapshotStatusAgesAgainstTheGivenInstant is the status panel: age from
// the provider's reference time, stale when it passes the freshness limit,
// provenance and both spans — all without a network, because the answer is
// on the disk already.
func TestSnapshotStatusReportsAgeProvenanceAndSpans(t *testing.T) {
	dir := t.TempDir()
	out, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": dir, "base": anAddress}))
	if err != nil {
		t.Fatal(err)
	}
	if answer := answerJSON(t, out); answer["installed"] != false {
		t.Fatalf("an empty directory reports something installed: %v", answer)
	}

	cache := servePublished(t, published(t), time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC))
	refresh(t, cache.address(), dir)

	out, err = SnapshotStatus(requestJSON(t, map[string]any{
		"dir": dir, "base": cache.address(), "now": "2026-12-13T06:30:00Z", "staleAfterSeconds": 900,
	}))
	if err != nil {
		t.Fatal(err)
	}
	answer := answerJSON(t, out)
	if answer["installed"] != true {
		t.Fatalf("after a refresh the directory reports nothing installed: %v", answer)
	}
	if answer["reference"] != referenceTime {
		t.Errorf("reference=%v, want %s", answer["reference"], referenceTime)
	}
	if answer["ageSeconds"] != float64(30*60) {
		t.Errorf("an answer given 30 minutes after the reference reads age %v", answer["ageSeconds"])
	}
	if answer["stale"] != true {
		t.Errorf("30 minutes old past a 15 minute limit is not stale: %v", answer)
	}
	if answer["validFrom"] != "2026-12-13T06:00:00Z" || answer["validTo"] != "2026-12-13T08:00:00Z" {
		t.Errorf("the predicted span reads %v..%v", answer["validFrom"], answer["validTo"])
	}
	if answer["measuredFrom"] != "2026-12-13T05:55:00Z" || answer["measuredFrom"] == answer["validFrom"] {
		t.Errorf("the measured span is not stated apart from the predicted one: %v..%v", answer["measuredFrom"], answer["measuredTo"])
	}
	provenance, _ := answer["provenance"].([]any)
	if len(provenance) == 0 {
		t.Fatalf("the snapshot credits nothing: %v", answer)
	}
	if base, _ := answer["base"].(string); !strings.HasPrefix(base, "https://127.0.0.1") {
		t.Errorf("the answer does not say which cache this came from: %q", base)
	}
}
