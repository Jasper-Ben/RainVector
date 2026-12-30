// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// These runs carry both products across the interface a client is actually
// allowed to use — the published store, the distribution handler, one HTTPS
// connection — and then evaluate what arrived with the network shut down (issue
// #49 criteria 4 and 6). The longer-range payload is the repository's own
// synthetic run (testdata/knmi/harmonie/PROVENANCE.md), and the grid the client
// checks it against is narrowed to that file's extent for the duration of each
// test, which is the same stand-in the ingestion tests use: five rows of six
// cells rather than the published 390 by 390, because a whole run would be 182 MB
// of grid in a test binary. Everything else about the product — its region, its
// dataset, sixty hourly hours, its own five-hour freshness bound, the absence of a
// mask companion — is the one a real cache publishes.
//
// One thing these runs cannot show, because no committed fixtures allow it: the
// two products both current over the same minutes. The radar pairs and the
// synthetic run belong to different weeks, so wherever one is current the other is
// outside its own validity. The handover between two live products is therefore
// proven in internal/forecast, where the rules live; what is proven here is that
// the cache, the client and the CLI carry two products and report each one
// separately — including when honesty means saying one is too old, or that the
// minutes it reaches are not the minutes the trip needs.

var (
	longerRangeOnce   sync.Once
	longerRangeBytes  []byte
	longerRangeFailed error
)

// longerRangePayload is the synthetic HARMONIE run encoded as a snapshot, the way
// ingestion publishes it.
func longerRangePayload(t *testing.T) []byte {
	t.Helper()
	longerRangeOnce.Do(func() {
		longerRangeBytes, longerRangeFailed = buildLongerRangePayload(
			time.Date(2026, 4, 5, 8, 30, 0, 0, time.UTC))
	})
	if longerRangeFailed != nil {
		t.Fatalf("the longer-range payload cannot be built: %v", longerRangeFailed)
	}
	return longerRangeBytes
}

// longerRangeCyclePublishedAt is a second statement of one synthetic cycle: the same
// grid and the same hours of weather, written as a file revised at the time named.
// A revision is part of what a payload says about itself, which is what makes this a
// correction a cache can publish in place of the run it restates.
func longerRangeCyclePublishedAt(t *testing.T, cycle string, published time.Time) []byte {
	t.Helper()
	body, err := harmonieCyclePayload(cycle, published)
	if err != nil {
		t.Fatalf("the %s cycle revised at %s cannot be built: %v", cycle, formatTime(published), err)
	}
	return body
}

func buildLongerRangePayload(published time.Time) ([]byte, error) {
	return harmonieCyclePayload("20260405T06", published)
}

// harmonieCyclePayload turns one committed synthetic cycle into the payload this
// build would install from it. The run in the file's own name and the run in the
// committed bytes have to agree, which is why the name is built from the cycle here
// rather than typed twice.
func harmonieCyclePayload(cycle string, published time.Time) ([]byte, error) {
	body, err := os.ReadFile(filepath.Join("..", "..", "testdata", "knmi", "harmonie", "synthetic-"+cycle+".nc"))
	if err != nil {
		return nil, err
	}
	file, err := knmi.OpenHarmonie("uwcw-ha-det-nl-2km_"+cycle+"_total-precipitation-accumulation-01h-gl.nc", body)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	forecast, err := snapshot.KNMIHarmonie(file, knmi.FileRevision{
		Size: int64(len(body)), Created: published, LastModified: published, Bracketed: true,
	})
	if err != nil {
		return nil, err
	}
	return snapshot.Encode(forecast)
}

// narrowerLongerRangeGrid narrows the pinned longer-range grid to the synthetic
// run's extent for the duration of one test and puts the pin back afterwards. The
// grid geometry is all it narrows: region, dataset, hours and freshness bound stay
// the ones a client installs against, so a payload naming another region or a
// different horizon is still refused here exactly as it is in the field.
//
// The table entry this narrows is the longer-range product named in
// https://github.com/Jasper-Ben/RainVector/issues/49.
func narrowerLongerRangeGrid(t *testing.T) {
	t.Helper()
	for n, product := range snapshot.Products {
		if product.Key != snapshot.LongerRangeProduct.Key {
			continue
		}
		before := product.Domain.Grid
		product.Domain.Grid = snapshot.Extent{
			Rows: 5, Columns: 6,
			XOffset: -1.0, YOffset: 48.5, XSize: 2.0, YSize: 1.0,
			Units:  "degrees_east,degrees_north",
			Origin: "LL",
		}
		snapshot.Products[n] = product
		t.Cleanup(func() {
			product.Domain.Grid = before
			snapshot.Products[n] = product
		})
		return
	}
	t.Fatal("the longer-range product is not in the product table")
}

// TestOneRefreshBringsBothProductsFromAPublishedCache is the ticket's fourth
// criterion in one run: a machine points at a cache, asks once, and gets both
// forecasts; then the network is closed and the trip is answered from what
// arrived, with each product's age and reach stated as its own.
func TestOneRefreshBringsBothProductsFromAPublishedCache(t *testing.T) {
	narrowerLongerRangeGrid(t)
	radar := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	model := longerRangePayload(t)
	cache := servePublished(t, t.TempDir(),
		publication{payload: radar, at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
		publication{payload: model, at: time.Date(2026, 4, 5, 8, 30, 0, 0, time.UTC)},
	)
	dir := t.TempDir()

	var refreshed bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &refreshed); err != nil {
		t.Fatalf("refreshing both products: %v\n%s", err, refreshed.String())
	}
	out := refreshed.String()
	for _, want := range []string{"refreshed nowcast snapshot", "refreshed longer-range snapshot"} {
		if !strings.Contains(out, want) {
			t.Errorf("one refresh did not bring both products:\n%s", out)
		}
	}
	for _, product := range snapshot.Products {
		if installedPayloadFor(t, dir, product) == "" {
			t.Errorf("the book holds no usable %s payload after a refresh that said otherwise:\n%s",
				product.Key, out)
		}
	}

	// The trip is deliberately longer than the nowcast reaches: at one kilometre
	// an hour the 2.7 km track takes two hours and forty-four minutes, so its last
	// three quarters are minutes only the longer-range product could ever speak
	// for. The committed fixtures put that product's validity in another week, so
	// the honest answer is that those minutes are uncovered — which is what the
	// answer has to say rather than showing a dry tail.
	var trip bytes.Buffer
	if err := run([]string{"trip",
		"--gpx", writeStraightGPX(t), "--speed", "1",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		"--dir", dir,
	}, &trip); err != nil {
		t.Fatalf("the offline trip: %v\n%s", err, trip.String())
	}
	answer := trip.String()
	if strings.Count(answer, "product=") != 2 {
		t.Errorf("the answer does not report exactly two products:\n%s", answer)
	}

	// The same installed pair across a departure window says which product each
	// candidate rested on, and a product that answered none of a trip's minutes is
	// marked unused rather than merely aged: these fixtures' model run belongs to a
	// different week than the radar's, so it contributes nothing here and the rows
	// have to say that (issue #49 criterion 6).
	var window bytes.Buffer
	if err := run([]string{"compare",
		"--gpx", writeStraightGPX(t), "--speed", "1",
		"--earliest", "2026-12-13T06:00:00Z", "--latest", "2026-12-13T06:30:00Z", "--spacing", "15m",
		"--now", "2026-12-13T06:15:00Z", "--dir", dir,
	}, &window); err != nil {
		t.Fatalf("the window over the same two products: %v\n%s", err, window.String())
	}
	if !strings.Contains(window.String(), "longer-range(age=6048h15m0s,unused)") {
		t.Errorf("a candidate answered by no model minute did not say the model was unused:\n%s", window.String())
	}
	if !strings.Contains(window.String(), "nowcast(age=15m0s,answered=2h0m0s,fresh)") {
		t.Errorf("the first candidate's radar contribution was not stated:\n%s", window.String())
	}

	for _, want := range []string{"product=nowcast", "product=longer-range"} {
		if !strings.Contains(answer, want) {
			t.Errorf("the answer does not name %s it is built from:\n%s", want, answer)
		}
	}
	// ADR 0014: "stale" describes the minutes that had to fall back on an old
	// product, not the existence of one. Every covered minute here belongs to a
	// current nowcast — the model's run is eight months old and its validity ended
	// in April, so it spoke for nothing — so the answer is current while the stale
	// product is still stated as stale, with the minutes it answered.
	if !strings.Contains(answer, "stale=yes") || !strings.Contains(answer, "product=longer-range") {
		t.Errorf("the longer-range product is eight months old at this answer time and the answer says nothing about it:\n%s",
			answer)
	}
	if strings.Contains(answer, "\nforecast reference=2026-12-13T06:00:00Z age=0s stale") {
		t.Errorf("an answer every minute of which came from a current nowcast was called stale:\n%s", answer)
	}
	if strings.Contains(answer, "installed=no") {
		t.Errorf("a product that is installed is reported missing:\n%s", answer)
	}
	if !strings.Contains(answer, "partial") {
		t.Errorf("the minutes past the longer-range product's own validity are shown as covered:\n%s", answer)
	}

	// The network is now a closed book: an answer that needed more weather would
	// fail here rather than on a machine with 30 minutes to spare.
	cache.server.Close()
	if again := run([]string{"trip",
		"--gpx", writeStraightGPX(t), "--speed", "1",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		"--dir", dir,
	}, new(bytes.Buffer)); again != nil {
		t.Errorf("the trip could not be answered with the cache unreachable: %v", again)
	}

	// Nothing about the trip travelled. Both products were asked for at fixed
	// addresses, and a fixed address carries no position, no track and no schedule
	// (DESIGN.md 4.3).
	for _, line := range cache.log.all() {
		for _, secret := range []string{"52.10", "5.18", "5.22", "straight.gpx", "2026-12-13T06:00"} {
			if strings.Contains(line.path+line.query, secret) {
				t.Errorf("a refresh of both products sent %q to the cache: %s %s", secret, line.method, line.path)
			}
		}
	}
}

// TestACachePublishingOnlyTheLongerRangeProductIsNotAWorkingCache exercises the
// other deployment the ticket names: a cache one release behind, or one configured
// for the model alone. Serving the nowcast is what makes an address a RainVector
// cache, so its absence is a failure to report — while the product that is there
// still arrives, and a trip from it says plainly that the nowcast is not installed
// rather than leaving a zero to be read as dry weather (#49 criterion 3, #48
// criterion 1).
func TestACachePublishingOnlyTheLongerRangeProductIsNotAWorkingCache(t *testing.T) {
	narrowerLongerRangeGrid(t)
	model := longerRangePayload(t)
	cache := servePublished(t, t.TempDir(),
		publication{payload: model, at: time.Date(2026, 4, 5, 8, 30, 0, 0, time.UTC)},
	)
	dir := t.TempDir()

	var refreshed bytes.Buffer
	err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &refreshed)
	out := refreshed.String()
	if err == nil {
		t.Errorf("a cache with no nowcast let the refresh pass as though nothing were missing:\n%s", out)
	}
	if !strings.Contains(out, "refreshed longer-range snapshot") {
		t.Errorf("the product that was published did not arrive:\n%s", out)
	}
	if strings.Contains(out, "refreshed nowcast") {
		t.Errorf("a product with no manifest at all was reported as installed:\n%s", out)
	}
	if installedPayloadFor(t, dir, snapshot.NowcastProduct) != "" {
		t.Error("the book holds a nowcast the cache never advertised")
	}

	// April, because that is the week the synthetic run describes: the trip is
	// answered entirely by the product that is there, and the answer says the other
	// one was not.
	var trip bytes.Buffer
	if err := run([]string{"trip",
		"--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-04-05T07:00:00Z", "--now", "2026-04-05T09:00:00Z",
		"--dir", dir,
	}, &trip); err != nil {
		t.Fatalf("the trip from a model-only install: %v\n%s", err, trip.String())
	}
	answer := trip.String()
	if !strings.Contains(answer, "product=nowcast installed=no") {
		t.Errorf("the missing nowcast is not stated as missing:\n%s", answer)
	}
	if !strings.Contains(answer, "product=longer-range") || !strings.Contains(answer, "coverage=100.0%") {
		t.Errorf("the longer-range product did not answer the whole trip:\n%s", answer)
	}
	if strings.Contains(answer, "no-estimate") {
		t.Errorf("a forecast that covered every minute was called an answer with no rates:\n%s", answer)
	}
}

// TestOneProductsTroubleLeavesTheOtherInstalled runs the failure criterion against
// the real shelf: the model run's bytes rot where they lie while the nowcast's are
// untouched. One refresh later, the product that can still be verified is
// revalidated, the product that cannot still holds the snapshot it installed last
// time, and the failure is said about the product it belongs to.
func TestOneProductsTroubleLeavesTheOtherInstalled(t *testing.T) {
	narrowerLongerRangeGrid(t)
	radar := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	model := longerRangePayload(t)
	root := t.TempDir()
	cache := servePublished(t, root,
		publication{payload: radar, at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
		publication{payload: model, at: time.Date(2026, 4, 5, 8, 30, 0, 0, time.UTC)},
	)
	dir := t.TempDir()
	var first bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &first); err != nil {
		t.Fatalf("the refresh that installs both products: %v\n%s", err, first.String())
	}
	kept := installedPayloadFor(t, dir, snapshot.LongerRangeProduct)

	// The cache stops offering the model run: its pointer is gone from the shelf,
	// so its manifest answers 404 while the nowcast's goes on answering. This is
	// an operator who disabled one feed, a cache one release behind, a dataset the
	// key cannot read — and the answer a traveler needs is the same in all of
	// them: the other product moves on, and the weather already installed for this
	// one stays where it is.
	if err := os.Remove(filepath.Join(root, "state", "latest", "knmi", "nl-model.json")); err != nil {
		t.Fatalf("withdrawing the longer-range product from the shelf: %v", err)
	}

	var second bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &second); err != nil {
		t.Errorf("a cache that serves one of two products is configured, not broken; the refresh failed anyway: %v\n%s",
			err, second.String())
	}
	out := second.String()
	if strings.Contains(out, "refreshed longer-range") || strings.Contains(out, "current longer-range") {
		t.Errorf("a product with nothing at its address was reported as though it answered:\n%s", out)
	}
	if !strings.Contains(out, "longer-range") {
		t.Errorf("the product that is missing went unmentioned:\n%s", out)
	}
	if got := installedPayloadFor(t, dir, snapshot.LongerRangeProduct); got != kept {
		t.Errorf("the unavailable product's installed snapshot changed: %s became %s", kept, got)
	}
	if installedPayloadFor(t, dir, snapshot.NowcastProduct) == "" {
		t.Error("the nowcast stopped being installed because a different product went away")
	}

	// And the weather it kept is still answerable: two products, one of them
	// frozen at the moment the cache stopped carrying it, said as such.
	var trip bytes.Buffer
	if err := run([]string{"trip",
		"--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-04-05T07:00:00Z", "--now", "2026-04-05T09:00:00Z",
		"--dir", dir,
	}, &trip); err != nil {
		t.Errorf("the trip could not be answered from the retained product: %v\n%s", err, trip.String())
	}
	if !strings.Contains(trip.String(), "product=longer-range") {
		t.Errorf("the retained product is absent from an answer that is using it:\n%s", trip.String())
	}
}

// installedPayloadFor is the file one product's record points at, or the empty
// string when this directory holds no usable record for that product.
func installedPayloadFor(t *testing.T, dir string, product snapshot.Product) string {
	t.Helper()
	book, note := cacheclient.ReadBook(dir)
	if note != "" {
		t.Fatalf("%s: %s", cacheclient.StateName, note)
	}
	state, ok := book.NewestUsable(dir, product)
	if !ok {
		return ""
	}
	return filepath.Join(dir, state.File)
}

// TestSnapshotsNamedPerProduct is the other way into the same answer: the
// operator names the payloads, one per product, which is how a comparison of two
// candidate files, or weather kept somewhere other than the cache directory, says
// what it means (issue #49 criterion 4). Two payloads of one product is a refusal rather than a choice,
// because the order of a combined answer is a claim about which product speaks
// first, and two copies of one product would make the answer's silence about that
// difference look like a fact about the weather.
func TestSnapshotsNamedPerProduct(t *testing.T) {
	narrowerLongerRangeGrid(t)
	radar := publishedPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	model := filepath.Join(t.TempDir(), snapshot.Format+".bin.zz")
	// The December cycle, so the two payloads overlap in time and the order of
	// preference is a fact the answer has to get right rather than one no trip can
	// tell the difference about.
	if err := os.WriteFile(model, decemberLongerRangePayload(t), 0o600); err != nil {
		t.Fatal(err)
	}
	trip := []string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z"}

	var out bytes.Buffer
	if err := run(append(trip, "--snapshot", radar, "--snapshot", model), &out); err != nil {
		t.Fatalf("a trip from two named payloads: %v\n%s", err, out.String())
	}
	answer := out.String()
	for _, want := range []string{"product=nowcast", "product=longer-range"} {
		if !strings.Contains(answer, want) {
			t.Errorf("naming two payloads did not produce a two-product answer (%s):\n%s", want, answer)
		}
	}

	// Typing the model first cannot make it the preferred product: the order of a
	// combined answer belongs to the product table, so the two flag orders have to
	// produce the same answer minute for minute (ADR 0014, issue #49 criterion 4).
	var modelFirst, radarFirst bytes.Buffer
	if err := run(append(trip, "--snapshot", model, "--snapshot", radar), &modelFirst); err != nil {
		t.Fatalf("a trip from payloads typed model-first: %v\n%s", err, modelFirst.String())
	}
	if err := run(append(trip, "--snapshot", radar, "--snapshot", model), &radarFirst); err != nil {
		t.Fatalf("the same payloads typed radar-first: %v\n%s", err, radarFirst.String())
	}
	if modelFirst.String() != radarFirst.String() {
		t.Errorf("the order the payloads were typed in changed the answer:\n%s\nversus\n%s",
			modelFirst.String(), radarFirst.String())
	}

	// One number cannot age two products, so a window-level limit beside a product
	// set is refused rather than silently preferred (ADR 0014).
	var windowed bytes.Buffer
	err := run([]string{"compare",
		"--gpx", writeStraightGPX(t), "--speed", "15",
		"--earliest", "2026-12-13T06:00:00Z", "--latest", "2026-12-13T06:30:00Z", "--spacing", "15m",
		"--now", "2026-12-13T06:00:00Z",
		"--snapshot", radar, "--snapshot", model, "--stale-after", "1h",
	}, &windowed)
	switch {
	case err == nil:
		t.Errorf("one freshness limit was accepted for two products:\n%s", windowed.String())
	case !strings.Contains(err.Error(), "nowcast") || !strings.Contains(err.Error(), "longer-range"):
		t.Errorf("the refusal did not name the products it refused to judge by one number: %v", err)
	}

	var twice bytes.Buffer
	err = run(append(trip, "--snapshot", radar, "--snapshot", publishedPair(t,
		"RAD_NL25_RAC_FM_202610151200.h5", "RAD_NL25_RAC_RT_202610151200.h5")), &twice)
	switch {
	case err == nil:
		t.Errorf("two payloads of one product were accepted:\n%s", twice.String())
	case !strings.Contains(err.Error(), "nowcast"):
		t.Errorf("the refusal did not say which product was named twice: %v", err)
	}
}

// TestAProductWhoseBytesAreGoneIsNotToldAsAnUnofferedProduct: the manifest was
// served, so this cache does offer the longer-range product — and the object it
// digested is gone from the shelf behind it. A cache in this repository checks its
// own shelf before answering for a manifest and would answer 503 instead; this is
// the other shape of the same fault, which is what a hole that opens after the
// manifest was served, or a cache written by somebody else, looks like from a
// device. Filed as "this cache publishes no longer-range forecast" the operator
// would be told about a configuration instead of the hole in front of them, and the
// device would keep its old run without being told why (docs/protocol.md: HTTP
// rules; issue #49 criterion 3).
func TestAProductWhoseBytesAreGoneIsNotToldAsAnUnofferedProduct(t *testing.T) {
	narrowerLongerRangeGrid(t)
	model := decemberLongerRangePayload(t)
	manifest := manifestFor(t, model, time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC))
	manifest.Snapshot.Region = snapshot.LongerRangeProduct.Region.ID
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	defer cache.close()
	cache.also = &servedProduct{
		region:   snapshot.LongerRangeProduct.Region,
		manifest: manifest,
		etag:     `"model-run"`,
		payload:  model,
	}
	cache.missingAlsoObject = true

	dir := t.TempDir()
	var out bytes.Buffer
	err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &out)
	switch {
	case err == nil:
		t.Errorf("a cache advertising bytes it does not have was accepted:\n%s", out.String())
	case !errors.Is(err, protocol.ErrBrokenPromise):
		t.Errorf("the failure is not reported as a promise the cache broke: %v", err)
	}
	answer := out.String()
	if strings.Contains(answer, "publishes no") {
		t.Errorf("a missing object was reported as a product this cache does not offer:\n%s", answer)
	}
	if !strings.Contains(err.Error(), "longer-range") {
		t.Errorf("the failure did not say which product\u2019s bytes were gone: %v", err)
	}
	if got := installedPayloadFor(t, dir, snapshot.LongerRangeProduct); got != "" {
		t.Errorf("a cache with a hole behind its manifests installed %s anyway", got)
	}
}

// decemberLongerRangePayload is the synthetic model product stated for the same
// hours as the December radar pair, which is what lets a test through the publishing
// and retrieval interfaces put two current products on one trip. Its reference time
// is 06:00Z and it reaches sixty hours, so on a trip that leaves the nowcast's
// horizon the model answers the minutes the radar cannot, and the answer says which
// of them said what (issue #49 criterion 6).
func decemberLongerRangePayload(t *testing.T) []byte {
	t.Helper()
	body, err := harmonieCyclePayload("20261213T06", time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("the December model cycle cannot be built: %v", err)
	}
	return body
}

// TestBothProductsAnswerOneTrip is the combined answer as a traveler gets it from a
// cache: one refresh installs both products, and a trip whose first two hours the
// radar can speak for and whose rest it cannot is answered by the model for the
// minutes past the nowcast's horizon. Both products are current here, so no verdict
// rests on stale weather; the point of the test is the seam between them, proven
// through the real publication and retrieval interfaces rather than at the evaluator
// seam issue #48 verified (issue #49 criterion 6).
func TestBothProductsAnswerOneTrip(t *testing.T) {
	narrowerLongerRangeGrid(t)
	radar := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	model := decemberLongerRangePayload(t)
	root := t.TempDir()
	cache := servePublished(t, root,
		publication{payload: radar, at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
		publication{payload: model, at: time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC)},
	)
	dir := t.TempDir()
	var refreshed bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &refreshed); err != nil {
		t.Fatalf("refreshing both products: %v\n%s", err, refreshed.String())
	}

	// One kilometre an hour over the 2.7 km track takes two hours and forty-four
	// minutes, so the last forty-four minutes are minutes only the model can speak
	// for, and the answer has to credit them to it.
	var trip bytes.Buffer
	if err := run([]string{"trip",
		"--gpx", writeStraightGPX(t), "--speed", "1",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		"--dir", dir,
	}, &trip); err != nil {
		t.Fatalf("the combined trip: %v\n%s", err, trip.String())
	}
	answer := trip.String()
	for _, want := range []string{
		"product=nowcast", "product=longer-range",
		"coverage=100.0%", "complete",
	} {
		if !strings.Contains(answer, want) {
			t.Errorf("the two-product trip misses %q:\n%s", want, answer)
		}
	}
	if strings.Contains(answer, "partial") || strings.Contains(answer, "stale=yes") ||
		!strings.Contains(answer, "age=0s fresh\n") {
		t.Errorf("a trip two current products covered end to end was called incomplete or stale:\n%s", answer)
	}
	// Each product is credited with the minutes it answered: two hours of nowcast,
	// which is its whole horizon, and the remainder of the 2h44m track to the model.
	// The remainder is not a round number because the track's own duration is not
	// one, so it is checked as a share rather than as a string.
	if !strings.Contains(answer, "covered=2h0m0s") {
		t.Errorf("the nowcast was not credited with its whole horizon:\n%s", answer)
	}
	switch credited := modelCoveredMinutes(t, answer); {
	case credited == 0:
		t.Errorf("the model answered no minute of a trip that ran past the nowcast's horizon:\n%s", answer)
	case credited >= 2*time.Hour+44*time.Minute:
		t.Errorf("the model was credited with the whole trip, which the nowcast reaches further into:\n%s", answer)
	}

	// The same two products over a departure window: the recommendation is a real
	// combined answer rather than a refusal, which is what the traveler asked for.
	var compared bytes.Buffer
	if err := run([]string{"compare",
		"--gpx", writeStraightGPX(t), "--speed", "1",
		"--earliest", "2026-12-13T06:00:00Z", "--latest", "2026-12-13T06:30:00Z", "--spacing", "15m",
		"--now", "2026-12-13T06:15:00Z", "--dir", dir,
	}, &compared); err != nil {
		t.Fatalf("the combined comparison: %v\n%s", err, compared.String())
	}
	window := compared.String()
	if !strings.Contains(window, "recommend departure=") {
		t.Errorf("two current products covering every candidate recommended nothing:\n%s", window)
	}
	if !strings.Contains(window, "product=nowcast") || !strings.Contains(window, "product=longer-range") {
		t.Errorf("the comparison did not say which products answered the window:\n%s", window)
	}
	if strings.Contains(window, "covered=0s") {
		t.Errorf("a window both products answered reported no minutes for a product:\n%s", window)
	}

	// The same two products six hours later: both are past their own limits — the
	// nowcast fifteen minutes after its reference time, the model five hours after
	// its — and their retained hours still answer the trip, so this is the case ADR
	// 0014 means when it says "stale" describes the minutes that had to fall back on
	// an old product. Both products answered minutes, so both are named (issue #49
	// criterion 6).
	var aged bytes.Buffer
	if err := run([]string{"trip",
		"--gpx", writeStraightGPX(t), "--speed", "1",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T12:00:00Z",
		"--dir", dir,
	}, &aged); err != nil {
		t.Fatalf("the same trip six hours later: %v\n%s", err, aged.String())
	}
	grown := aged.String()
	if !strings.Contains(grown, "stale: nowcast older than its own 15m0s, longer-range older than its own 5h0m0s") {
		t.Errorf("an answer whose every minute came from weather past both limits did not say so:\n%s", grown)
	}
	if !strings.Contains(grown, "coverage=100.0%") {
		t.Errorf("stale weather stopped answering a trip it still covers:\n%s", grown)
	}

	// And nothing about the route or the departure window ever left the machine:
	// every request this test made was a GET for one of this cache's own documents
	// or objects, with no query on it — the trip, the track and the window appear
	// nowhere in what was asked for (issue #49 criterion 6, ADR 0001).
	for _, asked := range cache.log.all() {
		if asked.method != http.MethodGet || asked.query != "" {
			t.Errorf("a request was not a plain GET of a documented path: %+v", asked)
		}
		switch asked.path {
		case "/api/v1/catalog",
			"/api/v1/forecasts/knmi/nl/latest.json",
			"/api/v1/forecasts/knmi/nl-model/latest.json":
		default:
			if !strings.HasPrefix(asked.path, "/api/v1/objects/") {
				t.Errorf("an undocumented address was asked for: %+v", asked)
			}
		}
	}
}

// modelCoveredMinutes reads the minutes the longer-range product was credited with
// out of a printed answer, so the test can state what the seam between two products
// did in terms of the minutes it moved rather than the exact string the printer
// happens to use.
func modelCoveredMinutes(t *testing.T, answer string) time.Duration {
	t.Helper()
	at := strings.Index(answer, "product=longer-range")
	if at < 0 {
		t.Fatalf("the answer names no longer-range product:\n%s", answer)
	}
	found := regexp.MustCompile(`covered=([0-9hms.]+)`).FindStringSubmatch(answer[at:])
	if found == nil {
		t.Fatalf("the longer-range product states no covered span:\n%s", answer)
	}
	minutes, err := time.ParseDuration(found[1])
	if err != nil {
		t.Fatalf("the covered span %q is not a duration: %v", found[1], err)
	}
	return minutes
}

// TestACorrectedModelRunReplacesTheOneItCorrected: the same model cycle restated is
// a correction, not new weather, and it arrives as a different digest, so a device
// has to take it — while the other product's installed payload and record stay where
// they were. A cache that published the correction under the same name, or that let
// one product's update disturb the other's, fails here rather than in the field
// (issue #49 criterion 3, docs/protocol.md: publication order).
func TestACorrectedModelRunReplacesTheOneItCorrected(t *testing.T) {
	narrowerLongerRangeGrid(t)
	radar := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	model := decemberLongerRangePayload(t)
	corrected := longerRangeCyclePublishedAt(t, "20261213T06",
		time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC))
	if bytes.Equal(model, corrected) {
		t.Fatal("the corrected payload is byte-identical to the one it corrects")
	}
	root := t.TempDir()
	cache := servePublished(t, root,
		publication{payload: radar, at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
		publication{payload: model, at: time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC)},
	)
	dir := t.TempDir()
	var first bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &first); err != nil {
		t.Fatalf("the refresh that installs both products: %v\n%s", err, first.String())
	}
	before := installedPayloadFor(t, dir, snapshot.LongerRangeProduct)
	nowcast := installedPayloadFor(t, dir, snapshot.NowcastProduct)

	if err := cache.publish(t, publication{
		payload: corrected, at: time.Date(2026, 12, 13, 11, 30, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("publishing the corrected run: %v", err)
	}
	var second bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &second); err != nil {
		t.Fatalf("refreshing into a correction: %v\n%s", err, second.String())
	}
	if got := installedPayloadFor(t, dir, snapshot.LongerRangeProduct); got == before || got == "" {
		t.Errorf("the correction did not replace the run it corrects: %s is installed\n%s", got, second.String())
	}
	if got := installedPayloadFor(t, dir, snapshot.NowcastProduct); got != nowcast {
		t.Errorf("one product's correction moved the other's installed payload: %s became %s", nowcast, got)
	}
	if !strings.Contains(second.String(), "refreshed longer-range") {
		t.Errorf("the refresh did not say it took the corrected run:\n%s", second.String())
	}
}

// TestAnAnswerNamesTheCacheItsProductsCameFrom: a machine that moved from one cache
// to another keeps the weather the first one sent standing, which is what the
// no-failover rule obliges it to do. The address the answer prints is the cache it
// selected, so the other product's origin has to be said separately: an answer that
// let one address vouch for both would attribute model hours to a cache that never
// published them (issue #49 criterion 5, ADR 0004).
func TestAnAnswerNamesTheCacheItsProductsCameFrom(t *testing.T) {
	narrowerLongerRangeGrid(t)
	radar := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	model := decemberLongerRangePayload(t)
	first := servePublished(t, t.TempDir(),
		publication{payload: radar, at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)},
		publication{payload: model, at: time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC)},
	)
	// The second cache is a release behind: it serves the nowcast and nothing at the
	// model's address.
	second := servePublished(t, t.TempDir(),
		publication{payload: radar, at: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC)})

	dir := t.TempDir()
	for _, cache := range []string{first.address(), second.address()} {
		var refreshed bytes.Buffer
		if err := run([]string{"refresh", "--cache", cache, "--dir", dir}, &refreshed); err != nil {
			t.Fatalf("refreshing from %s: %v\n%s", cache, err, refreshed.String())
		}
	}
	var trip bytes.Buffer
	if err := run([]string{"trip",
		"--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		"--dir", dir,
	}, &trip); err != nil {
		t.Fatalf("the trip across two caches: %v\n%s", err, trip.String())
	}
	answer := trip.String()
	if !strings.Contains(answer, "longer-range comes from "+first.address()) {
		t.Errorf("the answer did not say which cache its model hours came from:\n%s", answer)
	}
	if !strings.Contains(answer, "selected cache is "+second.address()) {
		t.Errorf("the answer did not name the cache that was selected:\n%s", answer)
	}
}

// TestTwoCachesHoldingTheSameRun: a directory can hold two records for one product at
// one reference time — a machine moved between caches with its files intact, or a run
// republished and fetched from a second address. The weather is the same either way;
// the claim about where it came from is not, and an answer cannot make two of them.
// The selected cache wins, whichever order the records are read in (issue #49
// criterion 5).
func TestTwoCachesHoldingTheSameRun(t *testing.T) {
	narrowerLongerRangeGrid(t)
	radar := payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	model := decemberLongerRangePayload(t)
	cache := servePublished(t, t.TempDir(),
		publication{payload: radar, at: time.Date(2026, 12, 13, 6, 15, 0, 0, time.UTC)},
		publication{payload: model, at: time.Date(2026, 12, 13, 6, 30, 0, 0, time.UTC)},
	)

	dir := t.TempDir()
	var out bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &out); err != nil {
		t.Fatalf("refresh: %v\n%s", err, out.String())
	}

	book, note := cacheclient.ReadBook(dir)
	if note != "" {
		t.Fatalf("%s: %s", cacheclient.StateName, note)
	}
	chosen := book.Products[book.Active][snapshot.LongerRangeProduct.Key]
	// A second address whose name sorts ahead of the local test cache's so that
	// reading the records in any order finds it first, holding the same bytes under
	// another name.
	other := filepath.Join(dir, "model-copy-"+cacheclient.StateName)
	body, err := os.ReadFile(filepath.Join(dir, chosen.File))
	if err != nil {
		t.Fatalf("read the installed model payload: %v", err)
	}
	if err := os.WriteFile(other, body, 0o600); err != nil {
		t.Fatalf("plant the second copy: %v", err)
	}
	late := chosen
	late.Base = "https://0.example"
	late.File = filepath.Base(other)
	if book.Products == nil {
		book.Products = map[string]map[string]cacheclient.State{}
	}
	book.Products[late.Base] = map[string]cacheclient.State{snapshot.LongerRangeProduct.Key: late}
	book.Sources[late.Base] = book.Sources[book.Active]
	raw, err := json.Marshal(book)
	if err != nil {
		t.Fatalf("write the book: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, cacheclient.StateName), raw, 0o600); err != nil {
		t.Fatalf("save the book: %v", err)
	}

	if got := installedPayloadFor(t, dir, snapshot.LongerRangeProduct); got != filepath.Join(dir, chosen.File) {
		t.Errorf("the answer is built from %s, not from what the selected cache sent", filepath.Base(got))
	}
	var trip bytes.Buffer
	if err := run([]string{"compare",
		"--gpx", writeStraightGPX(t), "--speed", "1",
		"--earliest", "2026-12-13T06:00:00Z", "--latest", "2026-12-13T06:30:00Z", "--spacing", "15m",
		"--now", "2026-12-13T06:20:00Z", "--dir", dir,
	}, &trip); err != nil {
		t.Fatalf("compare: %v\n%s", err, trip.String())
	}
	if strings.Contains(trip.String(), "which this answer did not ask") {
		t.Errorf("an answer built from the cache it selected still reported a substitution:\n%s", trip.String())
	}
}
