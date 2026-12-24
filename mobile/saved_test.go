// SPDX-License-Identifier: MIT

package mobile

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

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

// recordFields is what a saved route states about itself: an identity, the
// name the traveler chose, when it was put away, and the segment with the
// clock that times it. Nothing else belongs to a saved route — above all no
// departure, which is the promise that saving a route records no trip
// (issue #1 stories 10 and 11, GLOSSARY "Saved route").
var recordFields = []string{"id", "name", "savedAt", "segment", "speedKMH", "summary", "travel"}

func assertRecordFields(t *testing.T, record map[string]any, where string) {
	t.Helper()
	keys := make([]string, 0, len(record))
	for key := range record {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if got := strings.Join(keys, ","); got != strings.Join(recordFields, ",") {
		t.Errorf("the %s states [%s], not [%s]: %v", where, got, strings.Join(recordFields, ","), record)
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
	if answer := refresh(t, cache.address(), weather); answer["status"] != "refreshed" {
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
}

// TestSavedRoutesAreIndependentOfTheWeatherSource is issue #16 criterion 3
// both ways: clearing the cached weather leaves the saved routes exactly
// where they were — and deleting a saved route moves not one byte of the
// weather cache the traveler also keeps.
func TestSavedRoutesAreIndependentOfTheWeatherSource(t *testing.T) {
	cache := servePublished(t, published(t), time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC))
	weather := t.TempDir()
	if answer := refresh(t, cache.address(), weather); answer["status"] != "refreshed" {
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
	statusRaw, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": weather}))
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
	if answer := refresh(t, cache.address(), weather); answer["status"] != "refreshed" {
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
