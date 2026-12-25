// SPDX-License-Identifier: MIT

// These tests are the cache's side of docs/protocol.md: the addresses it answers,
// the status codes it owes, and what it says when the shelf behind it has a hole
// in it. The client's side is tested in internal/protocol and cmd/rainvector;
// what neither can see alone is whether the two read one document the same way.
// A conditional request answered for bytes the cache no longer holds is the kind
// of disagreement that leaves a device holding a forecast nobody can name, and it
// is invisible from either side on its own.
package distribution

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

func TestConditionalRequestsAnswerOnlyForWhatIsHere(t *testing.T) {
	cache := publishOne(t)
	manifestPath := mustManifestPath(t, "knmi", "nl")
	_, validator := cache.current(t)
	objectPath := mustObjectPath(t, cache.digest)

	for _, test := range []struct {
		name    string
		path    string
		ifMatch string
		wants   int
	}{
		{name: "a manifest nobody has asked for", path: "/" + manifestPath, wants: http.StatusOK},
		// A client offers the validator quoted, the way HTTP states an ETag.
		{name: "a manifest already held", path: "/" + manifestPath, ifMatch: `"` + validator + `"`,
			wants: http.StatusNotModified},
		{name: "an object nobody has asked for", path: "/" + objectPath, wants: http.StatusOK},
		{name: "an object already held", path: "/" + objectPath,
			ifMatch: `"` + cache.digest + `"`, wants: http.StatusNotModified},
		{
			name:  "an object address that is not a digest",
			path:  "/" + protocol.Prefix + "/objects/notadigest" + protocol.ObjectExt,
			wants: http.StatusNotFound,
		},
		{name: "a region nothing was published for", path: "/" + mustManifestPath(t, "knmi", "de"),
			wants: http.StatusNotFound},
		{name: "a path outside the prefix", path: "/rainvector/" + manifestPath, wants: http.StatusNotFound},
		{name: "a version of the protocol this cache is not", path: "/api/v2/catalog.json", wants: http.StatusNotFound},
	} {
		request := httptest.NewRequest(http.MethodGet, test.path, nil)
		if test.ifMatch != "" {
			request.Header.Set("If-None-Match", test.ifMatch)
		}
		response := httptest.NewRecorder()
		cache.handler().ServeHTTP(response, request)
		if response.Code != test.wants {
			t.Errorf("GET %s: %d, want %d", test.path, response.Code, test.wants)
		}
		if test.wants == http.StatusNotModified && response.Body.Len() != 0 {
			t.Errorf("GET %s: a 304 carried %d bytes of body", test.path, response.Body.Len())
		}
	}

	// The bytes go missing while a client still holds them. A conditional request
	// must then say 404 and not 304: a 304 is a promise about bytes this cache
	// has, and a device that believes it keeps a forecast whose name nobody can
	// serve — and never asks again, because the cache seemed to confirm it.
	cache.removeObject(t)
	response := cache.get("/"+objectPath, `"`+cache.digest+`"`)
	if response.Code != http.StatusNotFound {
		t.Errorf("a conditional request for bytes the shelf no longer holds: %d, want 404", response.Code)
	}
	if etag := response.Header().Get("ETag"); etag != "" {
		t.Errorf("the refusal states an ETag anyway, which is an invitation to keep holding: %s", etag)
	}
}

// TestACacheWithAHoleInItsShelfSaysUnavailable is the difference between "this
// region has no forecast" and "this cache cannot tell you". Only the second is a
// reason for a client to keep what it holds and ask again later, and a 404 for a
// hole teaches a client to stop asking a cache that has weather to give
// (docs/protocol.md: status codes).
func TestACacheWithAHoleInItsShelfSaysUnavailable(t *testing.T) {
	cache := publishOne(t)
	cache.removeObject(t)

	for _, path := range []string{"/" + protocol.CatalogPath(), "/" + mustManifestPath(t, "knmi", "nl")} {
		if got := cache.get(path, "").Code; got != http.StatusServiceUnavailable {
			t.Errorf("GET %s over a shelf with a hole: %d, want 503", path, got)
		}
	}
}

// TestOnlyReadsAreAnswered: writing is not part of this protocol at all, and a
// HEAD is how a client checks a forecast is there before spending bandwidth on it.
func TestOnlyReadsAreAnswered(t *testing.T) {
	cache := publishOne(t)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		response := httptest.NewRecorder()
		cache.handler().ServeHTTP(response, httptest.NewRequest(method, "/"+protocol.CatalogPath(), nil))
		if response.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /catalog.json: %d, want 405", method, response.Code)
		}
	}

	objectPath := mustObjectPath(t, cache.digest)
	response := httptest.NewRecorder()
	cache.handler().ServeHTTP(response, httptest.NewRequest(http.MethodHead, "/"+objectPath, nil))
	if response.Code != http.StatusOK {
		t.Fatalf("HEAD %s: %d", objectPath, response.Code)
	}
	if response.Body.Len() != 0 {
		t.Errorf("HEAD carried %d bytes of body", response.Body.Len())
	}
	if response.Header().Get("Content-Length") == "" {
		t.Error("HEAD stated no length, so a client cannot size a fetch it is about to make")
	}
	if response.Header().Get("ETag") == "" {
		t.Error("HEAD stated no digest, so a client cannot tell whether it already holds the object")
	}
}

// cache is a store in a temporary tree with one forecast published into it.
type cache struct {
	t      *testing.T
	root   string
	store  *storage.Store
	digest string
}

func publishOne(t *testing.T) *cache {
	t.Helper()
	root := t.TempDir()
	store, err := storage.Open(root, nil)
	if err != nil {
		t.Fatalf("opening a cache store: %v", err)
	}
	published, err := store.Publish(context.Background(), storage.Publication{
		Payload:     tinyPayload(t),
		PublishedAt: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("publishing a test forecast: %v", err)
	}
	return &cache{t: t, root: root, store: store, digest: published.Snapshot.SHA256}
}

func (c *cache) handler() http.Handler {
	c.t.Helper()
	handler := New(c.store)
	handler.Logf = func(format string, args ...any) {
		c.t.Helper()
		c.t.Logf("cache: "+format, args...)
	}
	return handler
}

func (c *cache) current(t *testing.T) (protocol.Manifest, string) {
	t.Helper()
	manifest, validator, err := c.store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatalf("reading the published manifest: %v", err)
	}
	return manifest, validator
}

// removeObject is the shelf with a hole in it: the pointer still names the
// forecast, and the file behind the name is gone.
func (c *cache) removeObject(t *testing.T) {
	t.Helper()
	if err := os.Remove(filepath.Join(c.root, "objects", c.digest+protocol.ObjectExt)); err != nil {
		t.Fatal(err)
	}
}

func (c *cache) get(path, ifMatch string) *httptest.ResponseRecorder {
	c.t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if ifMatch != "" {
		request.Header.Set("If-None-Match", ifMatch)
	}
	response := httptest.NewRecorder()
	c.handler().ServeHTTP(response, request)
	return response
}

func tinyPayload(t *testing.T) []byte {
	t.Helper()
	payload, err := snapshot.Encode(tinyForecast())
	if err != nil {
		t.Fatalf("encoding a test payload: %v", err)
	}
	return payload
}

// tinyForecast is a hand-built snapshot input, restated here rather than borrowed:
// a cache's fixtures should not depend on another package's tests, so a change to
// what the encoder's own tests feed it cannot silently change what is served here.
func tinyForecast() *snapshot.Forecast {
	reference := time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)
	return &snapshot.Forecast{
		ReferenceTime: reference,
		Region: snapshot.Region{
			Provider: "knmi", Dataset: "radar_forecast", DatasetVersion: "2.0", ID: "nl",
		},
		Grid: snapshot.Grid{
			Rows: 3, Columns: 2,
			XOffset: 0, YOffset: 3650, XSize: 1, YSize: -1,
			DimensionUnits: "KM,KM", ParAxes: "X,Y", Registration: "LU", DisplayOrigin: "UL",
			CRS: "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +x_0=0 +units=km",
		},
		Covers: func(row, column int) bool { return true },
		Steps: []snapshot.Step{
			{
				From: reference, To: reference.Add(5 * time.Minute),
				Scale: 0.12, NoData: []uint16{65534, 65535},
				Values: func() ([]uint16, error) { return []uint16{0, 1, 2, 3, 4, 5}, nil },
			},
			{
				From: reference.Add(5 * time.Minute), To: reference.Add(10 * time.Minute),
				Scale: 0.12, Offset: 0.25, NoData: []uint16{65534, 65535},
				Values: func() ([]uint16, error) { return []uint16{10, 20, 30, 40, 50, 65534}, nil },
			},
		},
		Provenance: snapshot.Provenance{
			Provider: "KNMI", Attribution: "KNMI, CC BY 4.0", License: "CC BY 4.0",
			LicenseURL:           "https://dataplatform.knmi.nl/catalog/licences.html",
			Organization:         "KNMI",
			Platform:             "KNMI Open Data",
			PlatformURL:          "https://catalog.example",
			NormalizationVersion: "1",
			Transformations:      []string{"accumulation depths divided by the forecast interval"},
			Sources: []snapshot.Source{{
				Role: "forecast", Dataset: "radar_forecast", DatasetVersion: "2.0",
				File: "SYNTHETIC.h5", SHA256: strings.Repeat("a", 64), Bytes: 12,
				Created: reference, LastModified: reference,
			}, {
				Role: "domain-mask", Dataset: "radar_data_rtcor_5m", DatasetVersion: "1.0",
				File: "SYNTHETIC_RT.h5", SHA256: strings.Repeat("b", 64), Bytes: 12,
				Created: reference, LastModified: reference,
			}},
		},
	}
}

func mustManifestPath(t *testing.T, provider, region string) string {
	t.Helper()
	path, err := protocol.ManifestPath(provider, region)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func mustObjectPath(t *testing.T, digest string) string {
	t.Helper()
	path, err := protocol.ObjectPath(digest)
	if err != nil {
		t.Fatal(err)
	}
	return path
}
