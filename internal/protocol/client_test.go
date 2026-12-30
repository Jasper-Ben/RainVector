// SPDX-License-Identifier: MIT

package protocol

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

const (
	digestA = "1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b7c8d9e0f1a2b"
	digestB = "b2a1f0e9d8c7b6a594837261504f3e2d1c0b9a89786756453423120fefdcbcba"
)

var published = time.Date(2026, 12, 13, 6, 2, 58, 0, time.UTC)

func TestAddresses(t *testing.T) {
	if got := CatalogPath(); got != "api/v1/catalog.json" {
		t.Errorf("CatalogPath() = %q", got)
	}
	if got, err := ManifestPath("knmi", "nl"); err != nil || got != "api/v1/forecasts/knmi/nl/latest.json" {
		t.Errorf("ManifestPath(knmi, nl) = %q, %v", got, err)
	}
	for _, bad := range [][2]string{
		{"KNMI", "nl"}, {"knmi", "../etc"}, {"knmi", "n l"}, {"", "nl"}, {"knmi", ""}, {"knmi", "-nl"},
	} {
		if got, err := ManifestPath(bad[0], bad[1]); err == nil {
			t.Errorf("ManifestPath(%q, %q) = %q and no error", bad[0], bad[1], got)
		}
	}
	if got, err := ObjectPath(digestA); err != nil || got != "api/v1/objects/"+digestA+".bin.zz" {
		t.Errorf("ObjectPath = %q, %v", got, err)
	}
	for _, bad := range []string{"", digestA[:63], strings.ToUpper(digestA), digestA + "00", digestA[:63] + "g"} {
		if got, err := ObjectPath(bad); err == nil {
			t.Errorf("ObjectPath(%q) = %q and no error", bad, got)
		}
	}
}

func TestReferencesStayOnTheConfiguredCache(t *testing.T) {
	bare := mustURL(t, "https://cache.example")
	prefixed := mustURL(t, "https://cache.example/storage")
	// A mount whose name needed escaping, spelled as an operator would spell it: the
	// escape belongs to one directory's name, and has to survive into every address
	// derived from it. Cleared on the way through, the request — and the credential
	// configured beside it — would go to a different directory than the one the
	// operator pointed at (ADR 0004).
	mounted, err := Address("https://cache.example/a%2Fb")
	if err != nil {
		t.Fatalf("refusing an address an operator may configure: %v", err)
	}

	for _, test := range []struct {
		name  string
		base  *url.URL
		gives string
		want  string
	}{
		{name: "relative under a bare host", base: bare, gives: CatalogPath(), want: "https://cache.example/api/v1/catalog.json"},
		{name: "relative under a path prefix", base: prefixed, gives: CatalogPath(), want: "https://cache.example/storage/api/v1/catalog.json"},
		{name: "leading slash", base: bare, gives: "/" + CatalogPath(), want: "https://cache.example/api/v1/catalog.json"},
		{name: "an escaped mount segment stays escaped", base: mounted, gives: CatalogPath(), want: "https://cache.example/a%2Fb/api/v1/catalog.json"},
		{name: "an escaped mount and an object", base: mounted, gives: "api/v1/objects/" + digestA + ".bin.zz", want: "https://cache.example/a%2Fb/api/v1/objects/" + digestA + ".bin.zz"},
	} {
		got, err := Resolve(test.base, test.gives)
		if err != nil {
			t.Errorf("%s: Resolve(%q) failed: %v", test.name, test.gives, err)
			continue
		}
		if got.String() != test.want {
			t.Errorf("%s: Resolve(%q) = %s, want %s", test.name, test.gives, got, test.want)
		}
	}

	for _, refused := range []string{
		"",
		// Relative only (ADR 0004): even a same-origin absolute URL can pin a
		// path from outside the prefix the cache was configured under.
		"https://cache.example/api/v1/objects/" + digestA + ".bin.zz",
		"https://elsewhere.example/api/v1/catalog.json",
		"http://cache.example/api/v1/catalog.json",
		"ftp://cache.example/api/v1/catalog.json",
		"//elsewhere.example/api/v1/catalog.json",
		"https://cache.example:444/api/v1/catalog.json",
		"https://user@cache.example/api/v1/catalog.json",
		"api/v1/catalog.json?token=secret",
		"api/v1/catalog.json#part",
		"/etc/passwd",
		"../../etc/passwd",
		"api/v1/objects/../../../etc/passwd",
		"storage/../../etc/passwd",
		"mailto:someone@example",
	} {
		for _, base := range []*url.URL{bare, prefixed} {
			if got, err := Resolve(base, refused); err == nil {
				t.Errorf("Resolve(%s, %q) = %s and no error", base, refused, got)
			}
		}
	}
}

func TestManifestCheck(t *testing.T) {
	if err := goodManifest().Check("knmi", "nl"); err != nil {
		t.Fatalf("a good manifest was refused: %v", err)
	}

	for _, test := range []struct {
		name   string
		change func(*Manifest)
		wants  error
	}{
		{"a protocol this client does not speak", func(m *Manifest) { m.ProtocolVersion = "rainvector-snapshot-v2" }, ErrIncompatible},
		{"a payload of another format", func(m *Manifest) { m.Snapshot.Format = "rainvector-snapshot-v0" }, ErrIncompatible},
		// Not incompatible, simply not the answer to this question: the client
		// asked for one region and got another's forecast.
		{"another region", func(m *Manifest) { m.Snapshot.Region = "de" }, nil},
		{"a pointer to some other object", func(m *Manifest) { m.Snapshot.Href = objectPathMust(digestB) }, ErrIncompatible},
		{"no address to fetch", func(m *Manifest) { m.Snapshot.SHA256 = "nope" }, ErrIncompatible},
		{"a body digest that is not one", func(m *Manifest) { m.Snapshot.BodySHA256 = "short" }, ErrIncompatible},
		{"more steps than a reader may lay out", func(m *Manifest) { m.Snapshot.Steps = snapshot.MaxSteps + 1 }, ErrIncompatible},
		{"a payload bigger than a client may hold", func(m *Manifest) { m.Snapshot.Bytes = snapshot.MaxPayloadBytes + 1 }, ErrIncompatible},
		{"a horizon that is no time at all", func(m *Manifest) { m.Snapshot.ValidTo = m.Snapshot.ValidFrom }, ErrIncompatible},
		{"already expired when it was written", func(m *Manifest) {
			m.Snapshot.Expires = m.UpdatedAt.Add(-time.Minute)
		}, ErrIncompatible},
		{"no provider revision", func(m *Manifest) { m.Source.Revision = "" }, ErrIncompatible},
	} {
		manifest := goodManifest()
		test.change(manifest)
		err := manifest.Check("knmi", "nl")
		if err == nil {
			t.Errorf("%s: refused nothing", test.name)
			continue
		}
		if test.wants != nil && !errors.Is(err, test.wants) {
			t.Errorf("%s: error = %v, want %v", test.name, err, test.wants)
		}
	}
}

// What an address may say is enumerated once, in endpoint_test.go; this says only
// that a client cannot exist without one, so the rules cannot be bypassed by
// whoever builds the client.
func TestClientRefusesAnAddressItCannotProtect(t *testing.T) {
	if client, err := NewClient("https://user:pass@cache.example", Credential{}); err == nil {
		t.Errorf("NewClient built a client for %s, which carries its credential in the address", client.Base)
	}
	if _, err := NewClient("https://cache.example/storage", Credential{}); err != nil {
		t.Errorf("NewClient refused a usable address: %v", err)
	}
}

func TestClientAsksTwiceAndAcceptsAnAnswerOfNothing(t *testing.T) {
	server, seen := testCache(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/catalog.json" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", `"catalog-1"`)
		if r.Header.Get("If-None-Match") == `"catalog-1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		writeJSON(t, w, goodCatalog())
	})

	client := mustClient(t, server)
	catalog, etag, err := client.Catalog(context.Background(), "")
	if err != nil {
		t.Fatalf("the first look failed: %v", err)
	}
	if len(catalog.Forecasts) != 1 || catalog.Forecasts[0].Region != "nl" {
		t.Fatalf("the catalog lists %+v", catalog.Forecasts)
	}
	if etag != `"catalog-1"` {
		t.Errorf("the client gave back the ETag %q", etag)
	}

	if _, got, err := client.Catalog(context.Background(), etag); !errors.Is(err, ErrNotModified) {
		t.Errorf("reasking with the ETag: error = %v, want ErrNotModified", err)
	} else if got != etag {
		t.Errorf("a 304 changed the stored ETag to %q, which would make the next refresh download again", got)
	}

	for _, request := range *seen {
		if request.RawQuery != "" {
			t.Errorf("%s carried the query %q", request.Path, request.RawQuery)
		}
		for _, header := range []string{"Authorization", "Cookie", "Referer", "X-Api-Key"} {
			if value := request.headers.Get(header); value != "" {
				t.Errorf("%s carried %s: %q", request.Path, header, value)
			}
		}
	}
}

func TestClientReadsAManifestAndThenItsBytes(t *testing.T) {
	payload := []byte("a payload, in as much as a test needs one")
	server, seen := testCache(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/forecasts/knmi/nl/latest.json":
			manifest := goodManifest()
			manifest.Snapshot.SHA256 = digestOf(payload)
			manifest.Snapshot.Href = objectPathMust(manifest.Snapshot.SHA256)
			w.Header().Set("ETag", `"latest-1"`)
			writeJSON(t, w, manifest)
		case "/api/v1/objects/" + digestOf(payload) + ".bin.zz":
			w.Header().Set("ETag", `"a-strong-etag"`)
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	})

	client := mustClient(t, server)
	manifest, etag, err := client.Forecast(context.Background(), "knmi", "nl", "")
	if err != nil {
		t.Fatalf("the manifest could not be read: %v", err)
	}
	if etag != `"latest-1"` {
		t.Errorf("the ETag came back as %q", etag)
	}
	got, err := client.Payload(context.Background(), manifest.Snapshot.Href, manifest.Snapshot.SHA256, io.Discard)
	if err != nil {
		t.Fatalf("the payload could not be fetched: %v", err)
	}
	if got != int64(len(payload)) {
		t.Errorf("wrote %d bytes of a %d byte payload", got, len(payload))
	}
	for _, request := range *seen {
		if request.Method != http.MethodGet {
			t.Errorf("the client made a %s request", request.Method)
		}
	}
}

func TestClientFailuresThatMustNotTouchAnInstalledSnapshot(t *testing.T) {
	for _, test := range []struct {
		name   string
		handle http.HandlerFunc
		fetch  func(*testing.T, *Client) error
		wants  error
	}{
		{
			name: "no cache at all",
			handle: func(w http.ResponseWriter, _ *http.Request) {
				panic(http.ErrAbortHandler) // as if the cache dropped the connection
			},
			fetch: func(t *testing.T, c *Client) error { _, _, err := c.Catalog(t.Context(), ""); return err },
			wants: ErrUnavailable,
		},
		{
			// Nothing at that address is its own answer: a cache serving one product
			// and not another says exactly this about the one it does not publish, and
			// a caller with two products to ask about cannot treat that as a failure
			// (issue #49 criterion 3).
			name:   "a forecast it does not have",
			handle: http.NotFound,
			fetch: func(t *testing.T, c *Client) error {
				_, _, err := c.Forecast(t.Context(), "knmi", "nl", "")
				return err
			},
			wants: ErrMissing,
		},
		{
			name: "a protocol this client does not speak",
			handle: func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(t, w, goodManifestOfVersion("rainvector-snapshot-v99"))
			},
			fetch: func(t *testing.T, c *Client) error {
				_, _, err := c.Forecast(t.Context(), "knmi", "nl", "")
				return err
			},
			wants: ErrIncompatible,
		},
		{
			name: "a document that is not the document promised",
			handle: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`<html>a proxy's login page</html>`))
			},
			fetch: func(t *testing.T, c *Client) error {
				_, _, err := c.Forecast(t.Context(), "knmi", "nl", "")
				return err
			},
			wants: ErrIncompatible,
		},
		{
			name: "a document past the size a client may hold",
			handle: func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprintf(w, `{"protocolVersion":%q,"catalog":{},"forecasts":[%s`,
					Version, strings.Repeat(" ", maxDocumentBytes))
			},
			fetch: func(t *testing.T, c *Client) error { _, _, err := c.Catalog(t.Context(), ""); return err },
			wants: ErrTooLarge,
		},
		{
			name: "a redirect to somewhere else",
			handle: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "https://unconfigured.example/api/v1/catalog.json")
				w.WriteHeader(http.StatusFound)
			},
			fetch: func(t *testing.T, c *Client) error { _, _, err := c.Catalog(t.Context(), ""); return err },
			wants: ErrUnavailable,
		},
		{
			name: "a payload that is not the bytes promised",
			handle: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("a different payload entirely"))
			},
			fetch: func(t *testing.T, c *Client) error {
				_, err := c.Payload(t.Context(), objectPathMust(digestA), digestA, io.Discard)
				return err
			},
			wants: ErrDigest,
		},
		{
			name: "a payload bigger than a reader may hold",
			handle: func(w http.ResponseWriter, _ *http.Request) {
				block := make([]byte, 1<<20)
				for range snapshot.MaxPayloadBytes/(1<<20) + 2 {
					if _, err := w.Write(block); err != nil {
						return
					}
				}
			},
			fetch: func(t *testing.T, c *Client) error {
				_, err := c.Payload(t.Context(), objectPathMust(digestA), digestA, io.Discard)
				return err
			},
			wants: ErrTooLarge,
		},
	} {
		server, _ := testCache(t, test.handle)
		err := test.fetch(t, mustClient(t, server))
		if !errors.Is(err, test.wants) {
			t.Errorf("%s: error = %v, want %v", test.name, err, test.wants)
		}
	}
}

func TestClientRefusesAPayloadAddressOfItsOwnMaking(t *testing.T) {
	server, _ := testCache(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a payload was fetched from %s after a digest that names none", r.URL.Path)
	})
	if _, err := mustClient(t, server).Payload(t.Context(), objectPathMust(digestA), "not-a-digest", io.Discard); !errors.Is(err, ErrIncompatible) {
		t.Errorf("error = %v, want ErrIncompatible", err)
	}
}

// seenRequest is one line of what the cache actually received, which is the
// privacy claim put to the test rather than asserted in a comment.
type seenRequest struct {
	Method   string
	Path     string
	RawQuery string
	headers  http.Header
}

func testCache(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *[]seenRequest) {
	t.Helper()
	var seen []seenRequest
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, seenRequest{
			Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, headers: r.Header.Clone(),
		})
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	return server, &seen
}

// mustClient is a client pointed at one of the test caches with nothing else
// configured, which is the ordinary cache: see armed for the one that has a
// credential.
func mustClient(t *testing.T, server *httptest.Server) *Client {
	t.Helper()
	return armed(t, server, Credential{})
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("%q is not a URL: %v", raw, err)
	}
	return parsed
}

func goodCatalog() *Catalog {
	return &Catalog{
		ProtocolVersion: Version,
		Catalog: CatalogBody{
			ETag:        `"catalog-1"`,
			Expires:     published.Add(15 * time.Minute),
			PublishedAt: published,
			UpdatedAt:   published.Add(14 * time.Minute),
		},
		Forecasts: []CatalogEntry{{
			ETag: `"latest-1"`, Href: manifestPathMust("knmi", "nl"),
			LatestPublication: published, Provider: "knmi", Region: "nl", SchemaVersion: 1,
		}},
	}
}

func goodManifest() *Manifest {
	return &Manifest{
		ProtocolVersion: Version,
		Snapshot: Publication{
			BodyBytes: 26841938, BodySHA256: digestB, Bytes: 830331,
			Expires:     published.Add(15 * time.Minute),
			Format:      Version,
			Href:        objectPathMust(digestA),
			PublishedAt: published,
			Region:      "nl",
			SHA256:      digestA,
			Steps:       25,
			UpdatedFrom: published.Add(-5 * time.Minute),
			ValidFrom:   published.Add(-5 * time.Minute),
			ValidTo:     published.Add(2 * time.Hour),
		},
		Source: Source{
			ETag: `"9df2c1e0a7b5f4e6"`, LastModified: published.Add(-time.Minute),
			Revision: "RAD_NL25_RAC_FM_202612130600.h5",
		},
		UpdatedAt: published.Add(30 * time.Second),
	}
}

func goodManifestOfVersion(version string) *Manifest {
	manifest := goodManifest()
	manifest.ProtocolVersion = version
	return manifest
}

// manifestPathMust and objectPathMust build addresses the tests name; the ones
// that must be well-formed are asserted where they are built, not skipped.
func manifestPathMust(provider, region string) string {
	built, err := ManifestPath(provider, region)
	if err != nil {
		panic(err) // a test that names an unaddressable region is a broken test
	}
	return built
}

func objectPathMust(digest string) string {
	built, err := ObjectPath(digest)
	if err != nil {
		panic(err) // the same for a digest that is not one
	}
	return built
}

func digestOf(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func writeJSON(t *testing.T, w http.ResponseWriter, document any) {
	t.Helper()
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

// TestAManifestWithoutItsBodyDigestIsRefused: the body digest is the promise a
// client checks its samples against, and the body length is what the inflated
// stream has to be. A manifest that omits either is not a weaker promise but a
// document whose promises cannot be checked, which is the same thing to refuse.
func TestAManifestWithoutItsBodyDigestIsRefused(t *testing.T) {
	for _, test := range []struct {
		name  string
		spoil func(*Publication)
		wants string
	}{
		{name: "no body digest", spoil: func(one *Publication) { one.BodySHA256 = "" }, wants: "no body digest"},
		{name: "no body length", spoil: func(one *Publication) { one.BodyBytes = 0 }, wants: "body bytes"},
	} {
		manifest := goodManifest()
		test.spoil(&manifest.Snapshot)
		err := manifest.Check("knmi", "nl")
		if err == nil {
			t.Errorf("%s: accepted a manifest whose promises cannot be checked", test.name)
			continue
		}
		if !strings.Contains(err.Error(), test.wants) {
			t.Errorf("%s: the failure names the wrong problem: %v", test.name, err)
		}
	}
}

// TestAnAnswerOfNothingThatNothingWasAskedAbout: a 304 answers a question, and a first
// refresh — or one recovering a file that went unreadable — asks none. Taken as "still
// current" it would leave a machine reporting a forecast it has never held, which is the
// one answer a cache must not be able to force out of a client. The second half is the
// bite: the very same status, asked about, means what it is supposed to mean.
func TestAnAnswerOfNothingThatNothingWasAskedAbout(t *testing.T) {
	server, _ := testCache(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"one"`)
		w.WriteHeader(http.StatusNotModified)
	})
	client := mustClient(t, server)

	if _, _, err := client.Forecast(context.Background(), "knmi", "nl", ""); err == nil {
		t.Error("an unconditional request was answered as though something had been compared")
	} else if !strings.Contains(err.Error(), "nothing had changed") {
		t.Errorf("the refusal says something else: %v", err)
	}
	if _, _, err := client.Forecast(context.Background(), "knmi", "nl", `"one"`); !errors.Is(err, ErrNotModified) {
		t.Errorf("the same answer to a request that named a validator: error = %v, want ErrNotModified", err)
	}
}

// TestAManifestThatPointsSomewhereElse: a reference is relative to this cache or it is
// not a reference, and the rule has to be applied when the manifest is read rather than
// when somebody asks for its bytes. Otherwise a manifest whose payload this machine
// already holds — where no download is ever attempted — can register a validator for an
// object address that a fresh install would refuse out of hand (ADR 0004).
func TestAManifestThatPointsSomewhereElse(t *testing.T) {
	for _, reference := range []string{
		"https://elsewhere.example/api/v1/objects/" + digestA + ".bin.zz",
		"//elsewhere.example/api/v1/objects/" + digestA + ".bin.zz",
		"../../objects/" + digestA + ".bin.zz",
		"api/v1/objects/" + digestA + ".bin.zz?token=" + aSecret,
		// Two branches refuse these, and both have to keep the secret out: this one,
		// where the pointer names an object other than the one the manifest digests
		// (Manifest.Check), and the query above, whose path matches and so reaches the
		// resolver (DESIGN.md 8).
		"https://traveller:" + aSecret + "@elsewhere.example/api/v1/objects/" + digestB + ".bin.zz",
	} {
		server, _ := testCache(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/forecasts/knmi/nl/latest.json" {
				t.Errorf("the client asked for %s, which is not somewhere this cache pointed it", r.URL.Path)
				http.NotFound(w, r)
				return
			}
			manifest := goodManifest()
			manifest.Snapshot.Href = reference
			writeJSON(t, w, manifest)
		})
		client := mustClient(t, server)
		_, _, err := client.Forecast(context.Background(), "knmi", "nl", "")
		if err == nil {
			t.Errorf("a manifest naming the object as %q was accepted", reference)
			continue
		}
		if strings.Contains(err.Error(), aSecret) {
			t.Errorf("the refusal repeated a secret out of the manifest: %v", err)
		}
	}
}
