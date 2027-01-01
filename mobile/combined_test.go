// SPDX-License-Identifier: MIT

package mobile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// These runs carry the combined forecast across the interface the Android app
// is allowed to use — the published cache, the binding call, the installed
// directory — and answer offline from what arrived. They are the Android half
// of ADR 0014: the rules themselves are proven in internal/forecast, and what
// is proven here is that one refresh brings both products, that each product
// is reported as itself, and that an answer names the product of its minutes
// (issue #50 criteria 1, 2, 3, 4).
//
// The longer-range payload is the repository's own synthetic run, and the
// grid the client checks it against is narrowed to that file's extent for the
// duration of each test, which is the same stand-in the CLI and ingestion
// tests use (cmd/rainvector/combined_test.go, issue #49): five rows of six
// cells rather than the published 390 by 390.

func TestRefreshReportsUnreadableRecordAsNotice(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, cacheclient.StateName), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	cache := serveProducts(t,
		servedPublication{payload: published(t), at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
	)
	raw, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": dir, "base": cache.address()}))
	if err != nil {
		t.Fatal(err)
	}
	statusNotices, _ := answerJSON(t, raw)["notices"].([]any)
	if len(statusNotices) == 0 || statusNotices[0].(map[string]any)["code"] != "status-record-unreadable" {
		t.Fatalf("status did not report the unreadable record: %v", statusNotices)
	}
	for name, result := range map[string]map[string]any{
		"trip": evaluate(t, map[string]any{
			"dir": dir, "base": cache.address(), "departure": "2026-12-13T06:00:00Z",
		}),
		"comparison": compareOf(t, map[string]any{
			"dir": dir, "base": cache.address(), "earliest": "2026-12-13T06:00:00Z",
			"latest": "2026-12-13T06:05:00Z",
		}),
	} {
		notices, _ := result["notices"].([]any)
		if len(notices) == 0 || notices[0].(map[string]any)["code"] != "status-record-unreadable" {
			t.Errorf("%s did not report the unreadable record: %v", name, result)
		}
	}
	answer := refresh(t, cache.address(), dir)
	one := productOf(t, answer, "nowcast")
	notices, _ := one["notices"].([]any)
	if len(notices) == 0 || notices[0].(map[string]any)["code"] != "record-unreadable" {
		t.Fatalf("unreadable record did not carry its notice: %v", one)
	}
}

func TestAllUnreadableProductsReportFailure(t *testing.T) {
	dir := t.TempDir()
	cache := serveProducts(t,
		servedPublication{payload: published(t), at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
	)
	refresh(t, cache.address(), dir)
	corruptInstalledProduct(t, dir, cache, "nowcast")
	for name, result := range map[string]map[string]any{
		"trip": evaluate(t, map[string]any{
			"dir": dir, "base": cache.address(), "departure": "2026-12-13T06:00:00Z",
		}),
		"comparison": compareOf(t, map[string]any{
			"dir": dir, "base": cache.address(), "earliest": "2026-12-13T06:00:00Z",
			"latest": "2026-12-13T06:05:00Z",
		}),
	} {
		products, _ := result["products"].([]any)
		if result["error"] != "unreadable-payload" || len(products) != 1 || products[0] != "nowcast" {
			t.Errorf("%s did not name the unreadable forecast: %v", name, result)
		}
	}
}

// narrowerLongerRangeGrid narrows the pinned longer-range grid to the synthetic
// run's extent for the duration of one test and puts the pin back afterwards.
func narrowerLongerRangeGrid(t *testing.T) {
	t.Helper()
	for n, product := range snapshot.Products {
		if product.Key != snapshot.LongerRangeProduct.Key {
			continue
		}
		before := product.Domain.Grid
		product.Domain.Grid = snapshot.Extent{
			Rows: 5, Columns: 6,
			XOffset: -1.0, YOffset: 48.5, XSize: 2.0, YSize: 1.0,
			Units:  "degrees_east,degrees_north",
			Origin: "LL",
		}
		snapshot.Products[n] = product
		t.Cleanup(func() {
			product.Domain.Grid = before
			snapshot.Products[n] = product
		})
		return
	}
	t.Fatal("the longer-range product is not in the product table")
}

// harmonieCyclePayload turns one committed synthetic cycle into the payload a
// cache would serve for it, the way the CLI tests publish it.
func harmonieCyclePayload(t *testing.T, cycle string, published time.Time) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(testdata, "harmonie", "synthetic-"+cycle+".nc"))
	if err != nil {
		t.Fatalf("the synthetic %s cycle cannot be read: %v", cycle, err)
	}
	file, err := knmi.OpenHarmonie("uwcw-ha-det-nl-2km_"+cycle+"_total-precipitation-accumulation-01h-gl.nc", body)
	if err != nil {
		t.Fatalf("the synthetic %s cycle cannot be opened: %v", cycle, err)
	}
	defer file.Close()
	forecast, err := snapshot.KNMIHarmonie(file, knmi.FileRevision{
		Size: int64(len(body)), Created: published, LastModified: published, Bracketed: true,
	})
	if err != nil {
		t.Fatalf("the synthetic %s cycle cannot be normalized: %v", cycle, err)
	}
	payload, err := snapshot.Encode(forecast)
	if err != nil {
		t.Fatalf("the synthetic %s cycle cannot be encoded: %v", cycle, err)
	}
	return payload
}

// decemberModelPayload is the synthetic model cycle for the same hours as the
// December radar pair, so a test can put two *current* products on one trip
// (cmd/rainvector/combined_test.go proves the same pair at the CLI seam).
func decemberModelPayload(t *testing.T) []byte {
	t.Helper()
	return harmonieCyclePayload(t, "20261213T06", time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC))
}

// slowRoute times the shared straight GPX at one kilometre an hour: the
// 2.7 km track takes two hours and forty-four minutes, so its last three
// quarters are minutes the nowcast cannot reach and only the model can ever
// speak for — the trip the combined forecast exists to answer (DESIGN.md
// 6.4, issue #50 criterion 4).
func slowRoute(t *testing.T) json.RawMessage {
	t.Helper()
	timed, err := BuildTimedRoute([]byte(straightGPX), 1, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	return json.RawMessage(timed)
}

// evaluateSlow asks one departure of the slow route, naming whatever source
// the fields do.
func evaluateSlow(t *testing.T, fields map[string]any) map[string]any {
	t.Helper()
	fields["timedRoute"] = slowRoute(t)
	out, err := EvaluateTrip(requestJSON(t, fields))
	if err != nil {
		t.Fatalf("EvaluateTrip: %v", err)
	}
	return answerJSON(t, out)
}

// compareSlow compares one window of the slow route.
func compareSlow(t *testing.T, fields map[string]any) map[string]any {
	t.Helper()
	fields["timedRoute"] = slowRoute(t)
	out, err := CompareDepartures(requestJSON(t, fields))
	if err != nil {
		t.Fatalf("CompareDepartures: %v", err)
	}
	return answerJSON(t, out)
}

// productOf reads one product's part of a refresh or status answer.
func productOf(t *testing.T, answer map[string]any, key string) map[string]any {
	t.Helper()
	list, _ := answer["products"].([]any)
	if list == nil {
		t.Fatalf("the answer carries no products: %v", answer)
	}
	for _, one := range list {
		product, _ := one.(map[string]any)
		if name, _ := product["product"].(string); name == key {
			return product
		}
	}
	t.Fatalf("the answer carries no %s product: %v", key, answer)
	return nil
}

// TestOneRefreshBringsBothProductsAndReportsEach is issue #50 criterion 2 at
// the binding seam: one explicit refresh action attempts both products of one
// cache, installs each that proves itself, and states each outcome — not the
// pair's least common denominator.
func TestOneRefreshBringsBothProductsAndReportsEach(t *testing.T) {
	narrowerLongerRangeGrid(t)
	cache := serveProducts(t,
		servedPublication{payload: published(t), at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
		servedPublication{payload: decemberModelPayload(t), at: time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC)},
	)
	dir := t.TempDir()

	answer := refresh(t, cache.address(), dir)
	if answer["status"] != "ok" {
		t.Fatalf("a refresh that installed both products answered %v: %v", answer["status"], answer)
	}
	nowcast := productOf(t, answer, "nowcast")
	if nowcast["status"] != "refreshed" {
		t.Errorf("the nowcast answered %v, not refreshed", nowcast["status"])
	}
	model := productOf(t, answer, "longer-range")
	if model["status"] != "refreshed" {
		t.Errorf("the longer-range forecast answered %v, not refreshed", model["status"])
	}
	for key, want := range map[string]string{
		"nowcast":      referenceTime,
		"longer-range": "2026-12-13T06:00:00Z",
	} {
		snapshot, _ := productOf(t, answer, key)["snapshot"].(map[string]any)
		if snapshot == nil {
			t.Fatalf("the refreshed %s names no installed snapshot", key)
		}
		if snapshot["reference"] != want {
			t.Errorf("the installed %s claims reference=%v, not %s", key, snapshot["reference"], want)
		}
	}

	// Asking the same cache again costs no bytes and says so per product.
	second := refresh(t, cache.address(), dir)
	if second["status"] != "ok" {
		t.Fatalf("asking a cache with nothing new answered %v", second["status"])
	}
	for _, key := range []string{"nowcast", "longer-range"} {
		if productOf(t, second, key)["status"] != "current" {
			t.Errorf("the %s answered %v, not current", key, productOf(t, second, key)["status"])
		}
	}
}

// TestOneRefreshReportsEachProductWhenOneIsBroken is issue #50 criterion 2's
// independence half: one product's broken publication cannot cost the
// traveler the other, and the answer says which one failed and which one
// came off — an aggregate that only reads as much as the outcomes say.
func TestOneRefreshReportsEachProductWhenOneIsBroken(t *testing.T) {
	narrowerLongerRangeGrid(t)
	radar := published(t)
	model := decemberModelPayload(t)
	cache := serveProducts(t,
		servedPublication{payload: radar, at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
		servedPublication{payload: model, at: time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC)},
	)
	rotObject(t, cache.root, model)
	dir := t.TempDir()

	answer := refresh(t, cache.address(), dir)
	if answer["status"] != "partial" {
		t.Fatalf("one broken product answered %v, not partial: %v", answer["status"], answer)
	}
	nowcast := productOf(t, answer, "nowcast")
	if nowcast["status"] != "refreshed" {
		t.Errorf("a broken model cost the traveler the nowcast: %v", nowcast)
	}
	product := productOf(t, answer, "longer-range")
	if product["status"] != "failed" {
		t.Fatalf("the broken product answered %v, not failed", product["status"])
	}
	if kind, _ := product["kind"].(string); kind == "" {
		t.Errorf("the failed %s names no kind: %v", "longer-range", product)
	}
	if _, there := product["snapshot"]; there {
		t.Errorf("the failed %s installed something anyway: %v", "longer-range", product)
	}

	// Status after the partial refresh: one product installed, the other
	// simply not there — freshness and coverage never conflated (criterion
	// 2's last clause belongs to the status panel).
	statusRaw, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": dir, "base": cache.address()}))
	if err != nil {
		t.Fatalf("SnapshotStatus: %v", err)
	}
	status := answerJSON(t, statusRaw)
	if status["installed"] != true {
		t.Errorf("a directory holding the nowcast says nothing is installed: %v", status)
	}
	if held := productOf(t, status, "nowcast"); held["installed"] != true {
		t.Errorf("the refreshed nowcast is not installed in the status: %v", held)
	}
	if absent := productOf(t, status, "longer-range"); absent["installed"] != false {
		t.Errorf("the product that never arrived reads as installed: %v", absent)
	}
}

// TestRefreshOfACacheThatPublishesOnlyTheNowcast is the self-hosted case the
// product table promises (issue #49 criterion 3): a cache may hold the radar
// alone, and that is a configuration, not a failure — said as its own outcome
// with its own note, while the aggregate stays honest.
func TestRefreshOfACacheThatPublishesOnlyTheNowcast(t *testing.T) {
	cache := serveProducts(t,
		servedPublication{payload: published(t), at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
	)
	dir := t.TempDir()

	answer := refresh(t, cache.address(), dir)
	if answer["status"] != "ok" {
		t.Fatalf("a cache that publishes the radar alone answered %v, not ok: %v", answer["status"], answer)
	}
	if productOf(t, answer, "nowcast")["status"] != "refreshed" {
		t.Errorf("the nowcast did not arrive from a cache that publishes it")
	}
	product := productOf(t, answer, "longer-range")
	if product["status"] != "absent" {
		t.Errorf("a cache holding no model answered %v, not absent", product["status"])
	}
	notes, _ := product["notes"].([]any)
	if !containsNote(notes, "publishes no longer-range") {
		t.Errorf("the absent product says nothing about the cache's offer: %v", product)
	}
}

// TestRefreshWithNobodyAnsweringFailsBothProductsAndKeepsWhatStands is
// criterion 2's offline half: a refresh that reaches nobody fails as itself,
// says so per product, and the machine keeps answering from the last good
// forecasts of whichever product it ever had.
func TestRefreshWithNobodyAnsweringFailsBothProductsAndKeepsWhatStands(t *testing.T) {
	narrowerLongerRangeGrid(t)
	cache := serveProducts(t,
		servedPublication{payload: published(t), at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
		servedPublication{payload: decemberModelPayload(t), at: time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC)},
	)
	dir := t.TempDir()
	if answer := refresh(t, cache.address(), dir); answer["status"] != "ok" {
		t.Fatalf("installing the fixture: %v", answer)
	}
	cache.server.Close()

	answer := refresh(t, cache.address(), dir)
	if answer["status"] != "failed" {
		t.Fatalf("a refresh that reached nobody answered %v, not failed", answer["status"])
	}
	for _, key := range []string{"nowcast", "longer-range"} {
		product := productOf(t, answer, key)
		if product["status"] != "failed" {
			t.Errorf("the %s answered %v, not failed", key, product["status"])
		}
		if kind, _ := product["kind"].(string); kind != "unavailable" {
			t.Errorf("the %s failed as %q, not unavailable", key, kind)
		}
		installed, _ := product["installed"].(map[string]any)
		if installed == nil {
			t.Fatalf("the failed %s does not say what it left in place: %v", key, product)
		}
	}

	// And the machine still knows its weather: the last good snapshots stand
	// for their products, aged as they were.
	statusRaw, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": dir, "base": cache.address(), "now": "2026-12-13T06:10:00Z"}))
	if err != nil {
		t.Fatalf("SnapshotStatus: %v", err)
	}
	status := answerJSON(t, statusRaw)
	for key, want := range map[string]string{
		"nowcast":      "2026-12-13T06:00:00Z",
		"longer-range": "2026-12-13T06:00:00Z",
	} {
		held := productOf(t, status, key)
		if held["installed"] != true || held["reference"] != want {
			t.Errorf("after the failure the %s reads installed=%v reference=%v", key, held["installed"], held["reference"])
		}
	}
}

// bothFixture installs both products from one December cache and hands back
// the directory, leaving the cache answering.
func bothFixture(t *testing.T) (string, *servedCache) {
	t.Helper()
	narrowerLongerRangeGrid(t)
	cache := serveProducts(t,
		servedPublication{payload: published(t), at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
		servedPublication{payload: decemberModelPayload(t), at: time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC)},
	)
	dir := t.TempDir()
	if answer := refresh(t, cache.address(), dir); answer["status"] != "ok" {
		t.Fatalf("installing both products: %v", answer)
	}
	return dir, cache
}

// TestSnapshotStatusStatesEachProductsOwnVerdict is criterion 3's weather
// panel: each product's age judged against its own limit — the model run is
// never stale merely for being older than the radar, and the radar is stale
// two quarters after its reference time however young the model looks.
func TestSnapshotStatusStatesEachProductsOwnVerdict(t *testing.T) {
	dir, cache := bothFixture(t)

	statusRaw, err := SnapshotStatus(requestJSON(t, map[string]any{
		"dir": dir, "base": cache.address(), "now": "2026-12-13T08:00:00Z",
	}))
	if err != nil {
		t.Fatalf("SnapshotStatus: %v", err)
	}
	status := answerJSON(t, statusRaw)
	if status["installed"] != true {
		t.Fatalf("a directory holding both products says nothing is installed: %v", status)
	}

	nowcast := productOf(t, status, "nowcast")
	if nowcast["installed"] != true || nowcast["reference"] != referenceTime {
		t.Fatalf("the nowcast reads %v", nowcast)
	}
	if nowcast["staleAfterSeconds"] != float64(15*60) || nowcast["stale"] != true {
		t.Errorf("a two-hour-old nowcast does not state its own 15-minute limit and verdict: %v", nowcast)
	}
	if nowcast["intervalSeconds"] != float64(300) {
		t.Errorf("the nowcast states interval %v, not five minutes", nowcast["intervalSeconds"])
	}
	if nowcast["measuredFrom"] != "2026-12-13T05:55:00Z" {
		t.Errorf("the nowcast's measured span is not stated: %v..%v", nowcast["measuredFrom"], nowcast["measuredTo"])
	}
	if _, there := nowcast["provenance"].([]any); !there {
		t.Errorf("the nowcast credits nothing: %v", nowcast)
	}

	model := productOf(t, status, "longer-range")
	if model["installed"] != true {
		t.Fatalf("the longer-range forecast reads %v", model)
	}
	if model["staleAfterSeconds"] != float64(5*60*60) || model["stale"] != false {
		t.Errorf("a two-hour-old model run must not be stale at its own five-hour limit: %v", model)
	}
	if model["intervalSeconds"] != float64(3600) {
		t.Errorf("the model states interval %v, not one hour", model["intervalSeconds"])
	}
	if units, _ := model["cellUnits"].(string); units == "" {
		t.Errorf("the model states no cell resolution: %v", model)
	}
	if _, there := model["measuredFrom"]; there {
		t.Errorf("the model is credited with a measured span it never had: %v..%v", model["measuredFrom"], model["measuredTo"])
	}
}

// TestEvaluateTripCreditsEachMinuteToItsProduct is criteria 3 and 4 at the
// trip seam: a trip whose first two hours the radar speaks for and whose rest
// only the model reaches comes back complete, with each product credited to
// the minute, every stretch naming its product, and the model's hourly
// interval stated where a five-minute mind would otherwise assume five
// minutes.
func TestEvaluateTripCreditsEachMinuteToItsProduct(t *testing.T) {
	dir, cache := bothFixture(t)

	answer := evaluateSlow(t, map[string]any{
		"dir": dir, "base": cache.address(),
		"departure": "2026-12-13T06:00:00Z", "now": "2026-12-13T06:00:00Z",
		"timeline": true,
	})
	if answer["installed"] != true || answer["estimate"] != true || answer["complete"] != true {
		t.Fatalf("two current products did not complete the trip: %v", summaryOf(answer))
	}
	nowcast := productOf(t, answer, "nowcast")
	if nowcast["coveredSeconds"] != float64(2*60*60) {
		t.Errorf("the nowcast was credited with %v s, not its whole two-hour horizon", nowcast["coveredSeconds"])
	}
	if nowcast["stale"] != false {
		t.Errorf("the current nowcast reads stale: %v", nowcast)
	}
	model := productOf(t, answer, "longer-range")
	if model["installed"] != true || model["absent"] == true {
		t.Fatalf("the longer-range forecast is missing from the answer: %v", model)
	}
	switch tail := model["coveredSeconds"].(float64); {
	case tail == 0:
		t.Errorf("the model answered no minute of a trip running past the radar's horizon")
	case tail >= 2*60*60:
		t.Errorf("the model was credited with %v s, more than the minutes past the horizon", tail)
	}
	if model["intervalSeconds"] != float64(3600) {
		t.Errorf("the answer hides the model's hourly interval: %v", model["intervalSeconds"])
	}
	if answer["stale"] != false {
		t.Errorf("a trip answered wholly by current products was called stale: %v", answer["stale"])
	}

	timeline, _ := answer["timeline"].([]any)
	if timeline == nil {
		t.Fatalf("the trip carries no timeline: %v", answer)
	}
	if last := timeline[len(timeline)-1].(map[string]any); last["product"] != "longer-range" {
		t.Errorf("the minutes past the nowcast's horizon name %v as their product", last["product"])
	}
	for _, one := range timeline {
		stretch := one.(map[string]any)
		if stretch["state"] == "unknown" {
			t.Errorf("a complete trip carries an unknown stretch: %v", stretch)
		}
	}
}

// TestEvaluateTripAnswersInstalledWeatherForACacheItWasNeverAsked keeps the
// installed snapshot's rule over both products: a source chosen but never
// refreshed is not a reason to stop answering offline. The installed weather
// answers, each block naming the cache its bytes came from, and the answer
// says it did not ask that cache (issue #43 criterion 5; ADR 0012 as
// amended, issue #49 criterion 5). No request goes to the new address: the
// serving witness below proves nobody dialed it.
func TestEvaluateTripAnswersInstalledWeatherForACacheItWasNeverAsked(t *testing.T) {
	dir, cache := bothFixture(t)
	never := serveWitnessed(t, published(t),
		time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), "", "",
	)

	answer := evaluateSlow(t, map[string]any{
		"dir": dir, "base": never.address(),
		"departure": "2026-12-13T06:00:00Z", "now": "2026-12-13T06:00:00Z",
	})
	if answer["installed"] != true {
		t.Fatalf("the installed weather stopped answering for a source it was never asked of: %v", summaryOf(answer))
	}
	for _, key := range []string{"nowcast", "longer-range"} {
		held := productOf(t, answer, key)
		if held["installed"] != true {
			t.Errorf("the %s stopped answering after a source change", key)
		}
		if from, _ := held["base"].(string); strings.TrimRight(from, "/") != strings.TrimRight(cache.address(), "/") {
			t.Errorf("the %s block credits %v for weather %s sent", key, from, cache.address())
		}
	}
	if asked := never.hits.Load(); asked != 0 {
		t.Errorf("an offline read dialled the selected cache %d times", asked)
	}
	statusRaw, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": dir, "base": never.address()}))
	if err != nil {
		t.Fatalf("SnapshotStatus: %v", err)
	}
	status := answerJSON(t, statusRaw)
	if status["installed"] != true {
		t.Fatalf("the status said nothing stands installed after a source change: %v", status)
	}
	for _, key := range []string{"nowcast", "longer-range"} {
		if productOf(t, status, key)["installed"] != true {
			t.Errorf("the %s reads uninstalled for a source the weather has not moved to yet", key)
		}
	}
}

func TestStatusCarriesStructuredProvenance(t *testing.T) {
	dir, cache := bothFixture(t)
	raw, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": dir, "base": cache.address()}))
	if err != nil {
		t.Fatal(err)
	}
	answer := answerJSON(t, raw)
	parts, _ := answer["provenanceParts"].([]any)
	found := map[string]bool{}
	for _, rawPart := range parts {
		part := rawPart.(map[string]any)
		code := part["code"].(string)
		found[code] = true
		if code == "external-modification" {
			t.Errorf("a first-party transformation was not structured: %v", part)
		}
	}
	for _, code := range []string{"source", "attribution", "radar-rates", "model-quantization", "model-cycle"} {
		if !found[code] {
			t.Errorf("provenance lacks %s: %v", code, parts)
		}
	}
	for name, result := range map[string]map[string]any{
		"trip": evaluate(t, map[string]any{
			"dir": dir, "base": cache.address(), "departure": "2026-12-13T06:00:00Z",
		}),
		"comparison": compareOf(t, map[string]any{
			"dir": dir, "base": cache.address(), "earliest": "2026-12-13T06:00:00Z",
			"latest": "2026-12-13T06:05:00Z",
		}),
	} {
		if entries, _ := result["provenanceParts"].([]any); len(entries) == 0 {
			t.Errorf("%s lost structured provenance: %v", name, result)
		}
	}
}

// TestUnreadableProductIsNamedAndTheAnswerContinues is ADR 0014's third way
// a product gives up a minute — it cannot be read at all — stated as a
// failure and not as dry weather: the radar's minutes still answer, the tail
// is uncovered, and the answer says the model's bytes were not there.
func TestUnreadableProductIsNamedAndTheAnswerContinues(t *testing.T) {
	dir, cache := bothFixture(t)
	corruptInstalledProduct(t, dir, cache, "longer-range")

	answer := evaluateSlow(t, map[string]any{
		"dir": dir, "base": cache.address(),
		"departure": "2026-12-13T06:00:00Z", "now": "2026-12-13T06:00:00Z",
	})
	if answer["installed"] != true {
		t.Fatalf("a damaged model says nothing is installed: %v", summaryOf(answer))
	}
	if answer["complete"] == true {
		t.Errorf("the minutes only the damaged model could reach read as covered")
	}
	model := productOf(t, answer, "longer-range")
	if failure, _ := model["failure"].(string); failure == "" {
		t.Errorf("the unreadable product is not named as a failure: %v", model)
	}
	notes, _ := answer["notes"].([]any)
	if !containsNote(notes, "longer-range") {
		t.Errorf("the answer's notes say nothing about the damaged product: %v", answer["notes"])
	}
	nowcast := productOf(t, answer, "nowcast")
	if nowcast["coveredSeconds"] != float64(2*60*60) {
		t.Errorf("the readable product's minutes were lost with the unreadable one: %v", nowcast["coveredSeconds"])
	}
}

// TestCompareDeparturesFoldsProductsAndRecommends is criterion 5 at the
// window seam: every candidate answers from the same products at the same
// answer time, the folded table says who spoke for the window, and each
// candidate row says who spoke for it.
func TestCompareDeparturesFoldsProductsAndRecommends(t *testing.T) {
	dir, cache := bothFixture(t)

	answer := compareSlow(t, map[string]any{
		"dir": dir, "base": cache.address(),
		"earliest": "2026-12-13T06:00:00Z", "latest": "2026-12-13T06:30:00Z",
		"spacingSeconds": float64(15 * 60), "now": "2026-12-13T06:15:00Z",
	})
	if answer["installed"] != true {
		t.Fatalf("the comparison found nothing installed: %v", summaryOf(answer))
	}
	if answer["covered"] == float64(0) {
		t.Errorf("two current products covering every candidate called none fully covered: %v", summaryOf(answer))
	}
	recommendation := objectOf(t, answer, "recommendation")
	recProducts := recommendProducts(t, recommendation)
	if recProducts["nowcast"] == nil || recProducts["nowcast"].(map[string]any)["coveredSeconds"] == float64(0) {
		t.Errorf("the recommendation names no nowcast minutes: %v", recommendation)
	}
	if recProducts["longer-range"] == nil || recProducts["longer-range"].(map[string]any)["coveredSeconds"] == float64(0) {
		t.Errorf("a 2h44m trip recommended at all was answered wholly inside the radar's horizon: %v", recProducts["longer-range"])
	}
	if timeline, _ := recommendation["timeline"].([]any); timeline == nil {
		t.Errorf("the recommendation carries no timeline: %v", summaryOf(recommendation))
	} else if last := timeline[len(timeline)-1].(map[string]any); last["product"] != "longer-range" {
		t.Errorf("the recommendation's tail names %v as its product", last["product"])
	}
}

// TestLateDeparturesRecommendNothingWithoutTheModel is criterion 4's honest
// refusal and the "late departures" probe: without the second product, the
// nowcast's horizon is the horizon — candidates whose trips run past it stay
// visible with their partial numbers, are never ranked, and no row that the
// radar could not finish is ever dry.
func TestLateDeparturesRecommendNothingWithoutTheModel(t *testing.T) {
	narrowerLongerRangeGrid(t)
	cache := serveProducts(t,
		servedPublication{payload: published(t), at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
	)
	dir := t.TempDir()
	if answer := refresh(t, cache.address(), dir); answer["status"] != "ok" {
		t.Fatalf("installing the radar alone: %v", answer)
	}

	answer := compareSlow(t, map[string]any{
		"dir": dir, "base": cache.address(),
		"earliest": "2026-12-13T07:45:00Z", "latest": "2026-12-13T08:30:00Z",
		"spacingSeconds": float64(15 * 60), "now": "2026-12-13T07:50:00Z",
	})
	if answer["covered"] != float64(0) {
		t.Errorf("candidates running past the nowcast's validity were counted fully covered: %v", summaryOf(answer))
	}
	if _, there := answer["recommendation"]; there {
		t.Errorf("a wholly uncovered window recommended a departure")
	}
	if reason, _ := answer["noRecommendationReason"].(string); reason == "" {
		t.Errorf("the absence of a recommendation is unexplained: %v", summaryOf(answer))
	}
	for _, candidate := range candidatesOf(t, answer) {
		if candidate["complete"] == true {
			t.Errorf("a candidate past the horizon claims a complete trip: %v", candidate)
		}
		if candidate["estimate"] != false {
			if covered, _ := candidate["coveredSeconds"].(float64); covered == 0 {
				t.Errorf("a candidate the radar finished speaking during reads dry: %v", candidate)
			}
		}
	}
}

// TestLateDeparturesReachTheModelWhenOneIsInstalled is the other half of the
// horizon: the same window the radar-alone directory refused is fully
// answerable once the longer-range product stands beside it, and the answer
// says so per product (DESIGN.md 6.4).
func TestLateDeparturesReachTheModelWhenOneIsInstalled(t *testing.T) {
	dir, cache := bothFixture(t)

	answer := compareSlow(t, map[string]any{
		"dir": dir, "base": cache.address(),
		"earliest": "2026-12-13T07:45:00Z", "latest": "2026-12-13T08:30:00Z",
		"spacingSeconds": float64(15 * 60), "now": "2026-12-13T07:50:00Z",
	})
	if answer["covered"] == float64(0) {
		t.Errorf("the installed model did not extend the window's coverage: %v", summaryOf(answer))
	}
	if recommendation, ok := answer["recommendation"].(map[string]any); !ok {
		t.Errorf("a window the model completes recommended nothing: %v", summaryOf(answer))
	} else if products := recommendProducts(t, recommendation); products["longer-range"] == nil ||
		products["longer-range"].(map[string]any)["coveredSeconds"] == float64(0) {
		t.Errorf("a recommended late departure did not say the model answered its hours: %v", recommendation)
	}
}

func summaryOf(answer map[string]any) map[string]any {
	summary := map[string]any{}
	for _, key := range []string{"status", "installed", "estimate", "complete", "covered", "noRecommendationReason", "stale"} {
		if value, there := answer[key]; there {
			summary[key] = value
		}
	}
	if products, there := answer["products"]; there {
		summary["products"] = products
	}
	return summary
}

func recommendProducts(t *testing.T, recommendation map[string]any) map[string]any {
	t.Helper()
	list, _ := recommendation["products"].([]any)
	if list == nil {
		t.Fatalf("the recommendation names no products: %v", recommendation)
	}
	byName := map[string]any{}
	for _, one := range list {
		product := one.(map[string]any)
		byName[product["product"].(string)] = product
	}
	return byName
}

// corruptInstalledProduct damages the payload one product's record names in
// this directory, leaving the record itself standing.
func corruptInstalledProduct(t *testing.T, dir string, cache *servedCache, key string) {
	t.Helper()
	product, ok := snapshot.ProductForKey(key)
	if !ok {
		t.Fatalf("no product is filed under %q", key)
	}
	base, err := canonicalBase(cache.address())
	if err != nil {
		t.Fatal(err)
	}
	book, _ := cacheclient.ReadBook(dir)
	state := book.Record(base, product)
	if state.File == "" {
		t.Fatalf("the %s product has no record here", key)
	}
	corruptFile(t, filepath.Join(dir, state.File))
}

// installedNowcast says a refresh brought the radar cleanly, which is what
// "the fixture installed" means at a cache that may also state it publishes
// no model (issue #49 criterion 3).
func installedNowcast(t *testing.T, answer map[string]any) bool {
	return answer["status"] == "ok" && productOf(t, answer, "nowcast")["status"] == "refreshed"
}

// TestRefreshOfOneProductAsksNothingOfTheOther is the app's stop lever
// between the two attempts one refresh action makes: a gomobile call cannot
// be cancelled once it starts, so the binding lets one call name one product
// and the app checks whether the traveler still wants the other between the
// calls (issue #50 criterion 1).
func TestRefreshOfOneProductAsksNothingOfTheOther(t *testing.T) {
	narrowerLongerRangeGrid(t)
	dir, cache := bothFixture(t)

	// A directory this fixture just installed already holds both products;
	// a filtered refresh of one answers for one, and never queries the
	// other product's address.
	before := len(cache.requested())
	out, err := RefreshFromCache(requestJSON(t, map[string]any{
		"dir": dir, "base": cache.address(), "product": "nowcast",
	}))
	if err != nil {
		t.Fatalf("RefreshFromCache: %v", err)
	}
	answer := answerJSON(t, out)
	if answer["status"] != "ok" {
		t.Fatalf("a refresh of the nowcast answered %v: %v", answer["status"], answer)
	}
	list, _ := answer["products"].([]any)
	if len(list) != 1 {
		t.Fatalf("a filtered refresh reported %v products: %v", len(list), answer)
	}
	if got, _ := list[0].(map[string]any)["product"]; got != "nowcast" {
		t.Fatalf("the filtered refresh answered for %v: %v", got, answer)
	}

	// Which address that call queried, and which it did not: the model's
	// path was asked for no more than a current refresh would ask.
	nowcast := ""
	for _, path := range cache.requested()[before:] {
		if strings.Contains(path, "nl-model") {
			nowcast = path
		}
	}
	if nowcast != "" {
		t.Fatalf("a refresh filtered to the nowcast queried the model at %q", nowcast)
	}

	// And a product this build does not know fails loudly rather than
	// quietly refreshing something else.
	if _, err := RefreshFromCache(requestJSON(t, map[string]any{
		"dir": dir, "base": cache.address(), "product": "severe-nowcast",
	})); err == nil {
		t.Fatal("a filter naming no known product was accepted")
	}
}

// TestStaleNowcastFreshModelSaysWhichIsWhich is the freshness half of ADR
// 0014 crossing the binding: a trip leaning on old radar while the model
// stands fresh is stale in aggregate, stale on the radar's row, and fresh on
// the model's — the aggregate never overstates or hides which product aged.
func TestStaleNowcastFreshModelSaysWhichIsWhich(t *testing.T) {
	narrowerLongerRangeGrid(t)
	dir, cache := bothFixture(t)

	answer := evaluateSlow(t, map[string]any{
		"dir": dir, "base": cache.address(),
		"departure": "2026-12-13T07:30:00Z", "now": "2026-12-13T07:00:00Z",
	})
	// An hour after both references: the nowcast is stale at its own
	// fifteen minutes, and the core's priority is current first, stale
	// second — the model, an hour into its five-hour limit, answers every
	// minute it reaches, and the stale radar is left unused, visible as the
	// old forecast it is rather than hidden (ADR 0014; the CLI decides the
	// same way, which is the match issue #50 asks for).
	held := productOf(t, answer, "nowcast")
	if held["stale"] != true {
		t.Fatalf("a one-hour-old nowcast is not stale at its own limit: %v", held)
	}
	heldModel := productOf(t, answer, "longer-range")
	if heldModel["stale"] != false {
		t.Errorf("the model an hour into its own limit is stale: %v", heldModel)
	}
	if v, ok := heldModel["coveredSeconds"].(float64); !ok || v <= 0 {
		t.Fatalf("the fresh model did not take the minutes the stale nowcast would have spoken for: %v", summaryOf(answer))
	}
	if answer["stale"] != false {
		t.Errorf("a product that spoke no minute makes the answer stale: %v", summaryOf(answer))
	}

	// And once both products have aged — five and a half hours on, past
	// their own limits — the stale nowcast speaks again for the minutes the
	// model cannot: it is the closer forecast, and a second pass over stale
	// weather is what a traveler who left the phone at home gets. Both rows
	// say stale, and so does the answer (ADR 0014; issue #50 criterion 2).
	aged := evaluateSlow(t, map[string]any{
		"dir": dir, "base": cache.address(),
		"departure": "2026-12-13T06:00:00Z", "now": "2026-12-13T11:30:00Z",
	})
	if aged["stale"] != true {
		t.Errorf("nothing answers from stale weather: %v", summaryOf(aged))
	}
	if spoke := productOf(t, aged, "nowcast"); spoke["stale"] != true {
		t.Errorf("the stale nowcast did not say stale: %v", summaryOf(aged))
	} else {
		spokeNames(t, aged, "nowcast")
	}
	if tail := productOf(t, aged, "longer-range"); tail["stale"] != true {
		t.Errorf("the model did not say stale at the end of its own limit: %v", summaryOf(aged))
	} else {
		spokeNames(t, aged, "longer-range")
	}
}
