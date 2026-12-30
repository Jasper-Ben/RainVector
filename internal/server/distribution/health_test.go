// SPDX-License-Identifier: MIT

package distribution

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/server/storage"
)

// healthClock publishes one forecast into a store whose clock the test turns.
type healthClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *healthClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *healthClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

func publishWithClock(t *testing.T, at time.Time) (*cache, *healthClock) {
	t.Helper()
	clock := &healthClock{at: at}
	root := t.TempDir()
	store, err := storage.Open(root, &storage.Options{Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	published, err := store.Publish(context.Background(), storage.Publication{Payload: tinyPayload(t)})
	if err != nil {
		t.Fatal(err)
	}
	return &cache{t: t, root: root, store: store, digest: published.Snapshot.SHA256}, clock
}

func (c *cache) serve(path string) *httptest.ResponseRecorder {
	c.t.Helper()
	response := httptest.NewRecorder()
	c.handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	return response
}

// TestReadinessNeverFailsBecauseTheForecastIsStale is acceptance criterion 3's
// last clause, and the operational rule underneath stories 25 and 55: a
// stale forecast is information, and a deployment whose readiness probe
// drops a cache for being stale converts an upstream outage into a total
// outage. Readiness answers whether the cache can serve what it has — never
// whether the weather it holds is young.
func TestReadinessNeverFailsBecauseTheForecastIsStale(t *testing.T) {
	c, clock := publishWithClock(t, time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC))

	response := c.serve("/readyz")
	if response.Code != http.StatusOK {
		t.Fatalf("a published cache answered %d: %s", response.Code, response.Body)
	}
	var ready struct {
		Ready   bool `json:"ready"`
		Regions []struct {
			Provider    string    `json:"provider"`
			Region      string    `json:"region"`
			PublishedAt time.Time `json:"publishedAt"`
			Expires     time.Time `json:"expires"`
			Expired     bool      `json:"expired"`
		} `json:"regions"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &ready); err != nil {
		t.Fatalf("readyz body: %v\n%s", err, response.Body)
	}
	if !ready.Ready || len(ready.Regions) != 1 {
		t.Fatalf("ready answer %+v", ready)
	}
	if ready.Regions[0].Expired {
		t.Error("a freshly published forecast reported itself expired")
	}

	clock.Advance(storage.ValidityHorizon + time.Hour)
	response = c.serve("/readyz")
	if response.Code != http.StatusOK {
		t.Fatalf("a stale-but-published cache answered %d: %s — readiness must not fail for staleness",
			response.Code, response.Body)
	}
	if err := json.Unmarshal(response.Body.Bytes(), &ready); err != nil {
		t.Fatal(err)
	}
	if !ready.Ready || !ready.Regions[0].Expired {
		t.Errorf("the stale state went unstated or fatal: %+v", ready)
	}
}

// TestReadinessAndLivenessAnswerForTheStoreTheyCanSee separates the two
// probes the way the design does: liveness says the process is alive — which
// a broken shelf does not contradict — and readiness says what it can
// actually hand out. An empty store is alive but not ready; a store whose
// pointer names a gone object is neither.
func TestReadinessAndLivenessAnswerForTheStoreTheyCanSee(t *testing.T) {
	// A store nobody has published to: alive, not ready.
	root := t.TempDir()
	store, err := storage.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &cache{t: t, root: root, store: store}
	if got := c.serve("/healthz").Code; got != http.StatusOK {
		t.Errorf("healthz on an empty store: %d", got)
	}
	response := c.serve("/readyz")
	if response.Code != http.StatusServiceUnavailable {
		t.Errorf("readyz on an empty store: %d, want 503: %s", response.Code, response.Body)
	}
	if !strings.Contains(response.Body.String(), "nothing is published") {
		t.Errorf("the empty store's refusal says %q", response.Body)
	}

	// A store with a hole in its shelf: still alive (its process is), and
	// not pretending to be ready.
	published := publishOne(t)
	published.removeObject(t)
	if got := published.serve("/healthz").Code; got != http.StatusOK {
		t.Errorf("healthz on a holed shelf: %d, want the process judged by itself", got)
	}
	if got := published.serve("/readyz").Code; got != http.StatusServiceUnavailable {
		t.Errorf("readyz on a holed shelf: %d, want 503", got)
	}
}

// TestMetricsAreAggregateNotPerRequest is story 56 measured: the answer to
// "what is this cache doing" is counters per kind and outcome — never a
// ledger of who fetched what. A request that would name a region is counted
// in the same bucket as every other request for that kind, and the body
// carries no path, no client, and no validator an observer could follow.
func TestMetricsAreAggregateNotPerRequest(t *testing.T) {
	c, clock := publishWithClock(t, time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC))
	manifest, _ := c.current(t)
	manifestPath := "/" + mustManifestPath(t, "knmi", "nl")
	objectPath := "/" + mustObjectPath(t, c.digest)
	// One handler, not one per request: the counters belong to a process,
	// and a deployment does not restart its process for every scrape.
	handler := New(c.store)
	serve := func(path string) {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, path, nil))
	}
	for range 3 {
		serve("/api/v1/catalog.json")
		serve(manifestPath)
		serve(objectPath)
	}
	serve("/api/v1/forecasts/knmi/nowhere/latest.json") // a 404 counts too
	_ = manifest

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("metrics answered %d", response.Code)
	}
	body := response.Body.String()
	for _, want := range []string{
		`rainvector_cache_requests_total{kind="object",outcome="served"} 3`,
		`rainvector_cache_requests_total{kind="manifest",outcome="served"} 3`,
		`rainvector_cache_requests_total{kind="catalog",outcome="served"} 3`,
		`rainvector_cache_requests_total{kind="manifest",outcome="notfound"} 1`,
		"rainvector_forecast_reference_time_seconds{provider=\"knmi\",region=\"nl\"}",
		"rainvector_forecast_expires_seconds{provider=\"knmi\",region=\"nl\"}",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics miss %q:\n%s", want, body)
		}
	}
	// Aggregate means no addresses: nothing served has a URL left in it.
	for _, forbidden := range []string{manifestPath, objectPath, "00000000", "If-None-Match"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("metrics leaked %q into the aggregate:\n%s", forbidden, body)
		}
	}
	// And the forecast gauges must say when the cache's answer turns stale.
	if !strings.Contains(body, fmt.Sprintf("%d", int(manifest.Snapshot.Expires.Unix()))) {
		t.Errorf("the expiry gauge is not the manifest's own expiry:\n%s", body)
	}
	clock.Advance(time.Minute) // the clock matters to readiness, not to counters
}

// TestTheCacheLogsFailuresNotTraffic pins the default half of story 56: an
// ordinary read, including the very first fetch of the day, writes nothing.
// Only a failure on the server's side says anything, and it says that once.
func TestTheCacheLogsFailuresNotTraffic(t *testing.T) {
	c, _ := publishWithClock(t, time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC))
	var logged []string
	handler := New(c.store)
	handler.Logf = func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}
	for _, path := range []string{"/api/v1/catalog.json", "/readyz", "/healthz", "/" + mustObjectPath(t, c.digest)} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code >= 400 {
			t.Fatalf("%s answered %d", path, response.Code)
		}
	}
	if len(logged) != 0 {
		t.Errorf("ordinary traffic logged %d lines: %q", len(logged), logged)
	}

	// A holed shelf does speak — once, and about itself.
	c.removeObject(t)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/catalog.json", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("a holed shelf answered %d", response.Code)
	}
	if len(logged) != 1 {
		t.Errorf("the failure logged %d lines, want exactly the one it owes: %q", len(logged), logged)
	}
}

// TestHealthEndpointsSayNothingOnAQuery keeps the new paths inside the
// protocol's rule that nothing here is a parameter.
func TestHealthEndpointsSayNothingOnAQuery(t *testing.T) {
	c, _ := publishWithClock(t, time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC))
	for _, path := range []string{"/healthz?follow=me", "/readyz?region=nl", "/metrics?search=knmi"} {
		response := c.serve(strings.Split(path, "?")[0]) // serve() cannot carry queries; do it by hand
		if response.Code != http.StatusOK {
			t.Fatalf("baseline %s answered %d", path, response.Code)
		}
	}
	for _, path := range []string{"/healthz?follow=me", "/readyz?region=nl", "/metrics?search=knmi"} {
		response := httptest.NewRecorder()
		c.handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusBadRequest {
			t.Errorf("%s answered %d, want the query refused like every other path", path, response.Code)
		}
	}
}

// TestMetricsTellTheIngestHalfToo: the serving process and the ingestion
// process share a store and nothing else (ADR 0003), so the ingest loop's
// health reaches the operator through that same store — and one /metrics
// answer shows both halves of the cache.
func TestMetricsTellTheIngestHalfToo(t *testing.T) {
	c, _ := publishWithClock(t, time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC))
	held, err := c.store.Lease(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if err := held.RecordIngest(storage.IngestStatus{
		PublishedTotal: 7,
		FailuresTotal:  2,
		LastPublished:  time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
		LastFailureAt:  time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC),
		LastFailure:    "the provider listing failed",
		// The per-product pages of the same document, which is what a cache with
		// two feeds has to be able to answer: the aggregate says the cache is
		// working, and only the product rows say which one is not (#49
		// criterion 5).
		Products: map[string]storage.IngestStatus{
			"longer-range": {
				PublishedTotal: 2,
				FailuresTotal:  2,
				LastPublished:  time.Date(2026, 12, 13, 4, 30, 0, 0, time.UTC),
				LastFailureAt:  time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC),
				LastFailure:    "the model run could not be read",
			},
			"nowcast": {
				PublishedTotal: 5,
				LastPublished:  time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	body := c.serve("/metrics").Body.String()
	for _, want := range []string{
		"rainvector_ingest_published_total 7",
		"rainvector_ingest_failures_total 2",
		"rainvector_ingest_last_success_seconds 1797141900",
		`rainvector_ingest_product_published_total{product="longer-range"} 2`,
		`rainvector_ingest_product_failures_total{product="longer-range"} 2`,
		`rainvector_ingest_product_last_failure_seconds{product="longer-range"} 1797141600`,
		`rainvector_ingest_product_published_total{product="nowcast"} 5`,
		`rainvector_ingest_product_failures_total{product="nowcast"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics miss %q:\n%s", want, body)
		}
	}
	// One metric name, one label dimension: the totals carry no labels and the
	// product rows always carry one, because an exposition that mixed the two
	// under a single name is not a scrapeable document.
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "rainvector_ingest_published_total") ||
			strings.HasPrefix(line, "rainvector_ingest_failures_total") ||
			strings.HasPrefix(line, "rainvector_ingest_last_success_seconds") ||
			strings.HasPrefix(line, "rainvector_ingest_last_failure_seconds") {
			if strings.Contains(line, "{") {
				t.Errorf("an aggregate ingest series grew a label, which makes the scrape invalid: %s", line)
			}
		}
		if strings.HasPrefix(line, "rainvector_ingest_product_") && !strings.Contains(line, "{product=") {
			t.Errorf("a per-product ingest series lost its label: %s", line)
		}
	}
	if strings.Contains(body, "https://") || strings.Contains(body, "X-Amz") {
		t.Errorf("metrics carried a URL of some kind:\n%s", body)
	}
}
