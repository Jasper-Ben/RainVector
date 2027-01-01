// SPDX-License-Identifier: MIT

package mobile

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/server/distribution"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
)

// Issue #17: the traveler's own cache. What the binding must prove about it
// is that the address decides everything — which host a request (and its
// credential) is sent to, whose snapshot an answer describes, and that
// nothing a self-hosted source does can reach, change or substitute the
// hosted one (criterion 1, 2 and 3; issue #1 stories 33, 35, 36, 39, 40).

// serving is a published cache with a witness: every request it answered,
// counted, and every Authorization header it was offered. A test that says
// "the other cache saw nothing" checks this and not the caller's word.
type serving struct {
	cache *servedCache
	hits  atomic.Int64
	auth  atomic.Value // string: the last Authorization header offered
}

func serveWitnessed(t *testing.T, payload []byte, publishedAt time.Time, user, password string) *serving {
	t.Helper()
	store, err := storage.Open(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("opening a cache store: %v", err)
	}
	if _, err := store.Publish(context.Background(), storage.Publication{
		Payload: payload, PublishedAt: publishedAt,
	}); err != nil {
		t.Fatalf("publishing to the cache store: %v", err)
	}
	witnessed := &serving{}
	witnessed.auth.Store("")
	inner := distribution.New(store)
	gate := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			witnessed.hits.Add(1)
			if header := r.Header.Get("Authorization"); header != "" {
				witnessed.auth.Store(header)
			}
			if user != "" {
				gotUser, gotPassword, ok := r.BasicAuth()
				if !ok || gotUser != user || gotPassword != password {
					w.Header().Set("WWW-Authenticate", `Basic realm="private"`)
					http.Error(w, "this cache asks who is asking", http.StatusUnauthorized)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
	server := httptest.NewUnstartedServer(gate(inner))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{theAuthority.certificate}}
	server.StartTLS()
	t.Cleanup(server.Close)
	witnessed.cache = &servedCache{t: t, store: store, server: server}
	return witnessed
}

func (s *serving) address() string { return s.cache.address() }

// TestTestCacheReportsAProtectedCacheAsUsable is the connection test as the
// settings screen uses it: a private cache on its own port and prefix,
// asking Basic Auth, answers as reachable — protocol version, what it
// serves, and the canonical spelling of the address that was tested, so the
// screen can show the traveler the mount their credential belongs to
// (issue #1 stories 34, 35 and 36; issue #17 criterion 1).
func TestTestCacheReportsAProtectedCacheAsUsable(t *testing.T) {
	private := serveWitnessed(t, published(t),
		time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), "cyclist", "rain-gates")

	out, err := TestCache(requestJSON(t, map[string]any{
		"base": private.address(), "user": "cyclist", "password": "rain-gates",
	}))
	if err != nil {
		t.Fatal(err)
	}
	answer := answerJSON(t, out)
	if answer["status"] != "ok" {
		t.Fatalf("a protected cache with the right credential failed the test: %v", answer)
	}
	if base, _ := answer["base"].(string); !strings.HasPrefix(base, "https://127.0.0.1") {
		t.Errorf("the answer does not name the tested endpoint: %q", base)
	}
	if answer["protocol"] != protocol.Version {
		t.Errorf("the cache claims protocol %v, not %s", answer["protocol"], protocol.Version)
	}
	forecasts, _ := answer["forecasts"].([]any)
	if len(forecasts) != 1 {
		t.Fatalf("the answer lists %v forecasts, want the one region served: %v", len(forecasts), answer)
	}
	entry, _ := forecasts[0].(map[string]any)
	if entry["provider"] != "knmi" || entry["region"] != "nl" {
		t.Errorf("the cache claims to serve %v/%v", entry["provider"], entry["region"])
	}
	if offered := offeredTo(private); !strings.HasPrefix(offered, "Basic ") {
		t.Errorf("the front door was offered %q, not a Basic credential", offered)
	}
}

// offeredTo is the Authorization header a witnessed cache was last given.
func offeredTo(s *serving) string {
	offered, _ := s.auth.Load().(string)
	return offered
}

// TestTestCacheNamesEveryWayAnEndpointCanFail is the actionable-errors half
// of criterion 1: each way a refresh would fail comes back as a kind the
// screen can explain — an address that cannot name a cache, nothing
// listening, a name that does not resolve, a certificate this machine will
// not vouch for, a refused credential, and a document this build cannot read
// (issue #1 story 35; issue #17 criterion 1).
func TestTestCacheNamesEveryWayAnEndpointCanFail(t *testing.T) {
	// A front door that was not opened for this traveler.
	private := serveWitnessed(t, published(t),
		time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), "cyclist", "rain-gates")
	// A port nothing listens on.
	dead := "https://127.0.0.1:9"
	// A name no resolver will answer.
	gone := "https://rainvector-cache.invalid."
	// A certificate this machine's authority did not sign.
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(untrusted.Close)
	// Something behind an HTTPS port that answers with neither catalog nor
	// protocol: a proxy front door pointed at the wrong upstream.
	garbage := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "<html>a server index, not a cache</html>")
	}))
	garbage.TLS = &tls.Config{Certificates: []tls.Certificate{theAuthority.certificate}}
	garbage.StartTLS()
	t.Cleanup(garbage.Close)
	otherRegion := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.Catalog{
			ProtocolVersion: protocol.Version,
			Forecasts:       []protocol.CatalogEntry{{Provider: "dwd", Region: "de"}},
		})
	}))
	otherRegion.TLS = &tls.Config{Certificates: []tls.Certificate{theAuthority.certificate}}
	otherRegion.StartTLS()
	t.Cleanup(otherRegion.Close)
	emptyCatalog := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.Catalog{ProtocolVersion: protocol.Version, Forecasts: []protocol.CatalogEntry{}})
	}))
	emptyCatalog.TLS = &tls.Config{Certificates: []tls.Certificate{theAuthority.certificate}}
	emptyCatalog.StartTLS()
	t.Cleanup(emptyCatalog.Close)
	missingCatalog := httptest.NewUnstartedServer(http.NotFoundHandler())
	missingCatalog.TLS = &tls.Config{Certificates: []tls.Certificate{theAuthority.certificate}}
	missingCatalog.StartTLS()
	t.Cleanup(missingCatalog.Close)

	for _, one := range []struct {
		address string
		kind    string
	}{
		{"http://cache.example/rainvector/", "address"},
		{"https://user:hunter2@cache.example/", "address"},
		{"https://cache.example/?debug=1", "address"},
		{dead, "unavailable"},
		{gone, "unknown-host"},
		{untrusted.URL, "untrusted"},
		{garbage.URL, "incompatible"},
		{otherRegion.URL, "missing-region"},
		{emptyCatalog.URL, "missing-region"},
		{missingCatalog.URL, "missing-catalog"},
	} {
		out, err := TestCache(requestJSON(t, map[string]any{"base": one.address}))
		if err != nil {
			t.Fatalf("TestCache(%s): %v", one.address, err)
		}
		answer := answerJSON(t, out)
		if got := mustKind(t, answer); got != one.kind {
			t.Errorf("%s failed as %q, want %q (%v)", one.address, got, one.kind, answer["message"])
		}
	}

	out, err := TestCache(requestJSON(t, map[string]any{
		"base": private.address(), "user": "cyclist", "password": "wrong",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if kind := mustKind(t, answerJSON(t, out)); kind != "unauthorized" {
		t.Errorf("a refused credential failed as %q, want unauthorized", kind)
	}
}

// TestTestCacheChoosesNothing: a connection test is a question. It installs
// nothing, remembers nothing, and moves no snapshot — a traveler can probe
// any address without that probe becoming a source or a forecast
// (issue #1 story 41; issue #17 criterion 1).
func TestTestCacheChoosesNothing(t *testing.T) {
	private := serveWitnessed(t, published(t),
		time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), "", "")
	dir := t.TempDir()

	out, err := TestCache(requestJSON(t, map[string]any{"base": private.address()}))
	if err != nil {
		t.Fatal(err)
	}
	if answerJSON(t, out)["status"] != "ok" {
		t.Fatalf("the test of a serving cache failed: %v", out)
	}
	statusRaw, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": dir, "base": private.address()}))
	if err != nil {
		t.Fatal(err)
	}
	if status := answerJSON(t, statusRaw); status["installed"] != false {
		t.Errorf("a connection test left a machine claiming an installed snapshot: %v", status)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("a connection test wrote into a directory: %v (%v)", entries, err)
	}
}

// TestValidateCacheAddressRefusesWhatAnAddressMayNotSay is criterion 1's
// first line: the settings screen can say "that is not a cache address"
// before anything asks a question — and the one spelling it accepts comes
// back canonical, so the mount the credential is offered to is the spelling
// the directory will remember (issue #1 story 34; issue #17 criterion 1).
func TestValidateCacheAddressRefusesWhatAnAddressMayNotSay(t *testing.T) {
	for _, one := range []struct {
		raw, want string
	}{
		{"https://cache.example", "https://cache.example/"},
		{"https://cache.example:8443", "https://cache.example:8443/"},
		{"https://proxy.example/rainvector", "https://proxy.example/rainvector/"},
		{"https://proxy.example/rainvector/", "https://proxy.example/rainvector/"},
	} {
		out, err := ValidateCacheAddress(requestJSON(t, map[string]any{"base": one.raw}))
		if err != nil {
			t.Fatal(err)
		}
		answer := answerJSON(t, out)
		if answer["ok"] != true || answer["canonical"] != one.want {
			t.Errorf("%s came back %v, want the canonical %s", one.raw, answer, one.want)
		}
	}
	for _, bad := range []string{
		"", // an empty field is a keystroke, and it gets an answer, not a crash
		"http://cache.example/",
		"https://cyclist:rain-gates@cache.example/",
		"https://cache.example/rainvector?token=1",
		"https://cache.example/../other/",
		"https://cache.example//rainvector/",
		"https:///rainvector/",
		"https://:443/",
		"https://cache.example:65536/",
		"https://cache.example:0/",
		"cache.example",
	} {
		out, err := ValidateCacheAddress(requestJSON(t, map[string]any{"base": bad}))
		if err != nil {
			t.Fatal(err)
		}
		if answer := answerJSON(t, out); answer["ok"] != false {
			t.Errorf("%s was accepted as an address: %v", bad, answer)
		}
	}
	// The empty draft asks the same question of a connection test, and it
	// is refused before any socket is even considered (issue #17 criterion 1).
	out, err := TestCache(requestJSON(t, map[string]any{"base": ""}))
	if err != nil {
		t.Fatal(err)
	}
	if answer := answerJSON(t, out); answer["status"] != "failed" || answer["kind"] != "address" {
		t.Errorf("testing no address came back %v, want a failure of kind address", answer)
	}
}

// TestRefreshPresentsItsCredentialToItsOwnCacheAlone is criterion 2's
// scoping rule proven where it cannot be faked — at the far ends: the
// private cache records the Basic header it was offered, and the hosted
// cache records every request it ever saw. Refreshing the private cache,
// even in a directory that first learned weather from the hosted one, must
// leave the hosted witness empty and its bytes untouched
// (issue #1 stories 36 and 39; issue #17 criterion 3).
func TestRefreshPresentsItsCredentialToItsOwnCacheAlone(t *testing.T) {
	february := payloadOfPair(t, "RAD_NL25_RAC_FM_202602150000.h5", "RAD_NL25_RAC_RT_202602150000.h5")
	hosted := serveWitnessed(t, february,
		time.Date(2026, 2, 15, 0, 5, 0, 0, time.UTC), "", "")
	private := serveWitnessed(t, published(t),
		time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), "cyclist", "rain-gates")
	dir := t.TempDir()

	if answer := refresh(t, hosted.address(), dir); !installedNowcast(t, answer) {
		t.Fatalf("installing from the hosted cache: %v", answer)
	}
	hostedHits := hosted.hits.Load()

	out, err := RefreshFromCache(requestJSON(t, map[string]any{
		"base": private.address(), "dir": dir, "user": "cyclist", "password": "rain-gates",
	}))
	if err != nil {
		t.Fatal(err)
	}
	answer := answerJSON(t, out)
	if !installedNowcast(t, answer) {
		t.Fatalf("refreshing the private cache answered %v", answer)
	}
	if offered := offeredTo(private); !strings.HasPrefix(offered, "Basic ") {
		t.Errorf("the private front door was offered %q", offered)
	}
	if extra := hosted.hits.Load() - hostedHits; extra != 0 {
		t.Errorf("a self-hosted refresh sent %d requests to the hosted cache", extra)
	}
	if offered := offeredTo(hosted); offered != "" {
		t.Errorf("a private password reached the hosted cache: %q", offered)
	}
}

// TestSelfHostedRefreshFailureNeverNamesTheHostedSnapshot is criterion 3's
// wording half: with the hosted forecast installed and the private cache
// refusing, the failed answer belongs to the failed source — no installed
// snapshot, no "keeping", and a note that says plainly that what the
// directory holds came from somebody else (issue #1 stories 40 and 41;
// issue #17 criterion 3).
func TestSelfHostedRefreshFailureNeverNamesTheHostedSnapshot(t *testing.T) {
	hosted := serveWitnessed(t, published(t),
		time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), "", "")
	dir := t.TempDir()
	if answer := refresh(t, hosted.address(), dir); !installedNowcast(t, answer) {
		t.Fatalf("installing the hosted fixture: %v", answer)
	}

	out, err := RefreshFromCache(requestJSON(t, map[string]any{
		"base": "https://127.0.0.1:9", "dir": dir,
	}))
	if err != nil {
		t.Fatal(err)
	}
	answer := answerJSON(t, out)
	if kind := mustKind(t, answer); kind != "unavailable" {
		t.Errorf("the dead private cache failed as %q", kind)
	}
	if _, there := productOf(t, answer, "nowcast")["installed"]; there {
		t.Errorf("the failed self-hosted refresh reported the hosted snapshot as installed: %v", answer)
	}
	if _, there := productOf(t, answer, "nowcast")["snapshot"]; there {
		t.Errorf("a failure claimed a snapshot: %v", answer)
	}
	if notes, _ := productOf(t, answer, "nowcast")["notes"].([]any); !containsNote(notes, "also holds a snapshot from") {
		t.Errorf("the answer did not say whose forecast the directory holds: %v", answer)
	}
}

// TestSwitchingSourcesKeepsWeatherAnsweringWithDisclosure is issue #43
// criterion 5's offline half: two caches in one directory, and the weather
// keeps answering whichever of them stands selected. The new source is
// answered by the installed forecast until an explicit refresh moves it —
// with its age shown, each block naming the cache its bytes came from, and
// a note saying the answer did not ask that cache. The old source keeps
// exactly what it delivered, without the note; a stale offer on the new one
// is refused with its kept-elsewhere weather named as elsewhere; and only a
// refresh that the selected cache answers moves which record vouches.
func TestSwitchingSourcesKeepsWeatherAnsweringWithDisclosure(t *testing.T) {
	december := serveWitnessed(t, published(t),
		time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), "", "")
	february := payloadOfPair(t, "RAD_NL25_RAC_FM_202602150000.h5", "RAD_NL25_RAC_RT_202602150000.h5")
	private := serveWitnessed(t, february,
		time.Date(2026, 2, 15, 0, 5, 0, 0, time.UTC), "", "")
	dir := t.TempDir()
	if answer := refresh(t, december.address(), dir); !installedNowcast(t, answer) {
		t.Fatalf("installing from the first cache: %v", answer)
	}

	// The new source stands selected, and has been asked nothing: the
	// installed forecast answers its status, aged and attributed as ever.
	statusRaw, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": dir, "base": private.address()}))
	if err != nil {
		t.Fatal(err)
	}
	status := answerJSON(t, statusRaw)
	if status["installed"] != true {
		t.Fatalf("a source change cost the traveler the installed forecast: %v", status)
	}
	held := productOf(t, status, "nowcast")
	if held["reference"] != referenceTime {
		t.Errorf("the kept forecast lost its reference time: %v", held)
	}
	if from, _ := held["base"].(string); strings.TrimRight(from, "/") != strings.TrimRight(december.address(), "/") {
		t.Errorf("the answer credits %v for weather %s delivered", from, december.address())
	}
	if asked := private.hits.Load(); asked != 0 {
		t.Errorf("a status asked of the new source dialled it %d times", asked)
	}
	// The address check the settings editor runs on every typed address is
	// lexical: the traveler's own new address can be checked while looking
	// at the old source's weather without the witness ever ringing (issue
	// #43 criterion 7's binding half).
	if v, err := ValidateCacheAddress(requestJSON(t, map[string]any{"base": private.address()})); err != nil {
		t.Fatal(err)
	} else if answer := answerJSON(t, v); answer["ok"] != true {
		t.Errorf("the local address check refused the address it was shown: %v", answer)
	}
	if asked := private.hits.Load(); asked != 0 {
		t.Errorf("the local address check dialled the cache %d times", asked)
	}
	// The installed weather answers a trip for the new source too — offline.
	route, err := BuildTimedRoute([]byte(straightGPX), 1, 15, false)
	if err != nil {
		t.Fatal(err)
	}
	evaluation, err := EvaluateTrip(requestJSON(t, map[string]any{
		"timedRoute": json.RawMessage(route), "dir": dir, "base": private.address(),
		"departure": "2026-12-13T06:00:00Z", "now": "2026-12-13T06:00:00Z",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if answer := answerJSON(t, evaluation); answer["installed"] != true {
		t.Errorf("a trip for the new source could not be answered from the installed forecast: %v", answer)
	}
	if asked := private.hits.Load(); asked != 0 {
		t.Errorf("an offline evaluation dialled the new source %d times", asked)
	}
	// The old source still answers for exactly what it delivered — and says
	// nothing about answering for another, because it is answering for itself.
	heldRaw, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": dir, "base": december.address()}))
	if err != nil {
		t.Fatal(err)
	}
	if answer := answerJSON(t, heldRaw); answer["installed"] != true {
		t.Errorf("the first source lost its record when the traveler looked elsewhere: %v", answer)
	} else if from, _ := productOf(t, answer, "nowcast")["base"].(string); strings.TrimRight(from, "/") != strings.TrimRight(december.address(), "/") {
		t.Errorf("a source answering for itself credited some other cache: %v", answer)
	}

	// And its older weather: the new cache's February offer is refused by
	// the rollback floor, and what the refusal keeps belongs to December's
	// cache — named as elsewhere, never as this source's snapshot.
	out, err := RefreshFromCache(requestJSON(t, map[string]any{"base": private.address(), "dir": dir}))
	if err != nil {
		t.Fatal(err)
	}
	answer := answerJSON(t, out)
	if answer["status"] != "ok" || productOf(t, answer, "nowcast")["status"] != "keeping" {
		t.Fatalf("the older offer was not kept out: %v", answer)
	}
	if _, there := productOf(t, answer, "nowcast")["snapshot"]; there {
		t.Errorf("the kept snapshot was presented as the new source's weather: %v", answer)
	}
	notes, _ := productOf(t, answer, "nowcast")["notes"].([]any)
	if !containsNote(notes, "not from the cache you selected") {
		t.Errorf("the answer did not name whose snapshot it kept: %v", answer)
	}
	// A refresh that installed nothing newer moved no answer: the status
	// still stands on December's record and still says so.
	if againRaw, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": dir, "base": private.address()})); err == nil {
		again := answerJSON(t, againRaw)
		if from, _ := productOf(t, again, "nowcast")["base"].(string); strings.TrimRight(from, "/") != strings.TrimRight(december.address(), "/") {
			t.Errorf("a keeping refresh moved the answer to %v: %v", from, again)
		}
	} else {
		t.Fatal(err)
	}

	// The act that does move it: a refresh this cache answers installs its
	// record, the same weather now stands under the selected address, and
	// the disclosure retires because nothing answers for another.
	home := serveWitnessed(t, published(t),
		time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC), "", "")
	moved := refresh(t, home.address(), dir)
	if moved["status"] != "ok" {
		t.Fatalf("refreshing the third cache failed: %v", moved)
	}
	atHomeRaw, err := SnapshotStatus(requestJSON(t, map[string]any{"dir": dir, "base": home.address()}))
	if err != nil {
		t.Fatal(err)
	}
	atHome := answerJSON(t, atHomeRaw)
	if from, _ := productOf(t, atHome, "nowcast")["base"].(string); strings.TrimRight(from, "/") != strings.TrimRight(home.address(), "/") {
		t.Errorf("the explicit refresh did not move the answer to the selected cache: %v", atHome)
	}
	if notes, _ := atHome["notes"].([]any); containsNote(notes, "did not ask") {
		t.Errorf("an answer from the selected cache carried a disclosure anyway: %v", atHome)
	}
}

// TestBaseScopedReadsRefuseAnAddressThatCannotBeOne keeps a mis-set-up
// source loud: a status, evaluation or comparison whose named source is not
// an address at all ends in a refusal rather than quietly answering from
// whichever cache last visited the directory.
func TestBaseScopedReadsRefuseAnAddressThatCannotBeOne(t *testing.T) {
	dir := installFixture(t)
	// Every request is otherwise valid, so the only thing wrong with each
	// answer is the address — the refusal named here is the address one,
	// not whatever earlier complaint the missing field would have earned.
	route, err := BuildTimedRoute([]byte(straightGPX), 1, 15, false)
	if err != nil {
		t.Fatal(err)
	}
	asked := []struct {
		name string
		call func() (string, error)
	}{
		{"status", func() (string, error) {
			return SnapshotStatus(requestJSON(t, map[string]any{"dir": dir, "base": "cache on the hill"}))
		}},
		{"evaluation", func() (string, error) {
			return EvaluateTrip(requestJSON(t, map[string]any{
				"timedRoute": json.RawMessage(route), "dir": dir, "base": "http://cache.example/",
				"departure": referenceTime, "now": referenceTime,
			}))
		}},
		{"comparison", func() (string, error) {
			return CompareDepartures(requestJSON(t, map[string]any{
				"timedRoute": json.RawMessage(route), "dir": dir, "base": "https://cache.example:65536/",
				"earliest": "2026-12-13T06:00:00Z", "latest": "2026-12-13T06:20:00Z", "now": referenceTime,
			}))
		}},
	}
	for _, one := range asked {
		_, err := one.call()
		if err == nil {
			t.Errorf("a %s about an address that cannot be one answered without refusing", one.name)
			continue
		}
		if !strings.Contains(err.Error(), "cache address") {
			t.Errorf("the %s refused for the wrong reason: %v", one.name, err)
		}
	}
}

func containsNote(notes []any, want string) bool {
	for _, note := range notes {
		if text, _ := note.(string); strings.Contains(text, want) {
			return true
		}
	}
	return false
}

// The next two helpers keep a child process's answers apart from the
// parent's witnesses; see offline_test.go for the namespace the child runs
// in.

// TestSelfHostedSourceSurvivesNoNetworkAndSubstitutesNothing extends
// #14's claim with #17's rule: in a process with no route to anywhere, a
// refresh of the private cache fails — and the failure changes nothing of
// the traveler's weather. A private source that has never delivered is
// answered from the forecast already on the machine, named as the hosted
// cache's weather and never vouched for by the private address (issue #43
// criterion 5); nothing was substituted over the wire, because no code path
// could reach anything (issue #1 stories 29, 39 and 40; issue #17 criterion
// 3; issue #52).
func TestSelfHostedSourceSurvivesNoNetworkAndSubstitutesNothing(t *testing.T) {
	const childEnv = "RAINVECTOR_MOBILE_SELFHOSTED_CHILD"
	if dir := os.Getenv(childEnv); dir != "" {
		selfHostedWithoutANetwork(t, dir, os.Getenv(offlineAddressEnv))
		return
	}
	if out, err := exec.Command("unshare", "--map-root-user", "--net", "--", "true").CombinedOutput(); err != nil {
		t.Skipf("this system forbids the network namespace this test runs in (%v): %s",
			err, strings.TrimSpace(string(out)))
	}
	cache := servePublished(t, published(t), time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC))
	dir := t.TempDir()
	if answer := refresh(t, cache.address(), dir); !installedNowcast(t, answer) {
		t.Fatalf("installing the fixture: %v", answer)
	}

	cmd := exec.Command("unshare", "--map-root-user", "--net", "--", os.Args[0],
		"-test.run=^"+t.Name()+"$", "-test.v")
	cmd.Env = append(os.Environ(), childEnv+"="+dir, offlineAddressEnv+"="+cache.address())
	out, err := cmd.CombinedOutput()
	t.Log("the network-disabled half:\n" + string(out))
	if err != nil {
		t.Errorf("the self-hosted source did not survive a networkless process: %v\n%s", err, out)
	}
}

func selfHostedWithoutANetwork(t *testing.T, dir, hosted string) {
	t.Helper()
	assertNoWayOut(t, hosted)

	const private = "https://private-cache.invalid/"
	out, err := RefreshFromCache(requestJSON(t, map[string]any{"base": private, "dir": dir}))
	if err != nil {
		t.Fatalf("RefreshFromCache: %v", err)
	}
	answer := answerJSON(t, out)
	if answer["status"] != "failed" {
		t.Fatalf("a refresh with no network answered %v, not failed", answer["status"])
	}
	for _, key := range []string{"nowcast", "longer-range"} {
		if _, there := productOf(t, answer, key)["snapshot"]; there {
			t.Errorf("a refresh that reached nobody installed a %s: %v", key, answer)
		}
	}

	route, err := BuildTimedRoute([]byte(straightGPX), 1, 15, false)
	if err != nil {
		t.Fatal(err)
	}
	// The self-hosted source has never delivered weather. The installed
	// forecast answers anyway — offline, aged, and named as the hosted
	// cache's, which is what keeps a failed or absent source from costing
	// the traveler an answer they already paid for (issue #43 criterion 5).
	tripRaw, err := EvaluateTrip(requestJSON(t, map[string]any{
		"timedRoute": json.RawMessage(route), "dir": dir, "base": private,
		"departure": "2026-12-13T06:00:00Z", "now": "2026-12-13T06:00:00Z",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if held := answerJSON(t, tripRaw); held["installed"] != true {
		t.Errorf("the installed forecast stopped answering for the private source: %v", held)
	} else if from, _ := productOf(t, held, "nowcast")["base"].(string); from == private {
		t.Errorf("the private source was let to vouch for the hosted snapshot: %v", held)
	}
	// The hosted source the machine was refreshed from still answers, aged
	// and all, because the failed refresh disturbed nothing (issue #1
	// stories 25 and 41).
	full, err := EvaluateTrip(requestJSON(t, map[string]any{
		"timedRoute": json.RawMessage(route), "dir": dir, "base": hosted,
		"departure": "2026-12-13T06:00:00Z", "now": "2026-12-13T06:00:00Z",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if answer := answerJSON(t, full); answer["installed"] != true || answer["estimate"] != true {
		t.Errorf("the failed refresh changed the hosted source's answer: %v", answer)
	}
}

// TestTheProviderAPIIsNotACache is issue #52's bound on the bindings: the only
// address a phone may name is a RainVector cache, and the KNMI Open Data
// endpoint — however its host is spelled, ported or mounted — is refused
// before a request is built. Two things follow, and both are witnessed here:
// a cache password can never be offered to the provider, and a refresh that
// names the provider changes nothing about what this directory holds or
// contacted (DESIGN.md 4.3; the guard that outlives the deleted key path).
func TestTheProviderAPIIsNotACache(t *testing.T) {
	february := payloadOfPair(t, "RAD_NL25_RAC_FM_202602150000.h5", "RAD_NL25_RAC_RT_202602150000.h5")
	hosted := serveWitnessed(t, february,
		time.Date(2026, 2, 15, 0, 5, 0, 0, time.UTC), "", "")
	dir := t.TempDir()
	if answer := refresh(t, hosted.address(), dir); !installedNowcast(t, answer) {
		t.Fatalf("installing from the hosted cache: %v", answer)
	}
	hostedHits := hosted.hits.Load()
	book, err := os.ReadFile(dir + "/cache.json")
	if err != nil {
		t.Fatal(err)
	}

	for _, address := range []string{
		"https://api.dataplatform.knmi.nl/",
		"https://API.DataPlatform.KNMI.NL:443/open-data/",
	} {
		out, err := RefreshFromCache(requestJSON(t, map[string]any{
			"base": address, "dir": dir, "user": "cyclist", "password": "rain-gates",
		}))
		if err != nil {
			t.Fatal(err)
		}
		answer := answerJSON(t, out)
		if kind := mustKind(t, answer); kind != "address" {
			t.Errorf("%s failed as %q, not as an address", address, kind)
		}
		if message, _ := answer["message"].(string); !strings.Contains(message, "not a RainVector cache") {
			t.Errorf("%s was refused without naming what it is: %q", address, message)
		}

		out, err = TestCache(requestJSON(t, map[string]any{
			"base": address, "user": "cyclist", "password": "rain-gates",
		}))
		if err != nil {
			t.Fatal(err)
		}
		if message, _ := answerJSON(t, out)["message"].(string); !strings.Contains(message, "not a RainVector cache") {
			t.Errorf("testing %s did not refuse it as the provider: %v", address, answerJSON(t, out))
		}
	}

	if extra := hosted.hits.Load() - hostedHits; extra != 0 {
		t.Errorf("refusing the provider sent %d requests to the hosted cache", extra)
	}
	if after, err := os.ReadFile(dir + "/cache.json"); err != nil || string(after) != string(book) {
		t.Errorf("a refused address changed what the directory remembers: %v", err)
	}
}
