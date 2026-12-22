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
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// The four ways a refresh can fail, and every one of them leaves the client
// holding what it already had. They are distinguished because the answer to "why
// could I not refresh?" reaches the user differently: nothing to do (ErrNot
// Modified), a cache that is not there (ErrUnavailable), a cache this client
// cannot read (ErrIncompatible), and a cache whose bytes are not what it said
// (ErrDigest, ErrTooLarge).
var (
	ErrNotModified  = errors.New("the cache has nothing new")
	ErrUnavailable  = errors.New("the cache could not serve it")
	ErrIncompatible = errors.New("the cache speaks something this client cannot read")
	ErrTooLarge     = errors.New("the response is larger than a client may hold")
	ErrDigest       = errors.New("the bytes are not the bytes that were promised")
)

// maxDocumentBytes bounds one JSON document. A catalog or manifest is names,
// digests and times; anything past this is not the answer to the question asked.
const maxDocumentBytes = 1 << 20

// Client asks one cache for its catalog, the manifests its catalog lists, and
// the payloads those manifests name. It never follows a redirect, never sends a
// credential, and never asks for a URL that is not under the base the operator
// configured — so the whole conversation is three GETs with no query, no cookie
// and no identity (DESIGN.md 4.3, 5.2).
type Client struct {
	Base *url.URL
	HTTP *http.Client
}

// requestTimeout bounds one request. A payload is at most what a reader may
// hold, so a cache that has not answered in a minute is not a slow cache but a
// silent one, and a silent cache must stop holding a refresh open rather than
// leave a device waiting for weather it will not get.
const requestTimeout = 60 * time.Second

// NewClient points a client at a cache. HTTPS is required everywhere except
// loopback, where the tests' own server lives: a forecast is redistributable
// data, so there is no reason to hand it over in plaintext to anyone who can
// watch the wire, and a cache that requires a credential is not this cache.
func NewClient(base string) (*Client, error) {
	parsed, err := url.Parse(base)
	if err != nil {
		return nil, errors.New("the cache address is not a URL")
	}
	if parsed.Scheme != "https" && !(parsed.Scheme == "http" && isLoopback(parsed.Hostname())) {
		return nil, fmt.Errorf("the cache address %s is not HTTPS", parsed.Scheme+"://"+parsed.Host)
	}
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("the cache address must name a host and a directory only")
	}
	if parsed.Host == "" {
		return nil, errors.New("the cache address names no host")
	}
	transport := &http.Client{Timeout: requestTimeout}
	// A redirect would take the request off the configured cache, and nothing
	// in this protocol needs one: every address is derived or content-named.
	transport.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		return fmt.Errorf("the cache redirected to %s, which is not the configured cache: %w",
			request.URL.Hostname(), ErrUnavailable)
	}
	return &Client{Base: parsed, HTTP: transport}, nil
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
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return 0, err
	}
	response, err := c.HTTP.Do(request)
	if err != nil {
		return 0, unavailable(err)
	}
	defer response.Body.Close()
	if err := status(response, address); err != nil {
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
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return "", err
	}
	if etag != "" {
		request.Header.Set("If-None-Match", etag)
	}
	response, err := c.HTTP.Do(request)
	if err != nil {
		return "", unavailable(err)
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
	if err := status(response, address); err != nil {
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

// status is what a response code means here. A cache is anonymous and public,
// so a 401 or 403 is not a challenge to answer but a cache that is not this
// cache; a 4xx or 5xx is simply nothing to read.
func status(response *http.Response, address *url.URL) error {
	switch {
	case response.StatusCode == http.StatusOK:
		return nil
	case response.StatusCode == http.StatusPermanentRedirect, response.StatusCode == http.StatusMovedPermanently,
		response.StatusCode == http.StatusFound, response.StatusCode == http.StatusSeeOther,
		response.StatusCode == http.StatusTemporaryRedirect:
		return fmt.Errorf("protocol: %s redirected: %w", address.Path, ErrUnavailable)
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

func isLoopback(host string) bool {
	address, err := netip.ParseAddr(host)
	return err == nil && address.IsLoopback()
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
