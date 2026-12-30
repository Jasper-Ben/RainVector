// SPDX-License-Identifier: MIT

package protocol

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// The ways a refresh can fail, and every one of them leaves the client holding
// what it already had. They are distinguished because the answer to "why could I
// not refresh?" reaches the user differently, and the fix differs just as much:
// nothing to do (ErrNotModified), nothing at that address (ErrMissing), nothing at
// the other end (ErrUnavailable), a host that cannot even be found
// (ErrUnknownHost), a connection whose TLS does not check out (ErrUntrusted), a
// front door that was not opened for this client (ErrUnauthorized), a cache this
// client cannot read (ErrIncompatible), and a cache whose bytes are not what it
// said (ErrDigest, ErrTooLarge).
// (DESIGN.md 4.3.1, issue #1 story 35.)
var (
	ErrNotModified = errors.New("the cache has nothing new")
	ErrUnavailable = errors.New("the cache could not serve it")
	// ErrMissing says nothing lives at one address. It is not the same answer as
	// ErrUnavailable: a cache that publishes one weather product and not another
	// says "there is nothing here" about the second in the same breath as it serves
	// the first, and a caller asking after several products has to be able to tell a
	// cache with nothing to offer from one that failed to offer it
	// (issue #49 criterion 3).
	ErrMissing = errors.New("the cache publishes nothing at that address")
	// ErrBrokenPromise says a manifest named an object this cache does not have.
	// It is ErrMissing arriving behind a promise, which is a different fact: the
	// cache advertised a forecast and cannot deliver the bytes it digested, so no
	// product — optional or not — may read this as "nothing is offered here" and
	// carry on as though the answer had been honest (docs/protocol.md: HTTP rules).
	ErrBrokenPromise = errors.New("the manifest names an object the cache does not have")
	ErrIncompatible  = errors.New("the cache speaks something this client cannot read")
	ErrTooLarge      = errors.New("the response is larger than a client may hold")
	ErrDigest        = errors.New("the bytes are not the bytes that were promised")
	ErrUnknownHost   = errors.New("the cache's host could not be found")
	ErrUntrusted     = errors.New("the cache's TLS was not accepted")
	ErrUnauthorized  = errors.New("the cache refused the credentials offered to it")
)

// maxDocumentBytes bounds one JSON document. A catalog or manifest is names,
// digests and times; anything past this is not the answer to the question asked.
const maxDocumentBytes = 1 << 20

// Client asks one cache for its catalog, the manifests its catalog lists, and
// the payloads those manifests name. It never follows a redirect and never asks
// for a URL that is not under the base the operator configured, so the whole
// conversation is three GETs with no query and no cookie, and with nothing about
// the traveler in it (DESIGN.md 4.3, 5.2). A cache whose front door asks for a
// user is answered with the one credential configured beside that address
// (Credential); an open cache is asked as plainly as it is asked by anyone else.
type Client struct {
	Base *url.URL
	HTTP *http.Client
	Auth Credential
}

// requestTimeout bounds one request. A payload is at most what a reader may
// hold, so a cache that has not answered in a minute is not a slow cache but a
// silent one, and a silent cache must stop holding a refresh open rather than
// leave a device waiting for weather it will not get.
const requestTimeout = 60 * time.Second

// NewClient points a client at a cache; see Address for what an address may say,
// which is the same question whether it is typed into a flag or saved in a
// settings screen.
func NewClient(base string, auth Credential) (*Client, error) {
	parsed, err := Address(base)
	if err != nil {
		return nil, err
	}
	transport := &http.Client{Timeout: requestTimeout}
	// A redirect would take the request off the configured cache, and nothing
	// in this protocol needs one: every address is derived or content-named. It
	// would also carry a credential to a host nobody configured it for, which is
	// the same rule seen from the other side (ADR 0004).
	transport.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		return fmt.Errorf("the cache redirected to %s, which is not the configured cache: %w",
			request.URL.Hostname(), ErrUnavailable)
	}
	return &Client{Base: parsed, HTTP: transport, Auth: auth}, nil
}

// offer presents the cache's own credential, if it has one. Every request this
// package makes is for an address Resolve derived from Client.Base, so offering it
// here cannot reach any other host: the scope of a credential is the address it
// was configured with, in the implementation as well as in the rule.
func (c *Client) offer(request *http.Request) {
	if c.Auth.offered() {
		request.SetBasicAuth(c.Auth.User, c.Auth.Password)
	}
}

// Catalog asks for the catalog, presenting etag when the client already holds
// one. A blank etag means this is the first look.
func (c *Client) Catalog(ctx context.Context, etag string) (*Catalog, string, error) {
	address, err := c.Resolve(CatalogPath())
	if err != nil {
		return nil, "", err
	}
	catalog := &Catalog{}
	fresh, err := c.getDocument(ctx, address, etag, catalog)
	if err != nil {
		// A 304 keeps the ETag: the copy held is still current, and forgetting
		// the validator would make every later refresh download it again.
		return nil, fresh, err
	}
	if err := catalog.CheckVersions(); err != nil {
		return nil, "", err
	}
	return catalog, fresh, nil
}

// Forecast asks what is current for one provider and region. The answer is a
// manifest to be believed only after the payload it names has been fetched and
// hashed: the manifest says which bytes to ask for, and the payload says what
// they are.
func (c *Client) Forecast(ctx context.Context, provider, region, etag string) (*Manifest, string, error) {
	address, err := c.ManifestAddress(provider, region)
	if err != nil {
		return nil, "", err
	}
	manifest := &Manifest{}
	fresh, err := c.getDocument(ctx, address, etag, manifest)
	if err != nil {
		return nil, fresh, err
	}
	if err := manifest.Check(provider, region); err != nil {
		return nil, "", err
	}
	// The object the manifest names is resolved now, not at the moment somebody asks
	// for its bytes. A reference to another host, or above this cache's own directory,
	// is refused whoever it arrives in — including in a manifest whose payload this
	// machine already holds, where no download would otherwise happen to notice
	// (ADR 0004: references stay on the configured cache).
	if _, err := Resolve(c.Base, manifest.Snapshot.Href); err != nil {
		return nil, "", err
	}
	return manifest, fresh, nil
}

// ManifestAddress is the address a refresh of one region goes to, which a caller
// that stores per-region ETags needs to name them too.
func (c *Client) ManifestAddress(provider, region string) (*url.URL, error) {
	reference, err := ManifestPath(provider, region)
	if err != nil {
		return nil, err
	}
	return c.Resolve(reference)
}

// Resolve turns one of the cache's own references into an address on this
// cache; see Resolve.
func (c *Client) Resolve(reference string) (*url.URL, error) {
	return Resolve(c.Base, reference)
}

// Payload fetches a payload into dst, refusing it unless the bytes hash to the
// digest the manifest gave. The limit is the format's own, so a cache cannot
// make a client write past what a reader would accept anyway, and a truncated
// object fails the digest rather than looking like a smaller forecast.
func (c *Client) Payload(ctx context.Context, reference, digest string, dst io.Writer) (int64, error) {
	if !isDigest(digest) {
		return 0, fmt.Errorf("protocol: %w: the manifest named no addressable digest", ErrIncompatible)
	}
	address, err := c.Resolve(reference)
	if err != nil {
		return 0, err
	}
	response, err := c.get(ctx, address, "")
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if err := c.status(response, address); err != nil {
		return 0, err
	}
	if response.ContentLength > snapshot.MaxPayloadBytes {
		return 0, fmt.Errorf("protocol: the cache offers %s bytes: %w",
			strconv.FormatInt(response.ContentLength, 10), ErrTooLarge)
	}
	// Hash while streaming: the alternative is to hold a whole payload and then
	// read it again, and a phone does not have that to spend.
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(response.Body, snapshot.MaxPayloadBytes+1))
	if err != nil {
		return written, unavailable(err)
	}
	if written > snapshot.MaxPayloadBytes {
		return written, fmt.Errorf("protocol: the payload is past the %d bytes a reader may hold: %w",
			snapshot.MaxPayloadBytes, ErrTooLarge)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != digest {
		return written, fmt.Errorf("protocol: the payload hashes to %s, not the %s the manifest promised: %w",
			got, digest, ErrDigest)
	}
	return written, nil
}

// getDocument does one conditional GET of a JSON document. A 304 is not a
// failure: it is the cache saying the copy held is still current, which is the
// whole reason an ETag is kept between refreshes.
func (c *Client) getDocument(ctx context.Context, address *url.URL, etag string, out any) (string, error) {
	response, err := c.get(ctx, address, etag)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotModified {
		if etag == "" {
			// Nothing was asked about, so there is nothing this answer could
			// mean. Treated as "still current", a first refresh — or one
			// recovering from a file that went unreadable — would report a
			// snapshot this machine does not have, which is the one answer a
			// cache must not be able to force.
			return "", fmt.Errorf("protocol: %s answered that nothing had changed although nothing was offered to check: %w",
				address, ErrIncompatible)
		}
		return etag, ErrNotModified
	}
	if err := c.status(response, address); err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxDocumentBytes+1))
	if err != nil {
		return "", unavailable(err)
	}
	if len(raw) > maxDocumentBytes {
		return "", fmt.Errorf("protocol: a %s document is past the %d bytes it may be: %w",
			address.Path, maxDocumentBytes, ErrTooLarge)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return "", fmt.Errorf("protocol: %s is not the document this protocol promises: %v: %w",
			address.Path, err, ErrIncompatible)
	}
	return response.Header.Get("ETag"), nil
}

// get is the one GET this package makes: a plain request for an address Resolve
// derived from the configured base, the configured credential on it, and a failure
// named by its kind rather than by the transport that raised it. A document and a
// payload differ in what they do with the answer, not in how it is asked for.
func (c *Client) get(ctx context.Context, address *url.URL, etag string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return nil, err
	}
	if etag != "" {
		request.Header.Set("If-None-Match", etag)
	}
	c.offer(request)
	response, err := c.HTTP.Do(request)
	if err != nil {
		return nil, classify(err)
	}
	return response, nil
}

// status is what a response code means here. A RainVector cache is anonymous: it
// has no account system and asks for nothing, so the 401 or 403 a traveler meets
// is the reverse proxy in front of it speaking, and what that answer means is
// actionable rather than mysterious — offer a credential, or the one offered is
// wrong (ADR 0004, issue #1 story 36). Every other 4xx and 5xx is simply nothing
// to read.
func (c *Client) status(response *http.Response, address *url.URL) error {
	switch {
	case response.StatusCode == http.StatusOK:
		return nil
	case response.StatusCode == http.StatusPermanentRedirect, response.StatusCode == http.StatusMovedPermanently,
		response.StatusCode == http.StatusFound, response.StatusCode == http.StatusSeeOther,
		response.StatusCode == http.StatusTemporaryRedirect:
		return fmt.Errorf("protocol: %s redirected: %w", address.Path, ErrUnavailable)
	case response.StatusCode == http.StatusUnauthorized, response.StatusCode == http.StatusForbidden,
		response.StatusCode == http.StatusProxyAuthRequired:
		if c.Auth.offered() {
			return fmt.Errorf("protocol: %s answered %d to the credential configured for it: %w",
				address.Path, response.StatusCode, ErrUnauthorized)
		}
		return fmt.Errorf("protocol: %s answered %d and no credential is configured for it: %w",
			address.Path, response.StatusCode, ErrUnauthorized)
	case response.StatusCode == http.StatusNotFound, response.StatusCode == http.StatusGone:
		return fmt.Errorf("protocol: %s answered %d: %w", address.Path, response.StatusCode, ErrMissing)
	case response.StatusCode >= 400:
		return fmt.Errorf("protocol: %s answered %d: %w", address.Path, response.StatusCode, ErrUnavailable)
	default:
		return fmt.Errorf("protocol: %s answered %d, which is no answer: %w",
			address.Path, response.StatusCode, ErrIncompatible)
	}
}

// unavailable names a failed request without repeating the URL it was made for,
// which Go quotes into its own error wrapper. The reason stays; the address is
// whatever the caller configured already and has no business in a log line
// beside a device's identifier.
func unavailable(err error) error {
	var request *url.Error
	if errors.As(err, &request) {
		err = request.Unwrap()
	}
	return fmt.Errorf("protocol: %v: %w", err, ErrUnavailable)
}

// classify names a request that never got an answer by the kind of thing that
// stopped it, so that "the cache could not serve it" is not said about a
// certificate, a host name or a proxy that answers in plaintext. What is none of
// the named kinds stays what it always was, because nothing better is known about
// it than that nothing came back.
func classify(err error) error {
	var request *url.Error
	if errors.As(err, &request) {
		err = request.Unwrap()
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return fmt.Errorf("protocol: looking up %s: %v: %w", dns.Name, dns.Err, ErrUnknownHost)
	}
	var unknownAuthority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var validity x509.CertificateInvalidError
	var roots x509.SystemRootsError
	var verification *tls.CertificateVerificationError
	if errors.As(err, &unknownAuthority) || errors.As(err, &hostname) || errors.As(err, &validity) ||
		errors.As(err, &roots) || errors.As(err, &verification) {
		return fmt.Errorf("protocol: %v: %w", err, ErrUntrusted)
	}
	// A TLS connection the far end refused arrives as an alert — at the handshake or
	// after it, since crypto/tls reports both the same way: through a net.OpError whose
	// operation is named "remote error", with an inner error that has no exported type.
	// A front door that insists on a client certificate, or a proxy that will not speak
	// the version offered, both look like this. It is the cache's TLS that was not
	// accepted, which is what a traveler needs to hear, and not that nothing was
	// listening.
	var remote *net.OpError
	if errors.As(err, &remote) && remote.Op == "remote error" {
		return fmt.Errorf("protocol: the cache refused the TLS connection: %v: %w", err, ErrUntrusted)
	}
	var record tls.RecordHeaderError
	if errors.As(err, &record) {
		// Not a bad certificate but no TLS at all: the address answered with
		// something else, which is what pointing --cache at the plain HTTP port
		// instead of the proxy looks like from here (ADR 0004: TLS ends at the
		// front door, and a client that reached the upstream has the wrong address).
		return fmt.Errorf("protocol: the address answered in plaintext although it was configured as HTTPS: %w",
			ErrUntrusted)
	}
	if errors.Is(err, http.ErrSchemeMismatch) {
		// The same thing seen from a redirect that was never followed.
		return fmt.Errorf("protocol: the address answered in plaintext although it was configured as HTTPS: %w",
			ErrUntrusted)
	}
	return unavailable(err)
}

// join puts a reference under the base directory, so a cache published below a
// path prefix still answers at <prefix>/api/v1/…
func join(basePath, reference string) string {
	directory := basePath
	if directory != "" && !strings.HasSuffix(directory, "/") {
		directory += "/"
	}
	if strings.HasPrefix(reference, "/") {
		return path.Clean(reference)
	}
	if directory == "" {
		return "/" + reference
	}
	return path.Clean(directory + reference)
}
