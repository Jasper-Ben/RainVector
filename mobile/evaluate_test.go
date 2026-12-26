// SPDX-License-Identifier: MIT

package mobile

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// straightGPX is the CLI's own covered route: two positions across the
// Netherlands, long enough to time and short enough to sit wholly inside the
// fixture's horizon.
const straightGPX = `<?xml version="1.0"?>
<gpx version="1.1" creator="test">
  <trk><trkseg>
    <trkpt lat="52.10" lon="5.18"/>
    <trkpt lat="52.10" lon="5.22"/>
  </trkseg></trk>
</gpx>`

// fixtureBase is the address installFixture refreshed from — the source the
// installed snapshot belongs to, which every read of that directory is now
// asked about by name (issue #17 criterion 3).
var fixtureBase string

// anAddress names a cache no test ever serves: a read of it must answer from
// its record alone, which is to say from nothing.
const anAddress = "https://cache.invalid/"

// installFixture refreshes one directory from a published fixture cache and
// closes the cache, so every later claim is a claim about the machine and not
// about the network.
func installFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cache := servePublished(t, published(t), time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC))
	answer := refresh(t, cache.address(), dir)
	if answer["status"] != "refreshed" {
		t.Fatalf("installing the fixture: %v", answer)
	}
	fixtureBase = cache.address()
	return dir
}

func evaluate(t *testing.T, fields map[string]any) map[string]any {
	t.Helper()
	route, err := BuildTimedRoute([]byte(straightGPX), 1, 15, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, named := fields["base"]; !named {
		fields["base"] = fixtureBase
	}
	fields["timedRoute"] = json.RawMessage(route)
	out, err := EvaluateTrip(requestJSON(t, fields))
	if err != nil {
		t.Fatalf("EvaluateTrip: %v", err)
	}
	return answerJSON(t, out)
}

// TestEvaluateTripAnswersFromTheInstalledSnapshotAlone is criterion 3's
// second half: with the cache closed, one trip is evaluated from the one
// snapshot, showing metrics, coverage, age, provenance and both spans — the
// same answer the CLI prints, from the same code.
func TestEvaluateTripAnswersFromTheInstalledSnapshotAlone(t *testing.T) {
	dir := installFixture(t)

	answer := evaluate(t, map[string]any{
		"dir":       dir,
		"departure": "2026-12-13T06:00:00Z",
		"now":       "2026-12-13T06:00:00Z",
	})
	if answer["installed"] != true {
		t.Fatalf("the answer denies there is a snapshot: %v", answer)
	}
	if answer["estimate"] != true {
		t.Fatalf("a trip across the covered Netherlands answered with no estimate: %v", answer)
	}
	if answer["complete"] != true {
		t.Errorf("a trip wholly inside the forecast is not complete: %v", answer)
	}
	if answer["coveredSeconds"] != answer["totalSeconds"] {
		t.Errorf("a complete trip disagrees about its own coverage: %v of %v", answer["coveredSeconds"], answer["totalSeconds"])
	}
	if _, there := answer["rainMM"]; !there {
		t.Errorf("a complete estimate names no rain: %v", answer)
	}
	if answer["departure"] != "2026-12-13T06:00:00Z" {
		t.Errorf("the answer echoes departure=%v", answer["departure"])
	}
	if answer["travel"] != "speed" {
		t.Errorf("the answer does not say the timing was speed-based: %v", answer["travel"])
	}
	if answer["reference"] != referenceTime || answer["ageSeconds"] != float64(0) {
		t.Errorf("age is not measured from the provider reference time: %v", answer)
	}
	if answer["stale"] != false {
		t.Errorf("a zero-age forecast is stale: %v", answer)
	}
	if answer["validFrom"] != "2026-12-13T06:00:00Z" || answer["validTo"] != "2026-12-13T08:00:00Z" {
		t.Errorf("the predicted span is misstated: %v..%v", answer["validFrom"], answer["validTo"])
	}
	if answer["measuredFrom"] != "2026-12-13T05:55:00Z" {
		t.Errorf("the measured span is misstated: %v", answer["measuredFrom"])
	}
	provenance, _ := answer["provenance"].([]any)
	joined := ""
	for _, one := range provenance {
		joined += one.(string)
	}
	if !strings.Contains(joined, forecastFixture) {
		t.Errorf("the answer credits none of the provenance to %s: %v", forecastFixture, answer["provenance"])
	}
}

// TestEvaluateTripSaysThereIsNoEstimateAndWhy: absent coverage is an answer,
// never a zero — and the metrics that would have described it are absent
// (issue #1 stories 21 and 23).
func TestEvaluateTripSaysThereIsNoEstimateAndWhy(t *testing.T) {
	dir := installFixture(t)

	// A trip after the forecast's last interval: the snapshot says nothing
	// out there, so it gets no vote on rain.
	answer := evaluate(t, map[string]any{
		"dir":       dir,
		"departure": "2026-12-13T09:00:00Z",
		"now":       "2026-12-13T06:00:00Z",
	})
	if answer["estimate"] != false {
		t.Fatalf("a trip wholly beyond the forecast came back as an estimate: %v", answer)
	}
	if _, there := answer["rainMM"]; there {
		t.Errorf("a no-estimate answer still prints metrics: %v", answer)
	}
	if reason, _ := answer["noEstimateReason"].(string); !strings.Contains(reason, "dry") {
		t.Errorf("the no-estimate answer does not warn against reading it as dry: %q", reason)
	}

	// A directory that never refreshed says the same kind of nothing.
	fresh := evaluate(t, map[string]any{
		"dir":       t.TempDir(),
		"departure": "2026-12-13T06:00:00Z",
		"now":       "2026-12-13T06:00:00Z",
	})
	if fresh["installed"] != false {
		t.Errorf("an empty directory invented a forecast: %v", fresh)
	}
	if _, there := fresh["estimate"]; there {
		t.Errorf("an empty directory still evaluated a trip: %v", fresh)
	}
}

// TestEvaluateTripStaleButCoveredStillAnswers: age past the limit is shown,
// not enforced away — a stale-but-covered forecast keeps its recommendation
// rights with its age visible (issue #1 story 25).
func TestEvaluateTripStaleButCoveredStillAnswers(t *testing.T) {
	dir := installFixture(t)
	answer := evaluate(t, map[string]any{
		"dir":               dir,
		"departure":         "2026-12-13T06:30:00Z",
		"now":               "2026-12-13T06:40:00Z",
		"staleAfterSeconds": int64(15 * time.Minute / time.Second),
	})
	if answer["stale"] != true {
		t.Errorf("40 minutes past the reference against a 15 minute limit is stale: %v", answer)
	}
	if answer["estimate"] != true || answer["complete"] != true {
		t.Errorf("staleness silenced a covered trip: %v", answer)
	}
}

// TestEvaluateTripRefusesBadAsks: an unknown field, a missing departure or a
// nonsensical measuring rule ends in an error, not a defaulted answer —
// refusing loudly is the rule every limit in this product follows.
func TestEvaluateTripRefusesBadAsks(t *testing.T) {
	route, err := BuildTimedRoute([]byte(straightGPX), 1, 15, false)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		request map[string]any
		want    string
	}{
		{"unknown field", map[string]any{"timedRoute": json.RawMessage(route), "dir": ".", "base": anAddress, "departure": referenceTime, "coalesce": true}, "request"},
		{"no departure", map[string]any{"timedRoute": json.RawMessage(route), "dir": ".", "base": anAddress}, "departure"},
		{"negative sample interval", map[string]any{"timedRoute": json.RawMessage(route), "dir": ".", "base": anAddress, "departure": referenceTime, "sampleIntervalSeconds": -3}, "positive"},
		{"negative wet threshold", map[string]any{"timedRoute": json.RawMessage(route), "dir": ".", "base": anAddress, "departure": referenceTime, "wetThresholdMMPerHour": -1}, "rate"},
	}
	for _, one := range cases {
		if _, err := EvaluateTrip(requestJSON(t, one.request)); err == nil {
			t.Errorf("%s: refused nothing", one.name)
		} else if !strings.Contains(err.Error(), one.want) {
			t.Errorf("%s: error = %v, want it to say %q", one.name, err, one.want)
		}
	}
}
