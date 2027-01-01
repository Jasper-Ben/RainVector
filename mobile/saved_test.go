// SPDX-License-Identifier: MIT

package mobile

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestSavedRouteNameProblemMatchesStore(t *testing.T) {
	tests := []struct {
		name, problem string
	}{
		{"\u0085 ", "empty"},
		{strings.Repeat("é", 101), "too-long"},
		{strings.Repeat("é", 100), ""},
		{strings.Repeat("a", 200) + "\u0085", ""},
	}
	for _, test := range tests {
		if got := SavedRouteNameProblem(test.name); got != test.problem {
			t.Fatalf("SavedRouteNameProblem(%q) = %q, want %q", test.name, got, test.problem)
		}
	}
	saved := saveTheFixture(t, t.TempDir(), strings.Repeat("a", 200)+"\u0085")
	if saved["name"] != strings.Repeat("a", 200) {
		t.Fatalf("stored name = %q", saved["name"])
	}
}

// saveTheFixture stores the straight fixture's one segment at 15 km/h under
// one name, and returns the record the save answered with.
func saveTheFixture(t *testing.T, dir, name string) map[string]any {
	t.Helper()
	out, err := SaveRoute(requestJSON(t, map[string]any{
		"dir":       dir,
		"name":      name,
		"gpxBase64": base64.StdEncoding.EncodeToString([]byte(straightGPX)),
		"segment":   1,
		"speedKMH":  15.0,
	}))
	if err != nil {
		t.Fatalf("SaveRoute(%s): %v", name, err)
	}
	return answerJSON(t, out)
}

func listTheSaved(t *testing.T, dir string) []map[string]any {
	t.Helper()
	out, err := ListSavedRoutes(requestJSON(t, map[string]any{"dir": dir}))
	if err != nil {
		t.Fatalf("ListSavedRoutes: %v", err)
	}
	answer := answerJSON(t, out)
	var routes []map[string]any
	raw, err := json.Marshal(answer["routes"])
	if err != nil {
		t.Fatalf("the list is not records (%v):\n%s", err, out)
	}
	if err := json.Unmarshal(raw, &routes); err != nil {
		t.Fatalf("the list holds what instead of records (%v):\n%s", err, out)
	}
	return routes
}

// recordFields is what a saved route saved with a speed states about itself:
// an identity, the name the traveler chose, when it was put away, and the
// segment with the clock that times it. Nothing else belongs to a saved
// route — above all no departure, which is the promise that saving a route
// records no trip (issue #1 stories 10 and 11, GLOSSARY "Saved route"). A
// route saved without a preference states the same list without the clock:
// "optionally" means absent, not defaulted (issue #16 story 10).
var recordFields = []string{"description", "id", "name", "savedAt", "segment", "speedKMH", "summary", "travel"}

func assertRecordFields(t *testing.T, record map[string]any, where string, want ...string) {
	t.Helper()
	if want == nil {
		want = recordFields
	}
	keys := make([]string, 0, len(record))
	for key := range record {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if got := strings.Join(keys, ","); got != strings.Join(want, ",") {
		t.Errorf("the %s states [%s], not [%s]: %v", where, got, strings.Join(want, ","), record)
	}
}

func TestLegacySavedRouteGetsStructuredDescription(t *testing.T) {
	dir := t.TempDir()
	raw, err := SaveRoute(requestJSON(t, map[string]any{
		"dir": dir, "name": "Legacy", "gpxBase64": base64.StdEncoding.EncodeToString([]byte(straightGPX)),
		"segment": 1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	saved := answerJSON(t, raw)
	id := saved["id"].(string)
	path := filepath.Join(dir, id, "record.json")
	recordBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(recordBytes, &record); err != nil {
		t.Fatal(err)
	}
	delete(record, "description")
	legacy, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	request := requestJSON(t, map[string]any{"dir": dir})
	type reply struct {
		raw string
		err error
	}
	start := make(chan struct{})
	replies := make(chan reply, 4)
	for range 4 {
		go func() {
			<-start
			result, err := ListSavedRoutes(request)
			replies <- reply{raw: result, err: err}
		}()
	}
	close(start)
	for range 4 {
		got := <-replies
		if got.err != nil {
			t.Fatal(got.err)
		}
		routes := answerJSON(t, got.raw)["routes"].([]any)
		if len(routes) != 1 || routes[0].(map[string]any)["description"] == nil {
			t.Fatalf("concurrent listing lost legacy details: %v", routes)
		}
	}
	listed := listTheSaved(t, dir)
	if len(listed) != 1 {
		t.Fatalf("legacy route disappeared: %v", listed)
	}
	description, _ := listed[0]["description"].(map[string]any)
	if description["points"] != float64(2) || description["timing"] == "" {
		t.Fatalf("legacy route lost its segment facts: %v", listed[0])
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(legacy) {
		t.Fatalf("listing changed the stored record: %s (%v)", after, err)
	}
	gpxPath := filepath.Join(dir, id, "route.gpx")
	info, err := os.Stat(gpxPath)
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(dir, id, "replacement.gpx")
	if err := os.WriteFile(replacement, []byte(strings.Replace(straightGPX, "5.22", "5.32", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, gpxPath); err != nil {
		t.Fatal(err)
	}
	replaced := listTheSaved(t, dir)
	replacedDescription, _ := replaced[0]["description"].(map[string]any)
	if replacedDescription["metres"] == description["metres"] {
		t.Fatalf("a replaced GPX kept an obsolete description: %v", replaced[0])
	}
	if err := os.WriteFile(gpxPath, []byte("damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	changed := listTheSaved(t, dir)
	if len(changed) != 1 || changed[0]["description"] != nil {
		t.Fatalf("a changed GPX kept an obsolete description: %v", changed)
	}
}

// TestSavedRoutesRefuseBadAsks: a saved-route call ends in an error rather
// than a defaulted or misplaced answer — an unknown request name, a route
// that cannot be timed, an identity that is not the store's own. The
// identity cases are the ones that matter most: an opening or a deleting is
// given a traveler-supplied string, and refuse-don't-clean means a name with
// path in it is refused, never resolved (issue #10's rule, turned inward).
func TestSavedRoutesRefuseBadAsks(t *testing.T) {
	routes := t.TempDir()
	// A directory beside the store, to be the thing a path-escaping
	// identity would have reached: it must survive every refusal below.
	outside := filepath.Join(filepath.Dir(routes), "somewhere-else")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		call    func(string) (string, error)
		request map[string]any
		want    string
	}{
		{"save names something the module does not take", SaveRoute, map[string]any{
			"dir": routes, "name": "n", "gpxBase64": gpxBase64(straightGPX), "segment": 1, "speedKMH": 15.0, "history": true,
		}, "request"},
		{"save without a name", SaveRoute, map[string]any{
			"dir": routes, "name": "   ", "gpxBase64": gpxBase64(straightGPX), "segment": 1, "speedKMH": 15.0,
		}, "name"},
		{"save of a recording that cannot time its own segment", SaveRoute, map[string]any{
			"dir": routes, "name": "n", "gpxBase64": gpxBase64(straightGPX), "segment": 1, "recorded": true,
		}, "speed"},
		{"save of a segment the file does not hold", SaveRoute, map[string]any{
			"dir": routes, "name": "n", "gpxBase64": gpxBase64(straightGPX), "segment": 4, "speedKMH": 15.0,
		}, "segment"},
		{"save of a file that did not arrive whole", SaveRoute, map[string]any{
			"dir": routes, "name": "n", "gpxBase64": "not base64 at all \x01", "segment": 1, "speedKMH": 15.0,
		}, "whole"},
		{"save naming both clocks", SaveRoute, map[string]any{
			"dir": routes, "name": "n", "gpxBase64": gpxBase64(straightGPX), "segment": 1, "speedKMH": 15.0, "recorded": true,
		}, "one"},
		{"open an identity that is a path", OpenSavedRoute, map[string]any{
			"dir": routes, "id": "../somewhere-else",
		}, "identity"},
		{"delete an identity that is a path", DeleteSavedRoute, map[string]any{
			"dir": routes, "id": "../somewhere-else",
		}, "identity"},
		{"open an identity the store never wrote", OpenSavedRoute, map[string]any{
			"dir": routes, "id": "0000000000000000",
		}, "identity"},
		{"delete an identity the store never wrote", DeleteSavedRoute, map[string]any{
			"dir": routes, "id": "0000000000000000",
		}, "identity"},
		{"list names something the module does not take", ListSavedRoutes, map[string]any{
			"dir": routes, "includeHistory": true,
		}, "request"},
		{"open names something the module does not take", OpenSavedRoute, map[string]any{
			"dir": routes, "id": "0000000000000000", "andSendTo": "https://cache.rainvector.org",
		}, "request"},
	}
	for _, one := range cases {
		if _, err := one.call(requestJSON(t, one.request)); err == nil {
			t.Errorf("%s: refused nothing", one.name)
		} else if !strings.Contains(err.Error(), one.want) {
			t.Errorf("%s: error = %v, want it to say %q", one.name, err, one.want)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Errorf("a refused identity still acted outside the store: %v", err)
	}
	if left := listTheSaved(t, routes); len(left) != 0 {
		t.Errorf("every save above was refused, yet %d are listed", len(left))
	}
}

func gpxBase64(gpx string) string {
	return base64.StdEncoding.EncodeToString([]byte(gpx))
}

// offlineStoreEnv names the directory the child of
// TestSavedRoutesMakeNoRequests saves into.
const offlineStoreEnv = "RAINVECTOR_MOBILE_OFFLINE_STORE"

// TestSavedRoutesMakeNoRequests is issue #16 criterion 2 in the shape Go can
// prove on this machine, beside #14 and #15's claim it shares a namespace
// with: in a process with no route to anywhere, a route is saved, listed,
// reopened, evaluated from the reopened bytes, and deleted — every call an
// answer, never a socket (issue #1 story 30).
func TestSavedRoutesMakeNoRequests(t *testing.T) {
	if store := os.Getenv(offlineStoreEnv); store != "" {
		saveAndDeleteWithoutANetwork(t, store, os.Getenv(offlineGPXEnv), os.Getenv(offlineDirectoryEnv), os.Getenv(offlineAddressEnv))
		return
	}
	if out, err := exec.Command("unshare", "--map-root-user", "--net", "--", "true").CombinedOutput(); err != nil {
		t.Skipf("this system forbids the network namespace this test runs in (%v); the claim rests on each call reading and writing only the directory it is handed: %s",
			err, strings.TrimSpace(string(out)))
	}
	// The child meets a traveler's machine: a snapshot somebody refreshed,
	// and a file the picker just handed over.
	cache := servePublished(t, published(t), time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC))
	weather := t.TempDir()
	if answer := refresh(t, cache.address(), weather); !installedNowcast(t, answer) {
		t.Fatalf("installing the fixture: %v", answer)
	}
	gpx := filepath.Join(t.TempDir(), "route.gpx")
	if err := os.WriteFile(gpx, []byte(straightGPX), 0o600); err != nil {
		t.Fatal(err)
	}
	store := t.TempDir()

	cmd := exec.Command("unshare", "--map-root-user", "--net", "--", os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(),
		offlineStoreEnv+"="+store, offlineDirectoryEnv+"="+weather,
		offlineGPXEnv+"="+gpx, offlineAddressEnv+"="+cache.address())
	out, err := cmd.CombinedOutput()
	t.Log("the network-disabled half:\n" + string(out))
	if err != nil {
		t.Errorf("saving, reopening or deleting with no network failed: %v\n%s", err, out)
	}
}

// saveAndDeleteWithoutANetwork is the child: prove there is no way out, then
// run the whole saved-route life through the store — and evaluate the trip
// it reopens, because "saved routes stay usable offline" is what the saving
// was for.
func saveAndDeleteWithoutANetwork(t *testing.T, store, gpxPath, weather, address string) {
	t.Helper()
	assertNoWayOut(t, address)

	gpx, err := os.ReadFile(gpxPath)
	if err != nil {
		t.Fatal(err)
	}
	out, err := SaveRoute(requestJSON(t, map[string]any{
		"dir": store, "name": "Offline commute", "gpxBase64": gpxBase64(string(gpx)), "segment": 1, "speedKMH": 15.0,
	}))
	if err != nil {
		t.Fatalf("saving a route with no network: %v\n%s", err, out)
	}
	id, _ := answerJSON(t, out)["id"].(string)
	if id == "" {
		t.Fatalf("the save answered without an identity: %s", out)
	}
	if listed := listTheSaved(t, store); len(listed) != 1 || listed[0]["id"] != id {
		t.Fatalf("listing the shelf with no network saw %v", listed)
	}
	out, err = OpenSavedRoute(requestJSON(t, map[string]any{"dir": store, "id": id}))
	if err != nil {
		t.Fatalf("reopening a saved route with no network: %v\n%s", err, out)
	}
	raw, err := base64.StdEncoding.DecodeString(answerJSON(t, out)["gpxBase64"].(string))
	if err != nil {
		t.Fatal(err)
	}
	timed, err := BuildTimedRoute(raw, 1, 15, false)
	if err != nil {
		t.Fatalf("timing the reopened route with no network: %v", err)
	}
	out, err = EvaluateTrip(requestJSON(t, map[string]any{
		"timedRoute": json.RawMessage(timed),
		"dir":        weather,
		"base":       address,
		"departure":  "2026-12-13T06:00:00Z",
		"now":        "2026-12-13T06:00:00Z",
	}))
	if err != nil {
		t.Fatalf("evaluating the reopened route with no network: %v\n%s", err, out)
	}
	if answer := answerJSON(t, out); answer["estimate"] != true || answer["complete"] != true {
		t.Fatalf("the offline answer from a saved route is not the answer: %v", answer)
	}
	if _, err := DeleteSavedRoute(requestJSON(t, map[string]any{"dir": store, "id": id})); err != nil {
		t.Fatalf("deleting a saved route with no network: %v", err)
	}
	if listed := listTheSaved(t, store); len(listed) != 0 {
		t.Fatalf("after deleting, the shelf still listed %v", listed)
	}
}

// TestSavedRoutesSweepInterruptedSaves is the deleting promise kept whole:
// a save interrupted by a process killed mid-write leaves only the staging
// name it was published from, and the next save or listing removes it. A
// route copy the shelf cannot show would otherwise be one the traveler can
// neither open nor delete (DESIGN.md 7.1).
func TestSavedRoutesSweepInterruptedSaves(t *testing.T) {
	routes := t.TempDir()
	staging := filepath.Join(routes, ".0123456789abcdef.part")
	if err := os.Mkdir(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "route.gpx"), []byte(straightGPX), 0o600); err != nil {
		t.Fatal(err)
	}

	if listed := listTheSaved(t, routes); len(listed) != 0 {
		t.Errorf("staging was listed as a saved route: %v", listed)
	}
	saveTheFixture(t, routes, "Real save")
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Errorf("the next save left the interrupted one's copy behind: %v", err)
	}
	if listed := listTheSaved(t, routes); len(listed) != 1 || listed[0]["name"] != "Real save" {
		t.Errorf("the shelf after the sweep reads %v", listed)
	}
}

// TestSavedRoutesAreIndependentOfTheWeatherSource is issue #16 criterion 3
// both ways: clearing the cached weather leaves the saved routes exactly
// where they were — and deleting a saved route moves not one byte of the
// weather cache the traveler also keeps.
func TestSavedRoutesAreIndependentOfTheWeatherSource(t *testing.T) {
	cache := servePublished(t, published(t), time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC))
	weather := t.TempDir()
	if answer := refresh(t, cache.address(), weather); !installedNowcast(t, answer) {
		t.Fatalf("installing the fixture: %v", answer)
	}
	routes := t.TempDir()
	saved := saveTheFixture(t, routes, "Commute")
	id, _ := saved["id"].(string)

	// Clearing the cached weather: every byte the refresh installed is
	// gone, and the saved route cannot care.
	if err := os.RemoveAll(weather); err != nil {
		t.Fatal(err)
	}
	statusRaw, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": weather, "base": cache.address()}))
	if err != nil {
		t.Fatalf("SnapshotStatus after clearing the weather: %v", err)
	}
	status := answerJSON(t, statusRaw)
	if status["installed"] != false {
		t.Errorf("the weather is cleared, yet the status still reports installed: %v", status)
	}
	out, err := OpenSavedRoute(requestJSON(t, map[string]any{"dir": routes, "id": id}))
	if err != nil {
		t.Fatalf("a saved route did not survive clearing the weather: %v", err)
	}
	opened := answerJSON(t, out)
	if whole := base64.StdEncoding.EncodeToString([]byte(straightGPX)); opened["gpxBase64"] != whole {
		t.Errorf("the saved route came back different after the weather was cleared")
	}
	if left := listTheSaved(t, routes); len(left) != 1 || left[0]["id"] != id {
		t.Errorf("the listing did not survive clearing the weather: %v", left)
	}

	// Deleting a saved route, with the weather installed again: the cache
	// must read the same before and after, byte for byte.
	if answer := refresh(t, cache.address(), weather); !installedNowcast(t, answer) {
		t.Fatalf("reinstalling the fixture: %v", answer)
	}
	before := directoryDigest(t, weather)
	if _, err := DeleteSavedRoute(requestJSON(t, map[string]any{"dir": routes, "id": id})); err != nil {
		t.Fatalf("DeleteSavedRoute: %v", err)
	}
	if after := directoryDigest(t, weather); after != before {
		t.Errorf("deleting a saved route moved the weather cache")
	}
}

// directoryDigest names a directory's whole content — every path and every
// byte below it — so a claim that nothing moved is a claim about the disk
// and not about one watched file.
func directoryDigest(t *testing.T, dir string) string {
	t.Helper()
	sum := sha256.New()
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		sum.Write([]byte(rel))
		if entry.IsDir() {
			return nil
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum.Write([]byte{0})
		sum.Write(contents)
		return nil
	})
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func TestSaveRouteRoundTripsThroughTheStore(t *testing.T) {
	routes := t.TempDir()

	saved := saveTheFixture(t, routes, "Home -> Work")
	id, _ := saved["id"].(string)
	if id == "" {
		t.Fatalf("the saved route came back with no identity to name it by: %v", saved)
	}
	assertRecordFields(t, saved, "save")
	if saved["name"] != "Home -> Work" {
		t.Errorf("the save does not carry the name the traveler chose: %v", saved)
	}
	if saved["travel"] != "speed" {
		t.Errorf("a route saved at a stated speed reports travel %v", saved["travel"])
	}
	if speed, _ := saved["speedKMH"].(float64); speed != 15 {
		t.Errorf("the timing preference did not survive the save: %v", saved)
	}

	listed := listTheSaved(t, routes)
	if len(listed) != 1 {
		t.Fatalf("one save listed as %d records", len(listed))
	}
	assertRecordFields(t, listed[0], "listing")
	if listed[0]["id"] != id {
		t.Errorf("the list names %v, not the route just saved (%s)", listed[0]["id"], id)
	}

	out, err := OpenSavedRoute(requestJSON(t, map[string]any{"dir": routes, "id": id}))
	if err != nil {
		t.Fatalf("OpenSavedRoute: %v", err)
	}
	opened := answerJSON(t, out)
	raw, err := base64.StdEncoding.DecodeString(opened["gpxBase64"].(string))
	if err != nil || string(raw) != straightGPX {
		t.Errorf("reopening returned GPX other than what was saved (err %v):\n%s", err, raw)
	}

	deleted, err := DeleteSavedRoute(requestJSON(t, map[string]any{"dir": routes, "id": id}))
	if err != nil {
		t.Fatalf("DeleteSavedRoute: %v", err)
	}
	if answer := answerJSON(t, deleted); answer["name"] != "Home -> Work" {
		t.Errorf("the deletion did not say which route it removed: %v", answer)
	}
	if left := listTheSaved(t, routes); len(left) != 0 {
		t.Errorf("deleting left %d records listed", len(left))
	}
	// Deleting removes RainVector's copy (issue #1 story 12): nothing may
	// stay under the store directory the binding was given.
	if entries, err := os.ReadDir(routes); err != nil {
		t.Fatalf("reading the store: %v", err)
	} else if len(entries) != 0 {
		leftovers := make([]string, 0, len(entries))
		for _, entry := range entries {
			leftovers = append(leftovers, entry.Name())
		}
		t.Errorf("deleting left files in RainVector's own store: %v", leftovers)
	}
	if _, err := os.Stat(filepath.Join(routes, id)); !os.IsNotExist(err) {
		t.Errorf("the deleted route's copy is still on disk: %v", err)
	}
}

// TestSaveRouteKeepsARouteWithoutAPreference: story 10's "optionally". A
// save that names no clock stores the route alone — the record carries no
// timing that could read as a preference the traveler never made — and
// reopening returns the very bytes to be timed by whichever clock is named
// when the route is finally used.
func TestSaveRouteKeepsARouteWithoutAPreference(t *testing.T) {
	routes := t.TempDir()
	bareFields := []string{"description", "id", "name", "savedAt", "segment", "summary"}

	out, err := SaveRoute(requestJSON(t, map[string]any{
		"dir":       routes,
		"name":      "Someday",
		"gpxBase64": base64.StdEncoding.EncodeToString([]byte(straightGPX)),
		"segment":   1,
	}))
	if err != nil {
		t.Fatalf("SaveRoute naming no timing: %v", err)
	}
	saved := answerJSON(t, out)
	assertRecordFields(t, saved, "save naming no timing", bareFields...)
	if saved["travel"] != nil || saved["speedKMH"] != nil {
		t.Errorf("a save naming no timing stored a clock anyway: %v", saved)
	}
	// A screen showing its default speed and a recording toggle nobody
	// touched is the same case when the explicit false arrives: nothing was
	// chosen, and nothing was chosen is stored as absence, not as "false".
	if out, err = SaveRoute(requestJSON(t, map[string]any{
		"dir":       routes,
		"name":      "Also someday",
		"gpxBase64": base64.StdEncoding.EncodeToString([]byte(straightGPX)),
		"segment":   1,
		"recorded":  false,
	})); err != nil {
		t.Fatalf("SaveRoute with recorded=false: %v", err)
	} else {
		assertRecordFields(t, answerJSON(t, out), "save with recorded=false", bareFields...)
	}

	opened, err := OpenSavedRoute(requestJSON(t, map[string]any{"dir": routes, "id": saved["id"]}))
	if err != nil {
		t.Fatalf("OpenSavedRoute: %v", err)
	}
	open := answerJSON(t, opened)
	raw, err := base64.StdEncoding.DecodeString(open["gpxBase64"].(string))
	if err != nil || string(raw) != straightGPX {
		t.Errorf("reopening returned GPX other than what was saved (err %v):\n%s", err, raw)
	}
	assertRecordFields(t, withoutKey(open, "gpxBase64"), "opening", bareFields...)

	// The clock the route never had is named at the timing call instead —
	// the ordinary BuildTimedRoute over the reopened bytes.
	timed, err := BuildTimedRoute(raw, 1, 30, false)
	if err != nil {
		t.Fatalf("timing the reopened route at the clock chosen at use: %v", err)
	}
	if !strings.Contains(timed, `"travel":"speed"`) {
		t.Errorf("the reopened route timed as something other than a speed: %s", timed)
	}

	// What must still be refused is what was always refused: a segment the
	// file does not hold, a name that is not a name, a speed that is not a
	// speed.
	if _, err := SaveRoute(requestJSON(t, map[string]any{
		"dir":       routes,
		"name":      "Nowhere",
		"gpxBase64": base64.StdEncoding.EncodeToString([]byte(straightGPX)),
		"segment":   9,
	})); err == nil || !strings.Contains(err.Error(), "segment 9") {
		t.Errorf("a clockless save of segment 9 answered %v", err)
	}
	if _, err := SaveRoute(requestJSON(t, map[string]any{
		"dir":       routes,
		"name":      "Nothing",
		"gpxBase64": base64.StdEncoding.EncodeToString([]byte(straightGPX)),
		"segment":   1,
		"speedKMH":  0.0,
	})); err == nil || !strings.Contains(err.Error(), "not a speed") {
		t.Errorf("a save naming speedKMH 0 answered %v", err)
	}
	// A segment no clock could ever run is not kept "for reuse" without a
	// named clock: the keep would promise a trip that can never happen.
	// (With a clock named, the ordinary timing rule already refuses it.)
	if _, err := SaveRoute(requestJSON(t, map[string]any{
		"dir":       routes,
		"name":      "Dot",
		"gpxBase64": base64.StdEncoding.EncodeToString([]byte(singlePointGPX)),
		"segment":   1,
	})); err == nil || !strings.Contains(err.Error(), "can time this segment") {
		t.Errorf("a clockless save of a segment no clock can run answered %v", err)
	}
	// A journey is a journey however fine the step: a step one ten
	// trillionth of a degree wide is 4ns of travel at 0.1 km/h and a
	// rounding to nothing at 1, and the clockless keep must not turn on
	// what one probe speed rounds to.
	if timed, err := BuildTimedRoute([]byte(hairStepGPX), 1, 1, false); err == nil {
		t.Fatalf("the probe speed stopped rounding the hair step to nothing, so the case below proves nothing: %s", timed)
	}
	if _, err := SaveRoute(requestJSON(t, map[string]any{
		"dir":       routes,
		"name":      "Hair",
		"gpxBase64": base64.StdEncoding.EncodeToString([]byte(hairStepGPX)),
		"segment":   1,
	})); err != nil {
		t.Errorf("a clockless save of a journey by a hair answered %v", err)
	}
	// And the listing says the same thing the keep acted on: usable, the
	// way it has always been usable, rounding be damned.
	listed, err := InspectGPX([]byte(hairStepGPX))
	if err != nil {
		t.Fatalf("InspectGPX: %v", err)
	}
	if !strings.Contains(listed, `"speedUsable":true`) {
		t.Errorf("the listing asked a probe speed instead of the geometry: %s", listed)
	}
	// The far edge of the same line: positions distinguishable to a
	// float64 whose distance underflows to nothing are not a journey. The
	// listing says unusable and the clockless keep refuses — both asking
	// the distance, neither guessing from the positions.
	if listed, err := InspectGPX([]byte(underflowGPX)); err != nil {
		t.Fatalf("InspectGPX: %v", err)
	} else if strings.Contains(listed, `"speedUsable":true`) {
		t.Errorf("the listing called an underflowing step usable: %s", listed)
	}
	if _, err := SaveRoute(requestJSON(t, map[string]any{
		"dir":       routes,
		"name":      "Mirage",
		"gpxBase64": base64.StdEncoding.EncodeToString([]byte(underflowGPX)),
		"segment":   1,
	})); err == nil || !strings.Contains(err.Error(), "can time this segment") {
		t.Errorf("a clockless keep of an underflowing step answered %v", err)
	}
}

// hairStepGPX is a journey two float steps wide: real, positive, and gone
// to a zero duration at 1 km/h.
const hairStepGPX = `<?xml version="1.0"?>
<gpx version="1.1" creator="test" xmlns="http://www.topografix.com/GPX/1/1">
  <trk><trkseg>
    <trkpt lat="0" lon="5.18"/>
    <trkpt lat="0.000000000000001" lon="5.18"/>
  </trkseg></trk>
</gpx>`

// underflowGPX is a route whose step is too fine for the sphere's
// arithmetic: distinguishable positions, zero distance.
const underflowGPX = `<?xml version="1.0"?>
<gpx version="1.1" creator="test" xmlns="http://www.topografix.com/GPX/1/1">
  <trk><trkseg>
    <trkpt lat="0" lon="5.18"/>
    <trkpt lat="1e-200" lon="5.18"/>
  </trkseg></trk>
</gpx>`

// singlePointGPX is a route that goes nowhere: one point, so no clock,
// recorded or steady, has anything to time.
const singlePointGPX = `<?xml version="1.0"?>
<gpx version="1.1" creator="test" xmlns="http://www.topografix.com/GPX/1/1">
  <trk><trkseg>
    <trkpt lat="52.10" lon="5.18"/>
  </trkseg></trk>
</gpx>`

func withoutKey(record map[string]any, key string) map[string]any {
	rest := make(map[string]any, len(record)-1)
	for k, v := range record {
		if k != key {
			rest[k] = v
		}
	}
	return rest
}
