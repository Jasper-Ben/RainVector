// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/server/distribution"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// The cache's own commands are where a store either says something true about a
// forecast or does not speak at all. These tests run them the way an operator
// would, and then read what came out through the same door a client will use.

func TestPublishPointsClientsAtTheSnapshot(t *testing.T) {
	root := t.TempDir()
	var stdout bytes.Buffer
	if err := run(publishArgs(t, root, outagePair()), &stdout); err != nil {
		t.Fatalf("publish: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	lines := strings.Fields(strings.TrimSpace(out))
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "manifest=") || !strings.HasPrefix(lines[1], "object=") {
		t.Fatalf("publish printed something other than the two addresses a client uses:\n%s", out)
	}
	reference := strings.TrimPrefix(lines[0], "manifest=")
	object := strings.TrimPrefix(lines[1], "object=")
	if want := "api/v1/forecasts/knmi/nl/latest.json"; reference != want {
		t.Errorf("publish pointed clients at %q, want %q", reference, want)
	}
	if !strings.HasPrefix(object, "api/v1/objects/") || !strings.HasSuffix(object, protocol.ObjectExt) {
		t.Errorf("the object address %q is not this protocol's object form", object)
	}

	store := openStore(t, root)
	manifest, etag, err := store.Manifest("knmi", "nl")
	if err != nil {
		t.Fatalf("the store does not hold what publish says it published: %v", err)
	}
	if etag == "" {
		t.Error("the published manifest has no validator, so no client can ask whether it still stands")
	}
	if got := "api/v1/objects/" + manifest.Snapshot.SHA256 + protocol.ObjectExt; got != object {
		t.Errorf("publish named %s, the manifest names %s", object, got)
	}
	file, _, err := store.Object(manifest.Snapshot.SHA256)
	if err != nil {
		t.Fatalf("the manifest names a payload the store cannot hand back: %v", err)
	}
	payload, err := io.ReadAll(file)
	file.Close()
	if err != nil {
		t.Fatalf("reading the published payload: %v", err)
	}
	opened, err := snapshot.Open(payload)
	if err != nil {
		t.Fatalf("the published payload does not open: %v", err)
	}
	from, until := opened.Validity()
	if manifest.Snapshot.ValidFrom != from || manifest.Snapshot.ValidTo != until {
		t.Errorf("the manifest's validity %s..%s disagrees with the payload's %s..%s",
			manifest.Snapshot.ValidFrom, manifest.Snapshot.ValidTo, from, until)
	}
	if manifest.Snapshot.Steps != len(opened.Metadata().Steps) {
		t.Errorf("the manifest promises %d steps, the payload holds %d",
			manifest.Snapshot.Steps, len(opened.Metadata().Steps))
	}
	if manifest.Snapshot.BodySHA256 != opened.Metadata().Body.SHA256 {
		t.Error("the manifest's body digest is not the payload's")
	}
	if !strings.HasSuffix(manifest.Snapshot.Href, "/"+digestOf(payload)+protocol.ObjectExt) {
		t.Errorf("the manifest's object reference %q is not the payload published beside it", manifest.Snapshot.Href)
	}
}

func TestPublishingTheSameForecastTwiceChangesNothing(t *testing.T) {
	root := t.TempDir()
	var stdout bytes.Buffer
	if err := run(publishArgs(t, root, outagePair()), &stdout); err != nil {
		t.Fatalf("the first publish: %v\n%s", err, stdout.String())
	}
	store := openStore(t, root)
	before, beforeETag, err := store.Manifest("knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	err = run(publishArgs(t, root, outagePair()), &stdout)
	if !errors.Is(err, storage.ErrNothingNew) {
		t.Fatalf("republishing the same forecast was not reported as nothing new: %v\n%s", err, stdout.String())
	}
	after, afterETag, err := store.Manifest("knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}
	if after.Snapshot.PublishedAt != before.Snapshot.PublishedAt || afterETag != beforeETag {
		t.Errorf("a publication that changed nothing moved the pointer and with it every client's cache:\n%s\n%s",
			before.Snapshot.PublishedAt, after.Snapshot.PublishedAt)
	}
}

func TestPublishRefusesInputsThatCannotBeHonest(t *testing.T) {
	root := t.TempDir()
	payload := encodePair(t, outagePair())
	payloadFile := filepath.Join(t.TempDir(), "snapshot.bin.zz")
	if err := os.WriteFile(payloadFile, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	croppedFile := filepath.Join(t.TempDir(), "cropped.bin.zz")
	if err := os.WriteFile(croppedFile, cropOfPair(t, outagePair()), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name  string
		args  []string
		wants string
	}{
		{
			name:  "a payload beside a provider file",
			args:  []string{"publish", "--root", root, "--payload", payloadFile, "--forecast", fixture(t, outagePair()[0])},
			wants: "one source",
		},
		{
			name:  "a forecast with no mask",
			args:  []string{"publish", "--root", root, "--forecast", fixture(t, outagePair()[0])},
			wants: "--accumulation",
		},
		{
			name: "a mask with no records behind it",
			args: []string{"publish", "--root", root, "--forecast", fixture(t, outagePair()[0]),
				"--accumulation", fixture(t, outagePair()[1])},
			wants: "--revisions",
		},
		{
			name:  "no input at all",
			args:  []string{"publish", "--root", root},
			wants: "--payload",
		},
		{
			name:  "a publication time in the future",
			args:  []string{"publish", "--root", root, "--payload", payloadFile, "--published-at", future},
			wants: "future",
		},
		{
			name:  "a payload that covers a corner of the country",
			args:  []string{"publish", "--root", root, "--payload", croppedFile},
			wants: "765 by 700",
		},
		{
			name:  "a publication time that is not a time",
			args:  []string{"publish", "--root", root, "--payload", payloadFile, "--published-at", "tuesday"},
			wants: "RFC 3339",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout bytes.Buffer
			err := run(test.args, &stdout)
			if err == nil {
				t.Fatalf("publish accepted it and said:\n%s", stdout.String())
			}
			if !strings.Contains(err.Error(), test.wants) {
				t.Errorf("the refusal does not name the problem (%q): %v", test.wants, err)
			}
		})
	}
}

// TestPublishFromAPayloadNeedsNoProviderAndNoKey is the whole reason a cache can
// be operated by someone with no relationship to KNMI at all: the payload
// carries its own provenance, so the publisher needs neither a credential nor a
// connection (ADR 0003).
func TestPublishFromAPayloadNeedsNoProviderAndNoKey(t *testing.T) {
	t.Setenv("KNMI_OPEN_DATA_API_KEY", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	payloadFile := filepath.Join(t.TempDir(), "snapshot.bin.zz")
	if err := os.WriteFile(payloadFile, encodePair(t, outagePair()), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	if err := run([]string{"publish", "--root", root, "--payload", payloadFile}, &stdout); err != nil {
		t.Fatalf("publishing a payload asked for something it should not need: %v\n%s", err, stdout.String())
	}
	manifest, _, err := openStore(t, root).Manifest("knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Source.Revision == "" || manifest.Source.LastModified.IsZero() {
		t.Errorf("the published manifest states no provider source (%+v), so no client can tell which file this came from",
			manifest.Source)
	}
}

func TestServeRefusesToAnswerTheInternetInPlaintext(t *testing.T) {
	root := t.TempDir()
	for _, test := range []struct {
		name  string
		args  []string
		wants string
	}{
		{
			name:  "every interface, no address",
			args:  []string{"serve", "--root", root, "--listen", "0.0.0.0:8080"},
			wants: "--base-url",
		},
		{
			name:  "a routable address over http",
			args:  []string{"serve", "--root", root, "--listen", "192.0.2.5:8080", "--base-url", "http://cache.example"},
			wants: "https",
		},
		{
			name:  "a routable address and no address",
			args:  []string{"serve", "--root", root, "--listen", "192.0.2.5:8080"},
			wants: "--base-url",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout bytes.Buffer
			err := run(test.args, &stdout)
			if err == nil {
				t.Fatalf("serve started anyway and said:\n%s", stdout.String())
			}
			if !strings.Contains(err.Error(), test.wants) {
				t.Errorf("the refusal does not say what to fix (%q): %v", test.wants, err)
			}
		})
	}
}

// serveOverTLS answers a cache handler over the TLS every cache address must carry
// (docs/protocol.md: Addresses). The certificate is made for this machine's own address
// under an authority that exists for this test alone, and the operating system is told
// about it the ordinary way — a file named by SSL_CERT_FILE, which Go reads once per
// process and keeps. That is why this lives here rather than in a helper: this is the
// one test in this package that speaks TLS, so it is also the one that decides what the
// process will trust, and it says so where the choice is visible.
func serveOverTLS(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("no key for the test authority: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(20261222),
		Subject:               pkix.Name{CommonName: "RainVector test cache"},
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
	file := filepath.Join(t.TempDir(), "cache-authority.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", file)

	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}}}
	server.StartTLS()
	return server
}

// TestServedCacheAnswersAClientEndToEnd is issue #9's publication requirement in
// one test: publish the region's whole horizon into a store, serve it, and let a
// client walk the catalog to a payload it can evaluate. Every promise the
// documents make is checked against the bytes, because a cache that keeps its
// documents tidy and its objects wrong is worse than no cache at all.
func TestServedCacheAnswersAClientEndToEnd(t *testing.T) {
	root := t.TempDir()
	var stdout bytes.Buffer
	if err := run(publishArgs(t, root, outagePair()), &stdout); err != nil {
		t.Fatalf("publish: %v\n%s", err, stdout.String())
	}
	server := serveOverTLS(t, distribution.New(openStore(t, root)))
	defer server.Close()

	client, err := protocol.NewClient(server.URL, protocol.Credential{})
	if err != nil {
		t.Fatalf("the test cache's address was refused: %v", err)
	}
	catalog, _, err := client.Catalog(t.Context(), "")
	if err != nil {
		t.Fatalf("the served catalog could not be read: %v", err)
	}
	if len(catalog.Forecasts) != 1 {
		t.Fatalf("the catalog lists %d regions, want the one published", len(catalog.Forecasts))
	}
	entry := catalog.Forecasts[0]
	if entry.Provider != "knmi" || entry.Region != "nl" {
		t.Errorf("the catalog lists %s/%s, want knmi/nl", entry.Provider, entry.Region)
	}

	manifest, etag, err := client.Forecast(t.Context(), "knmi", "nl", "")
	if err != nil {
		t.Fatalf("the latest manifest could not be read: %v", err)
	}
	if manifest.Snapshot.Region != "nl" || manifest.Snapshot.Steps == 0 {
		t.Errorf("the manifest names no forecast: %+v", manifest.Snapshot)
	}
	var downloaded bytes.Buffer
	if _, err := client.Payload(t.Context(), manifest.Snapshot.Href, manifest.Snapshot.SHA256, &downloaded); err != nil {
		t.Fatalf("the payload the manifest names could not be fetched: %v", err)
	}
	payload := downloaded.Bytes()
	opened, err := snapshot.Open(payload)
	if err != nil {
		t.Fatalf("the served payload does not open: %v", err)
	}
	if got := snapshot.RegionKNMI; opened.Region() != got {
		t.Errorf("the served snapshot is region %+v, want %+v", opened.Region(), got)
	}

	// The same question again, with the validator the cache gave: one request,
	// no body, and the client still holds the forecast it already had.
	again, sameETag, err := client.Forecast(t.Context(), "knmi", "nl", etag)
	if !errors.Is(err, protocol.ErrNotModified) {
		t.Fatalf("revalidating an unchanged manifest did not come back as unchanged: %v", err)
	}
	if again != nil || sameETag != etag {
		t.Errorf("an unchanged answer came back with a document (%v) or a new validator (%q)", again, sameETag)
	}

	// A payload is immutable, so asking for it by name twice must be answerable
	// without moving its bytes, and a client that cached it must be able to say
	// so with one header.
	digest := manifest.Snapshot.SHA256
	response, err := http.Get(server.URL + "/" + protocol.Prefix + "/objects/" + digest + protocol.ObjectExt)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("the object was served with %q, which no client may keep", response.Header.Get("Cache-Control"))
	}
	if got := response.Header.Get("ETag"); got != `"`+digest+`"` {
		t.Errorf("the object's validator is %q, not its address", got)
	}
}

func TestServedCacheHoldsItsPeace(t *testing.T) {
	root := t.TempDir()
	var stdout bytes.Buffer
	if err := run(publishArgs(t, root, outagePair()), &stdout); err != nil {
		t.Fatalf("publish: %v\n%s", err, stdout.String())
	}
	server := httptest.NewServer(distribution.New(openStore(t, root)))
	defer server.Close()

	for _, test := range []struct {
		method, path string
		wants        int
	}{
		{method: http.MethodPost, path: "/api/v1/catalog.json", wants: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/api/v1/catalog.json?region=nl&route=51.9,4.4", wants: http.StatusBadRequest},
		{method: http.MethodGet, path: "/api/v1/forecasts/knmi/../../secrets/latest.json", wants: http.StatusNotFound},
		{method: http.MethodGet, path: "/api/v1/forecasts/knmi/%2e%2e/latest.json", wants: http.StatusNotFound},
		{method: http.MethodGet, path: "/api/v1/forecasts/knmi/de/latest.json", wants: http.StatusNotFound},
		{method: http.MethodGet, path: "/api/v1/objects/0000000000000000000000000000000000000000000000000000000000000000" +
			protocol.ObjectExt, wants: http.StatusNotFound},
		{method: http.MethodGet, path: "/healthz", wants: http.StatusNotFound},
		{method: http.MethodGet, path: "/api/v1/", wants: http.StatusNotFound},
		{method: http.MethodGet, path: "/api/v1/objects/", wants: http.StatusNotFound},
	} {
		request, err := http.NewRequest(test.method, server.URL+test.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatalf("%s %s: %v", test.method, test.path, err)
		}
		response.Body.Close()
		if response.StatusCode != test.wants {
			t.Errorf("%s %s answered %d, want %d", test.method, test.path, response.StatusCode, test.wants)
		}
		if test.method == http.MethodPost && response.Header.Get("Allow") != "GET, HEAD" {
			t.Errorf("the refusal offered %q instead of reading only", response.Header.Get("Allow"))
		}
	}
}

// outagePair is the forecast whose horizon is empty: the smallest payload this
// repository can produce, so these tests stay about the protocol rather than
// about how fast DEFLATE is.
func outagePair() [2]string {
	return [2]string{"RAD_NL25_RAC_FM_202602150000.h5", "RAD_NL25_RAC_RT_202602150000.h5"}
}

func publishArgs(t *testing.T, root string, pair [2]string) []string {
	t.Helper()
	return []string{"publish", "--root", root,
		"--forecast", fixture(t, pair[0]),
		"--accumulation", fixture(t, pair[1]),
		"--revisions", revisionsFile(t)}
}

// fixture resolves a committed KNMI file relative to this package, because a Go
// test runs in its own directory while the fixtures live at the repository root.
func fixture(t *testing.T, base string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "testdata", "knmi", base))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the committed fixture %s is missing: %v", path, err)
	}
	return path
}

func revisionsFile(t *testing.T) string {
	t.Helper()
	return fixture(t, "domain-mask-revisions.json")
}

// normalizePair reads a committed pair the way the command does, and hands back the
// forecast it describes before any bytes are written, so a test can say what is wrong
// with a forecast rather than hand-writing bytes that are wrong.
func normalizePair(t *testing.T, pair [2]string) *snapshot.Forecast {
	t.Helper()
	product, err := knmi.Open(fixture(t, pair[0]))
	if err != nil {
		t.Fatal(err)
	}
	observation, err := knmi.Open(fixture(t, pair[1]))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(revisionsFile(t))
	if err != nil {
		t.Fatal(err)
	}
	var revisions map[string]knmi.FileRevision
	if err := json.Unmarshal(raw, &revisions); err != nil {
		t.Fatal(err)
	}
	masked, err := product.WithDomainMask(observation,
		revisions[product.Source.Name], revisions[observation.Source.Name])
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := snapshot.KNMI(product, masked)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func encodePair(t *testing.T, pair [2]string) []byte {
	t.Helper()
	payload, err := snapshot.Encode(normalizePair(t, pair))
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// cropOfPair is a forecast of the right region at the right reference time that covers
// twenty cells of the country. It is what a payload built by somebody who read the
// region label as the whole promise looks like, and it is a valid payload: a reader, a
// manifest and a label all agree about it, which is why the extent is checked too.
func cropOfPair(t *testing.T, pair [2]string) []byte {
	t.Helper()
	forecast := normalizePair(t, pair)
	const rows, columns = 20, 40
	forecast.Grid.Rows, forecast.Grid.Columns = rows, columns
	forecast.Covers = func(row, column int) bool { return true }
	for index := range forecast.Steps {
		forecast.Steps[index].Values = func() ([]uint16, error) {
			return make([]uint16, rows*columns), nil
		}
	}
	payload, err := snapshot.Encode(forecast)
	if err != nil {
		t.Fatalf("the cropped forecast does not even encode: %v", err)
	}
	return payload
}

func digestOf(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func openStore(t *testing.T, root string) *storage.Store {
	t.Helper()
	store, err := storage.Open(root, nil)
	if err != nil {
		t.Fatalf("the store this command just wrote could not be opened: %v", err)
	}
	return store
}

// TestAPublicationRefusedForItsDomainLeavesThePublishedForecast: a payload that is not
// the whole domain is refused, and refused *before* anything is pointed at it. A command
// that moved the pointer and then complained would have made the cache the worse for the
// operator's mistake, and every client would find out before the operator did
// (issue #9: a failed publication leaves the preceding readable forecast intact).
func TestAPublicationRefusedForItsDomainLeavesThePublishedForecast(t *testing.T) {
	root := t.TempDir()
	good := encodePair(t, outagePair())
	if err := run([]string{"publish", "--root", root, "--payload", writePayload(t, good)}, new(bytes.Buffer)); err != nil {
		t.Fatal(err)
	}
	store, err := storage.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	before, beforeETag, err := store.Manifest("knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}
	if want := snapshot.PayloadDigest(good); before.Snapshot.SHA256 != want {
		t.Fatalf("the store advertises %s, want %s", before.Snapshot.SHA256, want)
	}

	var refused bytes.Buffer
	err = run([]string{"publish", "--root", root, "--payload", writePayload(t, cropOfPair(t, outagePair()))}, &refused)
	if err == nil {
		t.Fatal("publishing a corner of the country as the whole of it was accepted")
	}
	after, afterETag, err := store.Manifest("knmi", "nl")
	if err != nil {
		t.Errorf("the refused publication left the cache unable to say what it holds: %v", err)
	}
	if after.Snapshot.SHA256 != before.Snapshot.SHA256 || afterETag != beforeETag {
		t.Errorf("the refusal moved the pointer anyway:\n%s\n%s", before.Snapshot.SHA256, after.Snapshot.SHA256)
	}
	object, size, err := store.Object(before.Snapshot.SHA256)
	if err != nil {
		t.Errorf("and the forecast that is advertised is no longer there to fetch: %v", err)
	} else {
		defer object.Close()
		if size <= 0 {
			t.Errorf("the advertised object is %d bytes", size)
		}
	}
}

// writePayload puts a payload where a command can be pointed at it.
func writePayload(t *testing.T, payload []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "snapshot.bin.zz")
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestAPublicationWhoseProvenanceCannotBeCheckedLeavesTheForecastInPlace: a payload
// picked up from somewhere else can state a source file and no way to check it — no
// digest, no publication moment — and the client that later installs it has to refuse
// it, because provenance that identifies a file by name alone cannot be checked against
// the provider's listing by anybody. The publisher therefore refuses it too, and refuses
// it before anything is pointed at it, rather than leaving the cache advertising a
// forecast only its error messages can describe.
func TestAPublicationWhoseProvenanceCannotBeCheckedLeavesTheForecastInPlace(t *testing.T) {
	root := t.TempDir()
	good := encodePair(t, outagePair())
	if err := run([]string{"publish", "--root", root, "--payload", writePayload(t, good)}, new(bytes.Buffer)); err != nil {
		t.Fatal(err)
	}
	store, err := storage.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	before, beforeETag, err := store.Manifest("knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}

	blind := bytes.Replace(good, []byte(forecastDigestOf(t, outagePair())), []byte(strings.Repeat(" ", 64)), 1)
	if bytes.Equal(blind, good) {
		t.Fatal("the payload states no source digest to blank out, so this proves nothing")
	}
	var refused bytes.Buffer
	if err := run([]string{"publish", "--root", root, "--payload", writePayload(t, blind)}, &refused); err == nil {
		t.Fatal("a payload that cannot say which version of its source file it was made from was published")
	} else if !strings.Contains(err.Error()+refused.String(), "SHA-256") {
		t.Errorf("the refusal says something else: %v (%s)", err, refused.String())
	}
	after, afterETag, err := store.Manifest("knmi", "nl")
	if err != nil {
		t.Errorf("the refused payload left the cache unable to say what it holds: %v", err)
	}
	if after.Snapshot.SHA256 != before.Snapshot.SHA256 || afterETag != beforeETag {
		t.Errorf("the refusal moved the pointer anyway:\n%s\n%s", before.Snapshot.SHA256, after.Snapshot.SHA256)
	}
}

// forecastDigestOf is the digest the payload credits its forecast file with, which is
// what a blank-out has to find.
func forecastDigestOf(t *testing.T, pair [2]string) string {
	t.Helper()
	raw, err := os.ReadFile(fixture(t, pair[0]))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// TestAPublicationWhoseAccumulationWasRewrittenAfterPublicationLeavesTheForecastInPlace:
// the two timestamps of a source record come from one entry in the provider's listing,
// and that entry is how a reader can tell afterwards that the file was never touched
// after it appeared. A payload stating a modification later than its own publication is
// describing an overwriting it asks this machine to take on trust, and the program that
// reads the provider's files refuses that pairing — so the arrangement is not one a
// provider ever produced, and it is not something a pointer should move for
// (ADR 0008).
func TestAPublicationWhoseAccumulationWasRewrittenAfterPublicationLeavesTheForecastInPlace(t *testing.T) {
	root := t.TempDir()
	good := encodePair(t, outagePair())
	if err := run([]string{"publish", "--root", root, "--payload", writePayload(t, good)}, new(bytes.Buffer)); err != nil {
		t.Fatal(err)
	}
	store, err := storage.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	before, beforeETag, err := store.Manifest("knmi", "nl")
	if err != nil {
		t.Fatal(err)
	}

	// The accumulation's own last-modified instant, found by starting from the one
	// record that can only be the mask and walking back to the timestamp beside it.
	const stamp = `"lastModified":"`
	const length = len("2026-01-02T03:04:05Z")
	where := func() int {
		role := bytes.Index(good, []byte(`"role":"domain-mask"`))
		if role < 0 {
			return -1
		}
		at := bytes.LastIndex(good[:role], []byte(stamp))
		if at < 0 || at+len(stamp)+length != role-2 {
			return -1
		}
		return at + len(stamp)
	}()
	if where < 0 {
		t.Fatal("the payload does not state a last-modified instant beside its domain-mask record, so this proves nothing")
	}
	stated, err := time.Parse(time.RFC3339, string(good[where:where+length]))
	if err != nil {
		t.Fatalf("the payload's own record does not state an instant: %q", good[where:where+length])
	}
	later := stated.Add(3 * time.Hour).UTC().Format(time.RFC3339)
	if len(later) != length {
		t.Fatalf("rewriting the timestamp would change the payload's length, which is a different test: %q", later)
	}
	rewritten := append(append([]byte{}, good[:where]...), []byte(later)...)
	rewritten = append(rewritten, good[where+length:]...)

	var refused bytes.Buffer
	if err := run([]string{"publish", "--root", root, "--payload", writePayload(t, rewritten)}, &refused); err == nil {
		t.Fatal("a payload whose accumulation was rewritten after it appeared was published")
	} else if !strings.Contains(err.Error()+refused.String(), "overwritten") {
		t.Errorf("the refusal says something else: %v (%s)", err, refused.String())
	}
	after, afterETag, err := store.Manifest("knmi", "nl")
	if err != nil {
		t.Errorf("the refused payload left the cache unable to say what it holds: %v", err)
	}
	if after.Snapshot.SHA256 != before.Snapshot.SHA256 || afterETag != beforeETag {
		t.Errorf("the refusal moved the pointer anyway:\n%s\n%s", before.Snapshot.SHA256, after.Snapshot.SHA256)
	}
}
