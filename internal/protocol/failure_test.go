// SPDX-License-Identifier: MIT

package protocol

import (
	"context"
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
	"strings"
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
		{"the front door asked for a certificate this client does not have", wantsAClientCertificate, ErrUntrusted},
		{"the certificate is not one this machine trusts", unknownAuthority, ErrUntrusted},
		{"the certificate is for somewhere else", wrongHost, ErrUntrusted},
		{"the certificate ran out", expiredCertificate, ErrUntrusted},
		{"the address speaks plaintext, not TLS", answeredInPlaintext, ErrUntrusted},
	} {
		t.Run(test.name, func(t *testing.T) {
			// No proxy in the middle of a test about how a connection failed: with
			// HTTPS_PROXY set in the environment, every one of these failures would
			// be somebody else's, and the DNS one would not be a DNS failure at all.
			_, _, err := directConnection(test.client(t)).Catalog(t.Context(), "")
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

// directConnection is a client that talks to the address it was given, with nothing
// in between: Go's own transport, minus whatever the environment says about proxies,
// so that the failure is the address's and not a middlebox's. A fixture that already
// chose a transport — to trust one certificate authority or to verify a different
// name than it is dialled by — has said how it connects, and is left as it is.
func directConnection(client *Client) *Client {
	if client.HTTP.Transport != nil {
		return client
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client.HTTP.Transport = transport
	return client
}

// answeredInPlaintext is what pointing --cache at the wrong port of a deployment
// looks like: the plain HTTP port of the cache itself, named as HTTPS because that
// is what the operator's address should have been. Nothing about the certificate is
// even reached, because the first bytes back are not a handshake
// (ADR 0004: TLS ends at the front door, so a client that reached the upstream has
// the wrong address).
func answeredInPlaintext(t *testing.T) *Client {
	t.Helper()
	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	client, err := NewClient("https://"+strings.TrimPrefix(server.URL, "http://"), Credential{})
	if err != nil {
		t.Fatalf("refusing the loopback address of a cache that speaks the wrong transport: %v", err)
	}
	return client
}

// nothingListening is a port this machine stopped listening on: the fastest way to
// a connection that is refused rather than merely slow.
func nothingListening(t *testing.T) *Client {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("this machine cannot hold a port open in order to close it: %v", err)
	}
	raw := "https://" + listener.Addr().String()
	listener.Close()
	client, err := NewClient(raw, Credential{})
	if err != nil {
		t.Fatalf("refusing the loopback address of a port that is not there: %v", err)
	}
	return client
}

// unresolvable asks a name that no resolver can answer for. The name is the one
// RFC 6761 reserves, so that nothing on earth is configured to look it up, and the
// lookup itself is kept on this machine: Go's own resolver is dialled at a port this
// test just stopped listening on, so the answer is a refused lookup rather than
// somebody's wildcard, and a suite that promises to need no network sends no query.
// The address is one Address accepts, so what fails has to be the name.
func unresolvable(t *testing.T) *Client {
	t.Helper()
	client, err := NewClient("https://rainvector-nosuchhost.invalid", Credential{})
	if err != nil {
		t.Fatalf("refusing an address that merely fails to resolve: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("this machine cannot hold a port open in order to close it: %v", err)
	}
	dead := listener.Addr().String()
	listener.Close()
	client = directConnection(client)
	dialer := &net.Dialer{Resolver: &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", dead)
		},
	}}
	client.HTTP.Transport.(*http.Transport).DialContext = dialer.DialContext
	return client
}

// wantsAClientCertificate is a front door that completes the TLS only for a traveler
// with a certificate of their own. The refusal comes back as a TLS alert, which
// crypto/tls hands over through an error with no exported type, so what is checked
// here is that a handshake the far end refused is told as the cache's TLS going wrong
// rather than as a host that never answered.
func wantsAClientCertificate(t *testing.T) *Client {
	t.Helper()
	certificate, pool := testCertificate(t, "weather.example.org", false)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a front door served a request whose handshake was never completed")
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{*certificate}, ClientAuth: tls.RequireAndVerifyClientCert}
	server.StartTLS()
	t.Cleanup(server.Close)

	client, err := NewClient(server.URL, Credential{})
	if err != nil {
		t.Fatalf("refusing the address of a front door that asks for a certificate: %v", err)
	}
	// The certificate itself is trusted and named right: the alert is the only thing
	// wrong with this TLS, which is what the case is about.
	client.HTTP.Transport = &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "weather.example.org"},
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
