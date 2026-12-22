// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
)

// The traveler's question before pointing a machine at somebody's cache: is it
// there, does it speak this protocol, does it have the forecast this command
// refreshes, and would it let this machine in (DESIGN.md 4.3.1, issue #1 story 35)?
// `cache test` answers it without installing anything, without choosing the
// endpoint, and without asking a second question of the cache.

func TestACacheTestSaysWhatTheCacheCanServe(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	var stdout bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", cache.address()}, &stdout); err != nil {
		t.Fatalf("testing a working cache: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"reachable",
		"protocol=" + protocol.Version,
		"serves " + "knmi/nl",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the answer never says %q:\n%s", want, out)
		}
	}
	// The address is repeated as the client read it, so what was tested is what the
	// traveler typed rather than something it happened to resolve to.
	if !strings.Contains(out, cache.address()) {
		t.Errorf("the answer does not name the cache it tested (%s):\n%s", cache.address(), out)
	}
}

// One request is the whole conversation: the catalog. Asking for a manifest or a
// payload would make the answer depend on which forecast is current, and would
// spend bandwidth on a question about reachability.
func TestACacheTestAsksTheCacheOneQuestion(t *testing.T) {
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.Path)
		for _, header := range []string{"If-None-Match", "Cookie", "Referer", "X-Api-Key", "Authorization"} {
			if value := r.Header.Get(header); value != "" {
				t.Errorf("a connection test carried %s: %q", header, value)
			}
		}
		if r.URL.Path != "/api/v1/catalog.json" {
			http.NotFound(w, r)
			return
		}
		writeTestJSON(w, &protocol.Catalog{
			ProtocolVersion: protocol.Version,
			Catalog:         protocol.CatalogBody{ETag: `"catalog-1"`},
			Forecasts: []protocol.CatalogEntry{{
				ETag: `"latest-1"`, Provider: "knmi", Region: "nl", SchemaVersion: 1,
			}},
		})
	}))
	t.Cleanup(server.Close)

	var stdout bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", server.URL}, &stdout); err != nil {
		t.Fatalf("testing a working cache: %v\n%s", err, stdout.String())
	}
	if len(asked) != 1 {
		t.Errorf("a connection test made %d requests, want the catalog alone: %v", len(asked), asked)
	}
}

// A cache is chosen by its address and its credential, and nothing else: a KNMI key
// must not be reachable from this path at all, because a key that can be sent to a
// cache eventually will be (DESIGN.md 4.3, issue #1 stories 38 and 43).
func TestACacheTestNeedsNoProviderKeyAndIgnoresOne(t *testing.T) {
	t.Setenv("KNMI_OPEN_DATA_API_KEY", "a-key-that-must-not-travel")
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	var stdout bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", cache.address()}, &stdout); err != nil {
		t.Fatalf("testing a cache with a provider key in the environment: %v\n%s", err, stdout.String())
	}
	// Naming a KNMI endpoint beside a cache is a contradiction rather than a
	// preference, and it is refused the same way refresh refuses it.
	var noisy bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", cache.address(),
		"--api-url", "https://api.dataplatform.knmi.nl"}, &noisy); err == nil {
		t.Errorf("a connection test accepted a KNMI endpoint beside the cache:\n%s", noisy.String())
	}
}

// The front door of a private cache is somebody else's software, and what it asks
// for is a user and a password: the credential is read from protected
// configuration, from a file nobody else on the machine can read, and it is offered
// to the address it was configured beside and nowhere else (ADR 0004,
// issue #1 story 36).
func TestACacheTestAnswersTheFrontDoorItWasConfiguredWith(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	front := httptest.NewServer(basicAuthFrontDoor(t, "traveler", "sunny afternoon", cache.address()))
	t.Cleanup(front.Close)

	var stdout bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", front.URL,
		"--auth-file", writeCredentialFile(t, "traveler", "sunny afternoon")}, &stdout); err != nil {
		t.Fatalf("testing a cache behind its front door: %v\n%s", err, stdout.String())
	}
	if !strings.Contains(stdout.String(), "reachable") {
		t.Errorf("the answer is not that the cache is reachable:\n%s", stdout.String())
	}

	// Without the file, the same cache answers the way a front door does, and the
	// answer says that is what happened.
	var refused bytes.Buffer
	err := run([]string{"cache", "test", "--cache", front.URL}, &refused)
	if !errors.Is(err, protocol.ErrUnauthorized) {
		t.Errorf("a cache that asked for a user was reported as %v, not as a refused credential\n%s", err, refused.String())
	}
	if !strings.Contains(err.Error(), "credential") {
		t.Errorf("the failure does not say a credential is what was missing: %v", err)
	}

	// A credential in the wrong file is still a secret in the wrong file.
	var loose bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", front.URL,
		"--auth-file", looseCredentialFile(t)}, &loose); err == nil {
		t.Errorf("a credential file readable by strangers was used:\n%s", loose.String())
	}
}

// A credential is a fact about one endpoint. Two caches on one machine must not
// come to share one: what the second is told is what the second was configured to
// be told (DESIGN.md 4.3).
func TestOneCachesCredentialIsNotOfferedToAnother(t *testing.T) {
	private := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	front := httptest.NewServer(basicAuthFrontDoor(t, "traveler", "sunny afternoon", private.address()))
	t.Cleanup(front.Close)

	var asked []http.Header
	open := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Header.Clone())
		if r.URL.Path == "/api/v1/catalog.json" {
			writeTestJSON(w, &protocol.Catalog{
				ProtocolVersion: protocol.Version,
				Forecasts:       []protocol.CatalogEntry{{Provider: "knmi", Region: "nl", SchemaVersion: 1}},
			})
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(open.Close)

	var first bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", front.URL,
		"--auth-file", writeCredentialFile(t, "traveler", "sunny afternoon")}, &first); err != nil {
		t.Fatalf("testing the private cache: %v\n%s", err, first.String())
	}
	var second bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", open.URL}, &second); err != nil {
		t.Fatalf("testing the open cache: %v\n%s", err, second.String())
	}
	for _, headers := range asked {
		if value := headers.Get("Authorization"); value != "" {
			t.Errorf("the private cache's credential arrived at an open cache: %q", value)
		}
	}
}

// A test that fails is not a way to change which cache a machine uses: the record
// of what is installed, and of whose forecast that is, says the same thing
// afterwards as it said before (issue #1 stories 39, 40 and 41).
func TestAFailedCacheTestLeavesTheChosenCacheAlone(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	dir := t.TempDir()
	var installed bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &installed); err != nil {
		t.Fatalf("installing the snapshot this test protects: %v\n%s", err, installed.String())
	}
	before := directoryState(t, dir)

	var stdout bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", closedAddress(t)}, &stdout); err == nil {
		t.Fatalf("a cache that is not there passed its connection test:\n%s", stdout.String())
	} else if !errors.Is(err, protocol.ErrUnavailable) {
		t.Errorf("an unreachable cache was reported as %v", err)
	}
	if got := directoryState(t, dir); got != before {
		t.Errorf("a failed connection test changed what this machine holds:\nbefore: %s\nafter:  %s", before, got)
	}
	if _, err := os.Stat(filepath.Join(dir, "cache.json")); err != nil {
		t.Errorf("the record the failed test was not entitled to touch is gone: %v", err)
	}
}

// basicAuthFrontDoor is what a reverse proxy puts in front of a RainVector cache:
// a challenge for whoever has no credential, and forwarding for whoever has the
// right one (ADR 0004). It is real proxying rather than a mock of one, so the
// cache behind it is the same cache a traveler would run.
func basicAuthFrontDoor(t *testing.T, user, password string, upstream string) http.Handler {
	t.Helper()
	target := mustURL(t, upstream)
	// SetURL keeps the path the client asked for, which is the whole of what a
	// RainVector proxy has to do: the protocol's own addresses are relative, so
	// nothing in the documents needs to know where it was mounted (ADR 0004).
	proxy := &httputil.ReverseProxy{Rewrite: func(request *httputil.ProxyRequest) {
		request.SetURL(target)
	}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sentUser, sentPassword, ok := r.BasicAuth()
		if !ok || sentUser != user || sentPassword != password {
			w.Header().Set("WWW-Authenticate", `Basic realm="rainvector"`)
			http.Error(w, "a user please", http.StatusUnauthorized)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

// mustURL is an address a test is about to hand to a proxy.
func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("%q is not a URL: %v", raw, err)
	}
	return parsed
}

// directoryState is everything a command's directory claims about what it holds,
// in one comparable string, whichever cache it was installed from.
func directoryState(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, cacheStateName))
	if err != nil {
		return "no " + cacheStateName + ": " + err.Error()
	}
	book := cacheBook{}
	if err := json.Unmarshal(raw, &book); err != nil {
		return "unreadable " + cacheStateName + ": " + err.Error()
	}
	state := book.answer()
	digest, err := digestFile(filepath.Join(dir, state.File))
	if err != nil {
		return "unreadable payload " + state.File + ": " + err.Error()
	}
	return strings.Join([]string{
		state.Base, state.File, digest, state.ETag,
		formatTime(state.Reference), formatTime(state.PublishedAt), state.Revision,
	}, " ")
}

// writeCredentialFile is the protected configuration a private cache's credential
// lives in: one line, one owner.
func writeCredentialFile(t *testing.T, user, password string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cache-credential")
	if err := os.WriteFile(path, []byte(user+":"+password+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// looseCredentialFile is the same secret with the wrong mode, which the command
// refuses to read rather than use.
func looseCredentialFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "loose-credential")
	if err := os.WriteFile(path, []byte("traveler:sunny afternoon\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// closedAddress is an address on this machine where nothing listens.
func closedAddress(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()
	return url
}
