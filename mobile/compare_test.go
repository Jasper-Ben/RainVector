// SPDX-License-Identifier: MIT

package mobile

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The comparison seam is the same one the CLI stands on — forecast.Compare
// over one installed snapshot — so what these tests can prove is the thing
// issue #15 asks of Android: that a window reaches the binding as two
// instants and comes back as every candidate in it, ranked by the rule the
// CLI ranks by, with the coverage of each one stated rather than assumed.

// compareOf runs one comparison of the shared route against one directory.
func compareOf(t *testing.T, fields map[string]any) map[string]any {
	t.Helper()
	route, err := BuildTimedRoute([]byte(straightGPX), 1, 15, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, named := fields["base"]; !named {
		fields["base"] = fixtureBase
	}
	fields["timedRoute"] = json.RawMessage(route)
	out, err := CompareDepartures(requestJSON(t, fields))
	if err != nil {
		t.Fatalf("CompareDepartures: %v", err)
	}
	return answerJSON(t, out)
}

func candidatesOf(t *testing.T, answer map[string]any) []map[string]any {
	t.Helper()
	list, ok := answer["candidates"].([]any)
	if !ok {
		t.Fatalf("the answer lists no candidates: %v", answer)
	}
	candidates := make([]map[string]any, 0, len(list))
	for _, one := range list {
		candidate, ok := one.(map[string]any)
		if !ok {
			t.Fatalf("a candidate is not an object: %v", one)
		}
		candidates = append(candidates, candidate)
	}
	return candidates
}

func objectOf(t *testing.T, answer map[string]any, key string) map[string]any {
	t.Helper()
	object, ok := answer[key].(map[string]any)
	if !ok {
		t.Fatalf("the answer carries no %q: %v", key, answer)
	}
	return object
}

func statesOf(t *testing.T, timeline []any) []string {
	t.Helper()
	states := make([]string, 0, len(timeline))
	for _, one := range timeline {
		stretch, ok := one.(map[string]any)
		if !ok {
			t.Fatalf("a stretch is not an object: %v", one)
		}
		states = append(states, stretch["state"].(string))
	}
	return states
}

// TestCompareDeparturesRanksOneSnapshotForOneWindow is criterion 1: the two
// instants the traveler named are both answered for, the candidates between
// them are listed, and one snapshot's reference time, age and provenance sit
// over the whole comparison because one snapshot answered it. It is also
// criterion 3's covered half and criterion 2's per-candidate metrics.
func TestCompareDeparturesRanksOneSnapshotForOneWindow(t *testing.T) {
	dir := installFixture(t)

	answer := compareOf(t, map[string]any{
		"dir":            dir,
		"earliest":       "2026-12-13T06:00:00Z",
		"latest":         "2026-12-13T07:47:30Z",
		"spacingSeconds": float64(900),
		"now":            "2026-12-13T06:00:00Z",
	})
	if answer["installed"] != true {
		t.Fatalf("the answer denies there is a snapshot: %v", answer)
	}
	candidates := candidatesOf(t, answer)
	if len(candidates) != 9 {
		t.Fatalf("the answer lists %d candidates, want 9:\n%v", len(candidates), candidates)
	}
	// The endpoints belong to the window: the first candidate is the earliest
	// departure, and the last is the latest one even though 15 minutes do not
	// land on it (issue #1 story 17).
	if first, last := candidates[0]["departure"], candidates[8]["departure"]; first != "2026-12-13T06:00:00Z" || last != "2026-12-13T07:47:30Z" {
		t.Errorf("the window came back as %v..%v, want 06:00:00..07:47:30", first, last)
	}
	if answer["earliest"] != "2026-12-13T06:00:00Z" || answer["latest"] != "2026-12-13T07:47:30Z" {
		t.Errorf("the answer restates the window as %v..%v", answer["earliest"], answer["latest"])
	}
	if answer["spacingSeconds"] != float64(900) {
		t.Errorf("spacing = %v, want the 900 s asked for", answer["spacingSeconds"])
	}
	for index, candidate := range candidates {
		if candidate["estimate"] != true {
			t.Errorf("candidate %d answered with no estimate: %v", index, candidate)
		}
		if candidate["complete"] != true {
			t.Errorf("candidate %d was not fully covered: %v", index, candidate)
		}
		if candidate["coveragePercent"] != float64(100) {
			t.Errorf("candidate %d covers %v%% of its trip, want all of it", index, candidate["coveragePercent"])
		}
		for _, key := range []string{"rainMM", "wetSeconds", "peakMMPerHour"} {
			if _, there := candidate[key]; !there {
				t.Errorf("candidate %d carries no %s: %v", index, key, candidate)
			}
		}
	}

	// One snapshot, so one reference time and one age for every candidate.
	if answer["reference"] != "2026-12-13T06:00:00Z" || answer["ageSeconds"] != float64(0) {
		t.Errorf("the comparison is aged from %v at %v s", answer["reference"], answer["ageSeconds"])
	}
	held := productOf(t, answer, "nowcast")
	if held["stale"] != false || held["staleAfterSeconds"] != float64(900) {
		t.Errorf("a fresh nowcast says stale=%v against its own %v s limit", held["stale"], held["staleAfterSeconds"])
	}
	if held["validFrom"] != "2026-12-13T06:00:00Z" || held["validTo"] != "2026-12-13T08:00:00Z" {
		t.Errorf("the predicted span came back as %v..%v", held["validFrom"], held["validTo"])
	}
	if held["measuredFrom"] != "2026-12-13T05:55:00Z" || held["measuredTo"] != "2026-12-13T06:00:00Z" {
		t.Errorf("the measured span came back as %v..%v", held["measuredFrom"], held["measuredTo"])
	}
	if provenance, ok := answer["provenance"].([]any); !ok || len(provenance) == 0 {
		t.Errorf("the comparison names no provenance: %v", answer["provenance"])
	}

	// The recommendation is one of the candidates and says how many the
	// ranking had to choose among (issue #1 story 19).
	recommendation := objectOf(t, answer, "recommendation")
	if _, ok := answer["noRecommendationReason"]; ok {
		t.Errorf("a covered window explained why it could not recommend: %v", answer)
	}
	if answer["covered"] != float64(9) {
		t.Errorf("covered = %v, want the 9 fully covered candidates", answer["covered"])
	}
	if _, there := recommendation["departure"]; !there {
		t.Fatalf("the recommendation names no departure: %v", recommendation)
	}
	// The winner has to be one of the candidates and say about the trip what
	// its own row says. Which candidate *ought* to win is the ranking rule's
	// business, proved with hand-ranked candidates where the rule lives
	// (internal/forecast/compare_test.go); what this seam can get wrong is
	// putting a winner in front of a list that contradicts it.
	named := recommendation["departure"].(string)
	row := slices.IndexFunc(candidates, func(candidate map[string]any) bool {
		return candidate["departure"] == named
	})
	if row < 0 {
		t.Fatalf("the recommendation %s is not among the candidates it was chosen from:\n%v", named, candidates)
	}
	for _, key := range []string{
		"estimate", "complete", "rainMM", "wetSeconds", "peakMMPerHour",
		"coveredSeconds", "totalSeconds", "coveragePercent",
	} {
		if !reflect.DeepEqual(candidates[row][key], recommendation[key]) {
			t.Errorf("the recommendation and candidate %s disagree about %s: %v vs %v",
				named, key, recommendation[key], candidates[row][key])
		}
	}

	// The recommended departure also says where and when its own trip is
	// wet, which is what a summary number hides (issue #1 story 15).
	timeline, ok := recommendation["timeline"].([]any)
	if !ok || len(timeline) == 0 {
		t.Fatalf("the recommendation carries no timeline: %v", recommendation)
	}
	last := timeline[len(timeline)-1].(map[string]any)
	if timeline[0].(map[string]any)["fromNanos"] != float64(0) {
		t.Error("the timeline does not start at the departure")
	}
	if last["toNanos"] != travelNanos(t) {
		t.Errorf("the timeline ends at %v ns, want the trip's own length %v", last["toNanos"], travelNanos(t))
	}
	for _, state := range statesOf(t, timeline) {
		if state == "unknown" {
			t.Errorf("a wholly covered candidate's timeline calls part of its trip unknown: %v", timeline)
		}
	}
}

// travelNanos is the length the timed route itself states, which is what a
// timeline that describes the whole trip must run to.
func travelNanos(t *testing.T) float64 {
	t.Helper()
	route, err := BuildTimedRoute([]byte(straightGPX), 1, 15, false)
	if err != nil {
		t.Fatal(err)
	}
	var encoded struct {
		DurationNanos float64 `json:"durationNanos"`
	}
	if err := json.Unmarshal([]byte(route), &encoded); err != nil {
		t.Fatal(err)
	}
	return encoded.DurationNanos
}

// TestCompareDeparturesExplainsAWindowItCannotRecommend is criterion 3's
// other half, and criterion 4's partial and missing rows in one window: the
// forecast falls silent at 08:00Z, so a candidate leaving at 07:55Z is wet
// where the snapshot can see and silent after, and the two later ones say
// nothing at all. None of them is offered as the best departure, and none
// reads as dry.
func TestCompareDeparturesExplainsAWindowItCannotRecommend(t *testing.T) {
	dir := installFixture(t)

	answer := compareOf(t, map[string]any{
		"dir":            dir,
		"earliest":       "2026-12-13T07:55:00Z",
		"latest":         "2026-12-13T08:25:00Z",
		"spacingSeconds": float64(900),
		"now":            "2026-12-13T06:00:00Z",
	})
	candidates := candidatesOf(t, answer)
	if len(candidates) != 3 {
		t.Fatalf("the answer lists %d candidates, want 3: %v", len(candidates), candidates)
	}
	if _, there := answer["recommendation"]; there {
		t.Errorf("a window with no fully covered candidate recommended one: %v", answer["recommendation"])
	}
	reason, there := answer["noRecommendationReason"]
	if !there {
		t.Fatal("a window that cannot recommend gave no reason")
	}
	if reason != "no-fully-covered-candidate" {
		t.Errorf("no recommendation reason = %v, want no-fully-covered-candidate", reason)
	}
	if answer["covered"] != float64(0) {
		t.Errorf("covered = %v, want none", answer["covered"])
	}

	var straddling, silent int
	for _, candidate := range candidates {
		switch estimate := candidate["estimate"]; {
		case estimate == false:
			silent++
			if reason := candidate["noEstimateReason"]; reason != "no-trip-coverage" {
				t.Errorf("candidate no estimate reason = %v, want no-trip-coverage", reason)
			}
			for _, key := range []string{"rainMM", "wetSeconds", "peakMMPerHour"} {
				if _, there := candidate[key]; there {
					t.Errorf("a candidate the forecast never spoke for still prints %s: %v", key, candidate)
				}
			}
		case candidate["complete"] == false:
			straddling++
			if _, there := candidate["rainMM"]; !there {
				t.Errorf("a straddling candidate lost the metrics it does have: %v", candidate)
			}
			if candidate["coveragePercent"].(float64) >= 100 {
				t.Errorf("a candidate whose trip outlived the forecast claims full coverage: %v", candidate)
			}
		}
	}
	if straddling == 0 || silent == 0 {
		t.Errorf("this window was meant to show a straddling candidate and a silent one, got %d and %d: %v",
			straddling, silent, candidates)
	}
}

// TestCompareDeparturesStaleButCoveringKeepsItsRecommendation: age is measured
// from the provider's reference time and shown, and passing the freshness
// limit marks the comparison stale without withdrawing a recommendation the
// snapshot still earns (issue #1 story 25). The same window inside its limit
// says fresh, so the mark belongs to the age and not to the comparison.
func TestCompareDeparturesStaleButCoveringKeepsItsRecommendation(t *testing.T) {
	dir := installFixture(t)
	window := map[string]any{
		"dir":            dir,
		"earliest":       "2026-12-13T06:00:00Z",
		"latest":         "2026-12-13T06:30:00Z",
		"spacingSeconds": float64(900),
		"now":            "2026-12-13T08:00:00Z",
	}

	stale := compareOf(t, window)
	if stale["stale"] != true || stale["ageSeconds"] != float64(7200) {
		t.Errorf("a two-hour-old nowcast against its own fifteen-minute limit says stale=%v age=%v",
			stale["stale"], stale["ageSeconds"])
	}
	if _, there := stale["recommendation"]; !there {
		t.Errorf("a stale snapshot that covers every candidate withdrew its recommendation: %v", stale)
	}

	current := compareOf(t, withField(window, "now", "2026-12-13T06:00:00Z"))
	if current["stale"] != false {
		t.Errorf("a zero-age snapshot inside its limit is still called stale: %v", current["stale"])
	}
}

// TestCompareDeparturesAnswersTheSameTwice is the claim the whole feature
// rests on: nothing about a comparison can move between one candidate and the
// next, so the same window, route and directory answer byte for byte the same
// way twice — and a refresh that lands in between cannot change an answer
// already given, because the answer came from the one snapshot opened for it.
func TestCompareDeparturesAnswersTheSameTwice(t *testing.T) {
	dir := installFixture(t)
	fields := map[string]any{
		"dir":            dir,
		"base":           fixtureBase,
		"earliest":       "2026-12-13T06:00:00Z",
		"latest":         "2026-12-13T06:20:00Z",
		"spacingSeconds": float64(300),
		"now":            "2026-12-13T06:00:00Z",
	}
	route, err := BuildTimedRoute([]byte(straightGPX), 1, 15, false)
	if err != nil {
		t.Fatal(err)
	}
	request := requestJSON(t, withField(fields, "timedRoute", json.RawMessage(route)))

	first, err := CompareDepartures(request)
	if err != nil {
		t.Fatalf("CompareDepartures: %v", err)
	}
	second, err := CompareDepartures(request)
	if err != nil {
		t.Fatalf("CompareDepartures: %v", err)
	}
	if first != second {
		t.Errorf("the same window answered twice differently:\n%s\n%s", first, second)
	}
	if got := len(candidatesOf(t, answerJSON(t, first))); got != 5 {
		t.Errorf("the default five-minute spacing made %d candidates, want 5", got)
	}
}

func TestCompareDeparturesAcceptsPositiveSubminuteSpacing(t *testing.T) {
	dir := installFixture(t)
	answer := compareOf(t, map[string]any{
		"dir": dir, "earliest": "2026-12-13T06:00:00Z", "latest": "2026-12-13T06:02:00Z",
		"spacingSeconds": float64(30), "now": "2026-12-13T06:00:00Z",
	})
	candidates := candidatesOf(t, answer)
	if len(candidates) != 5 {
		t.Fatalf("30-second spacing produced %d candidates, want 5", len(candidates))
	}
}

// TestCompareDeparturesRefusesBadAsks: the refusals are errors, never a
// shortened window, a coarsened spacing or a defaulted field — the same rule
// every limit in this product follows.
func TestCompareDeparturesRefusesBadAsks(t *testing.T) {
	dir := installFixture(t)
	route, err := BuildTimedRoute([]byte(straightGPX), 1, 15, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, ask := range []struct {
		name   string
		fields map[string]any
		want   string
	}{
		{"a field the binding does not know", map[string]any{
			"dir": dir, "earliet": "2026-12-13T06:00:00Z", "latest": "2026-12-13T06:20:00Z",
			"timedRoute": json.RawMessage(route),
		}, "earliet"},
		{"no latest departure", map[string]any{
			"dir": dir, "earliest": "2026-12-13T06:00:00Z", "timedRoute": json.RawMessage(route),
		}, "latest"},
		{"a window that closes before it opens", map[string]any{
			"dir": dir, "earliest": "2026-12-13T07:00:00Z", "latest": "2026-12-13T06:00:00Z",
			"timedRoute": json.RawMessage(route),
		}, "precedes"},
		{"a negative spacing", map[string]any{
			"dir": dir, "earliest": "2026-12-13T06:00:00Z", "latest": "2026-12-13T06:20:00Z",
			"spacingSeconds": float64(-30), "timedRoute": json.RawMessage(route),
		}, "not a duration"},
		// Naming no interval is not the same ask as naming none: the first
		// takes the proposed default (below), the second is refused outright,
		// so the binding ranks no window the CLI would decline to rank.
		{"an interval named as none", map[string]any{
			"dir": dir, "earliest": "2026-12-13T06:00:00Z", "latest": "2026-12-13T06:20:00Z",
			"spacingSeconds": float64(0), "timedRoute": json.RawMessage(route),
		}, "not a duration"},
		{"spacing beyond the duration range", map[string]any{
			"dir": dir, "earliest": "2026-12-13T06:00:00Z", "latest": "2026-12-13T06:20:00Z",
			"spacingSeconds": float64(9223372037), "timedRoute": json.RawMessage(route),
		}, "not a duration"},
		{"a departure window with no route", map[string]any{
			"dir": dir, "earliest": "2026-12-13T06:00:00Z", "latest": "2026-12-13T06:20:00Z",
		}, "timed route"},
		{"an instant that is not one", map[string]any{
			"dir": dir, "earliest": "tomorrow", "latest": "2026-12-13T06:20:00Z",
			"timedRoute": json.RawMessage(route),
		}, "earliest"},
	} {
		ask.fields["base"] = fixtureBase
		if _, err := CompareDepartures(requestJSON(t, ask.fields)); err == nil {
			t.Errorf("%s: asked for it and got an answer instead of a refusal", ask.name)
		} else if !strings.Contains(err.Error(), ask.want) {
			t.Errorf("%s: refused with %q, which does not name %q", ask.name, err, ask.want)
		}
	}
}

func TestCompareDeparturesReportsCandidateLimit(t *testing.T) {
	dir := installFixture(t)
	answer := compareOf(t, map[string]any{
		"dir": dir, "earliest": "2026-12-13T06:00:00Z", "latest": "2026-12-13T07:00:00Z",
		"spacingSeconds": float64(1), "now": "2026-12-13T06:00:00Z",
	})
	if answer["error"] != "candidate-limit" || answer["suggestedSpacingSeconds"] != float64(60) {
		t.Fatalf("candidate limit must carry a usable spacing: %v", answer)
	}
}

// TestCompareDeparturesRefusesAnIntervalWithNothingInstalled keeps that refusal
// independent of the cache: an ask no snapshot could rank is refused as the bad
// ask it is, rather than answered as nothing being installed.
func TestCompareDeparturesRefusesAnIntervalWithNothingInstalled(t *testing.T) {
	dir := t.TempDir()
	route, err := BuildTimedRoute([]byte(straightGPX), 1, 15, false)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := CompareDepartures(requestJSON(t, map[string]any{
		"timedRoute":     json.RawMessage(route),
		"dir":            dir,
		"base":           anAddress,
		"earliest":       "2026-12-13T06:00:00Z",
		"latest":         "2026-12-13T07:00:00Z",
		"spacingSeconds": float64(0),
		"now":            "2026-12-13T06:00:00Z",
	}))
	if err == nil {
		t.Fatalf("an unrankable ask was answered instead of refused: %v", answer)
	}
	if !strings.Contains(err.Error(), "spacing") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
}

// TestCompareDeparturesDefaultsAnIntervalNobodyNamed is the other half of that
// distinction: nobody named an interval, so the proposed five minutes is what
// the answer states it compared, and the candidates are the ones that interval
// puts in the window.
func TestCompareDeparturesDefaultsAnIntervalNobodyNamed(t *testing.T) {
	dir := installFixture(t)
	answer := compareOf(t, map[string]any{
		"dir":      dir,
		"earliest": "2026-12-13T06:00:00Z",
		"latest":   "2026-12-13T06:20:00Z",
		"now":      "2026-12-13T06:00:00Z",
	})
	if answer["spacingSeconds"] != float64(300) {
		t.Errorf("the answer compares at %v, want the proposed 300 s", answer["spacingSeconds"])
	}
	if len(candidatesOf(t, answer)) != 5 {
		t.Errorf("the default interval put %v candidates in the window, want 5", len(candidatesOf(t, answer)))
	}
}

// TestCompareDeparturesSaysThereIsNothingInstalled says what an empty directory
// means yet: an absence, and the answer says so instead of comparing an hour of
// departures against nothing.
func TestCompareDeparturesSaysThereIsNothingInstalled(t *testing.T) {
	answer := compareOf(t, map[string]any{
		"dir":      t.TempDir(),
		"earliest": "2026-12-13T06:00:00Z",
		"latest":   "2026-12-13T06:20:00Z",
		"now":      "2026-12-13T06:00:00Z",
	})
	if answer["installed"] != false {
		t.Errorf("an empty directory answered %v, want installed=false", answer)
	}
	if _, there := answer["candidates"]; there {
		t.Errorf("a machine with no forecast listed candidates: %v", answer)
	}
}

// TestEvaluateTripShowsWhereAndWhenAlongTheTrip is criterion 2 at the single
// trip seam, and the screen's tap on any candidate row: the same rule says
// which minutes are wet, which are only raining, which are dry — and which
// the forecast cannot speak for, which is the difference between a short
// answer and a wrong one.
func TestEvaluateTripShowsWhereAndWhenAlongTheTrip(t *testing.T) {
	dir := installFixture(t)

	answer := evaluate(t, map[string]any{
		"dir":       dir,
		"departure": "2026-12-13T07:55:00Z",
		"now":       "2026-12-13T06:00:00Z",
		"timeline":  true,
	})
	timeline, ok := answer["timeline"].([]any)
	if !ok || len(timeline) == 0 {
		t.Fatalf("the trip carried no timeline: %v", answer)
	}
	var covered, unknown []string
	for _, one := range timeline {
		stretch, ok := one.(map[string]any)
		if !ok {
			t.Fatalf("a stretch is not an object: %v", one)
		}
		state := stretch["state"].(string)
		if state == "unknown" {
			unknown = append(unknown, state)
			if _, there := stretch["rainMM"]; there {
				t.Errorf("an unknown stretch carries a depth the forecast never said: %v", stretch)
			}
		} else {
			covered = append(covered, state)
		}
		if stretch["toNanos"].(float64) <= stretch["fromNanos"].(float64) {
			t.Errorf("a stretch runs backwards or stands still: %v", stretch)
		}
		if _, there := stretch["fromMetres"]; !there {
			t.Errorf("a stretch says when but not where: %v", stretch)
		}
	}
	if len(unknown) == 0 {
		t.Errorf("a trip that outlived the forecast showed no unknown minutes: %v", timeline)
	}
	if len(covered) == 0 {
		t.Errorf("a trip with covered minutes showed none: %v", timeline)
	}
	if last := timeline[len(timeline)-1].(map[string]any); last["toNanos"] != travelNanos(t) {
		t.Errorf("the timeline ends at %v ns, want the trip's own %v ns", last["toNanos"], travelNanos(t))
	}
	for index := 1; index < len(timeline); index++ {
		previous := timeline[index-1].(map[string]any)
		one := timeline[index].(map[string]any)
		if one["fromNanos"] != previous["toNanos"] {
			t.Errorf("stretch %d starts where the previous one did not end: %v after %v", index, one, previous)
		}
		if one["state"] == previous["state"] {
			t.Errorf("stretch %d says the same thing as the one before it: %v", index, one)
		}
	}
}

// withField returns a copy, so a window asked twice is the same window.
func withField(fields map[string]any, name string, value any) map[string]any {
	out := make(map[string]any, len(fields)+1)
	for key, one := range fields {
		out[key] = one
	}
	out[name] = value
	return out
}
