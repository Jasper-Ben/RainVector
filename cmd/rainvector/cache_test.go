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
	pathpkg "path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/fsutil"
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
	if !strings.Contains(out, "refreshed nowcast snapshot reference=2026-12-13T06:00:00Z") {
		t.Errorf("the refresh did not say what it installed:\n%s", out)
	}
	if !strings.Contains(out, "cache-selected="+cache.address()) || !strings.Contains(out, "snapshot-record-cache="+cache.address()) {
		t.Errorf("the refresh did not name the selected cache and snapshot record:\n%s", out)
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
	if !strings.HasPrefix(out, "current nowcast snapshot reference=2026-12-13T06:00:00Z") {
		t.Errorf("an unchanged forecast was not reported as current:\n%s", out)
	}
	if !strings.Contains(out, "cache-selected="+cache.address()) || !strings.Contains(out, "snapshot-record-cache="+cache.address()) {
		t.Errorf("the revalidation did not name the selected cache and snapshot record:\n%s", out)
	}
	// Both answers must state these two facts and state them the same: two
	// answers that both omit a line compare equal, which would prove nothing
	// about the age while looking like a check.
	for _, key := range []string{"reference", "source"} {
		stated := answerValue(first.String(), key)
		if stated == "" {
			t.Fatalf("the first answer states no %s, so nothing was compared:\n%s", key, first.String())
		}
		if stated != answerValue(out, key) {
			t.Errorf("revalidating changed the %s the answer states:\n%s\n%s", key, first.String(), out)
		}
	}
	if after := cache.snapshotState(dir); after != before {
		t.Errorf("a refresh that found nothing new changed what is installed:\n%s", after)
	}

	// One conditional request per product, and no bytes: distributing a second
	// product through the same cache means a refresh that found nothing new asks two
	// manifests instead of one, which is the cost of two independently published
	// forecasts and is still not a download (DESIGN.md 5.2; issue #49 criterion 4).
	// This cache publishes the nowcast alone, so the second ask is a cache with
	// nothing at that address rather than a cache that failed.
	made := cache.requests.all()
	if want := []string{
		"/" + protocol.Prefix + "/forecasts/knmi/nl/" + protocol.Filename,
		"/" + protocol.Prefix + "/forecasts/knmi/nl-model/" + protocol.Filename,
	}; !slices.Equal(manifestPaths(made), want) {
		t.Errorf("the second refresh asked for %v, want %v", manifestPaths(made), want)
	}
	if got := objectRequests(made); len(got) != 0 {
		t.Errorf("a refresh that found nothing new fetched payloads: %v", got)
	}
	for _, line := range made {
		if !strings.HasSuffix(line.path, "knmi/nl/"+protocol.Filename) {
			continue
		}
		if line.etag == "" {
			t.Error("the revalidation carried no validator, so it downloaded a document it already had")
		}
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
		{
			// The three promises that decide later answers rather than this one:
			// what time the age is measured from, how large the file is, and which
			// provider file the samples came from. A manifest lying about any of
			// them installs a forecast whose every later statement is wrong.
			name: "the manifest misdates the forecast it names",
			spoils: func(c *fakeCache) {
				c.etag = `"new"`
				c.manifest.Snapshot.UpdatedFrom = c.manifest.Snapshot.UpdatedFrom.Add(time.Hour)
			},
			wants: "",
		},
		{
			name: "the manifest miscounts the payload",
			spoils: func(c *fakeCache) {
				c.etag = `"new"`
				c.manifest.Snapshot.Bytes++
			},
			wants: "",
		},
		{
			name: "the manifest names a file the payload did not come from",
			spoils: func(c *fakeCache) {
				c.etag = `"new"`
				c.manifest.Source.Revision = "RAD_NL25_RAC_FM_199901010000.h5"
			},
			wants: "",
		},
		{
			name: "the manifest's digest for the source file is not the payload's",
			spoils: func(c *fakeCache) {
				c.etag = `"new"`
				c.manifest.Source.ETag = strings.Repeat("0", 64)
			},
			wants: "",
		},
		{
			name: "the manifest states no time for the source file it names",
			spoils: func(c *fakeCache) {
				c.etag = `"new"`
				c.manifest.Source.LastModified = time.Time{}
			},
			wants: "",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The February forecast goes in first, so the December one the cache
			// goes on to offer is genuinely newer weather and the refresh below has
			// a reason to fetch: a client that already holds these bytes is right to
			// call them current without asking the shelf what is wrong with it.
			cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202602150000.h5", "RAD_NL25_RAC_RT_202602150000.h5")
			defer cache.close()
			dir := t.TempDir()
			var first bytes.Buffer
			if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &first); err != nil {
				t.Fatalf("the refresh that installs the first snapshot: %v\n%s", err, first.String())
			}
			kept := installedPayload(t, dir)
			before := cache.snapshotState(dir)
			installedDigest, err := fsutil.FileDigest(kept)
			if err != nil {
				t.Fatal(err)
			}

			cache.advance()
			test.spoils(cache)

			var stdout bytes.Buffer
			err = run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &stdout)
			if err == nil {
				t.Fatalf("a broken cache was accepted:\n%s", stdout.String())
			}
			after := cache.snapshotState(dir)
			if after != before {
				t.Errorf("the broken cache changed what is installed, and the answer said:\n%s", stdout.String())
			}
			got, err := fsutil.FileDigest(kept)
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

// TestCacheModeNeedsNoProviderKeyAndRefusesTheProvider: a cache refresh is the
// only refresh there is, it must work on a machine that has never heard of a
// KNMI key, and the provider's own address is not a cache under any spelling
// (issue #52).
func TestCacheModeNeedsNoProviderKeyAndRefusesTheProvider(t *testing.T) {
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
		{"refresh", "--cache", "https://api.dataplatform.knmi.nl", "--dir", dir},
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
			t.Errorf("%v asked for a provider key: %v", args, err)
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

	// An older forecast, published later: a cache replaying history, or a mirror
	// that has not caught up. The client must refuse it from the manifest alone,
	// without spending a payload on it — it was measured ten months before the
	// installed one, and a newer publication time says nothing about that
	// (issue #1 story 51).
	cache.offer(februaryPayload(t))

	var again bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &again); err != nil {
		t.Fatalf("a backwards publication ended the run: %v\n%s", err, again.String())
	}
	out := again.String()
	if !strings.HasPrefix(out, "keeping nowcast snapshot") {
		t.Errorf("a forecast measured before the installed one was not refused:\n%s", out)
	}
	if !strings.Contains(out, "measured at") {
		t.Errorf("the answer does not say why the forecast was refused:\n%s", out)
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
	// missingEveryObject 404s every product's object behind its served manifest,
	// which is the shape of a shelf with holes in it rather than of one bad
	// download (issue #49 criterion 3).
	missingEveryObject bool
	// missingAlsoObject 404s only the second product's object, which is one run's
	// bytes lost from a cache that still promises them, beside a nowcast that
	// refreshes normally.
	missingAlsoObject bool
	corruptObject     bool
	oversizedObject   bool
	shutdown          bool
	requests          requestLog

	// also is a second product this cache publishes, which is how a test says
	// "both products" without a second server. Its manifest path comes from the
	// payload's own region, so it cannot be pointed at the nowcast's address by
	// mistake, and a request for any region neither of them serves answers 404 —
	// which is what a cache one release behind looks like to a client.
	also *servedProduct
}

// servedProduct is one product's half of a cache: what its manifest says about
// the bytes, the validator it answers with, and the bytes themselves.
type servedProduct struct {
	// region is the product's own address in the cache, taken from the payload
	// that is being served rather than typed by the test, so a fake cannot point
	// a product at another product's manifest path.
	region   snapshot.Region
	manifest *protocol.Manifest
	etag     string
	payload  []byte
	status   int // the manifest's refusal, when it has one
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

// manifestPaths is the manifests one run of refreshes asked for, in the order it
// asked: the number of documents a refresh spent, and which products it went looking
// for.
func manifestPaths(lines []requestLine) []string {
	var paths []string
	for _, line := range lines {
		if strings.HasPrefix(line.path, "/"+protocol.Prefix+"/forecasts/") {
			paths = append(paths, line.path)
		}
	}
	return paths
}

// objectRequests is the part of a request log that asked for a payload rather than
// for a document: the question a test asks when it wants to know whether a refresh
// that decided not to install still spent the bytes.
func objectRequests(lines []requestLine) []requestLine {
	var objects []requestLine
	for _, line := range lines {
		if strings.HasPrefix(line.path, "/"+protocol.Prefix+"/objects/") {
			objects = append(objects, line)
		}
	}
	return objects
}

func (c *fakeCache) address() string { return c.server.URL }
func (c *fakeCache) close()          { c.server.Close() }

// plaintext is this server's address as an operator mistypes it: the same port on this
// machine, spelled without the TLS that every cache address must carry.
func (c *fakeCache) plaintext() string {
	return "http://" + strings.TrimPrefix(c.server.URL, "https://")
}

// advance makes the next publication look newer, so a test's refusal cannot be
// mistaken for the refresh deciding nothing had changed.
func (c *fakeCache) advance() {
	c.mu.Lock()
	current := c.manifest.Source.Revision
	c.mu.Unlock()
	c.offer(otherPair(c.t, current))
}

// offer publishes another forecast: the payload and every fact the manifest states
// about it come from these bytes, one minute later than the last publication.
func (c *fakeCache) offer(payload []byte) {
	c.mu.Lock()
	published := c.manifest.Snapshot.PublishedAt
	c.mu.Unlock()
	c.offerAt(payload, published.Add(time.Minute))
}

// restated offers the very same bytes under a manifest the test has bent, which is what
// a cache that misremembers its own forecast looks like from here: the payload is
// honest, the document describing it is not.
func (c *fakeCache) restated(payload []byte, bends func(*protocol.Manifest)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.payload = payload
	c.manifest = manifestFor(c.t, payload, time.Time{})
	bends(c.manifest)
	c.etag = fmt.Sprintf("%q", c.etag+"-restated")
}

// offerAt publishes a forecast dated whenever the test needs the publication to
// have happened — including in the same second as the one it replaces, which is
// what a clock that only ticks in whole seconds does to two real publications.
func (c *fakeCache) offerAt(payload []byte, publishedAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.payload = payload
	c.manifest = manifestFor(c.t, payload, publishedAt)
	c.etag = fmt.Sprintf("%q", c.etag+"-next")
}

// snapshotState is what a directory claims to hold, as one comparable string:
// the record plus the payload's digest, so a test can say nothing changed
// without reading every byte twice.
func (c *fakeCache) snapshotState(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, cacheclient.StateName))
	if err != nil {
		return "no " + cacheclient.StateName
	}
	book := cacheclient.Book{}
	if err := json.Unmarshal(raw, &book); err != nil {
		return "unreadable " + cacheclient.StateName
	}
	state := book.Answer(snapshot.NowcastProduct)
	digest, err := fsutil.FileDigest(filepath.Join(dir, state.File))
	if err != nil {
		return fmt.Sprintf("%s records %s, which cannot be read: %v", cacheclient.StateName, state.File, err)
	}
	return fmt.Sprintf("base=%s file=%s digest=%s etag=%s published=%s reference=%s revision=%s",
		state.Base, state.File, digest, state.ETag, formatTime(state.PublishedAt), formatTime(state.Reference), state.Revision)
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
	if product, region := c.productForManifestPath(r.URL.Path); product != nil {
		c.servedManifest(w, r, product)
		return
	} else if region != "" {
		http.NotFound(w, r) // a region this cache does not publish
		return
	}
	switch {
	case r.URL.Path == "/"+protocol.CatalogPath():
		c.catalog(w, r)
	case r.URL.Path == "/"+protocol.Prefix+"/forecasts/knmi/nl/"+protocol.Filename:
		c.manifestRequest(w, r)
	case strings.HasPrefix(r.URL.Path, "/"+protocol.Prefix+"/objects/"):
		c.objectRequest(w, r)
	default:
		http.NotFound(w, r)
	}
}

// productForManifestPath is the second product's manifest path, said by the
// payload rather than by the test, and which region a manifest path asked for so
// that an unknown one can be refused as the absence it is.
func (c *fakeCache) productForManifestPath(path string) (*servedProduct, string) {
	if c.also == nil {
		return nil, ""
	}
	href, err := protocol.ManifestPath(c.also.region.Provider, c.also.region.ID)
	if err != nil {
		c.t.Fatalf("the second product's region is not addressable: %v", err)
	}
	if path == "/"+href {
		return c.also, ""
	}
	if before, _, cut := strings.Cut(path, "/"+protocol.Prefix+"/forecasts/"); cut {
		if _, region, _ := strings.Cut(before, "/"); region != "" && strings.HasSuffix(region, "/"+protocol.Filename) {
			return nil, strings.TrimSuffix(region, "/"+protocol.Filename)
		}
	}
	return nil, ""
}

// servedManifest answers for one product by the same rules as the first: its own
// validator, its own refusal, its own bytes.
func (c *fakeCache) servedManifest(w http.ResponseWriter, r *http.Request, product *servedProduct) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if product.status != 0 {
		w.WriteHeader(product.status)
		return
	}
	w.Header().Set("ETag", product.etag)
	w.Header().Set("Cache-Control", "no-cache")
	if r.Header.Get("If-None-Match") == product.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	served := *product.manifest
	served.ProtocolVersion = c.protocolVersion
	writeTestJSON(w, served)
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
	entries := []protocol.CatalogEntry{c.catalogEntry(snapshot.NowcastProduct.Region, c.etag, c.manifest)}
	if c.also != nil {
		entries = append(entries, c.catalogEntry(c.also.region, c.also.etag, c.also.manifest))
	}
	w.Header().Set("ETag", `"catalog-1"`)
	w.Header().Set("Cache-Control", "no-cache")
	writeTestJSON(w, &protocol.Catalog{
		ProtocolVersion: protocol.Version,
		Catalog:         protocol.CatalogBody{ETag: `"catalog-1"`, PublishedAt: c.manifest.UpdatedAt, UpdatedAt: c.manifest.UpdatedAt},
		Forecasts:       entries,
	})
}

func (c *fakeCache) catalogEntry(region snapshot.Region, etag string, manifest *protocol.Manifest) protocol.CatalogEntry {
	reference, err := protocol.ManifestPath(region.Provider, region.ID)
	if err != nil {
		panic(err)
	}
	return protocol.CatalogEntry{
		ETag: etag, Href: reference, LatestPublication: manifest.Snapshot.PublishedAt,
		Provider: region.Provider, Region: region.ID, SchemaVersion: 1,
	}
}

func (c *fakeCache) objectRequest(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	if digest := strings.TrimSuffix(pathBase(r.URL.Path), ".bin.zz"); c.also != nil && digest != snapshot.PayloadDigest(c.payload) {
		// Both products' objects live on one shelf, addressed by digest: the
		// second product's payload is served by that address and nothing else, so
		// a client cannot fetch the nowcast's bytes by asking for the model's
		// digest, and vice versa.
		if digest != snapshot.PayloadDigest(c.also.payload) {
			http.NotFound(w, r)
			return
		}
		if c.missingEveryObject || c.missingAlsoObject {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(c.also.payload)
		return
	}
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

// pathBase is the last segment of a URL path, which is where an object's digest
// sits. The whole path after the first slash would name the address rather than the
// file, and a fake that compared that against a digest would 404 every object a
// nested address asked for and call it the client's failure.
func pathBase(path string) string {
	return pathpkg.Base(path)
}

// serveForecastPair publishes a real KNMI pair the way a cache would: the
// payload encoded from the pair, and a manifest whose every promise about it is
// taken from the payload itself.
func serveForecastPair(t *testing.T, forecastName, accumulationName string) *fakeCache {
	t.Helper()
	payload := payloadOfPair(t, forecastName, accumulationName)
	cache := &fakeCache{
		t:               t,
		payload:         payload,
		etag:            `"generation-1"`,
		protocolVersion: protocol.Version,
	}
	// Published when the weather was measured, which is the day the fixture
	// belongs to; the wall clock would state a manifest that expired years before
	// it was written.
	cache.manifest = manifestFor(t, payload, time.Time{})
	cache.server = serveTrusted(t, cache)
	return cache
}

// manifestFor is what a publisher would say about these bytes: every promise the
// manifest makes is read from the payload, the way internal/server/storage does
// it, so a fake cannot accidentally disagree with the file it serves and have the
// client's refusal blamed on the wrong thing.
func manifestFor(t *testing.T, payload []byte, publishedAt time.Time) *protocol.Manifest {
	t.Helper()
	opened, err := snapshot.Open(payload)
	if err != nil {
		t.Fatalf("the payload this test publishes does not open: %v", err)
	}
	digest := digestBytes(payload)
	from, to := opened.Validity()
	if publishedAt.IsZero() {
		publishedAt = from
	}
	body := opened.Metadata().Body
	source := forecastRecord(opened)
	return &protocol.Manifest{
		ProtocolVersion: protocol.Version,
		Snapshot: protocol.Publication{
			BodyBytes: int64(body.Bytes), BodySHA256: body.SHA256, Bytes: int64(len(payload)),
			// Fifteen minutes past publication, the way a store dates it: a
			// manifest expires after the moment it was written, not after the
			// weather it describes ran out.
			Expires:     publishedAt.Add(15 * time.Minute),
			Format:      protocol.Version,
			Href:        objectPath(t, digest),
			PublishedAt: publishedAt,
			Region:      "nl",
			SHA256:      digest,
			Steps:       len(opened.Metadata().Steps),
			UpdatedFrom: opened.ReferenceTime(),
			ValidFrom:   from,
			ValidTo:     to,
		},
		Source: protocol.Source{
			LastModified: source.LastModified,
			Revision:     source.File,
			ETag:         source.SHA256,
		},
		UpdatedAt: publishedAt,
	}
}

// decemberPayload and februaryPayload are the two attributed pairs, encoded once
// per test run: offering a new publication has to mean offering different weather,
// because the same digest is not newer in any sense the client is obliged to act
// on (issue #1 story 52), and encoding a whole KNMI domain twice per case would be
// the slowest part of the suite for no reason.
var (
	decemberPayloadOnce, februaryPayloadOnce   sync.Once
	decemberPayloadBytes, februaryPayloadBytes []byte
)

func decemberPayload(t *testing.T) []byte {
	t.Helper()
	decemberPayloadOnce.Do(func() {
		decemberPayloadBytes = payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	})
	return decemberPayloadBytes
}

func februaryPayload(t *testing.T) []byte {
	t.Helper()
	februaryPayloadOnce.Do(func() {
		februaryPayloadBytes = payloadOfPair(t, "RAD_NL25_RAC_FM_202602150000.h5", "RAD_NL25_RAC_RT_202602150000.h5")
	})
	return februaryPayloadBytes
}

// otherPair is the payload of the attributed pair a test did not just install.
func otherPair(t *testing.T, forecastName string) []byte {
	t.Helper()
	if strings.Contains(forecastName, "202612130600") {
		return februaryPayload(t)
	}
	return decemberPayload(t)
}

func objectPath(t *testing.T, digest string) string {
	path, err := protocol.ObjectPath(digest)
	if err != nil {
		t.Fatalf("the payload digest %q is not an address: %v", digest, err)
	}
	return path
}

// payloadDigest is the digest of a file a test wants to compare with another file.
func payloadDigest(t *testing.T, path string) string {
	t.Helper()
	digest, err := fsutil.FileDigest(path)
	if err != nil {
		t.Fatal(err)
	}
	return digest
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

// installedRecord is what a cache directory says stands installed: the record of
// the cache it is pointed at, or the freshest one here when nothing was ever
// installed from that address (cacheclient.Book.Answer).
// forecastRecord is the forecast file the payload credits its samples to.
func forecastRecord(opened *snapshot.Snapshot) snapshot.Source {
	for _, one := range opened.Metadata().Provenance.Sources {
		if one.Role == "forecast" {
			return one
		}
	}
	return snapshot.Source{}
}

func installedRecord(t *testing.T, dir string) cacheclient.State {
	t.Helper()
	book, note := cacheclient.ReadBook(dir)
	if note != "" {
		t.Fatalf("%s: %s", cacheclient.StateName, note)
	}
	state := book.Answer(snapshot.NowcastProduct)
	if state.File == "" {
		t.Fatalf("%s records no installed snapshot in %s", cacheclient.StateName, dir)
	}
	return state
}

// installedPayload names the snapshot a directory stands installed, which is what
// a test hands to trip and compare.
func installedPayload(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, installedRecord(t, dir).File)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the installed snapshot cannot be read: %v", err)
	}
	return path
}

// answerValue is what an answer states for one fact — the text after key= up to
// the next space — or the empty string when the answer says nothing about it.
// Pulling the value out, rather than comparing whole lines, is what lets the age
// grow between two runs while the reference time and the source file must not
// move; and a missing line reads as missing, not as an agreement.
func answerValue(answer, key string) string {
	for _, line := range strings.Split(strings.TrimSpace(answer), "\n") {
		if start := strings.Index(line, key+"="); start >= 0 {
			value := line[start+len(key)+1:]
			if end := strings.IndexAny(value, " "); end >= 0 {
				value = value[:end]
			}
			return value
		}
	}
	return ""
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

// TestACorrectionPublishedInTheSameSecondIsInstalled: a provider that repairs a
// file and publishes the correction can land in the same second as the mistake it
// replaces. Publication time is a fact about the cache's clock, so the bytes decide:
// different content with the same reference time is newer weather, and a client that
// called it "current" would leave a broken forecast installed
// (issue #1 story 52; cmd/rainvector: the digest is asked first).
func TestACorrectionPublishedInTheSameSecondIsInstalled(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer cache.close()
	dir := t.TempDir()
	var first bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &first); err != nil {
		t.Fatalf("the refresh that installs the first snapshot: %v\n%s", err, first.String())
	}
	// The digest, not the path: a refresh that installs a correction retires the
	// file it replaced, which is the point of the last assertion below.
	kept := payloadDigest(t, installedPayload(t, dir))
	keptPath := filepath.Base(installedPayload(t, dir))
	reference := installedRecord(t, dir).Reference.UTC().Format(time.RFC3339)

	cache.offerAt(correctedPayload(t), cache.manifest.Snapshot.PublishedAt)

	var again bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &again); err != nil {
		t.Fatalf("a correction published in the same second ended the run: %v\n%s", err, again.String())
	}
	out := again.String()
	if !strings.HasPrefix(out, "refreshed nowcast snapshot") {
		t.Errorf("a correction with the same reference time was not installed:\n%s", out)
	}
	if got := installedRecord(t, dir).Reference.UTC().Format(time.RFC3339); got != reference {
		t.Errorf("the correction changed the reference time from %s to %s", reference, got)
	}
	if now := installedPayload(t, dir); payloadDigest(t, now) == kept || filepath.Base(now) == keptPath {
		t.Errorf("the answer claimed a refresh and the file is the bytes it replaced:\n%s", out)
	}
}

// TestEachCacheKeepsItsOwnRecordOfWhatItInstalled is story 40's other half: the
// directory holds a snapshot an operator chose, and a second cache is another
// operator's opinion about it. Neither the first cache's validator may be spent on
// the second (who would answer 404 for a file it never published), nor may the
// detour cost the first cache the answer it could have given with a 304.
func TestEachCacheKeepsItsOwnRecordOfWhatItInstalled(t *testing.T) {
	own := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer own.close()
	neighbour := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer neighbour.close()
	dir := t.TempDir()

	var first bytes.Buffer
	if err := run([]string{"refresh", "--cache", own.address(), "--dir", dir}, &first); err != nil {
		t.Fatalf("the refresh that installs the snapshot: %v\n%s", err, first.String())
	}
	kept := installedPayload(t, dir)

	var detour bytes.Buffer
	if err := run([]string{"refresh", "--cache", neighbour.address(), "--dir", dir}, &detour); err != nil {
		t.Fatalf("a look at a second cache ended the run: %v\n%s", err, detour.String())
	}
	for _, line := range neighbour.requests.all() {
		if line.etag != "" {
			t.Errorf("the second cache was offered a validator for a forecast it never published: %s", line.etag)
		}
	}
	if payloadDigest(t, installedPayload(t, dir)) != payloadDigest(t, kept) {
		t.Errorf("looking at a second cache replaced the installed payload")
	}

	own.requests.reset()
	var back bytes.Buffer
	if err := run([]string{"refresh", "--cache", own.address(), "--dir", dir}, &back); err != nil {
		t.Fatalf("returning to the first cache ended the run: %v\n%s", err, back.String())
	}
	made := own.requests.all()
	if len(made) == 0 {
		t.Fatal("the first cache was asked nothing at all")
	}
	if made[0].etag == "" {
		t.Errorf("the detour spent the validator the first cache had issued; the answer came back with:\n%s", back.String())
	}
}

// remeasuredPayload is the December forecast with one step's samples replaced: the
// same reference time, region and grid, different bytes, so a different digest. It
// stands for the generation a provider publishes when it notices a file it has to
// replace, and two calls with different steps are two corrections of one forecast.
func remeasuredPayload(t *testing.T, step int, code uint16) []byte {
	t.Helper()
	normalized := normalizedOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	if step < 0 || step >= len(normalized.Steps) {
		t.Fatalf("the December pair has %d steps, not %d", len(normalized.Steps), step+1)
	}
	codes := make([]uint16, normalized.Grid.Rows*normalized.Grid.Columns)
	for index := range codes {
		codes[index] = code
	}
	normalized.Steps[step].Values = func() ([]uint16, error) { return codes, nil }
	payload, err := snapshot.Encode(normalized)
	if err != nil {
		t.Fatalf("the re-measured payload does not encode: %v", err)
	}
	return payload
}

// correctedPayload and its sibling are two different corrections of the same
// December forecast: the last step here, and a middle step there, of the 25 the pair
// carries.
func correctedPayload(t *testing.T) []byte {
	t.Helper()
	return remeasuredPayload(t, 24, 7)
}

func otherCorrectedPayload(t *testing.T) []byte {
	t.Helper()
	return remeasuredPayload(t, 12, 9)
}
