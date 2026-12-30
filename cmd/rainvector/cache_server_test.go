// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/fsutil"
	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/server/distribution"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// These runs put this command on the far side of a real cache: the store a
// publisher wrote, the handler that serves it, and an HTTP connection in between,
// with no provider key in the process and no route to send. It is the whole of
// issue #9 in one line — weather somebody else verified and published, evaluated
// here with the network switched off afterwards — and the reason to run the two
// halves together is that a misunderstanding between them shows up here rather
// than on a device with 30 minutes to spare.

func TestRefreshFromAPublishedCacheEndToEnd(t *testing.T) {
	payload := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	cache := servePublished(t, t.TempDir(), publication{
		payload: payload,
		at:      time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
	})
	dir := t.TempDir()

	var stdout bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &stdout); err != nil {
		t.Fatalf("refreshing from a published cache: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "refreshed nowcast snapshot reference=2026-12-13T06:00:00Z") {
		t.Fatalf("the refresh did not report the published forecast:\n%s", out)
	}
	installed := installedPayload(t, dir)
	if !strings.Contains(filepath.Base(installed), digestOf(payload)) {
		t.Errorf("the installed payload is not named for the bytes the cache served: %s", filepath.Base(installed))
	}

	// Nothing here needs the cache any more, and the comparison below must not
	// quietly depend on it: the server is closed before it runs, so a snapshot
	// that could only be evaluated by fetching more is caught here rather than on
	// a device with 30 minutes to spare.
	cache.server.Close()

	// The same weather, two ways of holding it: the provider's own pair, and the
	// snapshot a cache made of that pair. If these two answers ever disagree, the
	// format lost something on the way through and every number a cyclist is
	// shown is in question — not just the ones served by a cache.
	flags := compareFlags{
		earliest: "2026-12-13T06:00:00Z", latest: "2026-12-13T07:47:30Z",
		spacing: "15m", now: "2026-12-13T06:00:00Z",
	}
	var fromProvider, fromSnapshot bytes.Buffer
	if err := run(compare(t, flags), &fromProvider); err != nil {
		t.Fatalf("compare from provider files: %v\n%s", err, fromProvider.String())
	}
	if err := run(compareFromSnapshot(t, installed, flags), &fromSnapshot); err != nil {
		t.Fatalf("compare from the installed snapshot: %v\n%s", err, fromSnapshot.String())
	}
	if a, b := wetLines(fromProvider.String()), wetLines(fromSnapshot.String()); strings.Join(a, "\n") != strings.Join(b, "\n") {
		t.Errorf("the installed snapshot answers with different weather than the pair it was made from:\nprovider:\n%s\nsnapshot:\n%s",
			strings.Join(a, "\n"), strings.Join(b, "\n"))
	}
}

// TestRefreshKeepsTheInstalledSnapshotWhenTheServedBytesAreWrong runs the failure
// through the real store instead of a stub: the manifest is honest, the file
// behind its own name has rotted. A cache that cannot prove an object against its
// digest refuses to serve it, which reaches this command as an unavailable cache —
// and the installed forecast, which was verified when it arrived, stays put.
func TestRefreshKeepsTheInstalledSnapshotWhenTheServedBytesAreWrong(t *testing.T) {
	// The installed generation is the February one, so the newer publication the
	// cache goes on to advertise has a horizon that has not already closed: the
	// client is not allowed to decide the fetch is pointless and must try it,
	// which is the point of the test.
	good := payloadOfPair(t, "RAD_NL25_RAC_FM_202602150000.h5", "RAD_NL25_RAC_RT_202602150000.h5")
	rotten := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	root := t.TempDir()
	cache := servePublished(t, root, publication{
		payload: good, at: time.Date(2026, 2, 15, 0, 5, 0, 0, time.UTC),
	})
	dir := t.TempDir()
	var stdout bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &stdout); err != nil {
		t.Fatalf("the refresh that installs the first snapshot: %v\n%s", err, stdout.String())
	}
	kept := installedPayload(t, dir)
	before := cache.state(dir)

	if err := cache.publish(t, publication{
		payload: rotten, at: time.Date(2026, 2, 15, 2, 5, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("publishing the second generation: %v", err)
	}
	rotObject(t, cache.root, rotten)

	var again bytes.Buffer
	err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &again)
	if err == nil {
		t.Fatalf("a cache serving bytes that contradict their own name was accepted:\n%s", again.String())
	}
	if !errors.Is(err, protocol.ErrUnavailable) && !errors.Is(err, protocol.ErrDigest) {
		t.Errorf("the failure is not reported as the cache being unfit to serve: %v", err)
	}
	if got := cache.state(dir); got != before {
		t.Errorf("bytes on a stranger's shelf replaced what stood here anyway:\nbefore: %s\nafter:  %s", before, got)
	}
	if digest, err := digestFile(kept); err != nil || digest != digestOf(good) {
		t.Errorf("the installed payload is no longer the one that was verified: %v", err)
	}
}

// TestRefreshAsksARealCacheNothingAboutTheTrip reads the cache's own access log,
// which is the only trace a device leaves on a stranger's machine.
func TestRefreshAsksARealCacheNothingAboutTheTrip(t *testing.T) {
	payload := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	cache := servePublished(t, t.TempDir(), publication{
		payload: payload, at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
	})
	dir := t.TempDir()
	var stdout bytes.Buffer
	if err := run([]string{"refresh",
		"--cache", cache.address(), "--dir", dir}, &stdout); err != nil {
		t.Fatalf("refresh: %v\n%s", err, stdout.String())
	}
	// The trip this machine goes on afterwards must not appear anywhere in the
	// log, and the request that fetched its weather happened before it existed:
	// a refresh cannot know where it is going, which is the property the whole
	// cache design rests on.
	stdout.Reset()
	if err := run([]string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--snapshot", installedPayload(t, dir),
		"--depart", "2026-12-13T06:30:00Z", "--now", "2026-12-13T06:00:00Z"}, &stdout); err != nil {
		t.Fatalf("trip from the installed snapshot: %v\n%s", err, stdout.String())
	}

	requests := cache.log.all()
	// One manifest per product and the one payload the first of them named. This
	// cache publishes the nowcast alone, so the second manifest is the answer that
	// says so, and it is still a region name with nothing else beside it — which is
	// the property worth checking, whether or not the cache serves that product
	// (issue #49 criterion 5).
	if len(requests) != 3 {
		t.Fatalf("one refresh made %d requests, want one manifest per product and the payload: %v", len(requests), requests)
	}
	for _, line := range requests {
		if line.method != http.MethodGet {
			t.Errorf("%s %s: a refresh must only read", line.method, line.path)
		}
		if line.query != "" {
			t.Errorf("%s?%s carried a query", line.path, line.query)
		}
		for _, header := range []string{"Authorization", "Cookie", "Referer", "X-Api-Key", "X-Device-Id"} {
			if value := line.headers.Get(header); value != "" {
				t.Errorf("%s carried %s: %q", line.path, header, value)
			}
		}
		for _, leak := range []string{"route", "trip", "depart", "gpx", "52.", "51.", "4.4", "5.1"} {
			if strings.Contains(strings.ToLower(line.path+line.query), leak) {
				t.Errorf("%s says something about a trip (%q)", line.path+line.query, leak)
			}
		}
	}
}

// servedCache is a real store behind the real handler, on a loopback address,
// with the requests it received kept for inspection.
type servedCache struct {
	t      *testing.T
	root   string
	store  *storage.Store
	server *httptest.Server
	log    *requestLog
}

type publication struct {
	payload []byte
	at      time.Time
}

// servePublished is a cache as a client is allowed to see it: HTTPS, with the
// certificate the operating system is told to vouch for (docs/protocol.md: Addresses).
func servePublished(t *testing.T, root string, publications ...publication) *servedCache {
	t.Helper()
	return startPublished(t, root, false, publications...)
}

// servePublishedInClear is a cache with no TLS of its own, which is the one place
// ADR 0004 puts plaintext: on the machine running the proxy, behind the front door that
// ends it. Nothing is pointed at one of these as a cache address — an address must be
// HTTPS — so it exists for the test that runs a real front door in front of a real
// cache and wants the hop between them to be the documented one.
func servePublishedInClear(t *testing.T, root string, publications ...publication) *servedCache {
	t.Helper()
	return startPublished(t, root, true, publications...)
}

func startPublished(t *testing.T, root string, inTheClear bool, publications ...publication) *servedCache {
	t.Helper()
	store, err := storage.Open(root, nil)
	if err != nil {
		t.Fatalf("opening a cache store: %v", err)
	}
	watched := &requestLog{}
	handler := distribution.New(store)
	handler.Logf = func(format string, args ...any) {
		t.Helper()
		t.Logf("cache: "+format, args...)
	}
	var server *httptest.Server
	if inTheClear {
		server = httptest.NewServer(watched.around(handler))
		t.Cleanup(server.Close)
	} else {
		// serveTrusted registers its own cleanup.
		server = serveTrusted(t, watched.around(handler))
	}
	cache := &servedCache{t: t, root: root, store: store, server: server, log: watched}
	for _, one := range publications {
		if err := cache.publish(t, one); err != nil {
			t.Fatalf("publishing to the cache store: %v", err)
		}
	}
	return cache
}

func (c *servedCache) address() string { return c.server.URL }

func (c *servedCache) publish(t *testing.T, one publication) error {
	t.Helper()
	_, err := c.store.Publish(context.Background(), storage.Publication{
		Payload:     one.payload,
		PublishedAt: one.at,
	})
	return err
}

// state is everything this command's directory claims about what it holds, in one
// comparable string: a test that promises nothing changed has to name what
// "nothing" is.
func (c *servedCache) state(dir string) string {
	c.t.Helper()
	return directoryState(c.t, dir)
}

// requestLog is what an operator's access log would hold: one line per request
// and the headers that came with it, which is exactly the surface a stranger can
// see.
// around is the access log's own line: what a request was, in the words an
// operator would write down, with the headers that arrived beside it.
func (l *requestLog) around(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.record(requestLine{
			method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
			etag: r.Header.Get("If-None-Match"), headers: r.Header.Clone(),
		})
		next.ServeHTTP(w, r)
	})
}

// rotObject damages the bytes a digest names while leaving the name standing,
// which is bit rot rather than an attack: no attacker would bother publishing a
// second generation first.
func rotObject(t *testing.T, root string, payload []byte) {
	t.Helper()
	victim := digestOf(payload)
	entries, err := os.ReadDir(filepath.Join(root, "objects"))
	if err != nil {
		t.Fatalf("the store's shelf cannot be read: %v", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), victim) {
			continue
		}
		path := filepath.Join(root, "objects", entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("the object to damage cannot be read: %v", err)
		}
		raw[len(raw)/2] ^= 0xff
		raw[len(raw)-1] ^= 0xff
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatalf("the object could not be damaged: %v", err)
		}
		return
	}
	t.Fatalf("the payload this test means to damage is not on the shelf")
}

func digestOf(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func digestFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return digestOf(raw), nil
}

// TestALatePublicationOfAnOlderForecastIsKeptOut is the reordering case. The
// store refuses to publish older weather itself (internal/server/storage), so the
// cache that offers it is one this machine does not operate: an operator who
// repoints --cache at somebody else's mirror, or a mirror that has not caught up.
// Nothing in the document says the weather is older — the publication time is
// newer and the validator changed — so the reference time has to decide, and the
// installed snapshot stays (issue #1 stories 40 and 51).
func TestALatePublicationOfAnOlderForecastIsKeptOut(t *testing.T) {
	recent := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	own := servePublished(t, t.TempDir(), publication{
		payload: recent, at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
	})
	dir := t.TempDir()
	var first bytes.Buffer
	if err := run([]string{"refresh", "--cache", own.address(), "--dir", dir}, &first); err != nil {
		t.Fatalf("installing the December forecast: %v\n%s", err, first.String())
	}
	installed := installedPayload(t, dir)

	stale := payloadOfPair(t, "RAD_NL25_RAC_FM_202602150000.h5", "RAD_NL25_RAC_RT_202602150000.h5")
	elsewhere := servePublished(t, t.TempDir(), publication{
		payload: stale, at: time.Date(2026, 12, 13, 8, 5, 0, 0, time.UTC),
	})
	var second bytes.Buffer
	if err := run([]string{"refresh", "--cache", elsewhere.address(), "--dir", dir}, &second); err != nil {
		t.Fatalf("a late older publication ended the run: %v\n%s", err, second.String())
	}
	out := second.String()
	if !strings.HasPrefix(out, "keeping nowcast snapshot") {
		t.Errorf("the late publication was installed:\n%s", out)
	}
	if !strings.Contains(out, "measured at") {
		t.Errorf("the answer does not say the publication was older weather:\n%s", out)
	}
	if got := installedPayload(t, dir); got != installed {
		t.Errorf("the December snapshot is no longer the one installed: %s became %s", installed, got)
	}
	for _, line := range elsewhere.log.all() {
		if strings.Contains(line.path, "objects/") {
			t.Errorf("refusing the publication still fetched its payload: %s %s", line.method, line.path)
		}
	}
}

// TestAPayloadThatVanishedFromTheDirectoryIsFetchedAgain: the record of what is
// installed and the forecast itself are two files, and a cache that answers 304
// to a machine holding one of them would leave it with a promise and no weather.
func TestAPayloadThatVanishedFromTheDirectoryIsFetchedAgain(t *testing.T) {
	payload := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	cache := servePublished(t, t.TempDir(), publication{
		payload: payload, at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
	})
	dir := t.TempDir()
	var first bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &first); err != nil {
		t.Fatalf("installing the first snapshot: %v\n%s", err, first.String())
	}
	installed := installedPayload(t, dir)
	if err := os.Remove(installed); err != nil {
		t.Fatal(err)
	}

	var second bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &second); err != nil {
		t.Fatalf("a refresh after the payload went missing: %v\n%s", err, second.String())
	}
	out := second.String()
	if !strings.Contains(out, "not usable here") {
		t.Errorf("the answer pretends nothing is missing:\n%s", out)
	}
	if _, err := os.Stat(installedPayload(t, dir)); err != nil {
		t.Errorf("the payload was not fetched again: %v\n%s", err, out)
	}
	flags := compareFlags{
		earliest: "2026-12-13T06:00:00Z", latest: "2026-12-13T07:47:30Z",
		spacing: "15m", now: "2026-12-13T06:00:00Z",
	}
	if err := run(compareFromSnapshot(t, installedPayload(t, dir), flags), new(bytes.Buffer)); err != nil {
		t.Errorf("the snapshot restored cannot answer a trip: %v", err)
	}
}

// TestADirectoryBelongsToTheCacheItWasInstalledFrom is what switching operators
// must not do: an ETag belongs to the cache that issued it, and a snapshot that
// cache made is not the new one's to tidy away (issue #1 story 40).
func TestADirectoryBelongsToTheCacheItWasInstalledFrom(t *testing.T) {
	previous := payloadOfPair(t, "RAD_NL25_RAC_FM_202602150000.h5", "RAD_NL25_RAC_RT_202602150000.h5")
	own := servePublished(t, t.TempDir(), publication{
		payload: previous, at: time.Date(2026, 2, 15, 0, 5, 0, 0, time.UTC),
	})
	dir := t.TempDir()
	var first bytes.Buffer
	if err := run([]string{"refresh", "--cache", own.address(), "--dir", dir}, &first); err != nil {
		t.Fatalf("installing from the first cache: %v\n%s", err, first.String())
	}
	installed := installedPayload(t, dir)

	newer := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	elsewhere := servePublished(t, t.TempDir(), publication{
		payload: newer, at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
	})
	var second bytes.Buffer
	if err := run([]string{"refresh", "--cache", elsewhere.address(), "--dir", dir}, &second); err != nil {
		t.Fatalf("refreshing a directory that came from another cache: %v\n%s", err, second.String())
	}
	out := second.String()
	if !strings.Contains(out, "also holds a snapshot from") {
		t.Errorf("the answer does not say the snapshot came from elsewhere:\n%s", out)
	}
	if !strings.HasPrefix(out, "refreshed nowcast snapshot") {
		t.Errorf("the newer forecast from the new cache was not installed:\n%s", out)
	}
	for _, line := range elsewhere.log.all() {
		if line.etag != "" {
			t.Errorf("a validator issued by one cache was offered to another: %s %s etag=%s",
				line.method, line.path, line.etag)
		}
	}
	if _, err := os.Stat(installed); err != nil {
		t.Errorf("the other cache pruned a snapshot it did not make: %v", err)
	}
	// Two snapshots in one directory is the point: the forecast the previous
	// cache made is still here, unread and unreferenced, should this machine ever
	// be pointed back at that operator (issue #1 story 40).
	kept, err := filepath.Glob(filepath.Join(dir, "snapshot-*"+protocol.ObjectExt))
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 2 {
		t.Errorf("this directory holds %d installed snapshots, want the old operator's beside the new one's", len(kept))
	}
	if !strings.Contains(elsewhere.state(dir), digestOf(newer)) {
		t.Errorf("the new cache's forecast did not become the installed one:\n%s", elsewhere.state(dir))
	}
}

// TestARefreshOverHTTPSAnswersWithoutAskingAnything is criterion 1 of issue #9 taken
// literally: the forecast arrives over HTTPS, verified against a certificate the
// operating system vouches for — the file named by SSL_CERT_FILE, which Go's verifier
// reads and TestMain settled for the whole process — and the trip afterwards is
// answered from the files. Every cache here answers over that TLS, because a cache
// address is HTTPS wherever it points (docs/protocol.md: Addresses): what this test
// adds to the rest is the counting, which is what turns "evaluation needs no network"
// into something that was seen rather than something that was not seen.
func TestARefreshOverHTTPSAnswersWithoutAskingAnything(t *testing.T) {
	// The second half of this test runs again in a process with no network at all,
	// because "evaluation with the network disabled" is a statement about a process
	// rather than about a port being closed. This is that second run; the first line
	// is what it has to say.
	if dir := os.Getenv(offlineDirectoryEnv); dir != "" {
		evaluateWithoutANetwork(t, dir, os.Getenv(offlineAddressEnv))
		return
	}
	payload := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	cache := servePublished(t, t.TempDir(), publication{
		payload: payload, at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
	})
	// Every request this process makes is counted from here on. That is how
	// "evaluation with the network disabled" becomes an assertion instead of an
	// absence: the online half of this test has to be *seen* asking for weather, and
	// the offline half has to be seen asking for nothing. Neither environment
	// variables nor a closed port can say that — Go reads SSL_CERT_FILE once and
	// keeps the roots it found, so re-pointing it revokes nothing, and it declines to
	// proxy loopback addresses, so a proxy at a closed port is simply not used. What
	// is left is to watch the transport this protocol is spoken in.
	counted := &countingTransport{inner: http.DefaultTransport}
	uncounted := http.DefaultTransport
	http.DefaultTransport = counted
	defer func() { http.DefaultTransport = uncounted }()

	dir := t.TempDir()
	var first bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &first); err != nil {
		t.Fatalf("a refresh over HTTPS: %v\n%s", err, first.String())
	}
	out := first.String()
	if !strings.HasPrefix(out, "refreshed nowcast snapshot") {
		t.Errorf("the HTTPS refresh did not install a snapshot:\n%s", out)
	}
	if got, err := fsutil.FileDigest(installedPayload(t, dir)); err != nil {
		t.Fatal(err)
	} else if want := digestBytes(payload); got != want {
		t.Errorf("the payload installed over HTTPS is %s, the cache published %s", got, want)
	}

	// The conditional request works over the secure transport too, which is the
	// half that a loopback test would let a bug hide in: an ETag that only
	// reconciles in clear text is no use to anyone.
	var again bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &again); err != nil {
		t.Fatalf("the second refresh: %v\n%s", err, again.String())
	}
	if !strings.HasPrefix(again.String(), "current nowcast snapshot") {
		t.Errorf("the second HTTPS refresh re-downloaded, or worse:\n%s", again.String())
	}

	if seen := counted.seen(); seen == 0 {
		t.Fatal("two HTTPS refreshes went by without a single request being counted, so nothing below this line proves anything")
	}

	// Then evaluation with nothing to reach, which is the half a running test server
	// leaves open. The listener is closed, and a refresh against it is tried once to
	// see that it really fails: the address that answered a moment ago is now
	// unreachable, so any request made from here on would be to somewhere else — a
	// provider, a default route, some address this test never pointed the client at.
	// The count is what settles it: an answer from the installed snapshot that leaves
	// it unchanged asked nobody for anything (issue #9: HTTPS retrieval, then
	// evaluation with the network disabled).
	cache.server.Close()
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, new(bytes.Buffer)); err == nil {
		t.Error("a refresh reached its cache after this test closed the listener, so the claim below proves nothing")
	}
	quiet := counted.seen()
	offline := compareFlags{
		earliest: "2026-12-13T06:00:00Z", latest: "2026-12-13T07:47:30Z",
		spacing: "15m", now: "2026-12-13T06:00:00Z",
	}
	if err := run(compareFromSnapshot(t, installedPayload(t, dir), offline), new(bytes.Buffer)); err != nil {
		t.Errorf("the snapshot installed over HTTPS cannot answer a trip with no network: %v", err)
	}
	if asked := counted.seen() - quiet; asked != 0 {
		t.Errorf("answering a trip from a snapshot already on disk asked the network %d questions", asked)
	}

	// And once more from a process that has no network to speak of, so that the
	// claim is not resting on this one's good behaviour: the same snapshot, the same
	// evaluation, in a process where no address is reachable at all — including the
	// cache's, which is the control that says the evaluation is not quietly asking
	// somebody for weather and getting away with it.
	evaluateOfflineInAProcessWithNoNetwork(t, dir, cache.address())
}

// The three variables the network-disabled child is handed: which directory holds the
// snapshot, and which address it must not be able to reach.
const (
	offlineDirectoryEnv = "RAINVECTOR_OFFLINE_DIRECTORY"
	offlineAddressEnv   = "RAINVECTOR_OFFLINE_ADDRESS"
)

// evaluateOfflineInAProcessWithNoNetwork re-runs this test binary under unshare(1), in a
// user and network namespace of its own, and requires that run to evaluate the snapshot
// installed above — and to be unable to reach anything. If the system forbids the
// namespaces, that is said out loud rather than passed off as a success: the counted
// transport above stays honest either way, and says only what it says.
func evaluateOfflineInAProcessWithNoNetwork(t *testing.T, dir, address string) {
	t.Helper()
	if out, err := exec.Command("unshare", "--map-root-user", "--net", "--", "true").CombinedOutput(); err != nil {
		t.Skipf("this system forbids the network namespace the offline half of this test would run in (%v), so the claim rests on the counted transport alone: %s",
			err, strings.TrimSpace(string(out)))
	}
	cmd := exec.Command("unshare", "--map-root-user", "--net", "--", os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), offlineDirectoryEnv+"="+dir, offlineAddressEnv+"="+address)
	out, err := cmd.CombinedOutput()
	t.Log("the network-disabled half:\n" + string(out))
	if err != nil {
		t.Errorf("evaluating the installed snapshot with no network failed: %v\n%s", err, out)
	}
}

// evaluateWithoutANetwork is what the child does: proves it really has no network, proves
// the cache is unreachable from where it stands, and then answers a trip from the
// snapshot on disk. Issue #9 asks for retrieval over HTTPS and evaluation with the
// network disabled, and a process with no interfaces is the only way to say the second
// part rather than imply it.
func evaluateWithoutANetwork(t *testing.T, dir, address string) {
	t.Helper()
	// Two statements that this process really has no way out. What the kernel lists
	// as its interfaces, and — the one that bites — whether an address can be reached
	// at all: a listener on every address, dialed at the loopback address, is the
	// nearest destination there is, and in a namespace with nothing but a loopback
	// that was never brought up even that fails. A check that would pass in an
	// ordinary process is not a check.
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("this process cannot see which network interfaces it has, so it cannot claim to have none: %v", err)
	}
	for _, one := range interfaces {
		if one.Flags&net.FlagLoopback == 0 {
			t.Fatalf("a process meant to have no network holds the interface %s", one.Name)
		}
	}
	// Bound on every address, because the loopback address cannot be bound where
	// there is no loopback to bind; dialed at the loopback address, because that is
	// the closest destination there is and reaching it takes a route. A connection,
	// not a request: what is being asked is whether packets go anywhere, and an HTTP
	// exchange could fail for a hundred reasons a namespace has nothing to do with.
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("this process cannot even hold a socket open, which is not the claim being made: %v", err)
	}
	defer listener.Close()
	port := listener.Addr().String()
	port = port[strings.LastIndexByte(port, ':')+1:]
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			connection.Close()
		}
	}()
	if connection, err := net.DialTimeout("tcp", "127.0.0.1:"+port, 2*time.Second); err == nil {
		connection.Close()
		t.Fatal("this process can open a connection, so nothing it goes on to fail at proves anything about the network")
	}
	if err := run([]string{"refresh", "--cache", address, "--dir", dir}, new(bytes.Buffer)); err == nil {
		t.Error("a cache was reachable from a process with no network interfaces")
	}
	offline := compareFlags{
		earliest: "2026-12-13T06:00:00Z", latest: "2026-12-13T07:47:30Z",
		spacing: "15m", now: "2026-12-13T06:00:00Z",
	}
	var answer bytes.Buffer
	if err := run(compareFromSnapshot(t, installedPayload(t, dir), offline), &answer); err != nil {
		t.Errorf("the snapshot installed over HTTPS cannot answer a trip when the network is gone at the socket layer: %v\n%s",
			err, answer.String())
	}
}

// countingTransport is the transport of an ordinary HTTP client plus a tally of the
// requests that passed through it. It changes nothing about how requests are answered:
// it is here to be observed, and to be observed failing to be used.
type countingTransport struct {
	inner http.RoundTripper
	seenN atomic.Int64
}

func (c *countingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	c.seenN.Add(1)
	return c.inner.RoundTrip(request)
}

func (c *countingTransport) seen() int64 { return c.seenN.Load() }

// TestAPayloadThatWasCorruptedWhereItLayIsFetchedAgain: the directory is the
// client's only memory, and a file in it that no longer matches the digest written
// beside it is a file this client cannot trust for its weather. Checking the bytes
// rather than the record is what keeps a half-written or tampered copy from being
// believed because a 304 said the shelf was unchanged (issue #9 criterion 1).
func TestAPayloadThatWasCorruptedWhereItLayIsFetchedAgain(t *testing.T) {
	payload := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	cache := servePublished(t, t.TempDir(), publication{
		payload: payload, at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
	})
	dir := t.TempDir()
	var first bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &first); err != nil {
		t.Fatalf("installing the first snapshot: %v\n%s", err, first.String())
	}
	installed := installedPayload(t, dir)
	broken, err := os.ReadFile(installed)
	if err != nil {
		t.Fatal(err)
	}
	// A byte in the compressed body, not in the header: the framing still reads and
	// the length still adds up, so only the digest says these are not the bytes that
	// were promised.
	cut := len(broken) * 3 / 4
	broken[cut] ^= 0xff
	if err := os.WriteFile(installed, broken, 0o600); err != nil {
		t.Fatal(err)
	}

	var second bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &second); err != nil {
		t.Fatalf("a refresh after the payload was corrupted: %v\n%s", err, second.String())
	}
	out := second.String()
	if !strings.Contains(out, "not usable here") {
		t.Errorf("a corrupted payload was believed because the shelf said nothing had changed:\n%s", out)
	}
	if got, err := fsutil.FileDigest(installedPayload(t, dir)); err != nil {
		t.Fatal(err)
	} else if want := digestBytes(payload); got != want {
		t.Errorf("the restored payload is %s, the cache publishes %s:\n%s", got, want, out)
	}
	flags := compareFlags{
		earliest: "2026-12-13T06:00:00Z", latest: "2026-12-13T07:47:30Z",
		spacing: "15m", now: "2026-12-13T06:00:00Z",
	}
	if err := run(compareFromSnapshot(t, installedPayload(t, dir), flags), new(bytes.Buffer)); err != nil {
		t.Errorf("the snapshot restored cannot answer a trip: %v", err)
	}
}

// TestAPayloadTwoCachesInstalledIsNotTidiedAway: two operators can end up having
// installed the same bytes — a correction that one of them fetched before the other
// caught up — and a file another cache's record points at is not this refresh's to
// reclaim. Deleting it would leave the other operator holding a manifest and a
// validator for weather that is no longer on the disk (issue #1 story 40).
func TestAPayloadTwoCachesInstalledIsNotTidiedAway(t *testing.T) {
	first := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer first.close()
	second := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer second.close()
	dir := t.TempDir()

	// Both caches hold the December forecast; the second one gets a correction
	// published to it first, so the two records name different files.
	var one bytes.Buffer
	if err := run([]string{"refresh", "--cache", first.address(), "--dir", dir}, &one); err != nil {
		t.Fatalf("the first refresh: %v\n%s", err, one.String())
	}
	second.offer(correctedPayload(t))
	var two bytes.Buffer
	if err := run([]string{"refresh", "--cache", second.address(), "--dir", dir}, &two); err != nil {
		t.Fatalf("the correction the second cache published: %v\n%s", err, two.String())
	}

	// The first cache publishes the same correction, and both records now name one
	// file: the same bytes are the same file, whoever served them.
	first.offer(correctedPayload(t))
	var three bytes.Buffer
	if err := run([]string{"refresh", "--cache", first.address(), "--dir", dir}, &three); err != nil {
		t.Fatalf("the first cache publishing the correction: %v\n%s", err, three.String())
	}
	shared := recordFor(t, dir, second.address()).File
	if shared == "" || shared != recordFor(t, dir, first.address()).File {
		t.Fatalf("the two caches did not come to rest on one file: %s against %s",
			shared, recordFor(t, dir, first.address()).File)
	}

	// The second cache moves on to another correction. Its own superseded file is
	// its to remove — and the file it shares with the first cache is not.
	second.offer(otherCorrectedPayload(t))
	var four bytes.Buffer
	if err := run([]string{"refresh", "--cache", second.address(), "--dir", dir}, &four); err != nil {
		t.Fatalf("the second cache publishing again: %v\n%s", err, four.String())
	}
	if _, err := os.Stat(filepath.Join(dir, shared)); err != nil {
		t.Errorf("a payload the other cache still points at was tidied away: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, recordFor(t, dir, second.address()).File)); err != nil {
		t.Errorf("the second cache's own newest snapshot is not there: %v", err)
	}

	// And the first cache's copy still answers a question offline, which is the
	// only way to know the file is not merely present.
	flags := compareFlags{
		earliest: "2026-12-13T06:00:00Z", latest: "2026-12-13T07:47:30Z",
		spacing: "15m", now: "2026-12-13T06:00:00Z",
	}
	if err := run(compareFromSnapshot(t, filepath.Join(dir, shared), flags), new(bytes.Buffer)); err != nil {
		t.Errorf("the shared snapshot cannot answer a trip: %v", err)
	}
}

// TestACacheThatOfferedBytesAnotherCacheDeliveredRecordsThem is the other half of a
// directory shared between two operators: the second cache offers bytes the first one
// already delivered, so there is nothing to download and the answer says `current`. The
// record is the only thing missing, and it matters — without it the directory remembers
// only the first operator's kindness, and the day that operator publishes something new,
// the payload this endpoint was the one to hand over is tidied away as though nobody had
// asked for it (issue #1 story 40).
func TestACacheThatOfferedBytesAnotherCacheDeliveredRecordsThem(t *testing.T) {
	first := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer first.close()
	second := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer second.close()
	dir := t.TempDir()

	var one bytes.Buffer
	if err := run([]string{"refresh", "--cache", first.address(), "--dir", dir}, &one); err != nil {
		t.Fatalf("the first refresh: %v\n%s", err, one.String())
	}
	var two bytes.Buffer
	if err := run([]string{"refresh", "--cache", second.address(), "--dir", dir}, &two); err != nil {
		t.Fatalf("the second cache offering the same forecast: %v\n%s", err, two.String())
	}
	if !strings.HasPrefix(two.String(), "current nowcast snapshot") {
		t.Errorf("the second cache's offer was answered by a download:\n%s", two.String())
	}
	held := recordFor(t, dir, second.address())
	if held.File == "" {
		t.Fatalf("the cache that offered these bytes was left out of the record: %s", two.String())
	}
	if mine := recordFor(t, dir, first.address()).File; held.File != mine {
		t.Fatalf("the two caches were given different copies of one payload: %s against %s", held.File, mine)
	}
	shared := held.File

	first.offer(correctedPayload(t))
	var three bytes.Buffer
	if err := run([]string{"refresh", "--cache", first.address(), "--dir", dir}, &three); err != nil {
		t.Fatalf("the first cache moving on: %v\n%s", err, three.String())
	}
	if _, err := os.Stat(filepath.Join(dir, shared)); err != nil {
		t.Errorf("the payload the second cache was the one to deliver was tidied away: %v", err)
	}

	flags := compareFlags{
		earliest: "2026-12-13T06:00:00Z", latest: "2026-12-13T07:47:30Z",
		spacing: "15m", now: "2026-12-13T06:00:00Z",
	}
	if err := run(compareFromSnapshot(t, filepath.Join(dir, shared), flags), new(bytes.Buffer)); err != nil {
		t.Errorf("the snapshot the second cache delivered cannot answer a trip: %v", err)
	}
}

// TestAnUnusableCopyDoesNotOpenTheDoorToOlderWeather is the floor working without a
// safety margin: the cache being refreshed has a file that no longer matches its own
// record, so there is nothing to compare against locally — and the directory still
// holds a newer snapshot from another cache. A refresh that installed an older
// forecast in that moment would make the age move backwards precisely when this
// machine can least see that it has (issue #1 story 51).
func TestAnUnusableCopyDoesNotOpenTheDoorToOlderWeather(t *testing.T) {
	own := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer own.close()
	neighbour := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer neighbour.close()
	dir := t.TempDir()

	var first bytes.Buffer
	if err := run([]string{"refresh", "--cache", own.address(), "--dir", dir}, &first); err != nil {
		t.Fatalf("the first refresh: %v\n%s", err, first.String())
	}
	neighbour.offer(correctedPayload(t))
	var second bytes.Buffer
	if err := run([]string{"refresh", "--cache", neighbour.address(), "--dir", dir}, &second); err != nil {
		t.Fatalf("the neighbour's correction: %v\n%s", err, second.String())
	}

	corruptFile(t, filepath.Join(dir, recordFor(t, dir, own.address()).File))
	own.offer(februaryPayload(t))

	var again bytes.Buffer
	if err := run([]string{"refresh", "--cache", own.address(), "--dir", dir}, &again); err != nil {
		t.Fatalf("a refresh whose own copy is unreadable ended the run: %v\n%s", err, again.String())
	}
	out := again.String()
	if !strings.HasPrefix(out, "keeping nowcast snapshot") {
		t.Errorf("older weather was installed because the local copy could not be read:\n%s", out)
	}
	if !strings.Contains(out, "not usable here") {
		t.Errorf("the answer does not say the local copy is the reason:\n%s", out)
	}
	// The answer line, not the notes: the note is where the unreadable file belongs.
	if line, _, _ := strings.Cut(out, "\n"); strings.Contains(line, recordFor(t, dir, own.address()).File) {
		t.Errorf("the answer reports keeping a file that cannot be read:\n%s", out)
	}

	// Both files unreadable, and the same offer: the floor still holds, and the
	// answer cannot claim to be keeping anything. There is no usable snapshot here,
	// and a refresh that pretends otherwise leaves a device certain of weather it
	// cannot show.
	corruptFile(t, filepath.Join(dir, recordFor(t, dir, neighbour.address()).File))
	var nothing bytes.Buffer
	if err := run([]string{"refresh", "--cache", own.address(), "--dir", dir}, &nothing); err == nil {
		t.Errorf("with no readable snapshot anywhere the answer still claimed success:\n%s", nothing.String())
	}
}

// recordFor is what one cache's record says, which is not necessarily what the
// directory as a whole holds.
func recordFor(t *testing.T, dir, base string) cacheclient.State {
	t.Helper()
	// A record is keyed by the address the client settled on, so asking about one
	// cache means naming it the way the address book does rather than the way a
	// test happened to copy it out of a listener.
	address, err := protocol.Address(base)
	if err != nil {
		t.Fatalf("the test named a cache by an address the client would refuse (%q): %v", base, err)
	}
	book, note := cacheclient.ReadBook(dir)
	if note != "" {
		t.Fatalf("the cache record is itself unreadable: %s", note)
	}
	return book.Sources[address.String()]
}

// corruptFile changes one byte in a payload, where only the digest will notice.
func corruptFile(t *testing.T, path string) {
	t.Helper()
	bytes_, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	bytes_[len(bytes_)*3/4] ^= 0xff
	if err := os.WriteFile(path, bytes_, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestACacheCannotMoveTheRollbackFloorWithARestatedManifest: the bytes are already
// here, this cache is offering them, and the only thing missing is a record — which is
// exactly the moment a document must not be believed over the file it describes. A
// manifest that restates a known digest with a later measurement would otherwise write
// that date into local state, and the next honestly newer forecast would be refused
// because this machine remembered a forecast it never held (ADR 0002; issue #1 story 51).
func TestACacheCannotMoveTheRollbackFloorWithARestatedManifest(t *testing.T) {
	payload := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	own := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer own.close()
	neighbour := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer neighbour.close()
	dir := t.TempDir()

	var first bytes.Buffer
	if err := run([]string{"refresh", "--cache", own.address(), "--dir", dir}, &first); err != nil {
		t.Fatalf("the first refresh: %v\n%s", err, first.String())
	}

	neighbour.restated(payload, func(manifest *protocol.Manifest) {
		manifest.Snapshot.UpdatedFrom = manifest.Snapshot.UpdatedFrom.Add(24 * time.Hour)
	})
	var second bytes.Buffer
	if err := run([]string{"refresh", "--cache", neighbour.address(), "--dir", dir}, &second); err == nil {
		t.Errorf("a cache that restated a known forecast with a later measurement was believed:\n%s", second.String())
	}
	if held := recordFor(t, dir, neighbour.address()); held.File != "" {
		t.Errorf("the refused restatement was written into the record anyway: %+v", held)
	}

	// The directory is still in working order, which is what the failure has to leave
	// behind: the next forecast this neighbour publishes really is newer, and really is
	// installable.
	neighbour.offer(correctedPayload(t))
	var third bytes.Buffer
	if err := run([]string{"refresh", "--cache", neighbour.address(), "--dir", dir}, &third); err != nil {
		t.Fatalf("the next honest forecast could not be installed after the restatement was refused: %v\n%s",
			err, third.String())
	}
}

// Content addressing gives one forecast one file name whoever fetched it, so a payload
// can be standing in this directory because an older release's installer put it there,
// or because a machine was restored, or because a person copied it in. A record cannot
// see those other claims, so it is not entitled to delete: the privilege reaches only
// bytes this program put down on empty space, because an offline replay that loses its
// payload halfway through the trip is a worse failure than a file that outlives its
// usefulness (issue #52; ADR 0013).
func TestRefreshReclaimsOnlyThePayloadsItWroteItself(t *testing.T) {
	correction, restated := correctedPayload(t), otherCorrectedPayload(t)

	// What this build wrote into empty space is what it may reclaim, so that moving
	// on to a newer forecast does not pile up a payload per refresh.
	written := t.TempDir()
	first := serveForecastPair(t, decemberForecastFile, decemberAccumulationFile)
	defer first.close()
	var out bytes.Buffer
	if err := run([]string{"refresh", "--cache", first.address(), "--dir", written}, &out); err != nil {
		t.Fatalf("installing the forecast this build is to reclaim: %v\n%s", err, out.String())
	}
	doomed := filepath.Join(written, recordFor(t, written, first.address()).File)
	first.offer(correction)
	out.Reset()
	if err := run([]string{"refresh", "--cache", first.address(), "--dir", written}, &out); err != nil {
		t.Fatalf("refreshing past the payload this build wrote: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(doomed); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a payload this build installed into empty space was left behind: %v", err)
	}

	// An install landing on a file that was already here claims nothing, and the
	// refresh after it leaves that file where it stands.
	inherited := t.TempDir()
	standing := serveForecastPair(t, decemberForecastFile, decemberAccumulationFile)
	defer standing.close()
	pair := payloadOfPair(t, decemberForecastFile, decemberAccumulationFile)
	shared := snapshot.PayloadFileName(hashOf(pair))
	if err := os.WriteFile(filepath.Join(inherited, shared), pair, 0o644); err != nil {
		t.Fatalf("standing in a payload this build did not write: %v", err)
	}
	out.Reset()
	if err := run([]string{"refresh", "--cache", standing.address(), "--dir", inherited}, &out); err != nil {
		t.Fatalf("installing onto a payload that was already here: %v\n%s", err, out.String())
	}
	record := recordFor(t, inherited, standing.address())
	if record.Owned {
		t.Error("installing onto a file that already existed claimed ownership of it")
	}
	if record.File != filepath.Base(shared) {
		t.Fatalf("the record names %q, not the payload that stood here (%q)", record.File, shared)
	}
	standing.offer(restated)
	out.Reset()
	if err := run([]string{"refresh", "--cache", standing.address(), "--dir", inherited}, &out); err != nil {
		t.Fatalf("refreshing past a payload this build never wrote: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(inherited, record.File)); err != nil {
		t.Errorf("the payload this build never wrote was deleted: %v", err)
	}

	// Two caches can name one file, and the claim belongs to the file rather than to
	// whichever record mentions it first: the payload is reclaimed once the last of
	// them has moved on, not when the first of them does.
	sharedDir := t.TempDir()
	left, right := serveForecastPair(t, decemberForecastFile, decemberAccumulationFile),
		serveForecastPair(t, decemberForecastFile, decemberAccumulationFile)
	defer left.close()
	defer right.close()
	for _, cache := range []*fakeCache{left, right} {
		out.Reset()
		if err := run([]string{"refresh", "--cache", cache.address(), "--dir", sharedDir}, &out); err != nil {
			t.Fatalf("installing the forecast both caches offer: %v\n%s", err, out.String())
		}
	}
	sharedFile := filepath.Join(sharedDir, recordFor(t, sharedDir, left.address()).File)
	if name := recordFor(t, sharedDir, right.address()).File; filepath.Base(sharedFile) != name {
		t.Fatalf("the two caches did not come to share one payload: %q and %q", sharedFile, name)
	}
	left.offer(correction)
	out.Reset()
	if err := run([]string{"refresh", "--cache", left.address(), "--dir", sharedDir}, &out); err != nil {
		t.Fatalf("moving the first cache on: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(sharedFile); err != nil {
		t.Errorf("the payload was reclaimed while the second cache still named it: %v", err)
	}
	right.offer(restated)
	out.Reset()
	if err := run([]string{"refresh", "--cache", right.address(), "--dir", sharedDir}, &out); err != nil {
		t.Fatalf("moving the second cache on: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(sharedFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the payload both caches had moved off was left behind: %v", err)
	}
}

// dropObject removes the stored object for a payload, which is what a shelf with a
// hole in it is: the manifest that names it goes on being served.
func dropObject(t *testing.T, root string, payload []byte) {
	t.Helper()
	victim := digestOf(payload)
	entries, err := os.ReadDir(filepath.Join(root, "objects"))
	if err != nil {
		t.Fatalf("the store's shelf cannot be read: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), victim) {
			if err := os.Remove(filepath.Join(root, "objects", entry.Name())); err != nil {
				t.Fatalf("drop the object: %v", err)
			}
		}
	}
}
