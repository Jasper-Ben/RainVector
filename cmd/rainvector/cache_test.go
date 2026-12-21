// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// A cache is a stranger that happens to hold weather, and the refresh that
// visits it must behave like one: take nothing on trust, keep everything it
// already had when the stranger turns out to be wrong, and say nothing about
// the trip while asking. These tests run the real command against a real HTTPS
// server, because every one of those properties is about the boundary.

// TestRefreshFromCacheInstallsASnapshotThatEvaluatesOffline (issue #9, the
// offline claim): one anonymous fetch installs a forecast, and after the cache
// has been switched off forever the trip still answers — from the installed
// snapshot, with no network left to answer with.
func TestRefreshFromCacheInstallsASnapshotThatEvaluatesOffline(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	dir := t.TempDir()

	var stdout bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &stdout); err != nil {
		t.Fatalf("refresh from a cache: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "refreshed snapshot reference=2026-12-13T06:00:00Z") {
		t.Errorf("the refresh did not say what it installed:\n%s", out)
	}
	path := installedPayload(t, dir)

	// The cache is gone. A snapshot that needs the provider, or a cache, to be
	// understood is not a snapshot.
	cache.close()
	var answers [2]string
	for index, args := range [][2]string{
		{"trip", path},
		{"compare", path},
	} {
		var stdout bytes.Buffer
		command := []string{args[0], "--gpx", writeStraightGPX(t), "--speed", "15",
			"--snapshot", args[1], "--now", "2026-12-13T06:00:00Z"}
		if args[0] == "trip" {
			command = append(command, "--depart", "2026-12-13T06:30:00Z")
		} else {
			command = append(command,
				"--earliest", "2026-12-13T06:00:00Z", "--latest", "2026-12-13T06:45:00Z", "--spacing", "15m")
		}
		if err := run(command, &stdout); err != nil {
			t.Fatalf("%s with the cache switched off: %v\n%s", args[0], err, stdout.String())
		}
		answers[index] = stdout.String()
		for _, want := range []string{"reference=2026-12-13T06:00:00Z", "valid=2026-12-13T06:00:00Z..2026-12-13T08:00:00Z"} {
			if !strings.Contains(answers[index], want) {
				t.Errorf("%s misses %q:\n%s", args[0], want, answers[index])
			}
		}
	}
	if !strings.Contains(answers[1], "candidates=4") {
		t.Errorf("the offline comparison listed the wrong candidates:\n%s", answers[1])
	}
}

// TestRefreshAsksWhetherItIsStillCurrent (DESIGN.md 5.2): the second refresh
// revalidates the manifest and downloads nothing, and the age it reports is the
// age it reported the first time — reasking a cache is not refreshing the
// forecast.
func TestRefreshAsksWhetherItIsStillCurrent(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer cache.close()
	dir := t.TempDir()

	var first bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &first); err != nil {
		t.Fatalf("the first refresh: %v\n%s", err, first.String())
	}
	before := cache.snapshotState(dir)

	cache.requests.reset()
	var again bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &again); err != nil {
		t.Fatalf("the second refresh: %v\n%s", err, again.String())
	}
	out := again.String()
	if !strings.HasPrefix(out, "current snapshot reference=2026-12-13T06:00:00Z") {
		t.Errorf("an unchanged forecast was not reported as current:\n%s", out)
	}
	if lines(first.String())["reference"] != lines(out)["reference"] ||
		lines(first.String())["source"] != lines(out)["source"] {
		t.Errorf("revalidating changed the age or publication the answer states:\n%s\n%s", first.String(), out)
	}
	if after := cache.snapshotState(dir); after != before {
		t.Errorf("a refresh that found nothing new changed what is installed:\n%s", after)
	}

	made := cache.requests.all()
	if len(made) != 1 {
		t.Fatalf("the second refresh made %d requests, want one: %v", len(made), made)
	}
	if made[0].path != "/"+protocol.Prefix+"/forecasts/knmi/nl/"+protocol.Filename {
		t.Errorf("the refresh asked for %q instead of the region's latest manifest", made[0].path)
	}
	if made[0].etag == "" {
		t.Error("the revalidation carried no validator, so it downloaded a document it already had")
	}
}

// TestAFailingCacheNeverReplacesAUsableSnapshot: every way a cache can be wrong
// leaves the installed forecast exactly where it was, and says so.
func TestAFailingCacheNeverReplacesAUsableSnapshot(t *testing.T) {
	for _, test := range []struct {
		name   string
		spoils func(*fakeCache)
		wants  string
		accept func(*testing.T, error)
	}{
		{
			name:   "the cache is not there",
			spoils: func(c *fakeCache) { c.shutdown = true },
			wants:  "the installed snapshot is unchanged",
		},
		{
			name:   "the cache answers an error",
			spoils: func(c *fakeCache) { c.manifestStatus = http.StatusServiceUnavailable },
			wants:  "the installed snapshot is unchanged",
		},
		{
			name:   "the cache speaks a protocol this client does not",
			spoils: func(c *fakeCache) { c.protocolVersion = "rainvector-snapshot-v2"; c.etag = `"v2"` },
			wants:  "",
		},
		{
			name:   "the object the manifest names is gone",
			spoils: func(c *fakeCache) { c.missingObject = true; c.etag = `"new"` },
			wants:  "",
		},
		{
			name:   "the object is not the bytes promised",
			spoils: func(c *fakeCache) { c.corruptObject = true; c.etag = `"new"` },
			wants:  "",
		},
		{
			name:   "the object is larger than a reader may hold",
			spoils: func(c *fakeCache) { c.oversizedObject = true; c.etag = `"new"` },
			wants:  "",
		},
		{
			name: "the manifest promises a different forecast than it sends",
			spoils: func(c *fakeCache) {
				c.etag = `"new"`
				c.manifest.Snapshot.Steps++
			},
			wants: "",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
			defer cache.close()
			dir := t.TempDir()
			var first bytes.Buffer
			if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &first); err != nil {
				t.Fatalf("the refresh that installs the first snapshot: %v\n%s", err, first.String())
			}
			kept := installedPayload(t, dir)
			before := cache.snapshotState(dir)
			installedDigest, err := fileDigest(kept)
			if err != nil {
				t.Fatal(err)
			}

			test.spoils(cache)
			// The next publication the cache offers must look newer, so a failure
			// cannot be the boring result of an unchanged forecast.
			cache.advance()

			var stdout bytes.Buffer
			err = run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &stdout)
			if err == nil {
				t.Fatalf("a broken cache was accepted:\n%s", stdout.String())
			}
			after := cache.snapshotState(dir)
			if after != before {
				t.Errorf("the broken cache changed what is installed, and the answer said:\n%s", stdout.String())
			}
			got, err := fileDigest(kept)
			if err != nil || got != installedDigest {
				t.Errorf("the installed payload changed (%v):\n%s", err, stdout.String())
			}
			if test.wants != "" && !strings.Contains(stdout.String(), test.wants) {
				t.Errorf("the answer does not say it is keeping the installed copy (%q):\n%s", test.wants, stdout.String())
			}
		})
	}
}

// TestCacheRequestsSayNothingAboutTheTrip (DESIGN.md 4.3): what the cache can
// tell about this device is which region it asks about, which is information it
// had before the request arrived.
func TestCacheRequestsSayNothingAboutTheTrip(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer cache.close()
	dir := t.TempDir()
	var stdout bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &stdout); err != nil {
		t.Fatalf("refresh: %v\n%s", err, stdout.String())
	}

	gpx := writeStraightGPX(t)
	for _, line := range cache.requests.all() {
		if line.method != http.MethodGet {
			t.Errorf("%s %s: a refresh must only read", line.method, line.path)
		}
		if line.query != "" {
			t.Errorf("%s carried the query %q", line.path, line.query)
		}
		for _, header := range []string{"Authorization", "Cookie", "Referer", "X-Api-Key", "X-Device-Id"} {
			if value := line.headers.Get(header); value != "" {
				t.Errorf("%s carried %s: %q", line.path, header, value)
			}
		}
		for _, leak := range []string{"gpx", "route", "trip", "departure", filepath.Base(gpx)} {
			if strings.Contains(strings.ToLower(line.path+line.query), leak) {
				t.Errorf("%s?%s says something about a trip (%q)", line.path, line.query, leak)
			}
		}
		if _, err := url.Parse(line.path); err != nil {
			t.Errorf("%s is not even a clean path: %v", line.path, err)
		}
	}
}

// TestCacheModeNeedsNoProviderKeyAndRefusesADirectEndpoint: a cache refresh is
// not direct access with a second URL bolted on, and it must work on a machine
// that has never heard of a KNMI key.
func TestCacheModeNeedsNoProviderKeyAndRefusesADirectEndpoint(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer cache.close()
	dir := t.TempDir()
	t.Setenv("KNMI_OPEN_DATA_API_KEY", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	var stdout bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &stdout); err != nil {
		t.Fatalf("a cache refresh asked for a provider key: %v\n%s", err, stdout.String())
	}
	for _, args := range [][]string{
		{"refresh", "--cache", cache.address(), "--api-url", "https://api.example", "--dir", dir},
		{"refresh", "--cache", cache.address(), "--key-file", filepath.Join(t.TempDir(), "key"), "--dir", dir},
		{"refresh", "--cache", "http://cache.example", "--dir", dir},
		{"refresh", "--cache", "https://cache.example?token=secret", "--dir", dir},
	} {
		var stdout bytes.Buffer
		err := run(args, &stdout)
		if err == nil {
			t.Errorf("%v was accepted as a cache refresh:\n%s", args, stdout.String())
			continue
		}
		if strings.Contains(err.Error(), "KNMI Open Data API key") {
			t.Errorf("%v fell through to direct access and asked for a key: %v", args, err)
		}
	}
}

// TestRefreshDoesNotMoveTheInstalledForecastBackwards: a cache that publishes an
// older forecast than the one installed is refused, whatever its reasoning.
func TestRefreshDoesNotMoveTheInstalledForecastBackwards(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer cache.close()
	dir := t.TempDir()
	var stdout bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &stdout); err != nil {
		t.Fatalf("the first refresh: %v\n%s", err, stdout.String())
	}
	before := cache.snapshotState(dir)

	// A closed generation, published before the installed one: a cache replaying
	// history. The client must refuse it from the manifest alone, without
	// spending a payload on it — the forecast is over before the installed one
	// began, so it is not newer however the cache dates it.
	cache.manifest.UpdatedAt = cache.manifest.Snapshot.ValidFrom.Add(-time.Hour)
	cache.manifest.Snapshot.PublishedAt = cache.manifest.UpdatedAt
	cache.manifest.Snapshot.ValidFrom = cache.manifest.Snapshot.ValidFrom.Add(-24 * time.Hour)
	cache.manifest.Snapshot.ValidTo = cache.manifest.Snapshot.ValidTo.Add(-24 * time.Hour)
	cache.etag = `"older"`

	var again bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &again); err != nil {
		t.Fatalf("a backwards publication ended the run: %v\n%s", err, again.String())
	}
	out := again.String()
	if !strings.HasPrefix(out, "keeping snapshot") {
		t.Errorf("a forecast ending before the installed one was not refused:\n%s", out)
	}
	if cache.snapshotState(dir) != before {
		t.Errorf("the backwards publication was installed:\n%s", out)
	}
}

// fakeCache is a cache that can be told to be wrong in exactly one way at a
// time, and that remembers every request it received.
type fakeCache struct {
	t               *testing.T
	server          *httptest.Server
	mu              sync.Mutex
	manifest        *protocol.Manifest
	etag            string
	payload         []byte
	protocolVersion string
	manifestStatus  int
	missingObject   bool
	corruptObject   bool
	oversizedObject bool
	shutdown        bool
	requests        requestLog
}

type requestLine struct {
	method, path, query, etag string
	headers                   http.Header
}

type requestLog struct {
	mu    sync.Mutex
	lines []requestLine
}

func (l *requestLog) record(line requestLine) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
}

func (l *requestLog) all() []requestLine {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]requestLine(nil), l.lines...)
}

func (l *requestLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = nil
}

func (c *fakeCache) address() string { return c.server.URL }
func (c *fakeCache) close()          { c.server.Close() }

// advance makes the next publication look newer, so a test's refusal cannot be
// mistaken for the refresh deciding nothing had changed.
func (c *fakeCache) advance() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.manifest.UpdatedAt = c.manifest.Snapshot.PublishedAt.Add(time.Minute)
	c.manifest.Snapshot.PublishedAt = c.manifest.UpdatedAt
	c.etag = fmt.Sprintf("%q", c.etag+"-next")
}

// snapshotState is what a directory claims to hold, as one comparable string:
// the record plus the payload's digest, so a test can say nothing changed
// without reading every byte twice.
func (c *fakeCache) snapshotState(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, cacheStateName))
	if err != nil {
		return "no " + cacheStateName
	}
	state := cacheState{}
	if err := json.Unmarshal(raw, &state); err != nil {
		return "unreadable " + cacheStateName
	}
	digest, err := fileDigest(filepath.Join(dir, state.File))
	if err != nil {
		return fmt.Sprintf("%s records %s, which cannot be read: %v", cacheStateName, state.File, err)
	}
	return fmt.Sprintf("file=%s digest=%s etag=%s published=%s reference=%s revision=%s",
		state.File, digest, state.ETag, formatTime(state.PublishedAt), formatTime(state.Reference), state.Revision)
}

func (c *fakeCache) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.requests.record(requestLine{
		method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
		etag: r.Header.Get("If-None-Match"), headers: r.Header.Clone(),
	})
	if c.shutdown {
		c.server.CloseClientConnections()
		return
	}
	manifestPath := "/" + protocol.Prefix + "/forecasts/knmi/nl/" + protocol.Filename
	switch {
	case r.URL.Path == "/"+protocol.CatalogPath():
		c.catalog(w, r)
	case r.URL.Path == manifestPath:
		c.manifestRequest(w, r)
	case strings.HasPrefix(r.URL.Path, "/"+protocol.Prefix+"/objects/"):
		c.objectRequest(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (c *fakeCache) manifestRequest(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.manifestStatus != 0 {
		w.WriteHeader(c.manifestStatus)
		return
	}
	w.Header().Set("ETag", c.etag)
	w.Header().Set("Cache-Control", "no-cache")
	if r.Header.Get("If-None-Match") == c.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	served := *c.manifest
	served.ProtocolVersion = c.protocolVersion
	writeTestJSON(w, served)
}

func (c *fakeCache) catalog(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	reference, err := protocol.ManifestPath("knmi", "nl")
	if err != nil {
		panic(err)
	}
	w.Header().Set("ETag", `"catalog-1"`)
	w.Header().Set("Cache-Control", "no-cache")
	writeTestJSON(w, &protocol.Catalog{
		ProtocolVersion: protocol.Version,
		Catalog:         protocol.CatalogBody{ETag: `"catalog-1"`, PublishedAt: c.manifest.UpdatedAt, UpdatedAt: c.manifest.UpdatedAt},
		Forecasts: []protocol.CatalogEntry{{
			ETag: c.etag, Href: reference, LatestPublication: c.manifest.Snapshot.PublishedAt,
			Provider: "knmi", Region: "nl", SchemaVersion: 1,
		}},
	})
}

func (c *fakeCache) objectRequest(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	switch {
	case c.missingObject:
		http.NotFound(w, r)
	case c.corruptObject:
		_, _ = w.Write(bytes.Clone(c.payload[:len(c.payload)/2]))
	case c.oversizedObject:
		block := make([]byte, 1<<20)
		for range snapshot.MaxPayloadBytes/(1<<20) + 2 {
			if _, err := w.Write(block); err != nil {
				return
			}
		}
	default:
		_, _ = w.Write(c.payload)
	}
}

// serveForecastPair publishes a real KNMI pair the way a cache would: the
// payload encoded from the pair, and a manifest whose every promise about it is
// taken from the payload itself.
func serveForecastPair(t *testing.T, forecastName, accumulationName string) *fakeCache {
	t.Helper()
	payload := payloadOfPair(t, forecastName, accumulationName)
	opened, err := snapshot.Open(payload)
	if err != nil {
		t.Fatalf("the payload this test publishes does not open: %v", err)
	}
	digest := digestBytes(payload)
	from, to := opened.Validity()
	body := opened.Metadata().Body
	cache := &fakeCache{
		t:               t,
		payload:         payload,
		etag:            `"generation-1"`,
		protocolVersion: protocol.Version,
	}
	cache.manifest = &protocol.Manifest{
		ProtocolVersion: protocol.Version,
		Snapshot: protocol.Publication{
			BodyBytes: int64(body.Bytes), BodySHA256: body.SHA256, Bytes: int64(len(payload)),
			Expires:     to.Add(15 * time.Minute),
			Format:      protocol.Version,
			Href:        objectPath(t, digest),
			PublishedAt: to.Add(-2 * time.Hour),
			Region:      "nl",
			SHA256:      digest,
			Steps:       len(opened.Metadata().Steps),
			UpdatedFrom: opened.ReferenceTime(),
			ValidFrom:   from,
			ValidTo:     to,
		},
		Source: protocol.Source{
			LastModified: opened.ReferenceTime(),
			Revision:     forecastName,
		},
		UpdatedAt: to.Add(-2 * time.Hour),
	}
	cache.server = httptest.NewServer(cache)
	t.Cleanup(cache.server.Close)
	return cache
}

func objectPath(t *testing.T, digest string) string {
	path, err := protocol.ObjectPath(digest)
	if err != nil {
		t.Fatalf("the payload digest %q is not an address: %v", digest, err)
	}
	return path
}

func digestBytes(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func writeTestJSON(w http.ResponseWriter, document any) {
	raw, err := json.Marshal(document)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

// installedPayload names the one snapshot-shaped file a directory holds, which
// is what a test hands to trip and compare.
func installedPayload(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, entry := range entries {
		if payloadFileNameMatches(entry.Name()) {
			found = append(found, filepath.Join(dir, entry.Name()))
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s holds %d installed snapshots, want one: %v", dir, len(found), found)
	}
	return found[0]
}

func lines(answer string) map[string]string {
	seen := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(answer), "\n") {
		if key, _, ok := strings.Cut(line, "="); ok {
			seen[key] = line
		}
	}
	return seen
}
