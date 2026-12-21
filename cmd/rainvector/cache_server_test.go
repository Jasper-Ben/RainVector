// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/server/distribution"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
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
	if !strings.Contains(out, "refreshed snapshot reference=2026-12-13T06:00:00Z") {
		t.Fatalf("the refresh did not report the published forecast:\n%s", out)
	}
	installed := installedPayload(t, dir)
	if !strings.Contains(filepath.Base(installed), digestOf(payload)) {
		t.Errorf("the installed payload is not named for the bytes the cache served: %s", filepath.Base(installed))
	}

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
	if len(requests) != 2 {
		t.Fatalf("one refresh made %d requests, want the manifest and the payload: %v", len(requests), requests)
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

func servePublished(t *testing.T, root string, publications ...publication) *servedCache {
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
	server := httptest.NewServer(watched.around(handler))
	t.Cleanup(server.Close)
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
	raw, err := os.ReadFile(filepath.Join(dir, cacheStateName))
	if err != nil {
		return "no " + cacheStateName + ": " + err.Error()
	}
	state := cacheState{}
	if err := json.Unmarshal(raw, &state); err != nil {
		return "unreadable " + cacheStateName + ": " + err.Error()
	}
	digest, err := digestFile(filepath.Join(dir, state.File))
	if err != nil {
		return "unreadable payload " + state.File + ": " + err.Error()
	}
	return strings.Join([]string{
		state.File, digest, state.ETag,
		formatTime(state.Reference), formatTime(state.PublishedAt), state.Revision,
	}, " ")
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
