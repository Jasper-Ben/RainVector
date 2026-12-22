// SPDX-License-Identifier: MIT

package protocol

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A private cache is a RainVector cache with someone else's front door on it: the
// proxy asks for a user and password and forwards whatever gets in
// (ADR 0004, issue #1 story 36). The credential belongs to that one address, so
// the client offers it on every request it makes of that cache — the manifest of a
// cache that never saw a credential is a refusal, not a mystery.
func TestACacheBehindAnAuthenticatedProxyAnswersToTheConfiguredCredential(t *testing.T) {
	server, seen := testCache(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic "+basic("traveler", "sunny afternoon") {
			w.Header().Set("WWW-Authenticate", `Basic realm="rainvector"`)
			http.Error(w, "a user please", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/"+CatalogPath() {
			writeJSON(t, w, goodCatalog())
			return
		}
		writeJSON(t, w, goodManifest())
	})

	client := armed(t, server, Credential{User: "traveler", Password: "sunny afternoon"})
	catalog, _, err := client.Catalog(t.Context(), "")
	if err != nil {
		t.Fatalf("the credential was not enough for the cache it was configured for: %v", err)
	}
	if len(catalog.Forecasts) == 0 {
		t.Error("the catalog served behind the front door lists no forecast")
	}
	if _, _, err := client.Forecast(t.Context(), "knmi", "nl", ""); err != nil {
		t.Errorf("the manifest behind the front door was not fetched: %v", err)
	}
	requests := *seen
	if len(requests) != 2 {
		t.Fatalf("saw %d requests, want the catalog and the manifest", len(requests))
	}
	for _, request := range requests {
		if got := request.headers.Get("Authorization"); got != "Basic "+basic("traveler", "sunny afternoon") {
			t.Errorf("%s arrived with %q, not the credential this cache was configured with", request.Path, got)
		}
	}

	// And a machine that holds no credential for this cache gets the refusal the
	// front door means, not somebody else's catalog.
	if _, _, err := armed(t, server, Credential{}).Catalog(t.Context(), ""); err == nil {
		t.Error("a cache that asked for a user handed over its catalog anyway")
	}
}

// A credential is a fact about one endpoint, which is why the client carries it
// beside the address it belongs to rather than globally: an operator's password
// arriving at a stranger's cache is the leak this rule exists to make impossible
// (DESIGN.md 4.3, ADR 0004).
func TestOneCachesCredentialIsNotAnotherCaches(t *testing.T) {
	private, privateSeen := testCache(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			http.Error(w, "a user please", http.StatusUnauthorized)
			return
		}
		writeJSON(t, w, goodCatalog())
	})
	open, openSeen := testCache(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, goodCatalog())
	})

	if _, _, err := armed(t, private, Credential{User: "traveler", Password: "sunny afternoon"}).
		Catalog(t.Context(), ""); err != nil {
		t.Fatalf("the authenticated cache was not answered: %v", err)
	}
	// A cache this machine never configured a credential for is asked as plainly as
	// a cache with no front door at all.
	if _, _, err := armed(t, open, Credential{}).Catalog(t.Context(), ""); err != nil {
		t.Fatalf("the open cache was not answered: %v", err)
	}
	for _, request := range *openSeen {
		if value := request.headers.Get("Authorization"); value != "" {
			t.Errorf("a credential configured for one cache arrived at another: %q", value)
		}
	}
	if len(*privateSeen) == 0 {
		t.Error("the authenticated cache was never asked")
	}
}

// armed is a client for a test cache, with whatever credential the case is about
// configured beside the address it belongs to.
func armed(t *testing.T, server *httptest.Server, auth Credential) *Client {
	t.Helper()
	if !strings.HasPrefix(server.URL, "https://") {
		t.Fatalf("the test cache should have answered over HTTPS, got %s", server.URL)
	}
	client, err := NewClient(server.URL, auth)
	if err != nil {
		t.Fatalf("refusing the test cache's address: %v", err)
	}
	// The test certificate authority, and no system trust store: the client under
	// test proves it verifies the chain rather than accepting anything.
	client.HTTP.Transport = server.Client().Transport
	return client
}

// basic is RFC 9110's encoding of one credential, spelled out here so the test says
// what a proxy should see on the wire rather than recomputing the client's answer.
func basic(user, password string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
}
