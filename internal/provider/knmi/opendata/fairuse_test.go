// SPDX-License-Identifier: MIT

package opendata_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
)

// The fairness of the backoff itself (#51): a Retry-After raises the next
// attempt's wait without replacing the increasing curve, and the waits a
// client cannot spend at all leave as advice in the error rather than as a
// parked process — so the ingestion loop, not the retry loop, decides when
// to ask again.

// TestShortRetryAfterLiftsTheWaitItSurvives: a 429 naming one second buys
// at least that second before the next attempt — and the attempt still
// comes, on the curve or later. Advice that replaced the backoff would
// make a provider that answers "0" cheaper to poke than silence says.
func TestShortRetryAfterLiftsTheWaitItSurvives(t *testing.T) {
	var requests int32
	start := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&requests, 1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"files": []map[string]any{{
				"filename": "a.h5", "size": 4,
				"created": "2026-12-13T06:02:00Z", "lastModified": "2026-12-13T06:02:00Z",
			}},
		})
	}))
	defer srv.Close()
	client := &opendata.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()}
	file, err := client.Lookup(context.Background(), "radar_forecast", "2.0", "a.h5")
	if err != nil {
		t.Fatalf("Lookup after the named second: %v", err)
	}
	if file.Name != "a.h5" {
		t.Errorf("file = %q, want the retry to reach the real answer", file.Name)
	}
	if got := atomic.LoadInt32(&requests); got != 2 {
		t.Errorf("%d requests, want the refusal and the retry", got)
	}
	if elapsed := time.Since(start); elapsed < time.Second {
		t.Errorf("the retry came after %s; the named second is a floor, not a suggestion", elapsed)
	}
}

// TestEveryWaitPaysTheLargerOfAdviceAndCurve: an HTTP-date Retry-After
// states an instant, and an instant a few milliseconds short of the next
// whole second is advice smaller than the curve's own next wait — the
// reachable case where the two disagree. Every attempt must wait out the
// larger of the two it was offered: honouring advice as a floor lets an
// attempt come early only when the curve itself says early is wrong, and
// letting advice replace the curve lets it come early when the curve
// said otherwise. Because the server records the instant it named, the
// assertion holds whatever second boundary the requests happen to fall
// on.
func TestEveryWaitPaysTheLargerOfAdviceAndCurve(t *testing.T) {
	var guard adviceGuard
	guard.done = make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if guard.count() == 0 {
			// Land the first refusal 940 milliseconds into a second:
			// the instant it then names is owed back in about 60, well
			// under the curve's own 100 — advice below the curve,
			// which this implementation is only caught paying if some
			// request lands near a second's end. This makes it do so.
			now := time.Now()
			into := now.Sub(now.Truncate(time.Second))
			if into < 940*time.Millisecond {
				time.Sleep(940*time.Millisecond - into)
			} else {
				time.Sleep(time.Second - into + 940*time.Millisecond)
			}
		}
		n := guard.arrive(time.Now())
		if n < 4 {
			until := time.Now().UTC().Truncate(time.Second).Add(time.Second)
			guard.name(until)
			w.Header().Set("Retry-After", until.Format(http.TimeFormat))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"files": []map[string]any{{
				"filename": "a.h5", "size": 4,
				"created": "2026-12-13T06:02:00Z", "lastModified": "2026-12-13T06:02:00Z",
			}},
		})
		close(guard.done)
	}))
	defer srv.Close()
	client := &opendata.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()}
	if _, err := client.Lookup(context.Background(), "radar_forecast", "2.0", "a.h5"); err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	<-guard.done
	spans, advices := guard.spans(), guard.adviceOf()
	if len(spans) != len(advices) {
		t.Fatalf("%d waits between %d requests", len(spans), guard.count())
	}
	// The first refusal really named an instant under the curve's own
	// first wait — without that the assertion below could be the old
	// implementation agreeing with itself.
	if advices[0] >= 100*time.Millisecond {
		t.Errorf("the boundary wait named an instant %s out, not under the curve's first 100ms; the sub-curve case was not exercised", advices[0])
	}
	for i, span := range spans {
		floor := advices[i]
		if curve := 100 * time.Millisecond << i; curve > floor {
			floor = curve
		}
		if span+25*time.Millisecond < floor {
			t.Errorf("the wait before attempt %d was %s: the named instant was %s and the curve's own wait %s; the larger is the floor",
				i+2, span, advices[i], 100*time.Millisecond<<i)
		}
	}
}

type adviceGuard struct {
	mu      sync.Mutex
	n       int
	times   []time.Time
	advises []time.Duration
	done    chan struct{}
}

func (g *adviceGuard) arrive(at time.Time) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.n++
	g.times = append(g.times, at)
	return g.n
}

func (g *adviceGuard) name(until time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.advises = append(g.advises, time.Until(until))
}

func (g *adviceGuard) adviceOf() []time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]time.Duration(nil), g.advises...)
}

func (g *adviceGuard) count() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.n
}

func (g *adviceGuard) spans() []time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	spans := make([]time.Duration, 0, len(g.times))
	for i := 1; i < len(g.times); i++ {
		spans = append(spans, g.times[i].Sub(g.times[i-1]))
	}
	return spans
}

// TestBusyServerHandsItsWaitToTheLoop: a 5xx naming an hour is not a
// request this process should sit through — it is advice for the whole
// loop, carried by a BusyError with the hour in it, after exactly one
// request more than the refusal itself cost.
func TestBusyServerHandsItsWaitToTheLoop(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	client := &opendata.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()}
	_, err := client.Lookup(context.Background(), "radar_forecast", "2.0", "a.h5")
	var busy *opendata.BusyError
	if !errors.As(err, &busy) {
		t.Fatalf("err = %v, want it to state a busy server", err)
	}
	if busy.RetryAfter != time.Hour {
		t.Errorf("the carried wait is %v, want the hour the server named", busy.RetryAfter)
	}
	if got := atomic.LoadInt32(&requests); got != 1 {
		t.Errorf("%d requests, want the one refusal and nothing parked after it", got)
	}
}

// TestExhaustedServerErrorsNameThemselvesForTheLoop: server errors that
// outlast the retries arrive as BusyError with no wait named — enough for
// a loop to hold its next round back without inventing a pause the server
// never asked for.
func TestExhaustedServerErrorsNameThemselvesForTheLoop(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()
	client := &opendata.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()}
	_, err := client.Lookup(context.Background(), "radar_forecast", "2.0", "a.h5")
	var busy *opendata.BusyError
	if !errors.As(err, &busy) {
		t.Fatalf("err = %v, want a BusyError after the exhausted retries", err)
	}
	if busy.RetryAfter != 0 {
		t.Errorf("the carried wait is %v, want none the server never named", busy.RetryAfter)
	}
	if got := atomic.LoadInt32(&requests); got < 2 || got > 6 {
		t.Errorf("%d requests: retries must happen but stay bounded", got)
	}
}

// TestContentHostWaitsTravelAsAdviceToo: the download host's long named
// wait is the same kind of answer as the API's — advice above the retry
// loop's patience, not a park inside it.
func TestContentHostWaitsTravelAsAdviceToo(t *testing.T) {
	var api *httptest.Server
	var hits int32
	api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/url"):
			w.Write([]byte(`{"temporaryDownloadUrl":"` + api.URL + `/signed/a.h5?signature=x"}`))
		case r.URL.Path == "/signed/a.h5":
			atomic.AddInt32(&hits, 1)
			w.Header().Set("Retry-After", "1800")
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	client := &opendata.Client{BaseURL: api.URL, APIKey: "k"}
	_, err := client.Download(context.Background(), "radar_forecast", "2.0", "a.h5")
	var busy *opendata.BusyError
	if !errors.As(err, &busy) {
		t.Fatalf("err = %v, want the content host's wait carried as advice", err)
	}
	if busy.RetryAfter != 30*time.Minute {
		t.Errorf("the carried wait is %v, want the half hour the host named", busy.RetryAfter)
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Errorf("the content host was asked %d times, want the one refusal", got)
	}
}
