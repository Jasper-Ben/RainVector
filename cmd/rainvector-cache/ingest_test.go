// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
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
	if !strings.Contains(stdout.String(), "ingesting into "+root) {
		t.Errorf("the command never said what it started doing: %q", stdout.String())
	}

	// An outage after the first publication must be survived, said, and —
	// because this process is the only one that knows it happened — written
	// into the store for /metrics to read. With notifications off the next
	// chance to notice is the next fallback poll.
	fake.breakWith(`{"message":"gone: X-Amz-Credential=fake-open-data-key"}`)
	deadline := time.Now().Add(30 * time.Second)
	for {
		status, _, err := openStore(t, root).IngestStatus()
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
	manifest, _, err := openStore(t, root).Manifest("knmi", "nl")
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
