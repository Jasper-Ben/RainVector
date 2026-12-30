// SPDX-License-Identifier: MIT

package ingest_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
	"github.com/Jasper-Ben/RainVector/internal/server/ingest"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

func mustTime(t testing.TB, text string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		t.Fatal(err)
	}
	return at.UTC()
}

// A controlled KNMI: two datasets, mutable records, counted downloads, and a
// record read that can be made to change the moment a file is fetched. Nothing
// in these tests speaks to the network; the provider is exactly as KNMI-shaped
// as the interface the ingestion loop is written against.
type fakeKNMI struct {
	mu        sync.Mutex
	datasets  map[string]map[string]*fakeFile
	downloads map[string]int
	lists     int
	// listsBy counts answered listings per dataset, which is how a test states
	// a promise about one feed's cadence without counting the other feed's
	// questions against it.
	listsBy  map[string]int
	attempts int // listing calls, honoured or refused: what a round did
	refusals int // listing calls that answered an outage
	// failNow makes every API call answer a server error, an outage.
	failNow bool
	// stranded names files whose listing record answers while their bytes do not,
	// which is a provider half-delivering one dataset.
	stranded map[string]bool
	// busyFiles names files whose bytes answer with the service being busy, and how
	// long they advise waiting; a zero advice says nothing about when to return.
	busyFiles map[string]time.Duration
}

type fakeFile struct {
	body         []byte
	created      time.Time
	lastModified time.Time
}

func newFakeKNMI() *fakeKNMI {
	return &fakeKNMI{
		datasets: map[string]map[string]*fakeFile{
			"radar_forecast@2.0":       {},
			"nl_rdr_data_rtcor_5m@1.0": {},
		},
		downloads: map[string]int{},
	}
}

func datasetID(dataset, version string) string { return dataset + "@" + version }

func (f *fakeKNMI) set(dataset, version, name string, file *fakeFile) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// A test naming a dataset the shelf does not hold yet is describing a
	// provider with another dataset on it, which is what a second product is.
	if f.datasets[datasetID(dataset, version)] == nil {
		f.datasets[datasetID(dataset, version)] = map[string]*fakeFile{}
	}
	f.datasets[datasetID(dataset, version)][name] = file
}

func (f *fakeKNMI) downloadTotal() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := 0
	for _, n := range f.downloads {
		total += n
	}
	return total
}

// waitLists parks the test until the loop has earned n successful listings.
func (f *fakeKNMI) waitLists(n int, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for {
		f.mu.Lock()
		got := f.lists
		f.mu.Unlock()
		if got >= n {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitAttempts is the same promise about rounds that were refused: a failing
// listing never reaches the counter that successful ones earn, so a test
// watching an outage counts attempts, not successes.
func (f *fakeKNMI) waitAttempts(n int, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for {
		f.mu.Lock()
		got := f.attempts
		f.mu.Unlock()
		if got >= n {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitRefusals counts the rounds that met the outage, not merely attempted
// one: an outage test that waited on attempts alone could pass on the
// round that ran before the provider ever went down.
func (f *fakeKNMI) waitRefusals(n int, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for {
		f.mu.Lock()
		got := f.refusals
		f.mu.Unlock()
		if got >= n {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// unreachable makes one file's bytes refuse to arrive while its record still
// answers, so a test can strand one product without silencing its listing.
func (f *fakeKNMI) unreachable(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.stranded == nil {
		f.stranded = map[string]bool{}
	}
	f.stranded[name] = true
}

// busy makes one file answer with the KNMI service saying it is busy, which is a
// `BusyError`: with an advice it is a gateway-wide instruction to wait, and without
// one it is a server error that says nothing about when to come back.
func (f *fakeKNMI) busy(name string, retryAfter time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.busyFiles == nil {
		f.busyFiles = map[string]time.Duration{}
	}
	f.busyFiles[name] = retryAfter
}

func (f *fakeKNMI) downloadCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.downloads[name]
}

// listCount is how many listings the loop has asked for, answered or refused.
func (f *fakeKNMI) listCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists
}

// listCountFor is how many answered listings one dataset has had.
func (f *fakeKNMI) listCountFor(dataset string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listsBy[dataset]
}

func (f *fakeKNMI) ListNewest(ctx context.Context, dataset, version, prefix string, limit int) ([]opendata.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	if f.failNow {
		f.refusals++
		return nil, fmt.Errorf("KNMI listed nothing (HTTP 503)")
	}
	f.lists++
	if f.listsBy == nil {
		f.listsBy = map[string]int{}
	}
	f.listsBy[dataset]++
	var files []opendata.File
	for name, file := range f.datasets[datasetID(dataset, version)] {
		if prefix != "" && len(name) >= len(prefix) && name[:len(prefix)] != prefix {
			continue
		}
		files = append(files, opendata.File{
			Name: name, Size: int64(len(file.body)), Created: file.created, LastModified: file.lastModified,
		})
	}
	// Provider order: newest name first, like KNMI's filename sort.
	sortByDate(files)
	if len(files) > limit {
		files = files[:limit]
	}
	return files, nil
}

func sortByDate(files []opendata.File) {
	for i := 1; i < len(files); i++ {
		for j := i; j > 0 && files[j].Name > files[j-1].Name; j-- {
			files[j], files[j-1] = files[j-1], files[j]
		}
	}
}

func (f *fakeKNMI) Lookup(ctx context.Context, dataset, version, name string) (opendata.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNow {
		return opendata.File{}, fmt.Errorf("KNMI refused the lookup of %s (HTTP 503)", name)
	}
	file, ok := f.datasets[datasetID(dataset, version)][name]
	if !ok {
		return opendata.File{}, &opendata.NotFoundError{Name: name}
	}
	return opendata.File{
		Name: name, Size: int64(len(file.body)), Created: file.created, LastModified: file.lastModified,
	}, nil
}

func (f *fakeKNMI) Download(ctx context.Context, dataset, version, name string) ([]byte, error) {
	f.mu.Lock()
	if f.failNow {
		f.mu.Unlock()
		return nil, fmt.Errorf("KNMI's download of %s failed (HTTP 503)", name)
	}
	if wait, ok := f.busyFiles[name]; ok {
		f.mu.Unlock()
		return nil, &opendata.BusyError{RetryAfter: wait}
	}
	if f.stranded[name] {
		f.mu.Unlock()
		return nil, &opendata.NotFoundError{Name: name}
	}
	file, ok := f.datasets[datasetID(dataset, version)][name]
	if !ok {
		f.mu.Unlock()
		return nil, &opendata.NotFoundError{Name: name}
	}
	body := append([]byte(nil), file.body...)
	f.downloads[name]++
	f.mu.Unlock()
	return body, nil
}

// channelSource is a Subscriber the test feeds by hand.
type channelSource struct {
	streams chan chan<- ingest.Event
	mu      sync.Mutex
	current chan<- ingest.Event
}

func newChannelSource(buffer int) *channelSource {
	return &channelSource{streams: make(chan chan<- ingest.Event, buffer)}
}

func (c *channelSource) Subscribe(ctx context.Context) (<-chan ingest.Event, error) {
	out := make(chan ingest.Event, 16)
	c.streams <- out
	c.mu.Lock()
	c.current = out
	c.mu.Unlock()
	return out, nil
}

// publish pushes an event to the current stream, waiting for it to exist.
func (c *channelSource) publish(event ingest.Event) {
	c.mu.Lock()
	stream := c.current
	c.mu.Unlock()
	if stream == nil {
		stream = <-c.streams
	}
	stream <- event
}

var _ ingest.Subscriber = (*channelSource)(nil)

// knmiPair returns real, attributed fixture bytes and their fixture records,
// at a caller-chosen five-minute reference time derived from the files' own
// provenance rather than invented.
type pair struct {
	forecast, accumulation []byte
	forecastName, maskName string
	reference              time.Time
	forecastFile           *fakeFile
	maskFile               *fakeFile
}

func fixturePair(t testing.TB, reference time.Time) *pair {
	t.Helper()
	// The pair is the attributed fixture that this very reference names
	// (testdata/knmi/PROVENANCE.md): a file's content declares its own
	// minutes, and ingestion checks that claim, so a test may not ship one
	// file's bytes under another file's name and call it a later forecast.
	stamp := reference.UTC().Format("200601021504")
	forecast, err := os.ReadFile("../../../testdata/knmi/RAD_NL25_RAC_FM_" + stamp + ".h5")
	if err != nil {
		t.Fatal(err)
	}
	accumulation, err := os.ReadFile("../../../testdata/knmi/RAD_NL25_RAC_RT_" + stamp + ".h5")
	if err != nil {
		t.Fatal(err)
	}
	created := reference.Add(2 * time.Minute)
	return &pair{
		forecast:     forecast,
		accumulation: accumulation,
		forecastName: "RAD_NL25_RAC_FM_" + stamp + ".h5",
		maskName:     "RAD_NL25_RAC_RT_" + stamp + ".h5",
		reference:    reference.UTC(),
		forecastFile: &fakeFile{body: forecast, created: created, lastModified: created},
		maskFile:     &fakeFile{body: accumulation, created: reference.Add(90 * time.Second), lastModified: reference.Add(90 * time.Second)},
	}
}

func digestOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func openStore(t *testing.T, root string) *storage.Store {
	t.Helper()
	store, err := storage.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// currentDigest reads what the store serves for knmi/nl right now, or "".
func currentDigest(t *testing.T, store *storage.Store) string {
	t.Helper()
	manifest, _, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		return ""
	}
	return manifest.Snapshot.SHA256
}

// waitFor polls until read reports something different from was or the clock
// runs out, and fails the test when it does.
func waitFor(t *testing.T, was string, read func() string) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		now := read()
		if now != "" && now != was {
			return now
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %q after waiting", now)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestAnEventPublishesTheForecastItNames is the whole promise of notification-
// driven ingestion in one sentence: the provider says a file exists, the cache
// fetches it, and the store's manifest moves to it. Everything else in this
// package is what happens when that sentence goes wrong.
func TestAnEventPublishesTheForecastItNames(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	reference := mustTime(t, "2026-12-13T06:00:00Z")
	p := fixturePair(t, reference)
	fake.set("radar_forecast", "2.0", p.forecastName, p.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", p.maskName, p.maskFile)
	source := newChannelSource(4)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: fake, Subscriber: source,
		})
	}()

	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: p.forecastName})
	got := waitFor(t, "", func() string { return currentDigest(t, store) })
	if got != digestOfPayloadOf(t, p) {
		t.Errorf("the published payload is %s, want the forecast the event named", got)
	}
	manifest, _, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}
	if !manifest.Snapshot.UpdatedFrom.Equal(reference) {
		t.Errorf("reference time %s, want %s", manifest.Snapshot.UpdatedFrom, reference)
	}
	if fake.downloadCount(p.forecastName) != 1 || fake.downloadCount(p.maskName) != 1 {
		t.Errorf("the pair was fetched %d and %d times, want each once",
			fake.downloadCount(p.forecastName), fake.downloadCount(p.maskName))
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// digestOfPayloadOf encodes the fixture pair the way ingestion itself would,
// independently of this package, so the assertion is about the bytes and not
// about whichever payload the run happened to make.
func digestOfPayloadOf(t *testing.T, p *pair) string {
	t.Helper()
	dir := t.TempDir()
	forecastPath := filepath.Join(dir, p.forecastName)
	maskPath := filepath.Join(dir, p.maskName)
	if err := os.WriteFile(forecastPath, p.forecast, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(maskPath, p.accumulation, 0o600); err != nil {
		t.Fatal(err)
	}
	product, err := knmi.Open(forecastPath)
	if err != nil {
		t.Fatal(err)
	}
	observation, err := knmi.Open(maskPath)
	if err != nil {
		t.Fatal(err)
	}
	masked, err := product.WithDomainMask(observation,
		knmi.FileRevision{Size: int64(len(p.forecast)), Created: p.forecastFile.created, LastModified: p.forecastFile.lastModified},
		knmi.FileRevision{Size: int64(len(p.accumulation)), Created: p.maskFile.created, LastModified: p.maskFile.lastModified})
	if err != nil {
		t.Fatal(err)
	}
	forecast, err := snapshot.KNMI(product, masked)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := snapshot.Encode(forecast)
	if err != nil {
		t.Fatal(err)
	}
	return digestOf(raw)
}

// TestStartupReconcilesFilesPublishedWhileTheCacheWasDown: restart is just a
// disconnect that also lost the process, so the same reconciliation that
// heals missed notifications heals the restart — the newest file the provider
// lists must be found without a single event arriving.
func TestStartupReconcilesFilesPublishedWhileTheCacheWasDown(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	reference := mustTime(t, "2026-12-13T06:00:00Z")
	p := fixturePair(t, reference)
	fake.set("radar_forecast", "2.0", p.forecastName, p.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", p.maskName, p.maskFile)
	source := newChannelSource(1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{Store: store, Provider: fake, Subscriber: source})
	}()

	got := waitFor(t, "", func() string { return currentDigest(t, store) })
	if want := digestOfPayloadOf(t, p); got != want {
		t.Errorf("reconciled payload %s, want %s", got, want)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// TestDuplicateEventsFetchTheForecastOnce: notifications promise at-least-once
// delivery, which is another way of saying duplicates. Deduplication is not a
// performance feature here: the fetch is what costs quota, and the publish is
// what a client would see churn from.
func TestDuplicateEventsFetchTheForecastOnce(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	reference := mustTime(t, "2026-12-13T06:00:00Z")
	p := fixturePair(t, reference)
	fake.set("radar_forecast", "2.0", p.forecastName, p.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", p.maskName, p.maskFile)
	source := newChannelSource(8)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{Store: store, Provider: fake, Subscriber: source})
	}()

	for range 4 {
		source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: p.forecastName})
	}
	got := waitFor(t, "", func() string { return currentDigest(t, store) })
	if want := digestOfPayloadOf(t, p); got != want {
		t.Fatalf("payload %s, want %s", got, want)
	}
	// Four events, one publication, one pair fetched. The reconciliations the
	// extra events cause must stop at the listing, not at the download.
	if n := fake.downloadCount(p.forecastName); n != 1 {
		t.Errorf("the forecast was downloaded %d times, want once across duplicate events", n)
	}
	if n := fake.downloadCount(p.maskName); n != 1 {
		t.Errorf("the accumulation was downloaded %d times, want once across duplicate events", n)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// TestALateEventCannotMoveTheCacheBackwards is story 51 seen from the side of
// ingestion: a notification about an older file arrives after a newer one has
// been published. The listing already puts the newer file in front, the store
// would refuse the older one anyway, and the download for it must not even
// happen.
func TestALateEventCannotMoveTheCacheBackwards(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	newer := fixturePair(t, mustTime(t, "2026-12-13T06:00:00Z"))
	fake.set("radar_forecast", "2.0", newer.forecastName, newer.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", newer.maskName, newer.maskFile)
	source := newChannelSource(4)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{Store: store, Provider: fake, Subscriber: source})
	}()
	waitFor(t, "", func() string { return currentDigest(t, store) })

	// The late one: five minutes older, sound, and irrelevant now.
	later := fixturePair(t, mustTime(t, "2026-02-15T00:00:00Z"))
	fake.set("radar_forecast", "2.0", later.forecastName, later.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", later.maskName, later.maskFile)
	before := currentDigest(t, store)
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: later.forecastName})
	// Give the reconciliation its listing round trip, then look away.
	fake.waitLists(2, 2*time.Second)
	if got := currentDigest(t, store); got != before {
		t.Errorf("a late event moved the cache from %s to %s", short(got), short(before))
	}
	if n := fake.downloadCount(later.forecastName); n != 0 {
		t.Errorf("the late forecast was downloaded %d times, want not at all", n)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// TestTheProviderIsAskedWhenItCorrectsAPublishedFile settles the ambiguous
// ordering #11 names: the same minutes, an event saying something changed,
// and a cache that cannot tell correction from noise from the message alone.
// The listing's record against the manifest's says whether to fetch, and a
// moved record — a correction — installs as a new snapshot of the same
// reference time.
func TestTheProviderIsAskedWhenItCorrectsAPublishedFile(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	reference := mustTime(t, "2026-12-13T06:00:00Z")
	p := fixturePair(t, reference)
	fake.set("radar_forecast", "2.0", p.forecastName, p.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", p.maskName, p.maskFile)
	source := newChannelSource(4)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{Store: store, Provider: fake, Subscriber: source})
	}()
	first := waitFor(t, "", func() string { return currentDigest(t, store) })

	// The same event twice with nothing changed: the provider is asked (a
	// listing), and the answer "unchanged" costs no download.
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: p.forecastName})
	fake.waitLists(2, 2*time.Second)
	if n := fake.downloadCount(p.forecastName); n != 1 {
		t.Fatalf("an unchanged listing re-downloaded the forecast (%d fetches)", n)
	}
	if got := currentDigest(t, store); got != first {
		t.Fatalf("an unchanged listing moved the cache to %s", short(got))
	}

	// Now the correction: the product is re-issued under the same names —
	// both files rewritten, as a corrected composite product and its
	// accumulation are. The event cannot say whether that is noise or news;
	// the listing's moved records can, and the corrected pair must reach
	// clients as a new snapshot naming the same reference time. (A rewrite
	// of the accumulation alone is refused outright — see
	// TestAMaskCorrectedBesideAnUnchangedForecastIsRefused in the provider
	// package — and the loop surfaces that refusal, not a publish.)
	fake.mu.Lock()
	fake.datasets["nl_rdr_data_rtcor_5m@1.0"][p.maskName].lastModified = p.maskFile.lastModified.Add(45 * time.Minute)
	fake.datasets["radar_forecast@2.0"][p.forecastName].lastModified = p.forecastFile.lastModified.Add(45 * time.Minute)
	fake.mu.Unlock()
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: p.forecastName})
	second := waitFor(t, first, func() string { return currentDigest(t, store) })
	if second == first {
		t.Fatal("the correction did not become a new snapshot")
	}
	manifest, _, err := store.Manifest(t.Context(), "knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}
	if !manifest.Snapshot.UpdatedFrom.Equal(reference) {
		t.Errorf("the correction moved the reference time to %s", manifest.Snapshot.UpdatedFrom)
	}
	if manifest.Snapshot.Replaces.IsZero() {
		t.Error("the correction does not name the publication it supersedes")
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// TestAnUpstreamOutageKeepsTheLastGoodForecast is story 50 and story 55's
// first half at once: when the provider cannot answer, the cache keeps
// answering with what it has, and a later round that can answer catches up.
func TestAnUpstreamOutageKeepsTheLastGoodForecast(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	first := fixturePair(t, mustTime(t, "2026-02-15T00:00:00Z"))
	fake.set("radar_forecast", "2.0", first.forecastName, first.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", first.maskName, first.maskFile)
	source := newChannelSource(4)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{Store: store, Provider: fake, Subscriber: source})
	}()
	published := waitFor(t, "", func() string { return currentDigest(t, store) })

	// The provider goes down; a newer file is published into the hole.
	fake.mu.Lock()
	fake.failNow = true
	fake.mu.Unlock()
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: "RAD_NL25_RAC_FM_202610151200.h5"})
	if !fake.waitRefusals(1, 2*time.Second) {
		cancel()
		t.Fatal("the outage round never met the failing provider")
	}
	if got := currentDigest(t, store); got != published {
		t.Fatalf("an outage changed the cache to %s", short(got))
	}

	// The provider returns; the next listing finds the missed file.
	second := fixturePair(t, mustTime(t, "2026-10-15T12:00:00Z"))
	fake.mu.Lock()
	fake.failNow = false
	fake.mu.Unlock()
	fake.set("radar_forecast", "2.0", second.forecastName, second.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", second.maskName, second.maskFile)
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: second.forecastName})
	got := waitFor(t, published, func() string { return currentDigest(t, store) })
	if want := digestOfPayloadOf(t, second); got != want {
		t.Errorf("after the outage the cache serves %s, want %s", short(got), short(want))
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// TestAFailedFetchLeavesThePreviousForecastReadable: a file the provider
// lists but whose bytes cannot become a payload must leave the store exactly
// as it was — and must not wedge the loop against the same file forever.
func TestAFailedFetchLeavesThePreviousForecastReadable(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	good := fixturePair(t, mustTime(t, "2026-02-15T00:00:00Z"))
	fake.set("radar_forecast", "2.0", good.forecastName, good.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", good.maskName, good.maskFile)
	source := newChannelSource(4)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{Store: store, Provider: fake, Subscriber: source})
	}()
	goodDigest := waitFor(t, "", func() string { return currentDigest(t, store) })

	// A newer file whose forecast is not a forecast.
	bad := fixturePair(t, mustTime(t, "2026-10-15T12:00:00Z"))
	bad.forecastFile = &fakeFile{body: []byte("this is not HDF5"),
		created:      good.forecastFile.created.Add(5 * time.Minute),
		lastModified: good.forecastFile.created.Add(5 * time.Minute)}
	fake.set("radar_forecast", "2.0", bad.forecastName, bad.forecastFile)
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: bad.forecastName})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fake.downloadCount(bad.forecastName) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := currentDigest(t, store); got != goodDigest {
		t.Fatalf("a malformed file reached the store: %s", short(got))
	}
	// And the loop is still working: the next sound file gets through.
	next := fixturePair(t, mustTime(t, "2026-12-13T06:00:00Z"))
	fake.set("radar_forecast", "2.0", next.forecastName, next.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", next.maskName, next.maskFile)
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: next.forecastName})
	got := waitFor(t, goodDigest, func() string { return currentDigest(t, store) })
	if want := digestOfPayloadOf(t, next); got != want {
		t.Errorf("after a refused file the cache serves %s, want %s", short(got), short(want))
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// TestReconnectReconcilesNotificationsItMissed: the broker forgets what it
// was not asked to keep. The stream dying is the only notice of a gap, and
// reconciliation on reconnect is what closes it.
func TestReconnectReconcilesNotificationsItMissed(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	first := fixturePair(t, mustTime(t, "2026-02-15T00:00:00Z"))
	fake.set("radar_forecast", "2.0", first.forecastName, first.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", first.maskName, first.maskFile)

	// A subscriber whose first stream closes on command; the second opens
	// after the gap, having delivered nothing from it.
	source := &breakableSource{streams: make(chan chan<- ingest.Event, 4), broken: make(chan struct{})}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{Store: store, Provider: fake, Subscriber: source})
	}()
	published := waitFor(t, "", func() string { return currentDigest(t, store) })

	// A file published while the stream is alive but unannounced, then the
	// stream dies before any event arrives.
	missed := fixturePair(t, mustTime(t, "2026-10-15T12:00:00Z"))
	fake.set("radar_forecast", "2.0", missed.forecastName, missed.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", missed.maskName, missed.maskFile)
	source.breakNow()

	got := waitFor(t, published, func() string { return currentDigest(t, store) })
	if want := digestOfPayloadOf(t, missed); got != want {
		t.Errorf("the reconnect reconciled to %s, want %s", short(got), short(want))
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// breakableSource hands out a first stream that closes on command and a
// second one that just works.
type breakableSource struct {
	streams chan chan<- ingest.Event
	broken  chan struct{}
	first   chan ingest.Event
}

func (s *breakableSource) Subscribe(ctx context.Context) (<-chan ingest.Event, error) {
	out := make(chan ingest.Event, 4)
	s.streams <- out
	if s.first == nil {
		s.first = out
		go func() {
			<-s.broken
			close(out)
		}()
	}
	return out, nil
}

func (s *breakableSource) breakNow() { close(s.broken) }

func short(digest string) string {
	if len(digest) > 12 {
		return digest[:12]
	}
	return digest
}

// TestFallbackPollingIsBoundedWhenNothingArrives: fair use says a cache that
// hears nothing should poll less, not more, and never more often than its
// starting interval nor later than its cap, however long the silence lasts.
// The clock here is held in the test's hand, so the claim is about the
// spacing the loop asks for, observed over a simulated long night.
func TestFallbackPollingIsBoundedWhenNothingArrives(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	first := fixturePair(t, mustTime(t, "2026-02-15T00:00:00Z"))
	fake.set("radar_forecast", "2.0", first.forecastName, first.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", first.maskName, first.maskFile)
	clock := newHandClock()
	source := newChannelSource(1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: fake, Subscriber: source,
			PollInterval: time.Minute, MaxPollInterval: 8 * time.Minute,
			After: clock.After, TestPace: true,
		})
	}()
	waitFor(t, "", func() string { return currentDigest(t, store) })

	wanted := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 8 * time.Minute}
	for i, want := range wanted {
		got := clock.nextRequest(5 * time.Second)
		for got < 2*time.Millisecond {
			got = clock.nextRequest(5 * time.Second) // the settle window's ask, not a poll's
		}
		if got < time.Duration(float64(want)*0.8) || got > time.Duration(float64(want)*1.2) {
			t.Errorf("poll %d asked to wait %s, want about %s", i+1, got, want)
		}
		clock.fire()
		time.Sleep(50 * time.Millisecond) // let the round happen
	}

	// News resets the curve: a poll that finds a file earns the short
	// interval back, because the provider has demonstrably woken up. The
	// wait already armed before the news joins the long ones — it is the
	// round that will discover the file. (TestPace lifts the five-minute
	// fair-use floor here; against the live feed none of these curves
	// would start under it, which is TestScheduledPollingNeverOutrunsTheFeedInterval's
	// claim.)
	for got := clock.nextRequest(5 * time.Second); got < 2*time.Millisecond; {
		got = clock.nextRequest(5 * time.Second) // the settle window's ask, if any is still queued
	}
	fresher := fixturePair(t, mustTime(t, "2026-10-15T12:00:00Z"))
	fake.set("radar_forecast", "2.0", fresher.forecastName, fresher.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", fresher.maskName, fresher.maskFile)
	published := currentDigest(t, store)
	clock.fire() // the pending long poll, which now finds the newer file
	got := clock.nextRequest(5 * time.Second)
	for got < 2*time.Millisecond {
		got = clock.nextRequest(5 * time.Second)
	}
	if got > time.Duration(float64(time.Minute)*1.2) {
		t.Errorf("after finding news the loop waits %s, want back to about a minute", got)
	}
	if waitFor(t, published, func() string { return currentDigest(t, store) }) == "" {
		t.Fatal("the catching-up poll did not publish")
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// handClock answers After with a duration the test watches, and fires the
// waiting round only when the test says so.
type handClock struct {
	mu       sync.Mutex
	requests chan time.Duration
	release  chan struct{}
}

func newHandClock() *handClock {
	return &handClock{
		requests: make(chan time.Duration, 32),
		release:  make(chan struct{}),
	}
}

func (c *handClock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	go func() {
		c.mu.Lock()
		release := c.release
		c.mu.Unlock()
		c.requests <- d
		<-release
		ch <- time.Now()
	}()
	return ch
}

func (c *handClock) nextRequest(within time.Duration) time.Duration {
	select {
	case d := <-c.requests:
		return d
	case <-time.After(within):
		panic("the loop asked for no poll in the test's window")
	}
}

func (c *handClock) fire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.release)
	c.release = make(chan struct{})
}

// TestTheSecondIngestRefusesTheSameStore: one active publisher per deployment
// (DESIGN.md 4.2). The rule is enforced at the store, where the second
// publisher's own writes would be the damage, and the refusal is immediate
// and loud rather than a silent wait — two loops publishing the same store
// is a misconfiguration, and a misconfiguration that proceeds anyway is the
// bug.
func TestTheSecondIngestRefusesTheSameStore(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	p := fixturePair(t, mustTime(t, "2026-12-13T06:00:00Z"))
	fake.set("radar_forecast", "2.0", p.forecastName, p.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", p.maskName, p.maskFile)
	source := newChannelSource(2)

	firstCtx, firstStop := context.WithCancel(context.Background())
	defer firstStop()
	firstDone := make(chan error, 1)
	go func() {
		firstDone <- ingest.Run(firstCtx, &ingest.Options{
			Store: store, Provider: fake, Subscriber: source,
		})
	}()
	waitFor(t, "", func() string { return currentDigest(t, store) })

	second := make(chan error, 1)
	go func() {
		second <- ingest.Run(context.Background(), &ingest.Options{
			Store: store, Provider: newFakeKNMI(),
			PollInterval: time.Hour,
		})
	}()
	select {
	case err := <-second:
		if !errors.Is(err, storage.ErrLeaseHeld) {
			t.Fatalf("the second Run failed with %v, want ErrLeaseHeld", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second Run is publishing alongside the first")
	}
	firstStop()
	if err := <-firstDone; err != nil {
		t.Errorf("the first Run: %v", err)
	}
	// With the lease's holder gone, a successor takes over.
	thirdCtx, thirdStop := context.WithCancel(t.Context())
	defer thirdStop()
	started, third := make(chan struct{}), make(chan error, 1)
	go func() {
		third <- ingest.Run(thirdCtx, &ingest.Options{
			Store: store, Provider: newFakeKNMI(),
			PollInterval: time.Hour,
			Started:      func() { close(started) },
		})
	}()
	select {
	case <-started:
	case err := <-third:
		t.Fatalf("a successor could not take the lease from a finished holder: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("a successor did not finish acquiring the lease")
	}
	thirdStop()
	if err := <-third; err != nil {
		t.Errorf("shutting down the successor: %v", err)
	}
}

// TestTheLoopWritesItsReportIntoTheStore: the serving process and this one
// share a directory and no socket (ADR 0003), so the loop's totals have to
// live in the store for /metrics to have anything to say about ingestion.
// One publication and one failed round must survive as one and one — not as
// whatever the next process start happens to remember.
func TestTheLoopWritesItsReportIntoTheStore(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	reference := mustTime(t, "2026-12-13T06:00:00Z")
	p := fixturePair(t, reference)
	fake.set("radar_forecast", "2.0", p.forecastName, p.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", p.maskName, p.maskFile)
	source := newChannelSource(1)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: fake, Subscriber: source, PollInterval: time.Hour,
		})
	}()
	if got := waitFor(t, "", func() string { return currentDigest(t, store) }); got == "" {
		t.Fatal("the loop never published")
	}

	fake.mu.Lock()
	fake.failNow = true
	fake.mu.Unlock()
	// An event forces a reconcile that can only fail: the listing is the
	// first thing the loop asks, and it now refuses.
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: p.forecastName})
	deadline := time.Now().Add(15 * time.Second)
	for {
		status, _, err := store.IngestStatus(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if status.FailuresTotal >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the failure was never reported: %+v", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}

	status, seen, err := store.IngestStatus(t.Context())
	if err != nil || !seen {
		t.Fatalf("status: seen=%v err=%v", seen, err)
	}
	if status.PublishedTotal != 1 {
		t.Errorf("published total %d, want 1", status.PublishedTotal)
	}
	if status.LastPublished.IsZero() || status.LastFailureAt.IsZero() {
		t.Errorf("timestamps missing: %+v", status)
	}
	if status.LastFailure == "" {
		t.Error("the failure went unstated")
	}
}

// flakySource is a subscriber that refuses the first n attempts and then
// behaves like the channel source: the shape of a broker that is simply not
// up yet when the cache starts.
type flakySource struct {
	mu          sync.Mutex
	refusals    int
	reconnected bool
	inner       *channelSource
}

func (f *flakySource) Subscribe(ctx context.Context) (<-chan ingest.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refusals > 0 {
		f.refusals--
		return nil, errors.New("the broker is not listening yet")
	}
	stream, err := f.inner.Subscribe(ctx)
	if err == nil {
		f.reconnected = true
	}
	return stream, err
}

func (f *flakySource) recovered() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reconnected
}

// TestASubscriptionRefusedAtStartupIsRetried: a broker down at boot must
// cost the loop reaction speed and nothing else. There is no closed channel
// to act as the reconnect cue in this case — the stream never opened — so
// the fallback poll has to double as the reminder to ask again (#11).
func TestASubscriptionRefusedAtStartupIsRetried(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	reference := mustTime(t, "2026-02-15T00:00:00Z")
	p := fixturePair(t, reference)
	fake.set("radar_forecast", "2.0", p.forecastName, p.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", p.maskName, p.maskFile)
	source := newChannelSource(4)
	flaws := &flakySource{refusals: 2, inner: source}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: fake, Subscriber: flaws, PollInterval: 50 * time.Millisecond,
			TestPace: true,
		})
	}()
	first := waitFor(t, "", func() string { return currentDigest(t, store) })

	// The recovery is what this test is about, so it is asserted directly:
	// some poll must have re-opened the stream. Only then does a newer
	// file exist at the provider at all — a test that showed the provider
	// its new file first could reach the same digest by plain polling and
	// pass with notifications dead.
	deadline := time.Now().Add(5 * time.Second)
	for !flaws.recovered() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !flaws.recovered() {
		t.Fatal("no poll ever retried the refused subscription")
	}
	newer := fixturePair(t, mustTime(t, "2026-10-15T12:00:00Z"))
	fake.set("radar_forecast", "2.0", newer.forecastName, newer.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", newer.maskName, newer.maskFile)
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: p.forecastName})
	if got := waitFor(t, first, func() string { return currentDigest(t, store) }); got == "" {
		t.Fatal("the loop never got its notifications back")
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// dropCurrent ends the live stream, the shape of a broker dropping a
// subscription it just granted.
func (c *channelSource) dropCurrent() {
	c.mu.Lock()
	stream := c.current
	c.current = nil
	c.mu.Unlock()
	if stream != nil {
		close(stream)
	}
}

// TestADroppedStreamDoesNotHammerTheProvider: reconnect reconciliation is a
// promise, but a stream end is not news — a broker that grants subscriptions
// and drops them immediately must not turn every drop into a listing round.
// The closes here land right after the startup reconcile, so none of them
// should ask the provider anything at all (#11).
func TestADroppedStreamDoesNotHammerTheProvider(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	reference := mustTime(t, "2026-02-15T00:00:00Z")
	p := fixturePair(t, reference)
	fake.set("radar_forecast", "2.0", p.forecastName, p.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", p.maskName, p.maskFile)
	source := newChannelSource(4)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			// TestPace shortens the reconnect curve so the resubscribes
			// land inside the sleeps below; the listing promise being
			// tested is the same at any pace (#51).
			Store: store, Provider: fake, Subscriber: source, PollInterval: time.Hour,
			TestPace: true,
		})
	}()
	first := waitFor(t, "", func() string { return currentDigest(t, store) })
	// What the drops may cost is counted from here, not from the process's
	// beginning: how many listings the startup round spent is a fact about how
	// many products this cache ingests — one listing per feed whose answer rate
	// has passed — and nothing at all about restraint. The promise is about the
	// flapping: the first close legitimately reconciles (the reconnect promise),
	// and the two that follow must not each buy a listing (#51).
	before := fake.listCountFor("radar_forecast")
	for range 3 {
		source.dropCurrent()
		time.Sleep(100 * time.Millisecond) // let the loop resubscribe (and, if it errs, reconcile)
	}
	time.Sleep(300 * time.Millisecond) // let a listing the drops bought arrive
	if spent := fake.listCountFor("radar_forecast") - before; spent > 1 {
		cancel()
		t.Fatalf("the dropped streams bought %d listing rounds, want at most the one the reconnect promises", spent)
	}

	// Flapping cost restraint, not deafness: the resubscribed stream is
	// live, so the next announcement still lands immediately.
	later := fixturePair(t, mustTime(t, "2026-12-13T06:00:00Z"))
	fake.set("radar_forecast", "2.0", later.forecastName, later.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", later.maskName, later.maskFile)
	source.publish(ingest.Event{Dataset: "radar_forecast", Version: "2.0", Name: later.forecastName})
	if got := waitFor(t, first, func() string { return currentDigest(t, store) }); got != digestOfPayloadOf(t, later) {
		t.Errorf("after the flaps the cache serves %s, want the announced pair", short(got))
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}
