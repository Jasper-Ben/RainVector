// SPDX-License-Identifier: MIT

package ingest_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/server/ingest"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// The longer-range feed is the second half of what a cache publishes, and these
// tests hold it to the promises the nowcast's tests already hold the loop to: a
// run becomes a snapshot under its own region, its own trouble stays its own, and
// its own listing answers to its own clock. The file is the synthetic fixture the
// repository wrote for itself (testdata/knmi/harmonie/PROVENANCE.md), which is a
// stand-in for a real run: five rows of six cells rather than the published
// 390 by 390, so the domain these tests publish against is the product's with the
// fixture's extent, and every other rule of the product — region, dataset, sixty
// hourly hours, no mask companion — is the one the cache publishes with.

// modelRunFixture returns the name the synthetic run's own content declares and
// the feed that ingests it, with the grid of its domain set to the fixture's.
func modelRunFixture(t *testing.T, fake *fakeKNMI) (name string, feed ingest.Source) {
	t.Helper()
	name = "uwcw-ha-det-nl-2km_20260405T06_total-precipitation-accumulation-01h-gl.nc"
	body, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "knmi", "harmonie", "synthetic-20260405T06.nc"))
	if err != nil {
		t.Fatalf("read the synthetic parameter file: %v", err)
	}
	feed = ingest.LongerRangeFeed
	domain := feed.Product.Domain
	domain.Grid = snapshot.Extent{
		Rows: 5, Columns: 6,
		XOffset: -1.0, YOffset: 48.5, XSize: 2.0, YSize: 1.0,
		Units:  "degrees_east,degrees_north",
		Origin: "LL",
	}
	feed.Product.Domain = domain
	published := mustTime(t, "2026-04-05T08:30:00Z")
	fake.set(feed.Dataset, feed.Version, name, &fakeFile{body: body, created: published, lastModified: published})
	return name, feed
}

// TestTheLongerRangeFeedPublishesTheRunItLists is the publication half of the
// second product: the run on the provider's shelf becomes a snapshot under
// knmi/nl-model, and nothing about it touches the nowcast's pointer.
func TestTheLongerRangeFeedPublishesTheRunItLists(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	name, feed := modelRunFixture(t, fake)
	reference := mustTime(t, "2026-04-05T06:00:00Z")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: fake, Sources: []ingest.Source{feed},
			PollInterval: time.Hour, TestPace: true,
		})
	}()

	manifest := waitForManifest(t, ctx, store, "knmi", "nl-model")
	if !manifest.Snapshot.UpdatedFrom.Equal(reference) {
		t.Errorf("the publication names reference time %s, the run's own %s",
			manifest.Snapshot.UpdatedFrom.UTC(), reference.UTC())
	}
	if got := fake.downloadCount(name); got != 1 {
		t.Errorf("the parameter file was fetched %d times, want the once a new run costs", got)
	}
	if _, _, err := store.Manifest(ctx, "knmi", "nl"); err == nil {
		t.Error("the longer-range feed published a nowcast pointer too, and never asked for one")
	}
	// The page of the report this test reads is written after the manifest is
	// visible, so waiting for the manifest is not waiting for the counter: the wait
	// below is on the thing the assertions are about.
	product, status := waitForPublication(t, ctx, store, snapshot.LongerRangeProduct.Key)
	if product.PublishedTotal != 1 {
		t.Errorf("the page counts %d publications, want 1: %+v", product.PublishedTotal, product)
	}
	if status.PublishedTotal != product.PublishedTotal {
		t.Errorf("the aggregate says %d while the product's page says %d", status.PublishedTotal, product.PublishedTotal)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

func TestSwappedSquareDimensionsAreNotPublished(t *testing.T) {
	store := openStore(t, t.TempDir())
	fake := newFakeKNMI()
	name, feed := modelRunFixture(t, fake)
	feed.Product.Domain.Grid.Columns = 5
	body, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "knmi", "harmonie", "synthetic-20260405T06-square-swapped-links.nc"))
	if err != nil {
		t.Fatal(err)
	}
	published := mustTime(t, "2026-04-05T08:30:00Z")
	fake.set(feed.Dataset, feed.Version, name, &fakeFile{body: body, created: published, lastModified: published})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: fake, Sources: []ingest.Source{feed},
			PollInterval: time.Hour, TestPace: true,
		})
	}()
	status := waitForFailure(t, ctx, store, snapshot.LongerRangeProduct.Key)
	if failure := status.Products[snapshot.LongerRangeProduct.Key].LastFailure; !strings.Contains(failure, "DIMENSION_LIST dimension 2 does not reference latitude") {
		t.Errorf("failure = %q, want the mismatched dimension reference", failure)
	}
	if _, _, err := store.Manifest(ctx, "knmi", "nl-model"); err == nil {
		t.Error("published a run with swapped dimension references")
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// TestOneProductsTroubleLeavesTheOtherPublishing is why one loop serves two feeds
// rather than two loops sharing one lease: a file of one dataset that cannot be
// read must not be a reason the other product stops moving, and the report the
// operator reads has to say which product is the one in trouble.
func TestOneProductsTroubleLeavesTheOtherPublishing(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	first := fixturePair(t, mustTime(t, "2026-12-13T06:00:00Z"))
	fake.set("radar_forecast", "2.0", first.forecastName, first.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", first.maskName, first.maskFile)
	name, feed := modelRunFixture(t, fake)
	// The run is listed and then cannot be fetched: the shape of a provider whose
	// bytes for one dataset are unreachable while its listings answer.
	fake.unreachable(name)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: fake, Sources: []ingest.Source{ingest.RadarFeed, feed},
			PollInterval: 50 * time.Millisecond, TestPace: true,
		})
	}()

	if got := waitFor(t, "", func() string { return currentDigest(t, store) }); got == "" {
		t.Fatal("the nowcast never published while its own provider answered")
	}
	if _, _, err := store.Manifest(ctx, "knmi", "nl-model"); err == nil {
		t.Error("a product whose bytes could not be fetched published anyway")
	}
	// The trouble is reported, and reported against the product that had it.
	status := waitForFailure(t, ctx, store, snapshot.LongerRangeProduct.Key)
	if nowcast := status.Products[snapshot.NowcastProduct.Key]; nowcast.FailuresTotal != 0 {
		t.Errorf("the nowcast's page counts %d failures that were not its own: %s",
			nowcast.FailuresTotal, nowcast.LastFailure)
	} else if nowcast.PublishedTotal == 0 {
		t.Error("the nowcast stopped publishing because the other product could not be read")
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// TestEachFeedIsAskedAtItsOwnCadence is the fair-use promise spelled for a cache
// with two feeds: the loop runs at the quicker feed's pace and asks the slower one
// once per its own answer rate, so an hourly product costs an hourly question
// however often the five-minute one is asked (#51).
func TestEachFeedIsAskedAtItsOwnCadence(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	first := fixturePair(t, mustTime(t, "2026-12-13T06:00:00Z"))
	fake.set("radar_forecast", "2.0", first.forecastName, first.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", first.maskName, first.maskFile)
	_, feed := modelRunFixture(t, fake)
	clock := newPacedClock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: fake, Sources: []ingest.Source{ingest.RadarFeed, feed},
			PollInterval: time.Second, // the feed's floor is what spaces the asking
			Now:          clock.Now,
			After:        clock.After,
		})
	}()
	waitFor(t, "", func() string { return currentDigest(t, store) })
	waitForManifest(t, ctx, store, "knmi", "nl-model")

	// Walk forward through rounds, which is several of the model feed's floors
	// and many more of the nowcast's. The waits the loop asked for are the clock's
	// own record of what it scheduled.
	waits := []time.Duration{clock.nextRequest(t, 5*time.Second)}
	for range 8 {
		clock.advance(waits[len(waits)-1])
		waits = append(waits, clock.nextRequest(t, 5*time.Second))
	}
	var elapsed time.Duration
	for _, wait := range waits {
		elapsed += wait
	}
	radarLists, modelLists := fake.listCountFor("radar_forecast"), fake.listCountFor(feed.Dataset)
	if elapsed < 2*feed.Floor {
		t.Fatalf("the rounds walked only %v of clock, which cannot show an hourly feed's cadence", elapsed)
	}
	if radarLists < 3 {
		t.Errorf("the five-minute feed was listed %d times across %v of rounds; the loop runs at its pace",
			radarLists, elapsed)
	}
	// The startup round asks both feeds, and every floor since has asked the slow
	// one once more. No more, because each of those questions is one the provider
	// cannot yet answer.
	if allowable := 1 + int(elapsed/feed.Floor) + 1; modelLists > allowable {
		t.Errorf("the hourly feed was listed %d times across %v, want at most the %d its answer rate allows",
			modelLists, elapsed, allowable)
	}
	// The other half of the rule: the slow feed is asked, and not only at the
	// start. The rounds themselves are spaced by the quiet-poll backoff, which
	// grows past an hour on its own, so the number of times a floor can have
	// turned is not the number of rounds — but a feed that was asked once, at
	// startup, and never again is a feed whose product goes stale in silence.
	if modelLists < 2 {
		t.Errorf("the hourly feed was listed %d times across %v of rounds, and a feed that is never asked goes stale",
			modelLists, elapsed)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// waitForManifest waits for one region to have a pointer at all, which is how a
// test of the second product says "this product published" without reading the
// first product's pointer and calling it evidence.
func waitForManifest(t *testing.T, ctx context.Context, store *storage.Store, provider, region string) protocol.Manifest {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if manifest, _, err := store.Manifest(ctx, provider, region); err == nil && manifest.Snapshot.SHA256 != "" {
			return manifest
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no manifest ever appeared for %s/%s", provider, region)
	return protocol.Manifest{}
}

// waitForPublication waits for one product's page of the report to count a
// publication, and returns that page with the whole report so the aggregate can be
// compared with it.
func waitForPublication(t *testing.T, ctx context.Context, store *storage.Store, key string) (storage.IngestStatus, storage.IngestStatus) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		status, _, err := store.IngestStatus(ctx)
		if err != nil {
			t.Fatalf("the status page: %v", err)
		}
		if page, ok := status.Products[key]; ok && page.PublishedTotal > 0 {
			return page, status
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the product's page never counted a publication")
	return storage.IngestStatus{}, storage.IngestStatus{}
}

// waitForFailure waits for one product's page of the report to count a failure.
func waitForFailure(t *testing.T, ctx context.Context, store *storage.Store, key string) storage.IngestStatus {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		status, _, err := store.IngestStatus(ctx)
		if err != nil {
			t.Fatalf("the status page: %v", err)
		}
		if page, ok := status.Products[key]; ok && page.FailuresTotal > 0 {
			return status
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the failing product's page never counted a failure")
	return storage.IngestStatus{}
}

// TestAFeedsServerErrorWithoutAdviceDoesNotStopTheOther is criterion 1's hard case:
// KNMI answers one product's bytes with a server error. An error that carries no
// `Retry-After` says nothing about when to come back, so it is one file's trouble —
// the other feed's run is on a shelf that never asked anyone to wait, and skipping it
// would turn one dataset's outage into an hour of no forecast anywhere. An error that
// does carry the advice is a different answer, because it is the gateway speaking, so
// the second half of the test is the same pair with advice, where the round does stop.
func TestAFeedsServerErrorWithoutAdviceDoesNotStopTheOther(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	first := fixturePair(t, mustTime(t, "2026-12-13T06:00:00Z"))
	fake.set("radar_forecast", "2.0", first.forecastName, first.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", first.maskName, first.maskFile)
	name, feed := modelRunFixture(t, fake)
	fake.busy(first.forecastName, 0)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: fake, Sources: []ingest.Source{ingest.RadarFeed, feed},
			PollInterval: 50 * time.Millisecond, TestPace: true,
		})
	}()

	if manifest := waitForManifest(t, ctx, store, "knmi", "nl-model"); manifest.Snapshot.UpdatedFrom.IsZero() {
		t.Error("the longer-range run was never published while the radar's bytes were failing")
	}
	if got := fake.downloadCount(name); got == 0 {
		t.Error("the longer-range run was never fetched, so the radar's error stopped a feed that had done nothing wrong")
	}
	if _, _, err := store.Manifest(ctx, "knmi", "nl"); err == nil {
		t.Error("the nowcast published bytes that the provider refused to hand over")
	}
	status := waitForFailure(t, ctx, store, snapshot.NowcastProduct.Key)
	if model := status.Products[snapshot.LongerRangeProduct.Key]; model.FailuresTotal != 0 {
		t.Errorf("the longer-range page counts %d failures that were the radar's: %s",
			model.FailuresTotal, model.LastFailure)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// TestWhatTheProviderAsksForIsWaitedFor is the other half: `Retry-After` is the
// gateway's instruction, so both feeds stop, including the one that had not been
// asked yet. The wait is honoured rather than negotiated down to the poll interval.
func TestWhatTheProviderAsksForIsWaitedFor(t *testing.T) {
	root := t.TempDir()
	store := openStore(t, root)
	fake := newFakeKNMI()
	first := fixturePair(t, mustTime(t, "2026-12-13T06:00:00Z"))
	fake.set("radar_forecast", "2.0", first.forecastName, first.forecastFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", first.maskName, first.maskFile)
	name, feed := modelRunFixture(t, fake)
	fake.busy(first.forecastName, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingest.Run(ctx, &ingest.Options{
			Store: store, Provider: fake, Sources: []ingest.Source{ingest.RadarFeed, feed},
			PollInterval: 50 * time.Millisecond, TestPace: true,
		})
	}()

	// The radar's error is what the round ends on; the advice means the model's run
	// is left alone until the wait is over, which is minutes rather than this test.
	waitForFailure(t, ctx, store, snapshot.NowcastProduct.Key)
	if got := fake.downloadCount(name); got != 0 {
		t.Errorf("the longer-range run was fetched %d times although the provider asked the whole gateway to wait an hour", got)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}
