// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// The traveler's question before pointing a machine at somebody's cache: is it
// there, does it speak this protocol, does it have the forecast this command
// refreshes, and would it let this machine in (DESIGN.md 4.3.1, issue #1 story 35)?
// `cache test` answers it without installing anything, without choosing the
// endpoint, and without asking a second question of the cache.

func TestACacheTestSaysWhatTheCacheCanServe(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	var stdout bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", cache.address()}, &stdout); err != nil {
		t.Fatalf("testing a working cache: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"reachable",
		"protocol=" + protocol.Version,
		"serves " + "knmi/nl",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the answer never says %q:\n%s", want, out)
		}
	}
	// The address is repeated as the client read it, so what was tested is what the
	// traveler typed rather than something it happened to resolve to.
	if !strings.Contains(out, cache.address()) {
		t.Errorf("the answer does not name the cache it tested (%s):\n%s", cache.address(), out)
	}
}

// One request is the whole conversation: the catalog. Asking for a manifest or a
// payload would make the answer depend on which forecast is current, and would
// spend bandwidth on a question about reachability.
func TestACacheTestAsksTheCacheOneQuestion(t *testing.T) {
	var asked []string
	server := serveTrusted(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.Path)
		for _, header := range []string{"If-None-Match", "Cookie", "Referer", "X-Api-Key", "Authorization"} {
			if value := r.Header.Get(header); value != "" {
				t.Errorf("a connection test carried %s: %q", header, value)
			}
		}
		if r.URL.Path != "/api/v1/catalog.json" {
			http.NotFound(w, r)
			return
		}
		writeTestJSON(w, &protocol.Catalog{
			ProtocolVersion: protocol.Version,
			Catalog:         protocol.CatalogBody{ETag: `"catalog-1"`},
			// A real cache names where each entry is served, and a connection test
			// checks that the address is one under the base it was reached by
			// (docs/protocol.md: Catalog).
			Forecasts: []protocol.CatalogEntry{{
				ETag: `"latest-1"`, Provider: "knmi", Region: "nl", SchemaVersion: 1,
				Href: "api/v1/forecasts/knmi/nl/latest.json",
			}},
		})
	}))
	t.Cleanup(server.Close)

	var stdout bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", server.URL}, &stdout); err != nil {
		t.Fatalf("testing a working cache: %v\n%s", err, stdout.String())
	}
	if len(asked) != 1 {
		t.Errorf("a connection test made %d requests, want the catalog alone: %v", len(asked), asked)
	}
}

// A cache is chosen by its address and its credential, and nothing else. The
// provider's API is neither: it speaks no RainVector protocol, and a test is a
// request, so the address it dials is where a cache password would arrive
// (DESIGN.md 4.3; issue #1 stories 38 and 43; issue #52).
func TestACacheTestNeedsNoProviderKeyAndIgnoresOne(t *testing.T) {
	t.Setenv("KNMI_OPEN_DATA_API_KEY", "a-key-that-must-not-travel")
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	var stdout bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", cache.address()}, &stdout); err != nil {
		t.Fatalf("testing a cache with a provider key in the environment: %v\n%s", err, stdout.String())
	}
	// The option that used to name a provider endpoint is gone from the grammar,
	// and naming the provider's address as the cache is refused before anything
	// is dialled.
	for _, args := range [][]string{
		{"cache", "test", "--cache", cache.address(), "--api-url", "https://api.dataplatform.knmi.nl"},
		{"cache", "test", "--cache", "https://api.dataplatform.knmi.nl"},
		{"cache", "test", "--cache", "https://api.dataplatform.knmi.nl:443/knmi"},
	} {
		var refused bytes.Buffer
		if err := run(args, &refused); err == nil {
			t.Errorf("a connection test accepted %v:\n%s", args[2:], refused.String())
		}
	}
}

// The front door of a private cache is somebody else's software, and what it asks
// for is a user and a password. The credential comes from protected configuration,
// from a file nobody else on the machine can read, and it goes to the TLS address it
// was named beside and nowhere else (ADR 0004, issue #1 story 36): a working
// deployment's front door is met over TLS, end to end, in
// TestACacheBehindARealHTTPProxyAnswersToATraveler.
func TestACacheTestAnswersTheFrontDoorItWasConfiguredWith(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	door := frontDoor(t, "traveler", "sunny afternoon", "", cache.address())
	front := serveTrusted(t, door.around)

	// The pair in the file is offered to this address and to no other, over TLS, and
	// the door lets the request through with the credential removed from it.
	var accepted bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", front.URL,
		"--auth-file", writeCredentialFile(t, "traveler", "sunny afternoon")}, &accepted); err != nil {
		t.Fatalf("testing a cache behind its front door: %v\n%s", err, accepted.String())
	}
	if !strings.Contains(accepted.String(), "reachable") {
		t.Errorf("the answer is not that the cache is reachable:\n%s", accepted.String())
	}
	for _, seen := range door.all() {
		if seen.credential != "traveler" {
			t.Errorf("%s arrived at the front door as %q, not as the configured user", seen.path, seen.credential)
		}
	}

	// Without the file, the same cache answers the way a front door does, and the
	// answer says that is what happened.
	var refused bytes.Buffer
	err := run([]string{"cache", "test", "--cache", front.URL}, &refused)
	if !errors.Is(err, protocol.ErrUnauthorized) {
		t.Errorf("a cache that asked for a user was reported as %v, not as a refused credential\n%s", err, refused.String())
	}
	if !strings.Contains(err.Error(), "credential") {
		t.Errorf("the failure does not say a credential is what was missing: %v", err)
	}

	// A credential in the wrong file is still a secret in the wrong file, and it is
	// noticed before anything is asked of anybody.
	var loose bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", "https://cache.invalid/",
		"--auth-file", looseCredentialFile(t)}, &loose); err == nil {
		t.Errorf("a credential file readable by strangers was used:\n%s", loose.String())
	} else if !strings.Contains(err.Error(), "readable by group or others") {
		t.Errorf("a credential file with the wrong mode was refused as something else: %v", err)
	}
}

// The plaintext of this deployment is the hop between a proxy and the cache behind it,
// which this client is never on: on the far side of the front door there is a
// certificate to verify and, for a private cache, a credential to keep. So there is no
// address — not even this machine's own number — that either cache command will speak
// plaintext to, and it says so rather than connecting and hoping (ADR 0004,
// DESIGN.md 4.3.1).
func TestAPlaintextAddressIsRefusedBeforeAnyRequest(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	const because = "is not HTTPS"

	for _, args := range [][]string{
		{"cache", "test", "--cache", cache.plaintext()},
		{"refresh", "--cache", cache.plaintext(), "--dir", t.TempDir()},
	} {
		var stdout bytes.Buffer
		err := run(args, &stdout)
		if err == nil {
			t.Errorf("%v reached a cache over plaintext:\n%s", args, stdout.String())
			continue
		}
		if !strings.Contains(err.Error(), because) {
			t.Errorf("%v refused a plaintext address as something else: %v", args, err)
		}
	}
	if asked := cache.requests.all(); len(asked) != 0 {
		t.Errorf("refusing the plaintext address still asked the cache %d things", len(asked))
	}
}

// A test that fails is not a way to change which cache a machine uses: the record
// of what is installed, and of whose forecast that is, says the same thing
// afterwards as it said before, whether the command that failed was a connection
// test or a refresh (issue #1 stories 39, 40 and 41).
func TestAFailedTestAndAFailedRefreshLeaveTheChosenCacheAlone(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	dir := t.TempDir()
	var installed bytes.Buffer
	if err := run([]string{"refresh", "--cache", cache.address(), "--dir", dir}, &installed); err != nil {
		t.Fatalf("installing the snapshot this test protects: %v\n%s", err, installed.String())
	}
	before := directoryState(t, dir)

	var stdout bytes.Buffer
	if err := run([]string{"cache", "test", "--cache", closedAddress(t)}, &stdout); err == nil {
		t.Fatalf("a cache that is not there passed its connection test:\n%s", stdout.String())
	} else if !errors.Is(err, protocol.ErrUnavailable) {
		t.Errorf("an unreachable cache was reported as %v", err)
	}
	if got := directoryState(t, dir); got != before {
		t.Errorf("a failed connection test changed what this machine holds:\nbefore: %s\nafter:  %s", before, got)
	}
	if _, err := os.Stat(filepath.Join(dir, "cache.json")); err != nil {
		t.Errorf("the record the failed test was not entitled to touch is gone: %v", err)
	}

	// The same promise from the command that could have changed it: a refresh that
	// got nowhere leaves both the record of which cache this machine listens to and
	// that cache's own record of what it installed exactly as they were.
	if err := run([]string{"refresh", "--cache", closedAddress(t), "--dir", dir}, &stdout); err == nil {
		t.Fatal("a refresh from a cache that is not there succeeded")
	}
	if got := directoryState(t, dir); got != before {
		t.Errorf("a failed refresh changed what this machine holds:\nbefore: %s\nafter:  %s", before, got)
	}
}

// A credential file is one line of user:password, read as it was written and with
// nothing else in it (DESIGN.md 4.3, issue #1 story 36). What the password has to be
// to work is proved where a front door can say so, over TLS, in
// TestACacheBehindARealHTTPProxyAnswersToATraveler; what gets refused before any
// request is made is proved here.
func TestACredentialFileHoldsOneLineAndNothingElse(t *testing.T) {
	const address = "https://cache.invalid/"
	const because = "a credential file that is more than one line was used, and its extra content with it"

	for _, test := range []struct{ gives, because string }{
		{"traveler:sunny afternoon\nthe dog is called Bijt\n", because},
		// A blank continuation is a file that was left open in an editor, and a
		// carriage return inside the line is one header cannot carry.
		{"traveler:sunny afternoon\n  \n", because},
		// One line ending is how a text file ends; two are a file that goes on.
		{"traveler:sunny afternoon\n\n", because},
		{"traveler:sunny\r afternoon\n", because},
		{"sunny afternoon without anybody\n", "a credential file with no user in it was used"},
		{"", "an empty credential file was used"},
	} {
		path := filepath.Join(t.TempDir(), "credential")
		if err := os.WriteFile(path, []byte(test.gives), 0o600); err != nil {
			t.Fatal(err)
		}
		// The file has to be what stopped the command, rather than a host nobody
		// resolved: every refusal of a secret file names the file.
		var stdout bytes.Buffer
		if err := run([]string{"cache", "test", "--cache", address, "--auth-file", path}, &stdout); err == nil {
			t.Errorf("%s:\n%s", test.because, stdout.String())
		} else if !strings.Contains(err.Error(), path) {
			t.Errorf("%s, and the failure did not name the file: %v", test.because, err)
		}
	}
}

// frontDoor is what a reverse proxy puts in front of a RainVector cache: a challenge
// for whoever arrives without a credential, the mount prefix the cache is published
// under trimmed off on the way in, and forwarding for everybody else. It is real
// proxying rather than a mock of one, so the cache behind it is the same cache a
// traveler would run, asked the same way (ADR 0004).
func frontDoor(t *testing.T, user, password, mount, upstream string) *frontDoorLog {
	t.Helper()
	target := mustURL(t, upstream)
	proxy := &httputil.ReverseProxy{Rewrite: func(request *httputil.ProxyRequest) {
		// SetURL keeps the path the client asked for and changes only the origin,
		// which is the whole of what a RainVector front door does: the protocol's own
		// addresses are relative, so nothing in the documents has to know where it was
		// mounted (ADR 0004).
		request.SetURL(target)
	}}
	log := &frontDoorLog{}
	log.around = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sentUser, sentPassword, ok := r.BasicAuth()
		if !ok || sentUser != user || sentPassword != password {
			w.Header().Set("WWW-Authenticate", `Basic realm="rainvector"`)
			http.Error(w, "a user please", http.StatusUnauthorized)
			return
		}
		log.record(r.URL.Path, sentUser, r.Header.Clone())
		// What ends at the front door is the authentication as well as the TLS: the
		// request is forwarded without the credential, because the cache behind has no
		// account system to check it against (ADR 0004).
		r.Header.Del("Authorization")
		if mount != "" {
			if !strings.HasPrefix(r.URL.Path, mount+"/") {
				// The mount is the only thing this proxy forwards. A proxy that
				// guessed at something else would be a way into whatever else listens
				// upstream.
				http.NotFound(w, r)
				return
			}
			r.URL.Path = strings.TrimPrefix(r.URL.Path, mount)
		}
		proxy.ServeHTTP(w, r)
	})
	return log
}

// frontDoorLog is what a front door was asked for: the one place a traveler's
// credential can be seen arriving, and the one place the mount prefix still exists,
// because the cache behind it hears neither.
type frontDoorLog struct {
	around http.Handler
	mu     sync.Mutex
	seen   []frontDoorRequest
}

type frontDoorRequest struct {
	path       string
	credential string
	// headers is what arrived, before the door answered for it: the credential the
	// client sent belongs here and is what the door was asked to check, so this is
	// where a secret that should never have left the machine would first be seen.
	headers http.Header
}

func (l *frontDoorLog) record(path, credential string, headers http.Header) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seen = append(l.seen, frontDoorRequest{path: path, credential: credential, headers: headers})
}

func (l *frontDoorLog) all() []frontDoorRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]frontDoorRequest{}, l.seen...)
}

// mustURL is an address a test is about to hand to a proxy.
func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("%q is not a URL: %v", raw, err)
	}
	return parsed
}

// directoryState is everything a command's directory claims about what it holds,
// in one comparable string, whichever cache it was installed from.
func directoryState(t *testing.T, dir string) string {
	t.Helper()
	// Every byte in the directory, digest by digest. "The selection is unchanged" is a
	// claim about the whole of what this machine holds, and a comparison of chosen
	// fields is only as trustworthy as the fields somebody thought to list.
	var holds []string
	walk := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		digest, err := digestFile(path)
		if err != nil {
			return err
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		holds = append(holds, name+"="+digest)
		return nil
	})
	if walk != nil {
		return "unreadable directory: " + walk.Error()
	}
	slices.Sort(holds)
	raw, err := os.ReadFile(filepath.Join(dir, cacheclient.StateName))
	if err != nil {
		return "no " + cacheclient.StateName + ": " + err.Error()
	}
	book := cacheclient.Book{}
	if err := json.Unmarshal(raw, &book); err != nil {
		return "unreadable " + cacheclient.StateName + ": " + err.Error()
	}
	state := book.Answer(snapshot.NowcastProduct)
	digest, err := digestFile(filepath.Join(dir, state.File))
	if err != nil {
		return "unreadable payload " + state.File + ": " + err.Error()
	}
	// The record's own words, so that a failure says which promise broke rather than
	// only that two directory listings differ.
	return strings.Join(append(holds, strings.Join([]string{
		"answer", state.Base, state.File, digest, state.ETag,
		formatTime(state.Reference), formatTime(state.PublishedAt), state.Revision,
	}, " ")), "\n")
}

// writeCredentialFile is the protected configuration a private cache's credential
// lives in: one line, one owner.
func writeCredentialFile(t *testing.T, user, password string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cache-credential")
	if err := os.WriteFile(path, []byte(user+":"+password+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// looseCredentialFile is the same secret with the wrong mode, which the command
// refuses to read rather than use.
func looseCredentialFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "loose-credential")
	if err := os.WriteFile(path, []byte("traveler:sunny afternoon\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// closedAddress is an address on this machine where nothing listens.
func closedAddress(t *testing.T) string {
	t.Helper()
	server := serveTrusted(t, http.NotFoundHandler())
	url := server.URL
	server.Close()
	return url
}
