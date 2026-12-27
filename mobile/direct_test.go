// SPDX-License-Identifier: MIT

package mobile

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/direct"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
	"github.com/Jasper-Ben/RainVector/internal/server/ingest"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// A KNMI Open Data fake small enough for the binding's needs: the listing
// the API answers by name range, one signed download link per file, and the
// bytes — and a standing tripwire: anything this server is asked for that is
// not its Open Data surface fails the test, because the direct path has no
// business asking anybody else anything (issue #18 criterion 3).
type directFake struct {
	t         *testing.T
	server    *httptest.Server
	files     map[string]map[string]*directFile // "dataset@version" → name → file
	key       string
	apiHits   int32
	downloads int32
}

type directFile struct {
	body         []byte
	created      time.Time
	lastModified time.Time
	// serve, when set, answers the signed request instead of the body:
	// one file's lie about what a download looks like.
	serve func(http.ResponseWriter, *http.Request)
}

func newDirectFake(t *testing.T, key string) *directFake {
	fake := &directFake{t: t, files: map[string]map[string]*directFile{}, key: key}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(fake.server.Close)
	return fake
}

func (fake *directFake) set(dataset, version, name string, file *directFile) {
	key := dataset + "@" + version
	if fake.files[key] == nil {
		fake.files[key] = map[string]*directFile{}
	}
	fake.files[key][name] = file
}

// delete takes one record out of one dataset's listing, the way an
// expired-into-retention file vanishes from the newest page.
func (fake *directFake) delete(dataset, version, name string) {
	delete(fake.files[dataset+"@"+version], name)
}

// touch moves one file's lastModified, the way a correction lands on a
// listing.
func (fake *directFake) touch(dataset, version, name string, at time.Time) {
	fake.files[dataset+"@"+version][name].lastModified = at
}

func (fake *directFake) downloadHits() int { return int(atomic.LoadInt32(&fake.downloads)) }
func (fake *directFake) apiRequestHits() int {
	return int(atomic.LoadInt32(&fake.apiHits))
}

func (fake *directFake) serve(w http.ResponseWriter, r *http.Request) {
	fake.t.Helper()
	if strings.HasPrefix(r.URL.Path, "/signed/") {
		if got := r.Header.Get("Authorization"); got != "" {
			fake.t.Errorf("the download request carried Authorization %q", got)
		}
		atomic.AddInt32(&fake.downloads, 1)
		name := strings.TrimPrefix(r.URL.Path, "/signed/")
		for _, files := range fake.files {
			if file, ok := files[name]; ok {
				if file.serve != nil {
					file.serve(w, r)
					return
				}
				w.Write(file.body)
				return
			}
		}
		http.NotFound(w, r)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/open-data/v1/") {
		fake.t.Errorf("the direct path asked the fake KNMI for %s, which is not the Open Data API", r.URL.Path)
		http.NotFound(w, r)
		return
	}
	atomic.AddInt32(&fake.apiHits, 1)
	if r.Header.Get("Authorization") != fake.key {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/url"):
		stripped := strings.TrimSuffix(r.URL.Path, "/url")
		name := stripped[strings.LastIndex(stripped, "/")+1:]
		found := false
		for _, files := range fake.files {
			if _, ok := files[name]; ok {
				found = true
			}
		}
		if !found {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"contentType":"application/x-hdf5","size":"0","temporaryDownloadUrl":"%s/signed/%s?signature=knmi-test-token"}`,
			fake.server.URL, name)
	case strings.HasSuffix(r.URL.Path, "/files"):
		path := strings.TrimPrefix(r.URL.Path, "/open-data/v1/datasets/")
		cut := strings.Index(path, "/versions/")
		dataset, version := path[:cut], path[cut+len("/versions/"):len(path)-len("/files")]
		files := fake.files[dataset+"@"+version]
		query := r.URL.Query()
		var kept []*directFile
		var names []string
		for name := range files {
			if begin := query.Get("begin"); begin != "" && name < begin {
				continue
			}
			if end := query.Get("end"); end != "" && name > end {
				continue
			}
			names = append(names, name)
		}
		byName := make(map[string]*directFile, len(names))
		for _, name := range names {
			byName[name] = files[name]
		}
		// The API sorts by fixed-width filename, in the direction it is
		// asked for; both the listing and the exact-name lookup depend on
		// honouring it.
		descending := query.Get("sorting") != "asc"
		for i := range names {
			for j := i + 1; j < len(names); j++ {
				if (names[i] < names[j]) == descending {
					names[i], names[j] = names[j], names[i]
				}
			}
		}
		if max, err := strconv.Atoi(query.Get("maxKeys")); err == nil && len(names) > max {
			names = names[:max]
		}
		for _, name := range names {
			kept = append(kept, byName[name])
		}
		parts := make([]string, 0, len(kept))
		for i, file := range kept {
			parts = append(parts, fmt.Sprintf(`{"filename":%q,"size":%d,"created":%q,"lastModified":%q}`,
				names[i], len(file.body),
				file.created.Format(time.RFC3339), file.lastModified.Format(time.RFC3339)))
		}
		w.Write([]byte(`{"isTruncated":false,"resultCount":` + strconv.Itoa(len(kept)) +
			`,"maxResults":` + strconv.Itoa(len(kept)) + `,"files":[` + strings.Join(parts, ",") + `]}`))
	default:
		http.NotFound(w, r)
	}
}

// directFixturePair is the committed December pair with the publication
// records KNMI vouches for beside it in testdata, which is what the fake
// lists so installs earn the same records the bracket check re-reads.
func directFixturePair(t *testing.T) (fmName, rtName string, fmBytes, rtBytes []byte, fm, rt knmi.FileRevision) {
	t.Helper()
	raw, err := os.ReadFile(testdata + "domain-mask-revisions.json")
	if err != nil {
		t.Fatal(err)
	}
	var records map[string]knmi.FileRevision
	if err := json.Unmarshal(raw, &records); err != nil {
		t.Fatal(err)
	}
	fmName, rtName = forecastFixture, accumulationFixture
	if fmBytes, err = os.ReadFile(testdata + fmName); err != nil {
		t.Fatal(err)
	}
	if rtBytes, err = os.ReadFile(testdata + rtName); err != nil {
		t.Fatal(err)
	}
	return fmName, rtName, fmBytes, rtBytes, records[fmName], records[rtName]
}

// directRefresh calls RefreshDirect for one directory and returns its
// decoded answer, naming the loopback fake as the transport's far side.
func directRefresh(t *testing.T, fake *directFake, key, dir string) map[string]any {
	t.Helper()
	out, err := RefreshDirect(requestJSON(t, map[string]any{
		"base":     direct.SourceName,
		"dir":      dir,
		"key":      key,
		"endpoint": fake.server.URL,
	}))
	if err != nil {
		t.Fatalf("RefreshDirect: %v", err)
	}
	return answerJSON(t, out)
}

// TestRefreshDirectInstallsWhatTheCachePathWouldPublish is issue #18
// criterion 4 at the binding seam: the same source file normalized by the
// two paths lands on one digest — the phone keeps the snapshot, not the
// provider's pair (ADR 0005) — so the offline reader that answers on a
// cache's word answers on the direct one identically. The on-device cost of
// that reader remains #27's and #25's to measure; nothing here claims the
// provider-policy gate is resolved.
func TestRefreshDirectInstallsWhatTheCachePathWouldPublish(t *testing.T) {
	const key = "direct-install-key"
	fmName, rtName, fmBytes, rtBytes, fm, rt := directFixturePair(t)
	fake := newDirectFake(t, key)
	fake.set(knmi.RadarForecastDataset, knmi.RadarForecastVersion, fmName,
		&directFile{body: fmBytes, created: fm.Created, lastModified: fm.LastModified})
	fake.set(knmi.DomainMaskDataset, knmi.DomainMaskVersion, rtName,
		&directFile{body: rtBytes, created: rt.Created, lastModified: rt.LastModified})

	dir := t.TempDir()
	answer := directRefresh(t, fake, key, dir)
	if answer["status"] != "refreshed" {
		t.Fatalf("the first direct refresh did not install: %v", answer)
	}
	snap, _ := answer["snapshot"].(map[string]any)
	if snap == nil || snap["file"] == nil || snap["digest"] == nil {
		t.Fatalf("a refreshed answer names no snapshot: %v", answer)
	}
	if snap["base"] != direct.SourceName {
		t.Errorf("the snapshot names its source %v, not direct access: %v", snap["base"], answer)
	}
	if snap["revision"] != fmName {
		t.Errorf("the answer names the provider file %v, want %s", snap["revision"], fmName)
	}
	if _, err := os.Stat(filepath.Join(dir, "direct.json")); err != nil {
		t.Errorf("the install record is missing: %v", err)
	}
	for _, raw := range []string{fmName, rtName} {
		if _, err := os.Stat(filepath.Join(dir, raw)); !os.IsNotExist(err) {
			t.Errorf("the raw provider file %s was retained; direct mode keeps snapshots (ADR 0005)", raw)
		}
	}

	// The byte-for-byte claim: this payload is what the cache publisher's
	// encoder writes for the same pair, and what a cache refresh of that
	// publication installs — one digest under three names. payloadOfPair
	// is the same knmi.Open → WithDomainMask → snapshot.KNMI → Encode
	// sequence the server's ingestion runs on the same two files
	// (internal/server/ingest/ingest.go's publishPair), so the phone's
	// answer and the server's are the same normalization stated twice.
	published := payloadOfPair(t, fmName, rtName)
	want := snapshot.PayloadDigest(published)
	if snap["digest"] != want {
		t.Errorf("the direct install hashes to %v, not the publisher's %s for the same pair", snap["digest"], want)
	}
	if snap["file"] != snapshot.PayloadFileName(want) {
		t.Errorf("the payload is %v, want the digest-addressed %s", snap["file"], snapshot.PayloadFileName(want))
	}
	cache := servePublished(t, published, referenceMoment())
	viaCache := refresh(t, cache.address(), filepath.Join(t.TempDir(), "weather"))
	if viaCache["status"] != "refreshed" {
		t.Fatalf("installing the same pair through the cache path: %v", viaCache)
	}
	installed, _ := viaCache["snapshot"].(map[string]any)
	if installed["digest"] != want {
		t.Errorf("the same source file normalized for a cache hashes to %v, not %s", installed["digest"], want)
	}
}

// TestRefreshDirectAnswersEveryFailureWithoutMovingAnything is issue #18
// criterion 2 at the binding seam: a refused key, a quota wall, a dead wire
// and a malformed file each get a kind an app can say something about, an
// age that did not move, and no new source anywhere.
func TestRefreshDirectAnswersEveryFailureWithoutMovingAnything(t *testing.T) {
	const key = "direct-failure-key"
	fmName, rtName, fmBytes, rtBytes, fm, rt := directFixturePair(t)
	fake := newDirectFake(t, key)
	fake.set(knmi.RadarForecastDataset, knmi.RadarForecastVersion, fmName,
		&directFile{body: fmBytes, created: fm.Created, lastModified: fm.LastModified})
	fake.set(knmi.DomainMaskDataset, knmi.DomainMaskVersion, rtName,
		&directFile{body: rtBytes, created: rt.Created, lastModified: rt.LastModified})
	dir := t.TempDir()
	if answer := directRefresh(t, fake, key, dir); answer["status"] != "refreshed" {
		t.Fatalf("installing the fixture: %v", answer)
	}
	before := snapshotStatusOf(t, dir, direct.SourceName)
	digestOf := func() string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(dir, before["file"].(string)))
		if err != nil {
			t.Fatal(err)
		}
		return snapshot.PayloadDigest(raw)
	}
	installedDigest := digestOf()

	t.Run("credential", func(t *testing.T) {
		fake.key = "rotated-away" // the provider moved on; the traveler's key did not
		defer func() { fake.key = key }()
		downloadsBefore := fake.downloadHits()
		answer := directRefresh(t, fake, key, dir)
		if got := mustKind(t, answer); got != "credential" {
			t.Errorf("a refused key answered kind %q", got)
		}
		if strings.Contains(answer["message"].(string), "rotated-away") {
			t.Errorf("the refusal echoes the key: %v", answer["message"])
		}
		if fake.downloadHits() != downloadsBefore {
			t.Error("a refused key still downloaded weather")
		}
		installed, _ := answer["installed"].(map[string]any)
		if installed == nil || installed["digest"] != installedDigest {
			t.Errorf("an authentication failure did not state what it left untouched: %v", answer)
		}
		if digestOf() != installedDigest {
			t.Error("an authentication failure changed the installed snapshot")
		}
	})

	t.Run("quota", func(t *testing.T) {
		limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7200")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer limited.Close()
		out, err := RefreshDirect(requestJSON(t, map[string]any{
			"base": direct.SourceName, "dir": dir, "key": key, "endpoint": limited.URL,
		}))
		if err != nil {
			t.Fatal(err)
		}
		answer := answerJSON(t, out)
		if got := mustKind(t, answer); got != "quota" {
			t.Errorf("a quota wall answered kind %q", got)
		}
		if !strings.Contains(answer["message"].(string), "2h0m0s") {
			t.Errorf("the quota answer carries no advice the traveler can wait by: %v", answer["message"])
		}
		if digestOf() != installedDigest {
			t.Error("a quota wall changed the installed snapshot")
		}
	})

	t.Run("network", func(t *testing.T) {
		down := httptest.NewServer(http.NotFoundHandler())
		down.Close()
		answer := directRefresh(t, &directFake{t: t, server: down, key: key}, key, dir)
		if got := mustKind(t, answer); got != "network" {
			t.Errorf("a dead endpoint answered kind %q, want the wire named", got)
		}
		if digestOf() != installedDigest {
			t.Error("a network failure changed the installed snapshot")
		}
	})

	t.Run("invalid", func(t *testing.T) {
		badName := "RAD_NL25_RAC_FM_202612140000.h5"
		badCompanion := "RAD_NL25_RAC_RT_202612140000.h5"
		later := fm.Created.AddDate(0, 0, 1)
		fake.set(knmi.RadarForecastDataset, knmi.RadarForecastVersion, badName,
			&directFile{body: []byte("this is not HDF5"), created: later, lastModified: later})
		fake.set(knmi.DomainMaskDataset, knmi.DomainMaskVersion, badCompanion,
			&directFile{body: rtBytes, created: later, lastModified: later})
		defer func() {
			fake.delete(knmi.RadarForecastDataset, knmi.RadarForecastVersion, badName)
			fake.delete(knmi.DomainMaskDataset, knmi.DomainMaskVersion, badCompanion)
		}()
		answer := directRefresh(t, fake, key, dir)
		// With a sound snapshot installed, a malformed newer file is a
		// keeping that names what it refused, not a failure.
		if answer["status"] != "keeping" {
			t.Errorf("a malformed newer file answered %v, want keeping: %v", answer["status"], answer)
		}
		notes, _ := answer["notes"].([]any)
		mentioned := false
		for _, note := range notes {
			if strings.Contains(fmt.Sprint(note), badName) {
				mentioned = true
			}
		}
		if !mentioned {
			t.Errorf("the kept answer never named the file it refused: %v", answer["notes"])
		}
		if digestOf() != installedDigest {
			t.Error("a malformed candidate replaced the installed snapshot")
		}

		// With nothing installed, the same refusal is a failure of kind
		// invalid: the provider's files were the problem, not the wire or
		// the key. The sound pair is out of this provider's page, so the
		// refusal is all there is to report.
		badFake := newDirectFake(t, key)
		badFake.set(knmi.RadarForecastDataset, knmi.RadarForecastVersion, badName,
			&directFile{body: []byte("this is not HDF5"), created: later, lastModified: later})
		badFake.set(knmi.DomainMaskDataset, knmi.DomainMaskVersion, badCompanion,
			&directFile{body: rtBytes, created: later, lastModified: later})
		answer = directRefresh(t, badFake, key, t.TempDir())
		if got := mustKind(t, answer); got != "invalid" {
			t.Errorf("files that refuse to normalize answered kind %q: %v", got, answer)
		}
	})
}

// countingListener ticks the counter for every connection, so an attempt
// that dies before the first byte — a TLS handshake with no certificate to
// trust, say — still leaves evidence the guard had better have stopped.
type countingListener struct {
	net.Listener
	hits *int32
}

func (l countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		atomic.AddInt32(l.hits, 1)
	}
	return conn, err
}

// TestRefreshDirectNeedsAKeyAndANamedSource: the guards a miswired UI would
// trip — a deleted key, a cache address on the direct call, a wrong host on
// the transport — each answered before the provider is asked anything.
func TestRefreshDirectNeedsAKeyAndANamedSource(t *testing.T) {
	fake := newDirectFake(t, "unused")
	dir := t.TempDir()

	out, err := RefreshDirect(requestJSON(t, map[string]any{
		"base": direct.SourceName, "dir": dir, "endpoint": fake.server.URL,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := mustKind(t, answerJSON(t, out)); got != "credential" {
		t.Errorf("a missing key answered kind %q", got)
	}
	if hits := fake.apiRequestHits(); hits != 0 {
		t.Errorf("without a key the provider was asked %d times", hits)
	}

	out, err = RefreshDirect(requestJSON(t, map[string]any{
		"base": "https://cache.example/", "dir": dir, "key": "whatever",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := mustKind(t, answerJSON(t, out)); got != "address" {
		t.Errorf("a cache address on the direct call answered kind %q", got)
	}

	out, err = RefreshDirect(requestJSON(t, map[string]any{
		"base": direct.SourceName, "dir": dir, "key": "whatever", "endpoint": "http://weather.example.org",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := mustKind(t, answerJSON(t, out)); got != "address" {
		t.Errorf("an off-KNMI endpoint answered kind %q", got)
	}
}

// TestRedirectsAndContentQuotaAnswerTheirKind is issue #18 criterion 3's
// remaining transport edge: a provider-side handoff steered at a RainVector
// service the device knows is refused at the redirect — named, not dialed —
// and a quota wall stated by the content host is the same quota kind the
// API's own 429 is.
func TestRedirectsAndContentQuotaAnswerTheirKind(t *testing.T) {
	const key = "direct-transport-key"
	fmName, rtName, _, rtBytes, fm, rt := directFixturePair(t)
	fake := newDirectFake(t, key)
	// The refused service is a decoy that really answers, and counts: a
	// test that passed only because the open internet refused instead
	// would prove nothing.
	var hits int32
	decoyListener, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback for the decoy:", err)
	}
	decoy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	decoy.Listener.Close()
	decoy.Listener = countingListener{decoyListener, &hits} // connections count too:
	decoy.StartTLS()                                        // a TLS failure is still an attempt
	defer decoy.Close()
	fake.set(knmi.RadarForecastDataset, knmi.RadarForecastVersion, fmName,
		&directFile{created: fm.Created, lastModified: fm.LastModified, serve: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "https://"+decoyListener.Addr().String()+"/elsewhere.h5")
			w.WriteHeader(http.StatusFound)
		}})
	fake.set(knmi.DomainMaskDataset, knmi.DomainMaskVersion, rtName,
		&directFile{body: rtBytes, created: rt.Created, lastModified: rt.LastModified})
	// The fake answers at 127.0.0.1; the decoy is handed out under its
	// other loopback name, so the signed link itself clears the refusal
	// and it is the redirect the guard must stop.
	decoyHost := decoyListener.Addr().String()
	out, err := RefreshDirect(requestJSON(t, map[string]any{
		"base": direct.SourceName, "dir": t.TempDir(), "key": key,
		"endpoint": fake.server.URL, "blockHosts": []string{decoyHost},
	}))
	if err != nil {
		t.Fatal(err)
	}
	answer := answerJSON(t, out)
	if answer["status"] != "failed" {
		t.Fatalf("a handoff to a refused host answered %v: %v", answer["status"], answer)
	}
	if message, _ := answer["message"].(string); !strings.Contains(message, decoyHost) {
		t.Errorf("the refusal does not name the host it walked away from: %v", answer["message"])
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Errorf("the refused host was dialed %d times", n)
	}
	if _, ok := answer["snapshot"]; ok {
		t.Error("the refused handoff installed something")
	}

	fake.set(knmi.RadarForecastDataset, knmi.RadarForecastVersion, fmName,
		&directFile{created: fm.Created, lastModified: fm.LastModified, serve: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7200")
			w.WriteHeader(http.StatusTooManyRequests)
		}})
	answer = directRefresh(t, fake, key, t.TempDir())
	if got := mustKind(t, answer); got != "quota" {
		t.Errorf("a quota wall at the content host answered kind %q: %v", got, answer)
	}
	if message, _ := answer["message"].(string); !strings.Contains(message, "2h0m0s") {
		t.Errorf("the content host's wait did not reach the answer: %v", answer["message"])
	}
}

// TestDirectInstallsWhatServerIngestionPublishes is issue #18 criterion 4
// read as it sounds: the same two source files run through the two
// producers — a cache's ingestion loop (internal/server/ingest over the
// same fake provider) and the phone's binding — and both answers hash to
// one digest.
func TestDirectInstallsWhatServerIngestionPublishes(t *testing.T) {
	const key = "direct-ingest-parity-key"
	fmName, rtName, fmBytes, rtBytes, fm, rt := directFixturePair(t)
	fake := newDirectFake(t, key)
	fake.set(knmi.RadarForecastDataset, knmi.RadarForecastVersion, fmName,
		&directFile{body: fmBytes, created: fm.Created, lastModified: fm.LastModified})
	fake.set(knmi.DomainMaskDataset, knmi.DomainMaskVersion, rtName,
		&directFile{body: rtBytes, created: rt.Created, lastModified: rt.LastModified})

	store, err := storage.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	provider := &opendata.Client{BaseURL: fake.server.URL, APIKey: key}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = ingest.Run(ctx, &ingest.Options{Store: store, Provider: provider, PollInterval: 10 * time.Millisecond})
	}()
	serverDigest := ""
	deadline := time.Now().Add(30 * time.Second)
	for serverDigest == "" {
		if manifest, _, err := store.Manifest(context.Background(), "knmi", "nl"); err == nil {
			serverDigest = manifest.Snapshot.SHA256
		}
		if time.Now().After(deadline) {
			t.Fatal("the ingestion loop published nothing from the fake provider")
		}
		time.Sleep(10 * time.Millisecond)
	}

	answer := directRefresh(t, fake, key, t.TempDir())
	snap, _ := answer["snapshot"].(map[string]any)
	if snap == nil {
		t.Fatalf("the direct refresh installed nothing: %v", answer)
	}
	if snap["digest"] != serverDigest {
		t.Errorf("for the same source file the phone installed %v where server ingestion published %s",
			snap["digest"], serverDigest)
	}
}

// TestTheCachePathsRefuseTheKNMIEndpoint is issue #18 criterion 3's other
// edge: neither a cache refresh nor a cache test speaks to KNMI, so no
// password and no protocol call can travel there by mistake — the refusal
// arrives before any request, with the pointer to where a key does belong.
func TestTheCachePathsRefuseTheKNMIEndpoint(t *testing.T) {
	dir := t.TempDir()
	out, err := RefreshFromCache(requestJSON(t, map[string]any{"base": "https://api.dataplatform.knmi.nl", "dir": dir}))
	if err != nil {
		t.Fatal(err)
	}
	if got := mustKind(t, answerJSON(t, out)); got != "address" {
		t.Errorf("a cache refresh aimed at KNMI answered kind %q", got)
	}
	out, err = TestCache(requestJSON(t, map[string]any{"base": "https://api.dataplatform.knmi.nl", "user": "u", "password": "p"}))
	if err != nil {
		t.Fatal(err)
	}
	if got := mustKind(t, answerJSON(t, out)); got != "address" {
		t.Errorf("a cache test aimed at KNMI answered kind %q", got)
	}
	// The guard compares the host, not one spelling of it: a password
	// must not travel to KNMI because someone added a port, a capital, or
	// the formal trailing dot.
	for _, spelling := range []string{
		"https://API.dataplatform.knmi.nl", "https://api.dataplatform.knmi.nl:443", "https://api.dataplatform.knmi.nl.",
	} {
		out, err = TestCache(requestJSON(t, map[string]any{"base": spelling, "user": "u", "password": "p"}))
		if err != nil {
			t.Fatal(err)
		}
		if got := mustKind(t, answerJSON(t, out)); got != "address" {
			t.Errorf("a cache test aimed at %s answered kind %q, want address", spelling, got)
		}
	}
}

// TestDirectStatusAndEvaluationReadTheDirectRecordAlone is issue #18
// criterion 3 where the answers actually live: a snapshot another source
// left in the same directory is not direct mode's weather, and direct
// mode's snapshot is nobody else's — the installed or not verdict comes
// from the named source's record in whichever file it is kept.
func TestDirectStatusAndEvaluationReadTheDirectRecordAlone(t *testing.T) {
	const key = "direct-namespace-key"
	fmName, rtName, fmBytes, rtBytes, fm, rt := directFixturePair(t)
	fake := newDirectFake(t, key)
	fake.set(knmi.RadarForecastDataset, knmi.RadarForecastVersion, fmName,
		&directFile{body: fmBytes, created: fm.Created, lastModified: fm.LastModified})
	fake.set(knmi.DomainMaskDataset, knmi.DomainMaskVersion, rtName,
		&directFile{body: rtBytes, created: rt.Created, lastModified: rt.LastModified})
	dir := t.TempDir()
	if answer := directRefresh(t, fake, key, dir); answer["status"] != "refreshed" {
		t.Fatalf("installing the fixture: %v", answer)
	}

	status := snapshotStatusOf(t, dir, direct.SourceName)
	if status["installed"] != true || status["usable"] != true {
		t.Fatalf("the direct install is not what the status says the direct source holds: %v", status)
	}
	if status["base"] != direct.SourceName {
		t.Errorf("the status names the weather's source %v", status["base"])
	}
	if status["reference"] != referenceTime {
		t.Errorf("the status says reference %v, want %s", status["reference"], referenceTime)
	}
	if list, _ := status["provenance"].([]any); len(list) == 0 {
		t.Error("the status carries no provenance from the payload")
	}

	cache := servePublished(t, payloadOfPair(t, fmName, rtName), referenceMoment())
	if status := snapshotStatusOf(t, dir, cache.address()); status["installed"] == true {
		t.Errorf("a cache-only question was answered from the direct record: %v", status)
	}

	route, err := BuildTimedRoute([]byte(straightGPX), 1, 15, false)
	if err != nil {
		t.Fatal(err)
	}
	out, err := EvaluateTrip(requestJSON(t, map[string]any{
		"timedRoute": json.RawMessage(route), "dir": dir, "base": direct.SourceName,
		"departure": "2026-12-13T06:00:00Z", "now": "2026-12-13T06:00:00Z",
	}))
	if err != nil {
		t.Fatal(err)
	}
	answer := answerJSON(t, out)
	if answer["installed"] != true || answer["complete"] != true {
		t.Errorf("the trip did not evaluate complete on the direct install: %v", answer)
	}
	out, err = EvaluateTrip(requestJSON(t, map[string]any{
		"timedRoute": json.RawMessage(route), "dir": dir, "base": cache.address(),
		"departure": "2026-12-13T06:00:00Z", "now": "2026-12-13T06:00:00Z",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if answer := answerJSON(t, out); answer["installed"] == true {
		t.Errorf("an evaluation for the cache source was answered from the direct install: %v", answer)
	}

	// The other direction: a directory whose weather came only from a
	// cache says direct mode holds nothing.
	cacheDir := t.TempDir()
	if answer := refresh(t, cache.address(), cacheDir); answer["status"] != "refreshed" {
		t.Fatalf("installing through the cache: %v", answer)
	}
	if status := snapshotStatusOf(t, cacheDir, direct.SourceName); status["installed"] == true {
		t.Errorf("direct mode was credited with the cache's snapshot: %v", status)
	}
}

// TestTestKNMIAsksTheProviderOnce is the criterion-1 validation: the key's
// verdict comes from KNMI's own answer to one bounded listing, never from a
// RainVector service and never from a download.
func TestTestKNMIAsksTheProviderOnce(t *testing.T) {
	const key = "direct-test-key"
	fmName, rtName, fmBytes, rtBytes, fm, rt := directFixturePair(t)
	fake := newDirectFake(t, key)
	fake.set(knmi.RadarForecastDataset, knmi.RadarForecastVersion, fmName,
		&directFile{body: fmBytes, created: fm.Created, lastModified: fm.LastModified})
	fake.set(knmi.DomainMaskDataset, knmi.DomainMaskVersion, rtName,
		&directFile{body: rtBytes, created: rt.Created, lastModified: rt.LastModified})

	out, err := TestKNMI(requestJSON(t, map[string]any{
		"base": direct.SourceName, "key": key, "endpoint": fake.server.URL,
	}))
	if err != nil {
		t.Fatal(err)
	}
	answer := answerJSON(t, out)
	if answer["status"] != "ok" {
		t.Fatalf("a valid key did not pass the test: %v", answer)
	}
	if answer["latestFile"] != fmName {
		t.Errorf("the ok answer names the newest file %v, want %s", answer["latestFile"], fmName)
	}
	if hits := fake.apiRequestHits(); hits != 1 {
		t.Errorf("the validation asked the provider %d times, want one listing", hits)
	}
	if hits := fake.downloadHits(); hits != 0 {
		t.Errorf("the validation downloaded %d files", hits)
	}

	fake.key = "rotated-away" // the provider moved on; the traveler's key did not
	out, err = TestKNMI(requestJSON(t, map[string]any{
		"base": direct.SourceName, "key": key, "endpoint": fake.server.URL,
	}))
	if err != nil {
		t.Fatal(err)
	}
	if got := mustKind(t, answerJSON(t, out)); got != "credential" {
		t.Errorf("a refused key answered kind %q at the test", got)
	}
}

// The variables the network-disabled child is handed: the directory to
// install into. The fake provider and its bytes are made inside the child,
// because a loopback the child itself can reach is the most any process
// with no route can reach.
const directOfflineDirectoryEnv = "RAINVECTOR_MOBILE_DIRECT_DIRECTORY"

// TestDirectRefreshAndFailureMakeNoOtherRequests is issue #18 criterion 3
// in the shape Go can prove on this machine: direct mode's success — and a
// direct mode failure — both run to their answers inside a process whose
// only interface is loopback, so no RainVector endpoint could have been
// contacted on either path, and the install still answers offline.
func TestDirectRefreshAndFailureMakeNoOtherRequests(t *testing.T) {
	if dir := os.Getenv(directOfflineDirectoryEnv); dir != "" {
		directWorkWithoutANetwork(t, dir)
		return
	}
	if out, err := exec.Command("unshare", "--map-root-user", "--net", "--", "ip", "link", "set", "lo", "up").CombinedOutput(); err != nil {
		t.Skipf("this system forbids the namespace or the loopback this test runs on (%v): %s",
			err, strings.TrimSpace(string(out)))
	}
	cmd := exec.Command("unshare", "--map-root-user", "--net", "--", os.Args[0],
		"-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), directOfflineDirectoryEnv+"="+t.TempDir())
	out, err := cmd.CombinedOutput()
	t.Log("the direct-mode networkless half:\n" + string(out))
	if err != nil {
		t.Errorf("direct refresh with no network failed: %v\n%s", err, out)
	}
}

func directWorkWithoutANetwork(t *testing.T, dir string) {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("this process cannot see which network interfaces it has, so it cannot claim to have none: %v", err)
	}
	for _, one := range interfaces {
		if one.Flags&net.FlagLoopback == 0 {
			t.Fatalf("a process meant to have no network holds the interface %s", one.Name)
		}
	}
	const key = "direct-offline-key"
	fmName, rtName, fmBytes, rtBytes, fm, rt := directFixturePair(t)
	// A fresh namespace has the loopback interface but no address on it
	// until it is brought up; without this there is no loopback to have.
	if out, err := exec.Command("ip", "link", "set", "lo", "up").CombinedOutput(); err != nil {
		t.Fatalf("this namespace cannot bring its loopback up (%v): %s", err, strings.TrimSpace(string(out)))
	}
	// A second loopback server, reached by no code path: the one address
	// in this namespace the direct module could waste a request on and
	// still succeed at, so a hit on it would prove a leak even if the
	// interface census could not see one.
	var decoyHits int32
	decoy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&decoyHits, 1)
		t.Errorf("the direct path asked a server it was never given: %s %s", r.Method, r.URL.Path)
	}))
	defer decoy.Close()
	fake := newDirectFake(t, key)
	fake.set(knmi.RadarForecastDataset, knmi.RadarForecastVersion, fmName,
		&directFile{body: fmBytes, created: fm.Created, lastModified: fm.LastModified})
	fake.set(knmi.DomainMaskDataset, knmi.DomainMaskVersion, rtName,
		&directFile{body: rtBytes, created: rt.Created, lastModified: rt.LastModified})
	if answer := directRefresh(t, fake, key, dir); answer["status"] != "refreshed" {
		t.Fatalf("the loopback-only install failed: %v", answer)
	}
	if answer := snapshotStatusOf(t, dir, direct.SourceName); answer["installed"] != true {
		t.Fatalf("the installed snapshot is not there to evaluate: %v", answer)
	}
	fake.key = "rotated-away" // the provider moved on; the traveler's key did not
	if answer := directRefresh(t, fake, key, dir); answer["kind"] != "credential" {
		t.Fatalf("the failing path did not answer credential: %v", answer)
	}
	if answer := snapshotStatusOf(t, dir, direct.SourceName); answer["installed"] != true {
		t.Fatalf("the failure moved what stands installed: %v", answer)
	}
	// Every request both halves made landed on the loopback fake, and a
	// process with one interface could not have made any other.
	if hits := fake.apiRequestHits(); hits < 2 {
		t.Fatalf("the fake was asked %d times; the refreshes spoke to nobody", hits)
	}
	if hits := atomic.LoadInt32(&decoyHits); hits != 0 {
		t.Errorf("a server no path was given was asked %d times", hits)
	}
}

// snapshotStatusOf calls SnapshotStatus for one source and returns its
// decoded answer.
func snapshotStatusOf(t *testing.T, dir, base string) map[string]any {
	t.Helper()
	out, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": dir, "base": base}))
	if err != nil {
		t.Fatalf("SnapshotStatus(%s): %v", base, err)
	}
	return answerJSON(t, out)
}

func referenceMoment() time.Time {
	at, err := time.Parse(time.RFC3339, referenceTime)
	if err != nil {
		panic(err)
	}
	return at
}
