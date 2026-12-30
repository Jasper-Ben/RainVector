// SPDX-License-Identifier: MIT

package opendata_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
)

// TestClientRecordsWhatTheProviderSaidAboutRetiringIt is the ingestion
// obligation "read X-KNMI-Deprecation on every response"
// (docs/feasibility/knmi-longer-range-forecast.md): a product can be retired
// while it keeps answering with files, so the only evidence a cache has that it
// is not is its own traffic, and the traffic has to be counted for that claim to
// mean anything.
func TestClientRecordsWhatTheProviderSaidAboutRetiringIt(t *testing.T) {
	const key = "knmi-test-key-7"
	const notice = "This dataset will be retired on 2027-01-01; use uwcw-ha-det-nl-s2 instead."
	body := bytes.Repeat([]byte("nc4d"), 512)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/url"):
			w.Header().Set(opendata.DeprecationHeader, notice)
			fmt.Fprintf(w, `{"contentType":"application/netcdf","size":"%d","temporaryDownloadUrl":"http://%s/signed/file.nc"}`,
				len(body), r.Host)
		case r.URL.Path == "/signed/file.nc":
			// The content host is a different machine, and says nothing here.
			w.Write(body)
		case strings.HasSuffix(r.URL.Path, "/files"):
			w.Header().Set(opendata.DeprecationHeader, notice)
			w.Write([]byte(listAll(t, r)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	log := new(opendata.DeprecationLog)
	client := &opendata.Client{BaseURL: srv.URL, APIKey: key, HTTPClient: srv.Client(), Deprecations: log}
	ctx := context.Background()
	if _, err := client.ListNewest(ctx, "uwcw-ha-det-nl-s1", "1.0", "uwcw-ha-det-nl-2km_20261228T09", 10); err != nil {
		t.Fatalf("list: %v", err)
	}
	if _, err := client.Download(ctx, "uwcw-ha-det-nl-s1", "1.0", "uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc"); err != nil {
		t.Fatalf("download: %v", err)
	}

	statement, seenAt, stated := log.Latest()
	if !stated {
		t.Fatal("the client read no notice, although every API answer carried one")
	}
	if statement != notice {
		t.Errorf("the notice reads %q, want the provider's own words %q", statement, notice)
	}
	if time.Since(seenAt) > time.Minute || seenAfter(seenAt) {
		t.Errorf("the notice was seen at %s, which is not this moment", seenAt.UTC())
	}
	answers, withNotice := log.Counts()
	// One listing, one download resolution and the download itself: three answers,
	// two of them from the API and one from the content host.
	if answers != 3 {
		t.Errorf("the client read %d answers, want 3", answers)
	}
	if withNotice != 2 {
		t.Errorf("%d of those carried a notice, want 2 — the content host said nothing", withNotice)
	}
}

// TestClientCountsSilenceAsTrafficRatherThanAsSafety is the other half of the same
// obligation: an operator told "no notice" has to be able to tell a healthy
// product from a cache that stopped asking.
func TestClientCountsSilenceAsTrafficRatherThanAsSafety(t *testing.T) {
	const key = "knmi-test-key-8"
	body := bytes.Repeat([]byte("nc4d"), 64)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/url"):
			fmt.Fprintf(w, `{"contentType":"application/netcdf","size":"%d","temporaryDownloadUrl":"http://%s/signed/file.nc"}`,
				len(body), r.Host)
		case r.URL.Path == "/signed/file.nc":
			w.Write(body)
		case strings.HasSuffix(r.URL.Path, "/files"):
			w.Write([]byte(listAll(t, r)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	log := new(opendata.DeprecationLog)
	client := &opendata.Client{BaseURL: srv.URL, APIKey: key, HTTPClient: srv.Client(), Deprecations: log}
	ctx := context.Background()
	if _, err := client.ListNewest(ctx, "uwcw-ha-det-nl-s1", "1.0", "uwcw-ha-det-nl-2km_20261228T09", 10); err != nil {
		t.Fatalf("list: %v", err)
	}
	if _, _, stated := log.Latest(); stated {
		t.Error("a notice was recorded although no answer carried one")
	}
	if answers, withNotice := log.Counts(); answers != 1 || withNotice != 0 {
		t.Errorf("counts = %d answers, %d with a notice, want 1 and 0", answers, withNotice)
	}
}

// TestClientWithoutALogStillFetches is what separates a cache from a one-off
// command: the notice is a thing a cache reports, and a command that has nowhere
// to report it must not have to invent one.
func TestClientWithoutALogStillFetches(t *testing.T) {
	const key = "knmi-test-key-9"
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(opendata.DeprecationHeader, "This dataset will be retired.")
		if strings.HasSuffix(r.URL.Path, "/files") {
			w.Write([]byte(listAll(t, r)))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	client := &opendata.Client{BaseURL: srv.URL, APIKey: key, HTTPClient: srv.Client()}
	if _, err := client.ListNewest(context.Background(), "uwcw-ha-det-nl-s1", "1.0", "uwcw-ha-det-nl-2km_20261228T09", 10); err != nil {
		t.Fatalf("list without a log: %v", err)
	}
}

func seenAfter(at time.Time) bool { return at.After(time.Now().Add(time.Minute)) }

// TestEveryNoticeSurvivesTheRound is why the log is a list. One client serves a
// cache's two feeds, and the two products it ingests can be retiring on different
// days: a log that kept only the newest statement would let the second answer of a
// round erase the first, and the operator would read a round in which two datasets
// were retired and nothing was said.
func TestEveryNoticeSurvivesTheRound(t *testing.T) {
	const key = "knmi-test-key-9"
	notices := map[string]string{
		"radar_forecast":    "The radar forecast dataset will be retired on 2027-04-01.",
		"uwcw-ha-det-nl-s1": "This dataset will be retired.",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		notice := ""
		for dataset, statement := range notices {
			if strings.Contains(r.URL.Path, dataset) {
				notice = statement
				break
			}
		}
		if notice == "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set(opendata.DeprecationHeader, notice)
		w.Write([]byte(listAll(t, r)))
	}))
	defer srv.Close()

	log := new(opendata.DeprecationLog)
	client := &opendata.Client{BaseURL: srv.URL, APIKey: key, HTTPClient: srv.Client(), Deprecations: log}
	ctx := context.Background()
	if _, err := client.ListNewest(ctx, "radar_forecast", "2.0", "RAD_NL25_RAC", 10); err != nil {
		t.Fatalf("list the radar: %v", err)
	}
	if _, err := client.ListNewest(ctx, "uwcw-ha-det-nl-s1", "1.0", "uwcw-ha-det-nl-2km_20261228T09", 10); err != nil {
		t.Fatalf("list the model: %v", err)
	}
	// The same notice twice over is one statement, whatever the answer count says.
	if _, err := client.ListNewest(ctx, "uwcw-ha-det-nl-s1", "1.0", "uwcw-ha-det-nl-2km_20261228T09", 10); err != nil {
		t.Fatalf("list the model again: %v", err)
	}

	got := log.Statements()
	if len(got) != 2 {
		t.Fatalf("%d distinct notices were kept, want two: %q", len(got), got)
	}
	for _, want := range notices {
		if !slices.Contains(got, want) {
			t.Errorf("%q was lost; the log holds %q", want, got)
		}
	}
	if answers, withNotice := log.Counts(); answers != 3 || withNotice != 3 {
		t.Errorf("counts = %d answers, %d with a notice, want 3 and 3", answers, withNotice)
	}
}
