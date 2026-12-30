// SPDX-License-Identifier: MIT

package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// A cache's only promise is that what its documents say and what its shelf holds
// are the same weather. These tests check that promise from both ends: publish
// and then read the store the way a client will, and break things the way a bad
// disk, a killed process or a full filesystem would.

func TestDirectoryIngestCannotWriteThroughAReleasedLease(t *testing.T) {
	store := openTestStore(t)
	first, err := store.Lease(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Release()
	previous := IngestStatus{FailuresTotal: 7}
	if err := first.RecordIngest(previous); err != nil {
		t.Fatal(err)
	}
	first.Release()

	next, err := store.Lease(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer next.Release()
	if got := next.InitialStatus(); !equalStatus(got, previous) {
		t.Errorf("the successor inherited %+v, want %+v", got, previous)
	}
	want := IngestStatus{FailuresTotal: 8}
	if err := next.RecordIngest(want); err != nil {
		t.Fatal(err)
	}
	if err := first.RecordIngest(previous); !errors.Is(err, context.Canceled) {
		t.Errorf("the released lease's write returned %v, want context.Canceled", err)
	}
	if got, seen, err := store.IngestStatus(t.Context()); err != nil || !seen || !equalStatus(got, want) {
		t.Errorf("the successor's status did not survive: got %+v, present %t, err %v", got, seen, err)
	}
}

func TestPublishedForecastIsReadableWhereItsManifestPoints(t *testing.T) {
	store := openTestStore(t)
	payload := tinyPayload(t, nil)
	at := time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)
	published, err := publish(t, store, payload, at, time.Time{})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}

	manifest, validator, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatalf("a store that just published cannot say what it published: %v", err)
	}
	if validator == "" {
		t.Error("the manifest has no validator")
	}
	opened, err := snapshot.Open(payload)
	if err != nil {
		t.Fatalf("the payload this test published does not open: %v", err)
	}
	from, until := opened.Validity()
	metadata := opened.Metadata()
	publishedSnapshot := manifest.Snapshot
	for _, check := range []struct {
		what string
		got  any
		want any
	}{
		{"sha256", publishedSnapshot.SHA256, digestOf(payload)},
		{"bodySha256", publishedSnapshot.BodySHA256, metadata.Body.SHA256},
		{"bodyBytes", publishedSnapshot.BodyBytes, int64(metadata.Body.Bytes)},
		{"bytes", publishedSnapshot.Bytes, int64(len(payload))},
		{"steps", publishedSnapshot.Steps, len(metadata.Steps)},
		{"format", publishedSnapshot.Format, metadata.Format},
		{"region", publishedSnapshot.Region, "nl"},
		{"updatedFrom", publishedSnapshot.UpdatedFrom, metadata.ReferenceTime},
		{"validFrom", publishedSnapshot.ValidFrom, from},
		{"validTo", publishedSnapshot.ValidTo, until},
		{"publishedAt", publishedSnapshot.PublishedAt, at},
		{"expires", publishedSnapshot.Expires, at.Add(ValidityHorizon)},
	} {
		if fmt.Sprint(check.got) != fmt.Sprint(check.want) {
			t.Errorf("the manifest's %s = %v; the payload says %v", check.what, check.got, check.want)
		}
	}
	want, err := protocol.ObjectPath(digestOf(payload))
	if err != nil {
		t.Fatal(err)
	}
	if publishedSnapshot.Href != want {
		t.Errorf("the manifest points at %q, the payload's own address is %q", publishedSnapshot.Href, want)
	}
	if published.Snapshot.SHA256 != publishedSnapshot.SHA256 {
		t.Error("Publish returned a different manifest than the store holds")
	}

	file, size, err := store.Object(publishedSnapshot.SHA256)
	if err != nil {
		t.Fatalf("the address in the manifest does not resolve: %v", err)
	}
	defer file.Close()
	fetched, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(fetched)) != size || !bytes.Equal(fetched, payload) {
		t.Errorf("the object at %s is %d of %d promised bytes", want, len(fetched), size)
	}

	catalog, catalogETag, err := store.Catalog()
	if err != nil {
		t.Fatalf("the catalog of a store that holds one forecast: %v", err)
	}
	if catalogETag == "" {
		t.Error("the catalog has no validator")
	}
	if len(catalog.Forecasts) != 1 {
		t.Fatalf("the catalog lists %d regions, want one", len(catalog.Forecasts))
	}
	entry := catalog.Forecasts[0]
	if entry.Provider != "knmi" || entry.Region != "nl" {
		t.Errorf("the catalog lists %s/%s", entry.Provider, entry.Region)
	}
	if !entry.LatestPublication.Equal(at) {
		t.Errorf("the catalog's publication time %s is not the %s published", entry.LatestPublication, at)
	}
	if catalog.Catalog.PublishedAt != at || catalog.Catalog.Expires != at.Add(ValidityHorizon) {
		t.Errorf("the catalog's own times (%s, expires %s) do not follow the publication",
			catalog.Catalog.PublishedAt, catalog.Catalog.Expires)
	}
}

func TestPublishedManifestNamesTheProviderFiles(t *testing.T) {
	store := openTestStore(t)
	if _, err := publish(t, store, tinyPayload(t, nil), time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), time.Time{}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	manifest, _, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Source.Revision != "SYNTHETIC.h5" {
		t.Errorf("the manifest names source %q, not the file the payload came from", manifest.Source.Revision)
	}
	if manifest.Source.LastModified.IsZero() {
		t.Error("the manifest states no provider last-modified time, so a client cannot tell an overwritten file from the original")
	}
	if got, want := manifest.Source.ETag, strings.Repeat("a", 64); got != want {
		t.Errorf("the source validator is %q, want the provider file's digest %q", got, want)
	}
	if got, want := manifest.Source.URL,
		"https://catalog.example/datasets/radar_forecast/2.0/files/SYNTHETIC.h5"; got != want {
		t.Errorf("the source URL is %q, want the catalogue address %q built from the payload's own dataset and file", got, want)
	}
}

func TestRepublishingTheSamePayloadChangesNothing(t *testing.T) {
	store := openTestStore(t)
	payload := tinyPayload(t, nil)
	first := time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)
	if _, err := publish(t, store, payload, first, time.Time{}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	pointer := pointerFile(t, store)
	_, beforeETag := mustManifest(t, store)

	if _, err := publish(t, store, payload, first.Add(time.Hour), time.Time{}); !errors.Is(err, ErrNothingNew) {
		t.Fatalf("publishing the identical forecast again was reported as: %v", err)
	}
	if got := pointerFile(t, store); !bytes.Equal(got, pointer) {
		t.Errorf("a publication that changed nothing rewrote the pointer, and with it every client's cached answer:\n%s\n%s",
			pointer, got)
	}
	if _, afterETag := mustManifest(t, store); afterETag != beforeETag {
		t.Errorf("the validator moved from %q to %q for the same forecast", beforeETag, afterETag)
	}
}

// TestAPayloadThatDoesNotOpenWritesNothing: a publisher that encoded something
// broken must leave the store exactly as it found it. A tree walk is the only
// assertion that means "nothing", so this checks the whole directory rather than
// the two files publication would have touched.
func TestAPayloadThatDoesNotOpenWritesNothing(t *testing.T) {
	for _, test := range []struct {
		name    string
		corrupt func(payload []byte) []byte
	}{
		{
			name:    "truncated",
			corrupt: func(payload []byte) []byte { return payload[:len(payload)*3/4] },
		},
		{
			// The failure a publisher makes without noticing: the header's body
			// digest rewritten in place, so the file is whole and its samples no
			// longer answer to it.
			name:    "the declared body digest rewritten",
			corrupt: rewriteBodyDigest,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := openTestStore(t)
			payload := test.corrupt(tinyPayload(t, nil))
			before := tree(t, rootOf(t, store))
			if _, err := snapshot.Open(payload); err == nil {
				t.Fatalf("this test's damaged payload still opens, so it proves nothing")
			}
			if _, err := publish(t, store, payload, time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), time.Time{}); err == nil {
				t.Fatal("the store published a payload it could not read")
			}
			if got := tree(t, rootOf(t, store)); strings.Join(got, "\n") != strings.Join(before, "\n") {
				t.Errorf("a refused publication left files behind:\nbefore:\n%s\nafter:\n%s",
					strings.Join(before, "\n"), strings.Join(got, "\n"))
			}
			if _, _, err := store.Manifest(t.Context(), "knmi", "nl"); !errors.Is(err, ErrNothingPublished) {
				t.Errorf("after a refused publication the store claims something is published: %v", err)
			}
		})
	}
}

// TestAFailedVerificationLeavesThePreviousForecastReadable is the publication
// order working against a hostile disk: the object write cannot be trusted, and
// the pointer must not move.
func TestAFailedVerificationLeavesThePreviousForecastReadable(t *testing.T) {
	store := openTestStore(t)
	good := tinyPayload(t, nil)
	if _, err := publish(t, store, good, time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), time.Time{}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	pointer := pointerFile(t, store)

	next := tinyPayload(t, func(forecast *snapshot.Forecast) {
		forecast.Steps[0].Values = func() ([]uint16, error) { return []uint16{9, 9, 9, 9, 9, 9}, nil }
	})
	// Stand in the place the next object would go, with bytes that are not it.
	victim := pathOf(t, store, objectKey(digestOf(next)))
	if err := os.WriteFile(victim, []byte("not the forecast anybody ordered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := publish(t, store, next, time.Date(2026, 12, 13, 7, 5, 0, 0, time.UTC), time.Time{}); err == nil {
		t.Fatal("the store published over bytes that do not match the object's name")
	} else if !errors.Is(err, ErrCorrupt) {
		t.Errorf("the refusal does not say the store is corrupt: %v", err)
	}
	if got := pointerFile(t, store); !bytes.Equal(got, pointer) {
		t.Error("the pointer moved to a payload the store could not verify")
	}
	manifest, _, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Snapshot.SHA256 != digestOf(good) {
		t.Error("the previous forecast is no longer the one being served")
	}
}

func TestAnObjectThatFailsItsNameIsNotServed(t *testing.T) {
	store := openTestStore(t)
	payload := tinyPayload(t, nil)
	if _, err := publish(t, store, payload, time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), time.Time{}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	path := pathOf(t, store, objectKey(digestOf(payload)))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)/2] ^= 0xff
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	file, _, err := store.Object(digestOf(payload))
	if err == nil {
		file.Close()
		t.Fatal("the store handed out bytes that do not hash to the name they are filed under")
	}
	if !errors.Is(err, ErrCorrupt) {
		t.Errorf("the refusal does not say the store is corrupt: %v", err)
	}
}

func TestTwoRegionsCoexistAndAreListed(t *testing.T) {
	store := openTestStore(t)
	at := time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)
	if _, err := publish(t, store, tinyPayload(t, nil), at, time.Time{}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	if _, err := publish(t, store, tinyPayload(t, func(forecast *snapshot.Forecast) {
		forecast.Region.ID = "de"
		forecast.Grid.XOffset = 100
	}), at.Add(time.Hour), time.Time{}); err != nil {
		t.Fatalf("publishing a second region: %v", err)
	}

	catalog, _, err := store.Catalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Forecasts) != 2 {
		t.Fatalf("the catalog lists %d regions, want two", len(catalog.Forecasts))
	}
	for index, want := range []string{"de", "nl"} {
		if got := catalog.Forecasts[index].Region; got != want {
			t.Errorf("entry %d lists region %q, want %q (a listing whose order moves makes a client's cached entries useless)",
				index, got, want)
		}
	}
	// The catalog's own times are the newest publication's, not the moment the
	// question was asked: an unchanged shelf must hand out an unchanged document.
	if newest := catalog.Catalog.PublishedAt; !newest.Equal(at.Add(time.Hour)) {
		t.Errorf("the catalog says it was published %s, want the newest publication %s", newest, at.Add(time.Hour))
	}
	for _, region := range []string{"nl", "de"} {
		manifest, _, err := store.Manifest(t.Context(), "knmi", region)
		if err != nil {
			t.Fatalf("region %s is listed but not served: %v", region, err)
		}
		if manifest.Snapshot.Region != region {
			t.Errorf("the pointer filed under %s serves region %q", region, manifest.Snapshot.Region)
		}
	}
}

func TestASecondPublicationSaysWhichOneItSuperseded(t *testing.T) {
	store := openTestStore(t)
	first := time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)
	if _, err := publish(t, store, tinyPayload(t, nil), first, time.Time{}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	next := tinyPayload(t, func(forecast *snapshot.Forecast) {
		forecast.Steps[1].Values = func() ([]uint16, error) { return []uint16{1, 2, 3, 4, 5, 6}, nil }
	})
	second := first.Add(time.Hour)
	manifest, err := publish(t, store, next, second, time.Time{})
	if err != nil {
		t.Fatalf("the second publication: %v", err)
	}
	if !manifest.Snapshot.Replaces.Equal(first) {
		t.Errorf("the new publication says it supersedes %s, want the superseded snapshot's %s",
			manifest.Snapshot.Replaces, first)
	}
}

// TestOpeningABrokenPointerRefusesToStart: a cache that began serving and
// discovered the failure on a client's request would answer 503 forever with no
// explanation anyone but an operator could read.
func TestOpeningABrokenPointerRefusesToStart(t *testing.T) {
	store := openTestStore(t)
	if _, err := publish(t, store, tinyPayload(t, nil), time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), time.Time{}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	pointer := pathOf(t, store, manifestKey("knmi", "nl"))
	if err := os.WriteFile(pointer, []byte(`{"protocolVersion":"rainvector-snapshot-v1"`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(rootOf(t, store), nil); !errors.Is(err, ErrCorrupt) {
		t.Errorf("a cache whose pointer is nonsense started anyway, or failed for the wrong reason: %v", err)
	}
}

func TestReopeningTheSameTreeReadsIdentically(t *testing.T) {
	store := openTestStore(t)
	if _, err := publish(t, store, tinyPayload(t, nil), time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), time.Time{}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	first, firstETag := mustManifest(t, store)
	reopened, err := Open(rootOf(t, store), nil)
	if err != nil {
		t.Fatalf("a cache could not be restarted over its own directory: %v", err)
	}
	second, secondETag := mustManifest(t, reopened)
	if !first.UpdatedAt.Equal(second.UpdatedAt) || first.Snapshot.SHA256 != second.Snapshot.SHA256 {
		t.Errorf("restarting changed what the store says:\n%+v\n%+v", first.Snapshot, second.Snapshot)
	}
	if firstETag != secondETag {
		t.Errorf("restarting moved the validator from %q to %q, invalidating every client's cached answer",
			firstETag, secondETag)
	}
}

// TestConcurrentPublishesLeaveOneCompleteAnswer: two publishers may run at once
// (a systemd timer and a manual run, say). Whichever wins, a client must read a
// manifest that names a payload the shelf actually holds, and never a mixture.
func TestConcurrentPublishesLeaveOneCompleteAnswer(t *testing.T) {
	store := openTestStore(t)
	var writers sync.WaitGroup
	payloads := make([][]byte, 8)
	for index := range payloads {
		payloads[index] = tinyPayload(t, func(forecast *snapshot.Forecast) {
			code := uint16(index + 1)
			forecast.Steps[1].Values = func() ([]uint16, error) {
				return []uint16{code, code, code, code, code, code}, nil
			}
		})
	}
	for index, payload := range payloads {
		writers.Add(1)
		go func(index int, payload []byte) {
			defer writers.Done()
			at := time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC).Add(time.Duration(index) * time.Minute)
			if _, err := publish(t, store, payload, at, time.Time{}); err != nil && !errors.Is(err, ErrNothingNew) {
				t.Errorf("concurrent publish %d: %v", index, err)
			}
		}(index, payload)
	}
	writers.Wait()

	manifest, etag, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatalf("after concurrent publications the store cannot say what is current: %v", err)
	}
	if etag == "" {
		t.Error("the surviving manifest has no validator")
	}
	file, size, err := store.Object(manifest.Snapshot.SHA256)
	if err != nil {
		t.Fatalf("the surviving manifest names a payload the shelf does not hold: %v", err)
	}
	defer file.Close()
	fetched, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(fetched)) != size {
		t.Errorf("the surviving object is %d bytes, the shelf says %d", len(fetched), size)
	}
	opened, err := snapshot.Open(fetched)
	if err != nil {
		t.Fatalf("the surviving payload does not open: %v", err)
	}
	if got := opened.Metadata().Body.SHA256; got != manifest.Snapshot.BodySHA256 {
		t.Errorf("the surviving manifest's body digest %s is not the payload's %s", got, opened.Metadata().Body.SHA256)
	}
}

// store helpers /////////////////////////////////////////////////////////////////////////////

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("opening a store: %v", err)
	}
	return store
}

func publish(t *testing.T, store *Store, payload []byte, at, replaces time.Time) (*protocol.Manifest, error) {
	t.Helper()
	return store.Publish(context.Background(), Publication{
		Payload:     payload,
		PublishedAt: at,
		Replaces:    replaces,
	})
}

func mustManifest(t *testing.T, store *Store) (protocol.Manifest, string) {
	t.Helper()
	manifest, etag, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatalf("reading the manifest: %v", err)
	}
	return manifest, etag
}

func pointerFile(t *testing.T, store *Store) []byte {
	t.Helper()
	raw, err := os.ReadFile(pathOf(t, store, manifestKey("knmi", "nl")))
	if err != nil {
		t.Fatalf("the pointer a publication just wrote cannot be read: %v", err)
	}
	return raw
}

// tree lists every file in a store, so that "nothing was written" is a statement
// about the directory rather than about the files a test happened to think about.
func tree(t *testing.T, root string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		found = append(found, filepath.ToSlash(relative))
		return nil
	})
	if err != nil {
		t.Fatalf("walking the store: %v", err)
	}
	return found
}

// rewriteBodyDigest rewrites one hex digit of the payload header's declared body
// digest, leaving the file's length and its samples untouched.
func rewriteBodyDigest(payload []byte) []byte {
	marker := []byte(`"sha256":"`)
	at := bytes.Index(payload, marker)
	if at < 0 {
		panic("this test's payload carries no declared body digest")
	}
	damaged := bytes.Clone(payload)
	digit := at + len(marker)
	if damaged[digit] == '0' {
		damaged[digit] = '1'
		return damaged
	}
	damaged[digit] = '0'
	return damaged
}

// payload helpers /////////////////////////////////////////////////////////////////////////////

func tinyPayload(t *testing.T, mutate func(*snapshot.Forecast)) []byte {
	t.Helper()
	forecast := tinyForecast()
	if mutate != nil {
		mutate(forecast)
	}
	payload, err := snapshot.Encode(forecast)
	if err != nil {
		t.Fatalf("encoding a test payload: %v", err)
	}
	return payload
}

// tinyForecast is a hand-built snapshot input: a 3x2 grid over two steps, one
// mask that excludes a single cell, and codes small enough to read by eye. It is
// the same shape internal/snapshot's own tests use, restated here because a
// store's fixtures should not depend on another package's test helpers.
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
			CRS: "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +x_0=0 +y_0=0 +units=km",
		},
		Covers: func(row, column int) bool { return !(row == 1 && column == 1) },
		Steps: []snapshot.Step{
			{
				From:   reference.Add(-5 * time.Minute),
				To:     reference,
				Scale:  0.12,
				NoData: []uint16{65534, 65535},
				Values: func() ([]uint16, error) { return []uint16{0, 1, 2, 3, 4, 5}, nil },
			},
			{
				From:   reference,
				To:     reference.Add(5 * time.Minute),
				Scale:  0.12,
				Offset: 0.25,
				NoData: []uint16{65534, 65535},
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
				Created:      reference,
				LastModified: reference,
			}, {
				Role: "domain-mask", Dataset: "radar_data_rtcor_5m", DatasetVersion: "1.0",
				File: "SYNTHETIC_RT.h5", SHA256: strings.Repeat("b", 64), Bytes: 12,
				Created:      reference,
				LastModified: reference,
			}},
		},
	}
}

// TestPublishingAnOlderForecastIsRefused is the publisher's half of the rule
// that a machine's forecast never gets older by accident (issue #1 story 51).
// The client-side guard cannot catch every case: a client that was offline while
// a stale publication went up has nothing installed to compare against, so the
// reference time has to be refused where it is created.
func TestPublishingAnOlderForecastIsRefused(t *testing.T) {
	store := openTestStore(t)
	// The reference time tinyForecast states, and the publication times below.
	at := time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)
	if _, err := publish(t, store, tinyPayload(t, nil), at, time.Time{}); err != nil {
		t.Fatalf("first publication: %v", err)
	}
	manifest, _, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}

	older := tinyPayload(t, func(forecast *snapshot.Forecast) {
		forecast.ReferenceTime = forecast.ReferenceTime.Add(-time.Hour)
		for index := range forecast.Steps {
			forecast.Steps[index].From = forecast.Steps[index].From.Add(-time.Hour)
			forecast.Steps[index].To = forecast.Steps[index].To.Add(-time.Hour)
		}
	})
	_, err = publish(t, store, older, at.Add(time.Hour), time.Time{})
	if err == nil {
		t.Fatal("a forecast measured an hour earlier than the published one was accepted")
	}
	if !strings.Contains(err.Error(), "backwards") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
	after, _, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}
	if after.Snapshot.SHA256 != manifest.Snapshot.SHA256 {
		t.Error("the rejected publication moved the pointer anyway")
	}

	// The same reference time stays publishable: that is a corrected file for a
	// forecast already named, which story 52 asks the cache to accept.
	correction := tinyPayload(t, func(forecast *snapshot.Forecast) {
		code := uint16(9)
		forecast.Steps[1].Values = func() ([]uint16, error) {
			return []uint16{code, code, code, code, code, code}, nil
		}
	})
	if _, err := publish(t, store, correction, at.Add(2*time.Hour), time.Time{}); err != nil {
		t.Errorf("a correction of the same reference time was refused: %v", err)
	}
}

// TestAPointerWhoseObjectIsGoneIsCorrupt: a manifest that 404s on the payload it
// names sends a client to dig up the difference itself, where it cannot tell a
// hole in this cache from a region with no forecast. The cache says so instead,
// which every client already reads as "keep what you have" (docs/protocol.md).
func TestAPointerWhoseObjectIsGoneIsCorrupt(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)
	published, err := publish(t, store, tinyPayload(t, nil), at, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "objects", published.Snapshot.SHA256+protocol.ObjectExt)); err != nil {
		t.Fatal(err)
	}

	if _, _, err := store.Manifest(t.Context(), "knmi", "nl"); !errors.Is(err, ErrCorrupt) {
		t.Errorf("answering with a manifest whose payload is gone: %v, want ErrCorrupt", err)
	}
	if _, _, err := store.Catalog(); !errors.Is(err, ErrCorrupt) {
		t.Errorf("listing a region whose payload is gone: %v, want ErrCorrupt", err)
	}
}

// TestAStoreWithAHoleStillOpens is what makes a missing object recoverable: a
// store that refused to open would refuse both the republish that heals it and
// the 503 that tells clients to keep what they hold. The hole is reported where a
// client asks, not at the door (docs/protocol.md: status codes).
func TestAStoreWithAHoleStillOpens(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	published, err := publish(t, store, tinyPayload(t, nil), time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	object := filepath.Join(root, "objects", published.Snapshot.SHA256+protocol.ObjectExt)
	if err := os.Remove(object); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(root, nil)
	if err != nil {
		t.Fatalf("a store with a hole refused to open, which would make it unrecoverable: %v", err)
	}
	if _, _, err := reopened.Manifest(t.Context(), "knmi", "nl"); !errors.Is(err, ErrCorrupt) {
		t.Errorf("the hole was not reported where a client asks: %v", err)
	}

	// And the same payload can be published again, which is how an operator heals
	// it: the store must not treat its own pointer as a reason to refuse.
	if _, err := publish(t, reopened, tinyPayload(t, nil), time.Date(2026, 12, 13, 7, 5, 0, 0, time.UTC), time.Time{}); err != nil {
		t.Errorf("republishing the missing object was refused: %v", err)
	}
	if _, _, err := reopened.Manifest(t.Context(), "knmi", "nl"); err != nil {
		t.Errorf("the store is still short of the forecast it points at: %v", err)
	}
}

// TestConcurrentPublishersCannotMoveTheReferenceBackwards is the lock's purpose:
// two publishers that both read one pointer can both decide they are newer, and the
// one holding older weather must not be the one that renames last. The invariant is
// checked after every round rather than assumed from the order the goroutines ran,
// so the test says nothing about scheduling and everything about ordering
// (ADR 0005; issue #1 story 51).
func TestConcurrentPublishersCannotMoveTheReferenceBackwards(t *testing.T) {
	store := openTestStore(t)
	at := time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)
	newer := tinyPayload(t, nil)
	older := tinyPayload(t, func(forecast *snapshot.Forecast) {
		forecast.ReferenceTime = forecast.ReferenceTime.Add(-time.Hour)
		for index := range forecast.Steps {
			forecast.Steps[index].From = forecast.Steps[index].From.Add(-time.Hour)
			forecast.Steps[index].To = forecast.Steps[index].To.Add(-time.Hour)
		}
	})
	if _, err := publish(t, store, newer, time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), time.Time{}); err != nil {
		t.Fatal(err)
	}

	for round := 0; round < 8; round++ {
		manifest, _, err := store.Manifest(t.Context(), "knmi", "nl")
		if err != nil {
			t.Fatal(err)
		}
		before := manifest.Snapshot.UpdatedFrom

		var writers sync.WaitGroup
		writers.Add(2)
		go func() {
			defer writers.Done()
			// The older payload is refused, or finds itself already there; either
			// answer is the store declining to make the forecast older.
			if _, err := publish(t, store, older, at.Add(time.Duration(round)*time.Minute), time.Time{}); err != nil &&
				!errors.Is(err, ErrNothingNew) && !strings.Contains(err.Error(), "backwards") {
				t.Errorf("round %d: publishing the older forecast: %v", round, err)
			}
		}()
		go func() {
			defer writers.Done()
			if _, err := publish(t, store, newer, at.Add(time.Duration(round)*time.Minute), time.Time{}); err != nil &&
				!errors.Is(err, ErrNothingNew) {
				t.Errorf("round %d: publishing the newer forecast: %v", round, err)
			}
		}()
		writers.Wait()

		after, _, err := store.Manifest(t.Context(), "knmi", "nl")
		if err != nil {
			t.Fatal(err)
		}
		if after.Snapshot.UpdatedFrom.Before(before) {
			t.Fatalf("round %d: concurrent publication moved the reference time from %s to %s",
				round, before.UTC().Format(time.RFC3339), after.Snapshot.UpdatedFrom.UTC().Format(time.RFC3339))
		}
	}
}

// equalStatus compares two reports, which are not comparable with == because a
// product's page of one is a map.
func equalStatus(got, want IngestStatus) bool {
	return reflect.DeepEqual(got, want)
}
