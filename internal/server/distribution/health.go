// SPDX-License-Identifier: MIT

package distribution

// This file is the operational face of the cache: the three paths a probe or
// a Prometheus scraper asks for, and the arithmetic behind them. They live
// with the protocol handler, not beside it, because what they report is
// exactly what the handler knows — requests by kind and outcome, the store's
// published state — and a second source of that truth would drift (story 56:
// aggregate health signals, not per-request access logs).
//
// The paths sit at the root rather than under /api/v1 on purpose: they are
// not part of the client-facing protocol (docs/protocol.md serves only the
// protocol paths), they are what an orchestrator and a scraper talk to, and
// a proxy that forwards /rainvector/* upstream reaches them without anyone
// rewriting the probe's URL.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/server/storage"
)

const (
	pathHealth  = "/healthz"
	pathReady   = "/readyz"
	pathMetrics = "/metrics"
)

// counts are the handler's whole memory of its traffic: a sum per
// (kind, outcome) pair, plus bytes handed out. It is deliberately tiny —
// the request kinds are enumerable in the protocol, so the sums stay a
// handful of integers no matter how long the process runs or who asks.
type counts struct {
	mu          sync.Mutex
	byKind      map[string]int64 // key: kind + "\x00" + outcome
	bytesServed int64
}

func (c *counts) add(kind, outcome string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byKind == nil {
		c.byKind = map[string]int64{}
	}
	c.byKind[kind+"\x00"+outcome]++
}

func (c *counts) addBytes(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bytesServed += n
}

func (c *counts) snapshot() (map[string]int64, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(c.byKind))
	for key, n := range c.byKind {
		out[key] = n
	}
	return out, c.bytesServed
}

// health answers the one question liveness can ask: is this process here to
// answer at all. Nothing about the store belongs in this answer — a cache
// with an unreadable shelf is still a running cache, and killing it for its
// disk would turn an outage that clients ride out into one they cannot
// (DESIGN.md 7's failure model: keep serving what is known).
func (h *Handler) health(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Content-Type", "text/plain; charset=utf-8")
	response.Header().Set("Cache-Control", "no-store")
	_, _ = response.Write([]byte("ok\n"))
}

// ready answers "can this cache hand out a forecast right now" — and only
// that. Staleness is a field of the answer, never its sign: readiness that
// failed for a stale forecast would make every upstream outage a rollout
// outage, the exact mistake story 55's operational notes (and every
// postmortem about "the monitor kept the old server down") warn about. What
// does make the answer no is having nothing to serve: an empty store or a
// shelf whose entries 404, because serving would only 503, and a client
// that discovered the failure at load-balancer level would have learned it
// one download late.
func (h *Handler) ready(response http.ResponseWriter, request *http.Request) {
	type region struct {
		Provider    string    `json:"provider"`
		Region      string    `json:"region"`
		PublishedAt time.Time `json:"publishedAt"`
		Expires     time.Time `json:"expires"`
		Expired     bool      `json:"expired"`
	}
	var (
		body    any
		status  = http.StatusOK
		regions []region
	)
	catalog, _, err := h.Store.Catalog()
	switch err {
	case nil:
		now := h.Store.Now().UTC()
		for _, entry := range catalog.Forecasts {
			item := region{Provider: entry.Provider, Region: entry.Region, PublishedAt: entry.LatestPublication}
			if manifest, _, err := h.Store.Manifest(request.Context(), entry.Provider, entry.Region); err == nil {
				// Publication and expiry from one document: the catalog
				// and the manifest are two reads, and a republish between
				// them must not produce a region whose dates name two
				// different snapshots.
				item.PublishedAt = manifest.Snapshot.PublishedAt
				item.Expires = manifest.Snapshot.Expires
			}
			item.Expired = !item.Expires.IsZero() && item.Expires.Before(now)
			regions = append(regions, item)
		}
		body = struct {
			Ready   bool     `json:"ready"`
			Regions []region `json:"regions"`
		}{Ready: true, Regions: regions}
	case storage.ErrNothingPublished:
		status = http.StatusServiceUnavailable
		body = struct {
			Ready  bool   `json:"ready"`
			Reason string `json:"reason"`
		}{Ready: false, Reason: "nothing is published yet"}
	default:
		status = http.StatusServiceUnavailable
		body = struct {
			Ready  bool   `json:"ready"`
			Reason string `json:"reason"`
		}{Ready: false, Reason: "the store is not readable"}
		h.logf("%s: the readiness check failed: %v", pathReady, err)
	}
	raw, merr := json.Marshal(body)
	if merr != nil {
		h.unavailable(response, request, merr)
		return
	}
	response.Header().Set("Content-Type", "application/json")
	response.Header().Set("Cache-Control", "no-store")
	response.WriteHeader(status)
	_, _ = response.Write(raw)
}

// metrics renders the Prometheus text exposition format by hand. A library
// would bring a registry dependency, a second source of request truth
// (middleware that counts what the handler also counts, then disagrees),
// and a hundred default collectors this cache has nothing to say about. The
// format here is a handful of lines with two label values each; the
// exposition rules that matter — # TYPE before samples, one sample per
// line, no trailing whitespace — are obeyed and tested.
func (h *Handler) metrics(response http.ResponseWriter, request *http.Request) {
	var out strings.Builder
	write := func(format string, args ...any) {
		fmt.Fprintf(&out, format, args...)
	}

	byKind, bytesServed := h.tally.snapshot()
	write("# TYPE rainvector_cache_requests_total counter\n")
	keys := make([]string, 0, len(byKind))
	for key := range byKind {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		kind, outcome, _ := strings.Cut(key, "\x00")
		write("rainvector_cache_requests_total{kind=%q,outcome=%q} %d\n", kind, outcome, byKind[key])
	}
	write("# TYPE rainvector_cache_bytes_served_total counter\n")
	write("rainvector_cache_bytes_served_total %d\n", bytesServed)

	// The forecast gauges come from the store itself: what the cache can
	// serve and when its answer stops being today's, so the scraper needs
	// no memory of its previous scrape to see the cache has gone quiet —
	// comparing the expiry gauge to wall clock is the staleness alert, and
	// it is a query, not a state machine.
	write("# TYPE rainvector_forecast_reference_time_seconds gauge\n")
	write("# TYPE rainvector_forecast_expires_seconds gauge\n")
	write("# TYPE rainvector_forecast_regions gauge\n")
	catalog, _, err := h.Store.Catalog()
	regions := 0
	if err == nil {
		regions = len(catalog.Forecasts)
		for _, entry := range catalog.Forecasts {
			manifest, _, err := h.Store.Manifest(request.Context(), entry.Provider, entry.Region)
			if err != nil {
				continue
			}
			labels := fmt.Sprintf("{provider=%q,region=%q}", entry.Provider, entry.Region)
			write("rainvector_forecast_reference_time_seconds%s %s\n", labels,
				seconds(manifest.Snapshot.UpdatedFrom))
			write("rainvector_forecast_expires_seconds%s %s\n", labels, seconds(manifest.Snapshot.Expires))
		}
	} else if err != storage.ErrNothingPublished {
		h.logf("%s: the store could not be measured: %v", pathMetrics, err)
	}
	write("rainvector_forecast_regions %d\n", regions)

	// The ingestion half reports through the store it writes (ADR 0003: the
	// two processes share a directory, not a connection), so its totals
	// arrive here without the serving process ever meeting the loop.
	//
	// The per-product view is a second name rather than a label on these four,
	// which is not taste: an exposition may not carry one metric name with two
	// different label dimensions, and the unlabelled totals below were the only
	// ingestion series before a cache carried a second product. So the totals
	// answer "is this cache ingesting at all" — which an operator's existing
	// alert asks — and the product series answer "which product is in trouble",
	// which is the question a cache with two feeds has to be able to answer at
	// all (#49 criterion 5). Both come from the same status document.
	write("# TYPE rainvector_ingest_published_total counter\n")
	write("# TYPE rainvector_ingest_failures_total counter\n")
	write("# TYPE rainvector_ingest_last_success_seconds gauge\n")
	write("# TYPE rainvector_ingest_last_failure_seconds gauge\n")
	write("# TYPE rainvector_ingest_product_published_total counter\n")
	write("# TYPE rainvector_ingest_product_failures_total counter\n")
	write("# TYPE rainvector_ingest_product_last_success_seconds gauge\n")
	write("# TYPE rainvector_ingest_product_last_failure_seconds gauge\n")
	status, seen, err := h.Store.IngestStatus(request.Context())
	switch {
	case err != nil:
		h.logf("%s: the ingest status could not be measured: %v", pathMetrics, err)
	case seen:
		write("rainvector_ingest_published_total %d\n", status.PublishedTotal)
		write("rainvector_ingest_failures_total %d\n", status.FailuresTotal)
		write("rainvector_ingest_last_success_seconds %s\n", seconds(status.LastPublished))
		write("rainvector_ingest_last_failure_seconds %s\n", seconds(status.LastFailureAt))
		for _, key := range sortedProductKeys(status.Products) {
			product := status.Products[key]
			labels := fmt.Sprintf("{product=%q}", key)
			write("rainvector_ingest_product_published_total%s %d\n", labels, product.PublishedTotal)
			write("rainvector_ingest_product_failures_total%s %d\n", labels, product.FailuresTotal)
			write("rainvector_ingest_product_last_success_seconds%s %s\n", labels, seconds(product.LastPublished))
			write("rainvector_ingest_product_last_failure_seconds%s %s\n", labels, seconds(product.LastFailureAt))
		}
	default:
		write("rainvector_ingest_published_total 0\n")
		write("rainvector_ingest_failures_total 0\n")
		write("rainvector_ingest_last_success_seconds 0\n")
		write("rainvector_ingest_last_failure_seconds 0\n")
	}

	response.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	response.Header().Set("Cache-Control", "no-store")
	_, _ = response.Write([]byte(out.String()))
}

func seconds(t time.Time) string {
	if t.IsZero() {
		return "0"
	}
	return strconv.FormatInt(t.Unix(), 10)
}

// sortedProductKeys orders the product series, because a metrics document that
// shuffled its rows would make two scrapes of an unchanged cache differ.
func sortedProductKeys(products map[string]storage.IngestStatus) []string {
	keys := make([]string, 0, len(products))
	for key := range products {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func (h *Handler) logf(format string, args ...any) {
	if h.Logf != nil {
		h.Logf(format, args...)
	}
}
