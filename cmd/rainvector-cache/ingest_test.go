// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
	"github.com/Jasper-Ben/RainVector/internal/server/ingest"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// The ingest command is where the loop, the Open Data client, the key, and
// the store meet for the first time. Everything before this package was
// tested against interfaces; here the interfaces are wired, and a wrong
// dataset constant, a key that rides in the wrong header, or a store opened
// twice all look like success to every lower seam. These tests therefore
// run the command line itself against a stand-in KNMI and read the answer
// back through the store.

func TestTheIngestCommandKeepsAStoreCurrent(t *testing.T) {
	fake := newOpenDataFake(t, "fake-open-data-key")
	t.Setenv("KNMI_OPEN_DATA_API_KEY", "fake-open-data-key")
	root := t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stdout bytes.Buffer
	errs := make(chan error, 1)
	go func() {
		errs <- runWithContext(ctx, []string{
			"ingest",
			"--root", root,
			"--api-url", fake.server.URL,
			"--notifications", "off", // the test has no broker; polling mode is a supported deployment
			"--poll-interval", "1s", // the outage half waits on a poll, and tests do not wait five minutes
		}, &stdout)
	}()
	stop := func() {
		cancel()
		if err := <-errs; err != nil {
			t.Errorf("ingest: %v", err)
		}
	}

	want := digestOf(encodePair(t, outagePair()))
	got := waitForDigest(t, root, want)
	if got != want {
		stop()
		t.Fatalf("the store holds %s, want the pair's snapshot %s\nstdout: %s", got, want, stdout.String())
	}
	if !strings.Contains(stdout.String(), "ingesting into directory "+root) {
		t.Errorf("the command never said what it started doing: %q", stdout.String())
	}

	// An outage after the first publication must be survived, said, and —
	// because this process is the only one that knows it happened — written
	// into the store for /metrics to read. With notifications off the next
	// chance to notice is the next fallback poll.
	fake.breakWith(`{"message":"gone: X-Amz-Credential=fake-open-data-key"}`)
	deadline := time.Now().Add(30 * time.Second)
	for {
		status, _, err := openStore(t, root).IngestStatus(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if status.FailuresTotal >= 1 {
			if strings.Contains(status.LastFailure, "fake-open-data-key") ||
				strings.Contains(status.LastFailure, "X-Amz") {
				t.Errorf("the failure report carries a secret: %q", status.LastFailure)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the outage was never reported")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// And what is published stays published through it.
	if current := digestOfStore(t, root); current != want {
		t.Errorf("the outage moved the store to %s", current)
	}

	cancel()
	if err := <-errs; err != nil {
		t.Errorf("ingest: %v", err)
	}
}

// TestTheSecondIngestCommandRefusesTheSameStore: two loops over one store
// would double the quota spend, race the status page, and publish twice to
// say the same thing. The refusal is the whole concurrency policy of
// ingestion (issue #11's "exactly one active publisher"), and it has to be
// felt at the command line, where a deployment's restart overlap happens.
func TestTheSecondIngestCommandRefusesTheSameStore(t *testing.T) {
	fake := newOpenDataFake(t, "fake-open-data-key")
	t.Setenv("KNMI_OPEN_DATA_API_KEY", "fake-open-data-key")
	root := t.TempDir()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan error, 1)
	go func() {
		first <- runWithContext(ctx, []string{"ingest", "--root", root,
			"--api-url", fake.server.URL, "--notifications", "off"}, &bytes.Buffer{})
	}()
	// Wait until the first command has reached the store: the lease matters
	// only once it exists, and a race against the lease's own creation
	// would test the filesystem rather than the command.
	if digestOfStore(t, root) == "" {
		if got := waitForDigest(t, root, digestOf(encodePair(t, outagePair()))); got == "" {
			t.Fatal("the first ingest never published")
		}
	}
	err := run([]string{"ingest", "--root", root,
		"--api-url", fake.server.URL, "--notifications", "off"}, &bytes.Buffer{})
	if err == nil {
		t.Fatal("a second ingest accepted a store that was already being kept current")
	}
	if !strings.Contains(err.Error(), "another process") {
		t.Errorf("the refusal says %q, want it to name the other process", err)
	}
	cancel()
	if err := <-first; err != nil {
		t.Errorf("the first ingest: %v", err)
	}
}

func TestOldIngestStatusPutIsRefusedAfterBucketTakeover(t *testing.T) {
	const (
		claimKey  = "/weather-cache/state/leases/ingest.json"
		statusKey = "/weather-cache/state/ingest.json"
	)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_CONFIG_FILE", "/dev/null")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")

	submitted, finishPut := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(finishPut) })
	httpStatus := make(chan int, 1)
	var stalled atomic.Bool
	var mu sync.Mutex
	objects := make(map[string][]byte)
	shelf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path
		fail := func(status int, code string) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(status)
			fmt.Fprintf(w, "<Error><Code>%s</Code></Error>", code)
		}
		var body []byte
		oldReport := false
		if r.Method == http.MethodPut {
			var err error
			body, err = io.ReadAll(r.Body)
			if err != nil {
				fail(http.StatusBadRequest, "IncompleteBody")
				return
			}
			if key == statusKey {
				var report storage.IngestStatus
				if err := json.Unmarshal(body, &report); err != nil {
					fail(http.StatusBadRequest, "MalformedJSON")
					return
				}
				oldReport = report.FailuresTotal == 1 && stalled.CompareAndSwap(false, true)
				if oldReport {
					close(submitted)
					// Cancellation by the client cannot recall these bytes.
					// Test the condition when the bucket actually applies them.
					<-finishPut
				}
			}
		}

		mu.Lock()
		defer mu.Unlock()
		raw, found := objects[key]
		tag := func(raw []byte) string { return fmt.Sprintf(`"%x"`, md5.Sum(raw)) }
		if match := r.Header.Get("If-Match"); match != "" && (!found || match != tag(raw)) ||
			r.Header.Get("If-None-Match") == "*" && found {
			fail(http.StatusPreconditionFailed, "PreconditionFailed")
			if oldReport {
				httpStatus <- http.StatusPreconditionFailed
			}
			return
		}
		switch r.Method {
		case http.MethodHead: // the bucket exists
		case http.MethodGet:
			if r.URL.Query().Get("list-type") == "2" {
				w.Header().Set("Content-Type", "application/xml")
				fmt.Fprint(w, "<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>")
				return
			}
			if !found {
				fail(http.StatusNotFound, "NoSuchKey")
				return
			}
			w.Header().Set("ETag", tag(raw))
			w.Write(raw)
		case http.MethodPut:
			objects[key] = body
			w.Header().Set("ETag", tag(body))
			if oldReport {
				httpStatus <- http.StatusOK
			}
		case http.MethodDelete:
			delete(objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			fail(http.StatusMethodNotAllowed, "MethodNotAllowed")
		}
	}))
	defer shelf.Close()
	defer resume()

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "provider rejected the listing", http.StatusBadRequest)
	}))
	defer api.Close()

	cfg := storage.S3Config{Bucket: "weather-cache", Region: "us-east-1", Endpoint: shelf.URL,
		PathStyle: true, LeaseTTL: 3 * time.Second}
	store, err := storage.OpenS3(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.LeaseTTL = time.Minute
	next, err := storage.OpenS3(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	var loopErr error
	go func() {
		defer close(done)
		loopErr = ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: &opendata.Client{BaseURL: api.URL, APIKey: "test"},
			PollInterval: time.Hour,
		})
	}()
	defer func() { cancel(); resume(); <-done }()
	select {
	case <-submitted:
	case <-done:
		t.Fatalf("the old ingest returned before submitting its report: %v", loopErr)
	case <-ctx.Done():
		t.Fatal("the old ingest did not submit its report")
	}

	// Move the stored deadline back rather than waiting out the TTL. The
	// report above is still in flight when the next acquisition claims it.
	mu.Lock()
	objects[claimKey] = []byte(`{"holder":"expired","until":"2000-01-01T00:00:00Z"}`)
	mu.Unlock()
	winner, err := next.Lease(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer winner.Release()
	want := storage.IngestStatus{FailuresTotal: 42, LastFailure: "reported by the new holder"}
	if err := winner.RecordIngest(want); err != nil {
		t.Fatal(err)
	}
	resume()
	select {
	case status := <-httpStatus:
		if status != http.StatusPreconditionFailed {
			t.Errorf("the submitted PUT got HTTP %d after takeover, want 412", status)
		}
	case <-ctx.Done():
		t.Fatal("the bucket did not answer the old PUT")
	}
	select {
	case <-done:
		if !errors.Is(loopErr, storage.ErrLeaseHeld) || !strings.Contains(loopErr.Error(), "ingest") {
			t.Errorf("the old ingest returned %v, want the ingest lease loss", loopErr)
		}
	case <-ctx.Done():
		t.Fatal("the old ingest kept running after takeover")
	}
	if got, seen, err := next.IngestStatus(ctx); err != nil || !seen || !equalStatus(got, want) {
		t.Errorf("the new holder's status did not survive: got %+v, present %t, err %v", got, seen, err)
	}
}

// waitForDigest polls the store until it names a snapshot other than was.
func waitForDigest(t *testing.T, root, want string) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		now := digestOfStore(t, root)
		if now == want && now != "" {
			return now
		}
		if time.Now().After(deadline) {
			return now
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func digestOfStore(t *testing.T, root string) string {
	t.Helper()
	manifest, _, err := openStore(t, root).Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		return ""
	}
	return manifest.Snapshot.SHA256
}

// --- a KNMI Open Data stand-in, shaped like the real endpoints ---

type openDataFake struct {
	t      *testing.T
	server *httptest.Server
	mu     sync.Mutex
	files  map[string]fakeListedFile // by dataset@version/name
	key    string
	broken string
}

type fakeListedFile struct {
	name         string
	body         []byte
	created      time.Time
	lastModified time.Time
}

func newOpenDataFake(t *testing.T, key string) *openDataFake {
	t.Helper()
	fake := &openDataFake{t: t, files: map[string]fakeListedFile{}, key: key}
	// The committed fixtures come with the provider records KNMI published
	// for them, and the pairing rules in internal/provider/knmi read those
	// records as provenance — a stand-in that invented its own would be
	// refused for good reasons, testing nothing.
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "knmi", "domain-mask-revisions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var revisions map[string]struct {
		Size         int64     `json:"size"`
		Created      time.Time `json:"created"`
		LastModified time.Time `json:"lastModified"`
	}
	if err := json.Unmarshal(raw, &revisions); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{"RAD_NL25_RAC_FM_202602150000.h5", "radar_forecast/2.0"},
		{"RAD_NL25_RAC_RT_202602150000.h5", "nl_rdr_data_rtcor_5m/1.0"}} {
		body, err := os.ReadFile(fixture(t, pair[0]))
		if err != nil {
			t.Fatal(err)
		}
		record := revisions[pair[0]]
		fake.files[pair[1]+"/"+pair[0]] = fakeListedFile{
			name: pair[0], body: body, created: record.Created, lastModified: record.LastModified,
		}
	}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(fake.server.Close)
	return fake
}

func (fake *openDataFake) breakWith(body string) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.broken = body
}

func (fake *openDataFake) serve(w http.ResponseWriter, r *http.Request) {
	fake.t.Helper()
	if strings.HasPrefix(r.URL.Path, "/signed/") {
		if got := r.Header.Get("Authorization"); got != "" {
			fake.t.Errorf("a signed download carried an Authorization header: %q", got)
		}
		name := strings.TrimPrefix(r.URL.Path, "/signed/")
		for key, file := range fake.files {
			if strings.HasSuffix(key, "/"+name) {
				w.Write(file.body)
				return
			}
		}
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Authorization") != fake.key {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	fake.mu.Lock()
	broken := fake.broken
	fake.mu.Unlock()
	if broken != "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, broken)
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/url"):
		stripped := strings.TrimSuffix(r.URL.Path, "/url")
		name := stripped[strings.LastIndex(stripped, "/")+1:]
		for key, file := range fake.files {
			if strings.HasSuffix(key, "/"+name) {
				fmt.Fprintf(w, `{"contentType":"application/x-hdf5","size":"%d","temporaryDownloadUrl":"%s/signed/%s?signature=knmi-test-token"}`,
					len(file.body), fake.server.URL, name)
				return
			}
		}
		http.NotFound(w, r)
	case strings.HasSuffix(r.URL.Path, "/files"):
		path := strings.TrimPrefix(r.URL.Path, "/open-data/v1/datasets/")
		cut := strings.Index(path, "/versions/")
		dataset, version := path[:cut], path[cut+len("/versions/"):]
		version = strings.TrimSuffix(version, "/files")
		query := r.URL.Query()
		var kept []fakeListedFile
		for key, file := range fake.files {
			if !strings.HasPrefix(key, dataset+"/"+version+"/") {
				continue
			}
			if begin := query.Get("begin"); begin != "" && file.name < begin {
				continue
			}
			if end := query.Get("end"); end != "" && file.name > end {
				continue
			}
			kept = append(kept, file)
		}
		for i := range kept {
			for j := i + 1; j < len(kept); j++ {
				desc := query.Get("sorting") == "desc"
				if (kept[i].name < kept[j].name) == desc {
					kept[i], kept[j] = kept[j], kept[i]
				}
			}
		}
		if limit := query.Get("maxKeys"); limit != "" {
			var max int
			if _, err := fmt.Sscanf(limit, "%d", &max); err == nil && max >= 0 && len(kept) > max {
				kept = kept[:max]
			}
		}
		parts := make([]string, 0, len(kept))
		for _, file := range kept {
			parts = append(parts, fmt.Sprintf(`{"filename":%q,"size":%d,"created":%q,"lastModified":%q}`,
				file.name, len(file.body),
				file.created.Format(time.RFC3339), file.lastModified.Format(time.RFC3339)))
		}
		w.Write([]byte(`{"isTruncated":false,"resultCount":` + fmt.Sprint(len(kept)) +
			`,"maxResults":` + fmt.Sprint(len(kept)) + `,"startAfterFilename":"","nextPageToken":"","files":[` +
			strings.Join(parts, ",") + `]}`))
	default:
		http.NotFound(w, r)
	}
}

// equalStatus compares two reports, which are not comparable with == because a
// product's page of one is a map.
func equalStatus(got, want storage.IngestStatus) bool {
	return reflect.DeepEqual(got, want)
}

// TestTheProductFlagNamesEachFeedOnce: `--product` exists so an operator can run a
// cache with one feed, and naming the same product twice is a typo with a cost: two
// feeds for one product would ask the provider the same listing twice per round and
// spend the polling allowance of a product that has no second feed to spend it on.
func TestTheProductFlagNamesEachFeedOnce(t *testing.T) {
	both, err := (&ingestCmd{}).feeds()
	if err != nil {
		t.Fatalf("no --product flag names every feed this cache ingests: %v", err)
	}
	if len(both) != len(snapshot.Products) {
		t.Errorf("the default feeds are %d, want one per product", len(both))
	}

	for _, test := range []struct {
		name   string
		args   []string
		wanted []string
		fails  string
	}{
		{
			name:   "one product",
			args:   []string{"longer-range"},
			wanted: []string{"longer-range"},
		},
		{
			name:   "both in either order",
			args:   []string{"longer-range", "nowcast"},
			wanted: []string{"longer-range", "nowcast"},
		},
		{
			name:  "one product twice",
			args:  []string{"nowcast", "nowcast"},
			fails: "named twice",
		},
		{
			name:  "a product this cache does not ingest",
			args:  []string{"nowcast-annual"},
			fails: "not a product this cache ingests",
		},
	} {
		sources, err := (&ingestCmd{Products: test.args}).feeds()
		if test.fails != "" {
			switch {
			case err == nil:
				t.Errorf("%s: accepted %v, want the refusal to say %q", test.name, keys(sources), test.fails)
			case !strings.Contains(err.Error(), test.fails):
				t.Errorf("%s: refused with %q, want %q", test.name, err, test.fails)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", test.name, err)
			continue
		}
		if got := keys(sources); strings.Join(got, ",") != strings.Join(test.wanted, ",") {
			t.Errorf("%s: the feeds are %v, want %v", test.name, got, test.wanted)
		}
	}
}

func keys(sources []ingest.Source) []string {
	named := make([]string, len(sources))
	for index, source := range sources {
		named[index] = source.Product.Key
	}
	return named
}
