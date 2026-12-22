// SPDX-License-Identifier: MIT

package protocol

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The ways a cache can fail to be reachable, named as the kinds they are, because
// the fixes are unrelated: a certificate renewal, a host name, a password, a
// version, and a cable (DESIGN.md 4.3.1, issue #1 story 35). Collapsed into one
// "could not refresh" the traveler has to guess, and a traveler who guesses fixes
// the wrong thing.
func TestAFailedConnectionNamesTheKindOfFailure(t *testing.T) {
	for _, test := range []struct {
		name   string
		client func(t *testing.T) *Client
		wants  error
	}{
		{"nothing is listening at that address", nothingListening, ErrUnavailable},
		{"the host cannot be found", unresolvable, ErrUnknownHost},
		{"the certificate is not one this machine trusts", unknownAuthority, ErrUntrusted},
		{"the certificate is for somewhere else", wrongHost, ErrUntrusted},
		{"the certificate ran out", expiredCertificate, ErrUntrusted},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := test.client(t).Catalog(t.Context(), "")
			if err == nil {
				t.Fatal("a failing connection reported success")
			}
			t.Logf("what the client reported: %v", err)
			if !errors.Is(err, test.wants) {
				t.Errorf("error = %v, want %v", err, test.wants)
			}
		})
	}
}

// The front door of a private cache answers with a status code rather than a
// connection problem: the machine is there and reachable, and what it says is that
// this client is not allowed in. Saying so is what makes "offer a credential" or
// "fix the password" the answer instead of "the cache is down"
// (issue #1 story 36).
func TestACacheThatRefusesTheCredentialSaysThatIsWhy(t *testing.T) {
	for _, test := range []struct {
		name    string
		answers int
		gives   Credential
	}{
		{"asked for a user this client never configured", http.StatusUnauthorized, Credential{}},
		{"refused the user this client configured", http.StatusUnauthorized, Credential{User: "traveler", Password: "wrong"}},
		// Some proxies answer forbidden rather than a challenge when the user is
		// known but not allowed here; either way the front door is the answer.
		{"declined the request outright", http.StatusForbidden, Credential{User: "traveler", Password: "sunny afternoon"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			server, _ := testCache(t, func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "not for you", test.answers)
			})
			_, _, err := armed(t, server, test.gives).Catalog(t.Context(), "")
			if !errors.Is(err, ErrUnauthorized) {
				t.Errorf("error = %v, want %v", err, ErrUnauthorized)
			}
		})
	}
}

// nothingListening is a port this machine stopped listening on: the fastest way to
// a connection that is refused rather than merely slow.
func nothingListening(t *testing.T) *Client {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("this machine cannot hold a port open in order to close it: %v", err)
	}
	raw := "http://" + listener.Addr().String()
	listener.Close()
	client, err := NewClient(raw, Credential{})
	if err != nil {
		t.Fatalf("refusing the loopback address of a port that is not there: %v", err)
	}
	return client
}

// unresolvable asks a name that no resolver can be made to answer for, which is the
// only way to test a DNS failure without depending on somebody's resolver. The
// address itself must be one Address accepts, so the failure has to be the lookup.
func unresolvable(t *testing.T) *Client {
	t.Helper()
	client, err := NewClient("https://rainvector-nosuchhost.invalid", Credential{})
	if err != nil {
		t.Fatalf("refusing an address that merely fails to resolve: %v", err)
	}
	return client
}

// unknownAuthority is the test cache's own certificate, which no trust store on
// this machine has ever heard of. Nothing is skipped and nothing is injected: the
// chain is verified the ordinary way, and the verdict is that it leads nowhere.
func unknownAuthority(t *testing.T) *Client {
	t.Helper()
	server, _ := testCache(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("a cache answered a request whose TLS never checked out")
	})
	client, err := NewClient(server.URL, Credential{})
	if err != nil {
		t.Fatalf("refusing the test cache's address: %v", err)
	}
	return client
}

// wrongHost is a certificate that checks out against the authority it came from and
// then turns out to be for a different host — the misfiled virtual host, which
// ordinary verification is exactly for.
func wrongHost(t *testing.T) *Client {
	t.Helper()
	return cacheBehindCertificate(t, "weather.example.org", "archive.example.org", false)
}

// expiredCertificate is the same certificate with its validity behind it, which is
// what a renewal that quietly failed looks like from a client.
func expiredCertificate(t *testing.T) *Client {
	t.Helper()
	return cacheBehindCertificate(t, "weather.example.org", "weather.example.org", true)
}

// cacheBehindCertificate serves the catalog over HTTPS with a leaf issued by a
// throwaway authority this client is told to trust, and verifies it as servedFor.
// The trust store is the one this test made and verification is the ordinary
// default: the only thing arranged here is which name and which dates the
// certificate carries, because those are the two ways a real cache's TLS goes
// wrong.
func cacheBehindCertificate(t *testing.T, servedFor, servedAs string, expired bool) *Client {
	t.Helper()
	certificate, pool := testCertificate(t, servedAs, expired)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a cache answered a request whose TLS never checked out")
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{*certificate}}
	server.StartTLS()
	t.Cleanup(server.Close)

	client, err := NewClient(server.URL, Credential{})
	if err != nil {
		t.Fatalf("refusing the test cache's address: %v", err)
	}
	client.HTTP.Transport = &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: servedFor},
	}
	return client
}

// testCertificate is a leaf for one host under a throwaway authority. An empty host
// would be a certificate for nowhere, which no case here needs.
func testCertificate(t *testing.T, host string, expired bool) (*tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("no key for the test certificate: %v", err)
	}
	notBefore, notAfter := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	if expired {
		notBefore, notAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(20261222),
		Subject:               pkix.Name{CommonName: "RainVector test cache"},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
		DNSNames:              []string{host},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("the test certificate could not be made: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("the test certificate cannot be read back: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}
