// SPDX-License-Identifier: MIT

package mobile

import (
	"context"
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
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/server/distribution"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

const testdata = "../testdata/knmi/"

// The certificate every cache in these tests answers with, and the file that
// tells the operating system to vouch for it, in the ordinary way Go's
// verifier reads: a cache is reached over TLS and nowhere else, so a test
// cache must be verifiable by the standard machinery and not by anything this
// test arranges (cmd/rainvector proves the same rule at the CLI seam).
const testCAEnv = "RAINVECTOR_MOBILE_TEST_CA"

var theAuthority *certificateAuthority

func TestMain(m *testing.M) {
	if file := os.Getenv(testCAEnv); file != "" {
		os.Setenv("SSL_CERT_FILE", file)
		os.Exit(m.Run())
	}
	authority, err := newCertificateAuthority()
	if err != nil {
		fmt.Fprintln(os.Stderr, "no test certificate authority:", err)
		os.Exit(1)
	}
	theAuthority = authority
	os.Setenv(testCAEnv, authority.file)
	os.Setenv("SSL_CERT_FILE", authority.file)
	code := m.Run()
	os.RemoveAll(authority.directory)
	os.Exit(code)
}

type certificateAuthority struct {
	certificate tls.Certificate
	file        string
	directory   string
}

func newCertificateAuthority() (*certificateAuthority, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(20261223),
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
		return nil, err
	}
	directory, err := os.MkdirTemp("", "rainvector-mobile-test-authority")
	if err != nil {
		return nil, err
	}
	file := filepath.Join(directory, "cache-authority.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		return nil, err
	}
	return &certificateAuthority{
		certificate: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key},
		file:        file,
		directory:   directory,
	}, nil
}

// servedCache is a published cache on this machine's own address: the store a
// publisher wrote and the handler that serves it, which is the whole of the
// hosted mode's far side as the binding will meet it.
type servedCache struct {
	t      *testing.T
	root   string
	store  *storage.Store
	server *httptest.Server
	mu     sync.Mutex
	paths  []string
}

// requested lists the URL paths this cache was actually asked for, which is
// how a test tells "published nothing" apart from "was never asked" (issue
// #50 criterion 1).
func (c *servedCache) requested() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.paths...)
}

func (c *servedCache) record(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.paths = append(c.paths, path)
}

func servePublished(t *testing.T, payload []byte, publishedAt time.Time) *servedCache {
	t.Helper()
	return serveProducts(t, servedPublication{payload: payload, at: publishedAt})
}

func (c *servedCache) address() string { return c.server.URL }

func (c *servedCache) republish(payload []byte, publishedAt time.Time) {
	c.t.Helper()
	c.publish(payload, publishedAt)
}

// publish writes one more product's forecast into the served store, the way a
// publisher would: the payload itself says which product and region it is.
func (c *servedCache) publish(payload []byte, publishedAt time.Time) {
	c.t.Helper()
	if _, err := c.store.Publish(context.Background(), storage.Publication{
		Payload:     payload,
		PublishedAt: publishedAt,
	}); err != nil {
		c.t.Fatalf("publishing to the cache store: %v", err)
	}
}

// servedPublication is one product's forecast as the cache would hold it.
type servedPublication struct {
	payload []byte
	at      time.Time
}

// serveProducts is a cache that publishes one or more products: a hosted
// address publishes both, and a self-hosted one may publish the nowcast alone
// (issue #49 criterion 3, issue #50 criterion 1).
func serveProducts(t *testing.T, publications ...servedPublication) *servedCache {
	t.Helper()
	root := t.TempDir()
	store, err := storage.Open(root, nil)
	if err != nil {
		t.Fatalf("opening a cache store: %v", err)
	}
	cache := &servedCache{t: t, root: root, store: store}
	served := distribution.New(store)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cache.record(r.URL.Path)
		served.ServeHTTP(w, r)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{theAuthority.certificate}}
	server.StartTLS()
	t.Cleanup(server.Close)
	cache.server = server
	for _, one := range publications {
		cache.publish(one.payload, one.at)
	}
	return cache
}

// rotObject damages one published payload where it lies on the cache's shelf,
// so the cache keeps its manifest and loses the bytes behind it — a broken
// publication, not a withdrawn one.
func rotObject(t *testing.T, root string, payload []byte) {
	t.Helper()
	sum := sha256.Sum256(payload)
	victim := hex.EncodeToString(sum[:])
	entries, err := os.ReadDir(filepath.Join(root, "objects"))
	if err != nil {
		t.Fatalf("the store's shelf cannot be read: %v", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), victim) {
			continue
		}
		path := filepath.Join(root, "objects", entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("the object to damage cannot be read: %v", err)
		}
		raw[len(raw)/2] ^= 0xff
		raw[len(raw)-1] ^= 0xff
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatalf("the object could not be damaged: %v", err)
		}
		return
	}
	t.Fatalf("the payload this test means to damage is not on the shelf")
}

// corruptFile changes an installed payload where it lies, so the record still
// names the file and the file is no longer what it names.
func corruptFile(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the installed payload cannot be read: %v", err)
	}
	raw[len(raw)/2] ^= 0xff
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("the installed payload cannot be damaged: %v", err)
	}
}

// payloadOfPair encodes one KNMI fixture pair into the payload a cache would
// publish, so the binding is tested against a real payload and not an
// invented one.
func payloadOfPair(t *testing.T, forecastName, accumulationName string) []byte {
	t.Helper()
	name := func(one string) string { return filepath.Join(testdata, one) }
	product, err := knmi.Open(name(forecastName))
	if err != nil {
		t.Fatalf("open the forecast fixture: %v", err)
	}
	observation, err := knmi.Open(name(accumulationName))
	if err != nil {
		t.Fatalf("open the accumulation fixture: %v", err)
	}
	raw, err := os.ReadFile(name("domain-mask-revisions.json"))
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
		t.Fatalf("pair the fixtures: %v", err)
	}
	normalized, err := snapshot.KNMI(product, masked)
	if err != nil {
		t.Fatalf("normalize the pair: %v", err)
	}
	payload, err := snapshot.Encode(normalized)
	if err != nil {
		t.Fatalf("encode the pair: %v", err)
	}
	return payload
}

// requestJSON builds the binding's JSON call arguments.
func requestJSON(t *testing.T, fields map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// answerJSON reads a binding reply or fails the test.
func answerJSON(t *testing.T, out string) map[string]any {
	t.Helper()
	var answer map[string]any
	if err := json.Unmarshal([]byte(out), &answer); err != nil {
		t.Fatalf("the reply is not the JSON the binding promises (%v):\n%s", err, out)
	}
	return answer
}

// refresh calls RefreshFromCache and returns its decoded answer.
func refresh(t *testing.T, base, dir string) map[string]any {
	t.Helper()
	out, err := RefreshFromCache(requestJSON(t, map[string]any{"base": base, "dir": dir}))
	if err != nil {
		t.Fatalf("RefreshFromCache(%s): %v", base, err)
	}
	return answerJSON(t, out)
}

// The December fixture pair, published as a cache would publish it.
const (
	forecastFixture     = "RAD_NL25_RAC_FM_202612130600.h5"
	accumulationFixture = "RAD_NL25_RAC_RT_202612130600.h5"
	referenceTime       = "2026-12-13T06:00:00Z"
)

func published(t *testing.T) []byte {
	t.Helper()
	return payloadOfPair(t, forecastFixture, accumulationFixture)
}

// mustKind asserts a failure answer names its kind — at the top for a call
// that failed as a whole, and on every product for a refresh whose attempts
// each failed at their own cache request (issue #50 criterion 2).
func mustKind(t *testing.T, answer map[string]any) string {
	t.Helper()
	if answer["status"] != "failed" {
		t.Fatalf("the answer reports %v, not a failure", answer["status"])
	}
	if kind, _ := answer["kind"].(string); kind != "" {
		return kind
	}
	list, _ := answer["products"].([]any)
	for _, one := range list {
		product, _ := one.(map[string]any)
		if status, _ := product["status"].(string); status != "failed" {
			continue
		}
		if kind, _ := product["kind"].(string); kind != "" {
			return kind
		}
	}
	t.Fatalf("a failed answer names no kind: %v", answer)
	return ""
}

// spokeNames the product that answered a positive, countable number of
// minutes: an answer that merely failed to say coveredSeconds is not proof
// of contribution, and an offline claim must rest on minutes counted (issue
// #50 criterion 1).
func spokeNames(t *testing.T, answer map[string]any, product string) {
	t.Helper()
	row := productOf(t, answer, product)
	covered, ok := row["coveredSeconds"].(float64)
	if !ok {
		t.Fatalf("%s named no countable contribution: %v", product, row)
	}
	if covered <= 0 {
		t.Fatalf("%s answered no minute of the trip: %v", product, row)
	}
}
