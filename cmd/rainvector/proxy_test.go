// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
)

// What an operator actually runs and what a traveler actually configures, together:
// RainVector answering HTTP on a private address, and somebody else's reverse proxy
// in front terminating TLS, asking for a user and password, and mounting the whole
// thing below a path prefix (DESIGN.md 4.3.1, ADR 0004, issue #1 stories 34, 36 and
// 47). The proxy is a real proxy, the certificate is one this test made and the
// client is told to trust the ordinary way, and the cache behind it is the
// publisher's own store and handler — because the place this can go wrong is the
// seam between the three, and a mock cannot disagree with anything about a seam.

// The child half of the end-to-end run re-executes this test binary with these, and
// trusts the certificate authority they name through the operating system's trust
// store rather than through anything in this program's own code.
const (
	trustCAEnv       = "RAINVECTOR_TEST_TRUST_CA"
	privateCacheAEnv = "RAINVECTOR_TEST_CACHE_A"
	privateCacheBEnv = "RAINVECTOR_TEST_CACHE_B"
	credentialAEnv   = "RAINVECTOR_TEST_CREDENTIAL_A"
	credentialBEnv   = "RAINVECTOR_TEST_CREDENTIAL_B"
	wrongCredential  = "RAINVECTOR_TEST_WRONG_CREDENTIAL"
	privateDirectory = "RAINVECTOR_TEST_DIRECTORY"
	// Where the child leaves its record of the directory before the refused refresh.
	// Outside that directory, so that comparing every byte of it afterwards is a
	// comparison of what the command could touch and nothing else.
	stateProbeEnv = "RAINVECTOR_TEST_STATE_PROBE"

	// The marker for the second child half: the same commands, from a machine that
	// trusts nothing this test made.
	expectUntrusted = "RAINVECTOR_TEST_EXPECT_UNTRUSTED"

	// A provider key the child is run with, so that "no cache ever hears a KNMI key"
	// is a thing that could have gone wrong and been seen.
	providerKeyInUse = "a-key-that-must-not-travel"

	// Every private cache built here answers to a user of its own, which is what
	// makes "a credential is offered only to the endpoint it was named beside" a thing
	// the two front doors could contradict. The password's last character is a space
	// on purpose: a file read as one line has to hand that password over exactly as
	// it was written.
	frontUserA    = "traveler"
	frontUserB    = "mirror"
	frontPassword = "sunny afternoon "
)

// TestACacheBehindARealHTTPProxyAnswersToATraveler runs the whole deployment: two
// independent caches, each behind its own HTTPS front door with its own mount
// prefix, with this command on the far side of both. The traveler tests the first,
// refreshes from it, switches to the second, and then meets a front door that
// refuses the credential — which must change nothing at all.
func TestACacheBehindARealHTTPProxyAnswersToATraveler(t *testing.T) {
	if os.Getenv(trustCAEnv) != "" {
		travelerInTheChildProcess(t)
		return
	}

	authority := newCertificateAuthority(t)
	december := publication{
		payload: payloadOfPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5"),
		at:      time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
	}
	// Two caches that have never spoken to each other: separate stores, separate
	// fronts, and the same forecast each derived from the provider on its own. The
	// publication times differ, so their validators do too, and a borrowed validator
	// would then show up as a record that does not match the document it came from.
	first := servePrivateCache(t, t.TempDir(), "/rainvector", frontUserA, authority, december)
	second := servePrivateCache(t, t.TempDir(), "/rain", frontUserB, authority, publication{
		payload: december.payload,
		at:      december.at.Add(3 * time.Minute),
	})

	dir := t.TempDir()
	// Where the child leaves the directory's state before the refresh it must survive
	// unchanged; the child is told the path, this half reads it back.
	probe := filepath.Join(t.TempDir(), "state-before-the-refused-refresh")
	command := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	command.Env = append(os.Environ(),
		trustCAEnv+"="+authority.file,
		privateCacheAEnv+"="+first.address,
		privateCacheBEnv+"="+second.address,
		credentialAEnv+"="+writeCredentialFile(t, frontUserA, frontPassword),
		credentialBEnv+"="+writeCredentialFile(t, frontUserB, frontPassword),
		wrongCredential+"="+writeWrongCredentialFile(t),
		privateDirectory+"="+dir,
		stateProbeEnv+"="+probe,
	)
	out, err := command.CombinedOutput()
	t.Log("the traveler's own run:\n" + string(out))
	if err != nil {
		t.Fatalf("running the commands a traveler would run failed: %v\n%s", err, out)
	}

	// The control that says the run above really verified a certificate: the same
	// front door, from a machine that was never told to trust this authority, which
	// is what an ordinary laptop looks like. Verification is required rather than
	// merely available, so this traveler is turned away at the TLS and never gets to
	// the front door at all (DESIGN.md 4.3.1: normal certificate validation, never
	// disabled).
	refused := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
	// Whatever this machine happens to trust is irrelevant here: the one trust store
	// that matters is the test's own authority, and this child is not told about it.
	refused.Env = append(withoutTrust(os.Environ()),
		trustCAEnv+"="+authority.file,
		privateCacheAEnv+"="+first.address,
		credentialAEnv+"="+writeCredentialFile(t, frontUserA, frontPassword),
		expectUntrusted+"=1",
	)
	out, err = refused.CombinedOutput()
	t.Log("the same cache, untrusted:\n" + string(out))
	if err != nil {
		t.Fatalf("checking that an untrusted cache is refused failed: %v\n%s", err, out)
	}

	// Both endpoints ended up with a record, naming the same bytes, each carrying
	// the validator its own cache issued: the forecast was not fetched twice, and no
	// record borrowed another cache's answer (issue #1 story 40).
	one, two := recordFor(t, dir, first.address), recordFor(t, dir, second.address)
	switch {
	case one.File == "" || two.File == "":
		t.Fatalf("the two caches did not both come to a record: %+v and %+v", one, two)
	case one.File != two.File:
		t.Errorf("the same forecast was written twice, once per cache: %s and %s", one.File, two.File)
	case one.ETag == "" || one.ETag == two.ETag:
		t.Errorf("the records state the validators %q and %q, which is not one per cache", one.ETag, two.ETag)
	}
	if digest, err := digestFile(filepath.Join(dir, one.File)); err != nil {
		t.Error(err)
	} else if want := digestOf(december.payload); digest != want {
		t.Errorf("the snapshot installed through a proxy is %s, the published payload is %s", digest, want)
	}

	// The bytes travelled once. A file named by its own digest would look the same
	// however many times it was fetched, so the claim is checked where it can fail:
	// the second cache was asked about a forecast this machine already held, and
	// answered with a manifest rather than with the payload again
	// (issue #1 story 40).
	if asked := payloadsAsked(first); asked != 1 {
		t.Errorf("the first cache was asked for the payload %d times, want once", asked)
	}
	if asked := payloadsAsked(second); asked != 0 {
		t.Errorf("the payload was fetched %d more times from the second cache, which had nothing new to say", asked)
	}
	// And neither cache was ever asked with the other's validator: the records differ
	// because each states what its own cache issued, not because one repeated what it
	// had been told elsewhere.
	if wasOffered(second, one.ETag) || wasOffered(first, two.ETag) {
		t.Errorf("a validator was offered to a cache that never issued it: %q and %q", one.ETag, two.ETag)
	}
	// And each record states the validator its own cache answers with now, asked
	// straight of that cache rather than of the client: a record that had been written
	// under the other endpoint's name would state the other's answer here.
	if mine, answers := one.ETag, manifestETag(t, first); mine != answers {
		t.Errorf("%s's record states %q, and that cache answers with %s", first.address, mine, answers)
	}
	if mine, answers := two.ETag, manifestETag(t, second); mine != answers {
		t.Errorf("%s's record states %q, and that cache answers with %s", second.address, mine, answers)
	}

	// What the front doors were asked for, and what the caches behind them heard.
	for _, deployment := range []*privateCache{first, second} {
		front := deployment.front.all()
		if len(front) == 0 {
			t.Errorf("%s: the front door saw nothing, so nothing went through it", deployment.address)
		}
		for _, seen := range front {
			if !strings.HasPrefix(seen.path, deployment.mount+"/") {
				t.Errorf("the front door at %s was asked for %s, outside its mount", deployment.address, seen.path)
			}
			// Each front door knows one user, and each command named the credential
			// file of the endpoint it was given: a credential travelling to the wrong
			// deployment would show up here as the wrong name at the wrong door
			// (issue #1 story 36).
			if seen.credential != deployment.user {
				t.Errorf("%s arrived at %s as %q, whose front door knows only %q",
					seen.path, deployment.address, seen.credential, deployment.user)
			}
			// One header, exactly, and no other secret in any of what arrived: a
			// credential offered twice is a client that is asking twice, and a
			// provider key this far out is the mistake story 38 is about, seen where
			// it would first be noticed.
			if values := seen.headers.Values("Authorization"); len(values) != 1 {
				t.Errorf("%s arrived at %s with %d Authorization headers where one credential was configured",
					seen.path, deployment.address, len(values))
			}
			for name, values := range seen.headers {
				for _, value := range values {
					if strings.Contains(value, providerKeyInUse) {
						t.Errorf("a provider key arrived at the front door at %s in %s: %s", seen.path, name, value)
					}
				}
			}
		}
		for _, line := range deployment.cache.log.all() {
			if strings.HasPrefix(line.path, deployment.mount+"/") {
				t.Errorf("the mount prefix was passed on to the cache itself: %s", line.path)
			}
			if line.query != "" {
				t.Errorf("%s?%s: a cache request carried a query", line.path, line.query)
			}
			// The front door answers the challenge itself and forwards the request
			// without the credential, which is what ADR 0004 means by terminating
			// authentication at the proxy. What must never appear on this wire at any
			// depth, in any header, is the provider key (DESIGN.md 4.3, issue #1 story
			// 38) — and the child was run with one in its environment precisely so
			// this would show up if a code path ever decided to be helpful.
			if value := line.headers.Get("Authorization"); value != "" {
				t.Errorf("a credential reached the cache behind its front door at %s: %s", line.path, value)
			}
			for name, values := range line.headers {
				for _, value := range values {
					if strings.Contains(value, providerKeyInUse) {
						t.Errorf("the KNMI key reached the cache at %s in the %s header", line.path, name)
					}
				}
			}
			if value := line.headers.Get("X-Api-Key"); value != "" {
				t.Errorf("a cache request carried an API key header: %s", value)
			}
		}
	}

	// The refresh the front door refused: the machine still holds, and still
	// records, exactly what it held before it asked (issue #1 stories 36 and 41).
	held, err := os.ReadFile(probe)
	if err != nil {
		t.Fatalf("the child never recorded the state the refused refresh had to leave alone: %v", err)
	}
	if got := directoryState(t, dir); got != string(held) {
		t.Errorf("a refresh the cache refused changed what this machine holds:\nbefore: %s\nafter:  %s", held, got)
	}
}

// travelerInTheChildProcess is the run itself, from the traveler's side: the
// commands that must work, and one that must fail without leaving a mark.
func travelerInTheChildProcess(t *testing.T) {
	t.Helper()
	if os.Getenv(expectUntrusted) != "" {
		untrustedTraveler(t)
		return
	}
	// The trust store, stated the way an operator states it for a private
	// certificate authority, and read by the system's own verifier rather than by
	// this program.
	t.Setenv("SSL_CERT_FILE", mustEnv(t, trustCAEnv))
	// A key that must never travel anywhere near a cache, present so that the
	// caches' own logs can be read for it.
	t.Setenv("KNMI_OPEN_DATA_API_KEY", providerKeyInUse)
	first, second := mustEnv(t, privateCacheAEnv), mustEnv(t, privateCacheBEnv)
	one, two := mustEnv(t, credentialAEnv), mustEnv(t, credentialBEnv)
	dir := mustEnv(t, privateDirectory)

	for _, args := range [][]string{
		{"cache", "test", "--cache", first, "--auth-file", one},
		{"refresh", "--cache", first, "--auth-file", one, "--dir", dir},
		{"refresh", "--cache", second, "--auth-file", two, "--dir", dir},
	} {
		var out bytes.Buffer
		if err := run(args, &out); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out.String())
		}
		// Nothing in this deployment answers in plaintext, so nothing may say that it
		// does: the note is for the other half of the rule, which
		// TestAPlaintextAddressSaysSoOnTheWayOut runs against a local port.
		if strings.Contains(out.String(), "answers in plaintext") {
			t.Errorf("%v reported a plaintext wire where a front door ends the TLS:\n%s", args, out.String())
		}
		t.Logf("%v\n%s", args, out.String())
	}

	probe := directoryState(t, dir)
	if err := os.WriteFile(mustEnv(t, stateProbeEnv), []byte(probe), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	err := run([]string{"refresh", "--cache", second,
		"--auth-file", mustEnv(t, wrongCredential), "--dir", dir}, &out)
	switch {
	case err == nil:
		t.Errorf("a front door that refuses the credential let the refresh through:\n%s", out.String())
	case !errors.Is(err, protocol.ErrUnauthorized):
		t.Errorf("a refused credential was reported as something else: %v", err)
	default:
		t.Logf("the refused refresh: %v", err)
	}
}

// untrustedTraveler is the control: the same front door, the same credential, and a
// machine that has never heard of the authority that signed it. A client that let
// its verification be skipped would report a reachable cache here, and the run
// above would prove nothing about TLS.
func untrustedTraveler(t *testing.T) {
	t.Helper()
	var out bytes.Buffer
	err := run([]string{"cache", "test", "--cache", mustEnv(t, privateCacheAEnv),
		"--auth-file", mustEnv(t, credentialAEnv)}, &out)
	switch {
	case err == nil:
		t.Errorf("a cache whose certificate nothing on this machine trusts was accepted:\n%s", out.String())
	case !errors.Is(err, protocol.ErrUntrusted):
		t.Errorf("an untrusted cache was reported as something other than a TLS failure: %v", err)
	default:
		t.Logf("the untrusted cache: %v", err)
	}
}

// privateCache is one deployment: the cache answering in the clear on a private
// address, and the HTTPS front door the world is told to use, which asks for a user
// of its own.
type privateCache struct {
	cache   *servedCache
	front   *frontDoorLog
	mount   string
	user    string
	address string
}

// servePrivateCache is one deployment as an operator builds it: the cache publishing
// into its own directory and answering in the clear on a private address, and a
// front door in front of it that ends the TLS, asks for the credential, and is
// published below a mount of its own.
func servePrivateCache(t *testing.T, root, mount, user string, authority *certificateAuthority, one publication) *privateCache {
	t.Helper()
	cache := servePublished(t, root, one)
	if !strings.HasPrefix(cache.address(), "http://127.0.0.1") {
		t.Fatalf("the deployment's upstream is not answering in the clear on a private address: %s", cache.address())
	}
	door := frontDoor(t, user, frontPassword, mount, cache.address())
	server := httptest.NewUnstartedServer(door.around)
	// The certificate is this test's own authority's, valid for this machine's
	// address: a private cache with no publicly known name, which is what a home
	// deployment is, and the reason the client has to be told to trust it.
	server.TLS = &tls.Config{Certificates: []tls.Certificate{authority.certificate}}
	server.StartTLS()
	t.Cleanup(server.Close)

	address, err := protocol.Address(server.URL + mount + "/")
	if err != nil {
		t.Fatalf("the front door's address is not one a client may configure: %v", err)
	}
	return &privateCache{cache: cache, front: door, mount: mount, user: user, address: address.String()}
}

// payloadsAsked counts the payload requests one cache actually answered, which is
// how to tell a forecast that was fetched once from one that was fetched twice
// because the machine forgot where it had seen it.
func payloadsAsked(cache *privateCache) int {
	asks := 0
	for _, line := range cache.cache.log.all() {
		if strings.HasPrefix(line.path, "/api/v1/objects/") {
			asks++
		}
	}
	return asks
}

// manifestETag asks one cache, in the plainest way there is, what validator it puts
// on the manifest it serves right now.
func manifestETag(t *testing.T, cache *privateCache) string {
	t.Helper()
	reference, err := protocol.ManifestPath("knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.Get(strings.TrimSuffix(cache.cache.address(), "/") + "/" + reference)
	if err != nil {
		t.Fatalf("asking %s for its own manifest: %v", cache.address, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("asking %s for its own manifest: %s", cache.address, response.Status)
	}
	return response.Header.Get("ETag")
}

// wasOffered reports whether one cache was ever asked with that validator, which is
// the shape a borrowed validator takes on the wire: a conditional request naming a
// document the cache behind it never issued (issue #1 story 40).
func wasOffered(cache *privateCache, etag string) bool {
	if etag == "" {
		return false
	}
	for _, line := range cache.cache.log.all() {
		if line.etag == etag {
			return true
		}
	}
	return false
}

// certificateAuthority is a throwaway authority whose one leaf is valid for this
// machine's own address: the shape of a home deployment that put its own CA on the
// client, which is how a private cache's TLS stays honest without a publicly known
// name. Verification against a name rather than a number is covered too, at the
// other end of the same code path: `the certificate is for somewhere else` in
// failure_test.go is a name that does not match, and both are the standard
// verifier's answer to a chain this test made.
type certificateAuthority struct {
	certificate tls.Certificate
	file        string
}

func newCertificateAuthority(t *testing.T) *certificateAuthority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("no key for the test authority: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(20261222),
		Subject:               pkix.Name{CommonName: "RainVector private cache"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("the test certificate could not be made: %v", err)
	}
	// The file the operating system's verifier is told to trust, in the ordinary
	// way: one PEM, and no code of ours involved.
	path := filepath.Join(t.TempDir(), "private-cache-ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return &certificateAuthority{
		certificate: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		file:        path,
	}
}

// writeWrongCredentialFile is a real credential file with the right mode and the
// wrong password, which is the commonest way a front door is met: the second
// deployment's user, with yesterday's password for it.
func writeWrongCredentialFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "wrong-credential")
	if err := os.WriteFile(path, []byte(frontUserB+":yesterday afternoon\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestATravelersRequestsGoOnlyToTheCacheTheyConfigured is story 39 in the form that
// can be tested from here: there is no public RainVector cache in this program to
// contact, so the claim is that every request this process made went to the endpoint
// that was named — including when the refresh after it failed and the answer was a
// kept snapshot rather than a new one.
func TestATravelersRequestsGoOnlyToTheCacheTheyConfigured(t *testing.T) {
	cache := serveForecastPair(t, "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5")
	counted := &hostLog{inner: http.DefaultTransport}
	uncounted := http.DefaultTransport
	http.DefaultTransport = counted
	defer func() { http.DefaultTransport = uncounted }()

	dir := t.TempDir()
	var stdout bytes.Buffer
	for _, args := range [][]string{
		{"cache", "test", "--cache", cache.address()},
		{"refresh", "--cache", cache.address(), "--dir", dir},
	} {
		if err := run(args, &stdout); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, stdout.String())
		}
	}
	// The failure half, which is where a fallback would hide: a cache that is not
	// there is not a reason to ask anybody else, and that is as true of the connection
	// test as of the refresh. Both halves are run, because the two commands reach a
	// cache by different code and a fallback could hide in either.
	closed := closedAddress(t)
	askedOfCache := len(cache.requests.all())
	if err := run([]string{"refresh", "--cache", closed, "--dir", dir}, &stdout); err == nil {
		t.Error("a refresh from a cache that is not there succeeded")
	}
	if err := run([]string{"cache", "test", "--cache", closed}, &stdout); err == nil {
		t.Error("a connection test of a cache that is not there succeeded")
	}
	// And neither failure asked the healthy cache anything: not a catalog, not a
	// manifest, not a payload, no conditional request to tide the moment over.
	if now := len(cache.requests.all()); now != askedOfCache {
		t.Errorf("a failed test and a failed refresh asked the healthy cache for %d things it never did", now-askedOfCache)
	}

	// Nothing may leave for an address nobody named. The dead endpoint counts as
	// named, because a failing refresh was asked for it by the traveler; a public
	// RainVector cache would not, and story 39 is about that one.
	configured := []string{mustURL(t, cache.address()).Host, mustURL(t, closed).Host}
	asked := counted.hostsAsked()
	for _, host := range asked {
		if !slices.Contains(configured, host) {
			t.Errorf("a request left this machine for %s, which nobody configured: %v", host, asked)
		}
	}
	// And the run has to have actually talked to the cache it was pointed at, or the
	// assertion above proves nothing about where the traffic went: the catalog, the
	// manifest and the payload are three requests of their own.
	want := mustURL(t, cache.address()).Host
	reached := 0
	for _, host := range asked {
		if host == want {
			reached++
		}
	}
	if reached < 3 {
		t.Errorf("only %d requests reached the configured cache, so this proved nothing about the rest: %v", reached, asked)
	}
}

// hostLog is the ordinary transport plus a list of the hosts it was asked of: the
// one question story 39 asks is who else got a request, and an absence of evidence
// is not an answer.
type hostLog struct {
	// inner is the transport that was installed when this one was built, captured
	// then so that recording cannot end up asking itself.
	inner http.RoundTripper
	mu    sync.Mutex
	seen  []string
}

func (l *hostLog) RoundTrip(request *http.Request) (*http.Response, error) {
	l.mu.Lock()
	l.seen = append(l.seen, request.URL.Host)
	l.mu.Unlock()
	return l.inner.RoundTrip(request)
}

func (l *hostLog) hostsAsked() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string{}, l.seen...)
}

func mustEnv(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		t.Fatalf("%s is not set, so this is not the child half of the test", name)
	}
	return value
}

// withoutTrust is an environment with the system trust store left where it was
// found, so that a machine configured to trust something extraordinary cannot
// quietly decide what a test about ordinary trust observes.
func withoutTrust(environment []string) []string {
	var kept []string
	for _, entry := range environment {
		if strings.HasPrefix(entry, "SSL_CERT_FILE=") || strings.HasPrefix(entry, "SSL_CERT_DIR=") {
			continue
		}
		kept = append(kept, entry)
	}
	return kept
}
