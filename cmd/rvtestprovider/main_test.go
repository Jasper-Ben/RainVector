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
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
)

// The test provider exists for the deployment smoke checks of issue #12, and
// those checks are only as honest as this file: the provider must be the API
// the opendata client actually speaks, over the committed fixtures, with the
// records KNMI itself published for them. A provider that invented its own
// records would let the smoke pass while `ingest` still refused every real
// listing, so the expected values here come from the committed revision
// records and the fixture bytes themselves, never from this package.

const testKey = "fake-open-data-key"

// firstPair is what a fresh provider's listing already holds; the others
// arrive only when a smoke check publishes them.
const (
	firstPair   = "202602150000"
	secondPair  = "202612130600"
	restartPair = "202612200040"
)

func forecastFile(stamp string) string { return "RAD_NL25_RAC_FM_" + stamp + ".h5" }
func accumulationFile(stamp string) string {
	return "RAD_NL25_RAC_RT_" + stamp + ".h5"
}

// newProvider starts one handler on a test server, with the same fixtures a
// smoke check mounts.
func newProvider(t *testing.T, pairs ...string) *httptest.Server {
	t.Helper()
	provider := &providerState{
		key:     testKey,
		fixture: fixtures(t),
		files:   map[string]*listedFile{},
	}
	if err := provider.publishPairs(pairs...); err != nil {
		t.Fatalf("publish the fixture pairs: %v", err)
	}
	server := httptest.NewServer(provider.handler())
	t.Cleanup(server.Close)
	return server
}

func fixtures(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", "testdata", "knmi"))
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// revisions reads the committed provider records: they are the oracle for
// every record the provider must answer with.
func revisions(t *testing.T) map[string]struct {
	Size         int64     `json:"size"`
	Created      time.Time `json:"created"`
	LastModified time.Time `json:"lastModified"`
} {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(fixtures(t), "domain-mask-revisions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var records map[string]struct {
		Size         int64     `json:"size"`
		Created      time.Time `json:"created"`
		LastModified time.Time `json:"lastModified"`
	}
	if err := json.Unmarshal(raw, &records); err != nil {
		t.Fatal(err)
	}
	return records
}

func client(server *httptest.Server, key string) *opendata.Client {
	return &opendata.Client{BaseURL: server.URL, APIKey: key}
}

// TestTheProviderAnswersTheClientForItsFirstPair walks the whole client
// surface — list, lookup, download — over the pair a deployment starts with.
func TestTheProviderAnswersTheClientForItsFirstPair(t *testing.T) {
	server := newProvider(t, firstPair)
	c := client(server, testKey)
	records := revisions(t)

	listed, err := c.ListNewest(context.Background(), forecastDataset, forecastVersion,
		"RAD_NL25_RAC_FM_", 10)
	if err != nil {
		t.Fatalf("list the forecast dataset: %v", err)
	}
	if len(listed) != 1 || listed[0].Name != forecastFile(firstPair) {
		names := make([]string, len(listed))
		for i, file := range listed {
			names[i] = file.Name
		}
		t.Fatalf("the listing of a fresh provider holds %v, want only %s", names, forecastFile(firstPair))
	}

	found, err := c.Lookup(context.Background(), accumulationDataset, accumulationVersion,
		accumulationFile(firstPair))
	if err != nil {
		t.Fatalf("look up the accumulation: %v", err)
	}
	record := records[accumulationFile(firstPair)]
	if found.Size != record.Size || !found.Created.Equal(record.Created) ||
		!found.LastModified.Equal(record.LastModified) {
		t.Errorf("the listing record %v contradicts the committed one (size %d, created %s, modified %s)",
			found, record.Size, record.Created, record.LastModified)
	}

	body, err := c.Download(context.Background(), forecastDataset, forecastVersion,
		forecastFile(firstPair))
	if err != nil {
		t.Fatalf("download the forecast: %v", err)
	}
	if want := digestOf(t, filepath.Join(fixtures(t), forecastFile(firstPair))); digestOfBytes(body) != want {
		t.Errorf("the downloaded bytes hash to %s, the fixture hashes to %s", digestOfBytes(body), want)
	}
}

// TestTheProviderRefusesAWrongKey keeps the smoke honest about what a secret
// is for: an ingest loop with the wrong key must feel an authentication
// failure, not an empty listing.
func TestTheProviderRefusesAWrongKey(t *testing.T) {
	server := newProvider(t, firstPair)
	_, err := client(server, "not-the-key").ListNewest(context.Background(),
		forecastDataset, forecastVersion, "RAD_", 10)
	var refused *opendata.AuthError
	if !errors.As(err, &refused) {
		t.Fatalf("a wrong key answered %v, want an authentication refusal", err)
	}
}

// TestTheProviderOutageAndHeal: the outage half of the smoke needs the API
// to fail while the already-served bytes would still be there — the listing
// is what the loop notices on, and what its recovery notices.
func TestTheProviderOutageAndHeal(t *testing.T) {
	server := newProvider(t, firstPair)
	c := client(server, testKey)

	control(t, server, "/control/outage?body="+url.QueryEscape(`{"message":"gone: test outage"}`))
	if _, err := c.ListNewest(context.Background(), forecastDataset, forecastVersion,
		"RAD_", 10); err == nil {
		t.Fatal("the listing answered through an outage")
	}
	if _, err := c.Download(context.Background(), forecastDataset, forecastVersion,
		forecastFile(firstPair)); err == nil {
		t.Fatal("a download resolved through an outage")
	}

	control(t, server, "/control/heal")
	listed, err := c.ListNewest(context.Background(), forecastDataset, forecastVersion,
		"RAD_NL25_RAC_FM_", 10)
	if err != nil {
		t.Fatalf("the listing stayed broken after healing: %v", err)
	}
	if len(listed) != 1 || listed[0].Name != forecastFile(firstPair) {
		t.Errorf("the healed listing holds %v", listed)
	}
}

// TestTheProviderAdvancesItsListing is the recovery half of the smoke: a
// published pair shows up as the newest file of both datasets, at the
// records KNMI published for it, and a lookup proves the same records the
// listing sorted by.
func TestTheProviderAdvancesItsListing(t *testing.T) {
	server := newProvider(t, firstPair)
	c := client(server, testKey)
	records := revisions(t)

	control(t, server, "/control/publish?pair="+secondPair)

	newest, err := c.ListNewest(context.Background(), forecastDataset, forecastVersion,
		"RAD_NL25_RAC_FM_", 10)
	if err != nil {
		t.Fatalf("list after publishing: %v", err)
	}
	if len(newest) != 2 || newest[0].Name != forecastFile(secondPair) {
		t.Fatalf("the newest forecast is %v, want %s first of two", newest, forecastFile(secondPair))
	}
	record := records[forecastFile(secondPair)]
	if newest[0].Size != record.Size || !newest[0].LastModified.Equal(record.LastModified) {
		t.Errorf("the listing record of the new pair contradicts the committed one: %v", newest[0])
	}
	if _, err := c.Download(context.Background(), accumulationDataset, accumulationVersion,
		accumulationFile(secondPair)); err != nil {
		t.Fatalf("the published accumulation does not download: %v", err)
	}

	var status struct {
		Published []string `json:"published"`
		Outage    bool     `json:"outage"`
	}
	response, err := http.Get(server.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if err := json.NewDecoder(response.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if len(status.Published) != 2 || status.Published[0] != firstPair ||
		status.Published[1] != secondPair || status.Outage {
		t.Errorf("the status page says %v, want both pairs and no outage", status)
	}
}

// TestTheProviderRefusesAPairItCannotProve: a pair with no committed record
// would serve a listing the ingestion loop must refuse — refuse it at the
// control endpoint instead, where the smoke sees the mistake.
func TestTheProviderRefusesAPairItCannotProve(t *testing.T) {
	server := newProvider(t, firstPair)
	response, err := http.Post(server.URL+"/control/publish?pair=209901010000", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Errorf("publishing an unknown pair answered %d, want a refusal", response.StatusCode)
	}
}

func control(t *testing.T, server *httptest.Server, path string) {
	t.Helper()
	response, err := http.Post(server.URL+path, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body := new(bytes.Buffer)
		body.ReadFrom(response.Body)
		t.Fatalf("control %s answered %d: %s", path, response.StatusCode, body.String())
	}
}

func digestOf(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return digestOfBytes(raw)
}

func digestOfBytes(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
