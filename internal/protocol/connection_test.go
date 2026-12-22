// SPDX-License-Identifier: MIT

package protocol

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// aSecret stands in for anything a hostile catalog could put in a reference that this
// program must not repeat: a password, a token, the query of a signed URL.
const aSecret = "sunny-afternoon-not-for-stderr"

// A connection test is one question — "would a refresh work here?" — answered
// before a traveler commits to a cache (DESIGN.md 4.3.1, issue #1 story 35). It
// asks for the catalog and nothing else: the catalog is what a cache derives from
// its own store, so it is the one document that cannot flatter an endpoint that
// cannot actually serve a forecast.
func TestAConnectionTestReportsWhatACacheCanServe(t *testing.T) {
	server, seen := testCache(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+CatalogPath() {
			t.Errorf("a connection test asked for %s, which is not the catalog", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", `"catalog-1"`)
		writeJSON(t, w, goodCatalog())
	})

	report, err := armed(t, server, Credential{}).Test(t.Context(), snapshot.RegionKNMI)
	if err != nil {
		t.Fatalf("a working cache failed its connection test: %v", err)
	}
	if report.Address != armedAddress(t, server) {
		t.Errorf("the report names %s, tested at %s", report.Address, armedAddress(t, server))
	}
	if report.Protocol != Version {
		t.Errorf("the report says the cache speaks %q, which is not what its catalog said", report.Protocol)
	}
	if report.ETag != `"catalog-1"` {
		t.Errorf("the report carries the catalog validator %q", report.ETag)
	}
	if len(report.Forecasts) != 1 {
		t.Fatalf("the report lists coverage %+v", report.Forecasts)
	}
	entry := report.Covers(snapshot.RegionKNMI)
	if entry == nil {
		t.Fatalf("the catalog serves %+v, but the report does not say so: %+v", snapshot.RegionKNMI, report.Forecasts)
	}
	if !entry.LatestPublication.Equal(published) {
		t.Errorf("the newest publication is reported as %s, the catalog said %s",
			entry.LatestPublication, published)
	}

	requests := *seen
	if len(requests) != 1 {
		t.Fatalf("a connection test made %d requests, want the catalog alone: %v", len(requests), paths(requests))
	}
	for _, request := range requests {
		if request.Method != "GET" {
			t.Errorf("a connection test made a %s request", request.Method)
		}
		if request.RawQuery != "" {
			t.Errorf("a connection test asked for %s?%s", request.Path, request.RawQuery)
		}
		for _, header := range []string{"If-None-Match", "Cookie", "Referer", "X-Api-Key"} {
			if value := request.headers.Get(header); value != "" {
				t.Errorf("a first look carried %s: %q", header, value)
			}
		}
	}
}

// The answer a traveler needs from a connection test is not "reachable" but
// "reachable and able to serve the forecast this machine asks for". A cache that
// serves the whole world except the Netherlands is a working cache and the wrong
// one, and saying so is the difference between a fixable answer and a mystery
// (DESIGN.md 4.3.1).
func TestAConnectionTestSaysWhetherTheRegionWantedIsServed(t *testing.T) {
	for _, test := range []struct {
		name    string
		catalog func() *Catalog
		wants   string
	}{
		{
			name: "a cache that serves somewhere else",
			catalog: func() *Catalog {
				catalog := goodCatalog()
				catalog.Forecasts[0].Provider = "dwd"
				catalog.Forecasts[0].Region = "de"
				return catalog
			},
			wants: "dwd/de",
		},
		{
			// An empty cache is a true statement rather than an absence, and the
			// statement here is that nothing can be refreshed from it.
			name: "a cache nobody has published to",
			catalog: func() *Catalog {
				catalog := goodCatalog()
				catalog.Forecasts = []CatalogEntry{}
				return catalog
			},
			wants: "no forecast",
		},
		{
			name: "a region packaged in a schema this client cannot read",
			catalog: func() *Catalog {
				catalog := goodCatalog()
				catalog.Forecasts[0].SchemaVersion = SupportedSchema + 1
				return catalog
			},
			wants: "schema",
		},
		{
			// An older schema number is still the same payload magic, which is what
			// a reader actually checks, so this is the one direction that is served.
			name: "a region whose entry states no schema",
			catalog: func() *Catalog {
				catalog := goodCatalog()
				catalog.Forecasts[0].SchemaVersion = 0
				return catalog
			},
		},
		{
			// A refresh derives the manifest address from the provider and region
			// rather than from this reference, so neither of these sends a request
			// anywhere. They are still refused: a cache that cannot name its own
			// listing under the address it was reached by is mounted or published
			// wrong, which is the thing a connection test exists to say
			// (ADR 0004, DESIGN.md 5.2).
			name: "a listing that names somebody else's cache",
			catalog: func() *Catalog {
				catalog := goodCatalog()
				catalog.Forecasts[0].Href = "https://someone.elses.cache/api/v1/forecasts/knmi/nl/latest.json"
				return catalog
			},
			wants: "reference",
		},
		{
			// The route refresh would take is derived, never read from here, so a
			// listing that points inside the cache and still somewhere else is a
			// deployment with its mounts crossed rather than a broken wire — and the
			// one thing the traveler asked about (docs/protocol.md: Catalog).
			name: "a listing that is not where its own manifest lives",
			catalog: func() *Catalog {
				catalog := goodCatalog()
				catalog.Forecasts[0].Href = "api/v1/manifests/knmi/nl.json"
				return catalog
			},
			wants: "manifest",
		},
		{
			name: "a listing that asks a question",
			catalog: func() *Catalog {
				catalog := goodCatalog()
				catalog.Forecasts[0].Href = "api/v1/forecasts/knmi/nl/latest.json?key=" + aSecret
				return catalog
			},
			wants: "reference",
		},
		{
			// A refused reference is a reference that may be carrying somebody's
			// password, and what is said about it ends up on stderr, where whoever can
			// read the screen can read it too (DESIGN.md 8). So the answer names the
			// host and the path, which is what tells an operator a mount is crossed,
			// and leaves the credential out.
			name: "a listing that carries a password",
			catalog: func() *Catalog {
				catalog := goodCatalog()
				catalog.Forecasts[0].Href = "https://traveller:" + aSecret + "@someone.elses.cache/api/v1/forecasts/knmi/nl/latest.json"
				return catalog
			},
			wants: "credentials",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, _ := testCache(t, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(t, w, test.catalog())
			})
			report, err := armed(t, server, Credential{}).Test(t.Context(), snapshot.RegionKNMI)
			if test.wants == "" {
				if err != nil {
					t.Fatalf("a readable region was refused: %v", err)
				}
				if report.Covers(snapshot.RegionKNMI) == nil {
					t.Errorf("the report does not list %+v among what the cache serves", snapshot.RegionKNMI)
				}
				return
			}
			if err == nil {
				t.Errorf("a cache that cannot serve the region wanted passed its test: %+v", report)
				return
			}
			if !strings.Contains(err.Error(), test.wants) {
				t.Errorf("the failure does not name %q: %v", test.wants, err)
			}
			if strings.Contains(err.Error(), aSecret) {
				t.Errorf("the refusal repeated a password out of the catalog: %v", err)
			}
		})
	}
}

// A connection test asks the same question a refresh would, so a catalog that
// contradicts this protocol fails the same way a refresh would: as a cache this
// client cannot read, and not as a network problem somebody should go and look at.
func TestAConnectionTestRefusesWhatARefreshWouldRefuse(t *testing.T) {
	for _, test := range []struct {
		name    string
		catalog *Catalog
	}{
		{"another protocol", func() *Catalog {
			catalog := goodCatalog()
			catalog.ProtocolVersion = "rainvector-snapshot-v9"
			return catalog
		}()},
		{"a region name this protocol cannot address", func() *Catalog {
			catalog := goodCatalog()
			catalog.Forecasts[0].Region = "nl/../../etc"
			return catalog
		}()},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, _ := testCache(t, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(t, w, test.catalog)
			})
			_, err := armed(t, server, Credential{}).Test(t.Context(), snapshot.RegionKNMI)
			if !errors.Is(err, ErrIncompatible) {
				t.Errorf("a catalog %s reported as something other than unreadable: %v", test.name, err)
			}
		})
	}
}

// armedAddress is the address of a test cache as the client would name it: the
// canonical spelling, which is what a report has to repeat for a traveler to
// recognise the endpoint they configured.
func armedAddress(t *testing.T, server *httptest.Server) string {
	t.Helper()
	client, err := NewClient(server.URL, Credential{})
	if err != nil {
		t.Fatalf("refusing the test cache's address: %v", err)
	}
	return client.Base.String()
}

// paths is what a cache saw asked for, in the order it saw it.
func paths(requests []seenRequest) []string {
	var out []string
	for _, request := range requests {
		out = append(out, request.Method+" "+request.Path)
	}
	return out
}
