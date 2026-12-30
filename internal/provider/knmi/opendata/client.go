// SPDX-License-Identifier: MIT

// Package opendata is the network side of the KNMI provider: the Open Data
// API client that lists files, resolves provider-issued download URLs, and
// fetches their bytes. It is the only package beyond cmd/rvfeas that imports
// net/http; decoding lives in the knmi package, and nothing in the evaluation
// path reaches the network through this one (DESIGN.md 9).
//
// The API contract is the one published at
// https://developer.dataplatform.knmi.nl/open-data-api: list files newest
// first within a name range, ask for a file's temporaryDownloadUrl, and fetch
// that URL unauthenticated. The API key travels in the Authorization header
// of API requests only — never to a download URL or a redirect off the API
// host (DESIGN.md 4.3).
package opendata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/version"
)

// DefaultAPIURL is the only KNMI endpoint a client built without one talks to.
const DefaultAPIURL = "https://api.dataplatform.knmi.nl"

// DefaultAPIHost is the host behind it: the only remote name a personal key
// may ever be offered to outside a test.
const DefaultAPIHost = "api.dataplatform.knmi.nl"

// EndpointAllowed decides whether an operator-supplied endpoint may receive
// the key at all. A personal key belongs to KNMI (DESIGN.md 4.3); loopback —
// plaintext included — is the one exception, for the fake provider of the
// tests, and nothing else.
func EndpointAllowed(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return errors.New("the KNMI Open Data endpoint is not a URL")
	}
	// The input may carry credentials in its userinfo, query or fragment,
	// so this branch refuses without repeating it.
	if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return errors.New("the KNMI Open Data endpoint must be given as scheme://host only")
	}
	if (parsed.Scheme == "https" && parsed.Host == DefaultAPIHost) || isLoopback(parsed.Hostname()) {
		return nil
	}
	// What remains to name is only a bare URL, safe to show back.
	return fmt.Errorf("%s is neither the KNMI Open Data endpoint nor a loopback test server; the key is only ever sent to %s", parsed.Scheme+"://"+parsed.Host, DefaultAPIHost)
}

// IsLoopback reports whether an endpoint names a machine of one's own —
// the shape every test server has and no real deployment does.
func IsLoopback(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return isLoopback(parsed.Hostname())
}

// maxResponseBytes bounds one API JSON response: listings are name-and-size
// records, and anything past the limit is not the answer to the question.
const maxResponseBytes = 1 << 20

// maxDownloadBytes bounds one product file when the client states no limit.
// KNMI radar products are well under a megabyte (DESIGN.md 4.1).
const maxDownloadBytes = 64 << 20

// File is one file record of a dataset listing.
type File struct {
	Name         string
	Size         int64
	Created      time.Time
	LastModified time.Time
}

// Original reports whether the provider's record shows the file as never
// overwritten. KNMI exposes no shared revision id, so an original publication
// is the strongest identity evidence a record offers (ADR 0008, the revision
// guard in docs/feasibility/knmi-domain-mask.md); a corrected file says
// nothing reliable about which bytes it had when.
func (f File) Original() bool {
	return f.Size >= 0 && !f.Created.IsZero() && f.Created.Equal(f.LastModified)
}

// ErrTransport marks a failure whose cause is the request itself not
// arriving or not completing — DNS, TLS, dial, timeout, a cut body — as
// opposed to a refusal the provider stated in an HTTP answer: the kind of
// failure an app answers with "check your connection" rather than with a
// key or a wait (DESIGN.md 4.3; issue #18 criterion 2).
var ErrTransport = errors.New("transport")

// NotFoundError says the provider lists no file by that name.
type NotFoundError struct{ Name string }

func (e *NotFoundError) Error() string { return fmt.Sprintf("KNMI Open Data lists no file %s", e.Name) }

// AuthError says the provider refused the key itself (HTTP 401 or 403). It
// is never retried: hammering an endpoint that has just refused a key is
// how a personal key loses its quota (DESIGN.md 4.3).
type AuthError struct{ Status int }

func (e *AuthError) Error() string {
	return fmt.Sprintf("the KNMI Open Data API refused this key (HTTP %d): check that the key is current and that its terms were accepted", e.Status)
}

// QuotaError says the provider rate limits this key. A non-zero RetryAfter
// is the provider's own advice on when to return; it came from a wait too
// long to honour by sitting here.
type QuotaError struct{ RetryAfter time.Duration }

func (e *QuotaError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("the KNMI Open Data API rate limits this key; retry after %v", e.RetryAfter)
	}
	return "the KNMI Open Data API rate limits this key; try again after a short wait"
}

// BusyError says a server — the API's or the content host's — answered with
// server errors the retries were spent on. RetryAfter is a wait the server
// itself asked for, when it asked for one: a refusal that names a wait too
// long to park for arrives as this error rather than as a parked process, so
// the loop can defer its whole next attempt instead of asking again now (#51).
type BusyError struct{ RetryAfter time.Duration }

func (e *BusyError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("the KNMI Open Data service is busy and asked to retry after %v", e.RetryAfter)
	}
	return "the KNMI Open Data service is answering with server errors; waiting is safer than retrying now"
}

// Transient failures are retried a bounded number of times with increasing
// delays. A Retry-After no longer than retryGrace raises the next attempt's
// wait to at least its own length — the provider's advice is a floor on the
// exponential curve, never a replacement for it — and a longer one becomes
// advice carried in the error rather than a parked process (#51).
const (
	maxAttempts  = 4
	firstBackoff = 100 * time.Millisecond
	retryGrace   = 30 * time.Second
)

func backoffDelay(attempt int) time.Duration { return firstBackoff << attempt }

// Client talks to one KNMI Open Data endpoint with one key. A zero Client is
// not usable; BaseURL and APIKey must be set, and HTTPClient may be set to
// control TLS, proxies and timeouts (tests point it at a fake provider).
type Client struct {
	// BaseURL is the API origin, without a trailing slash, for example
	// DefaultAPIURL. Tests set it to a fake provider's URL.
	BaseURL string
	// APIKey is the personal key, sent only to BaseURL's host.
	APIKey string
	// HTTPClient is used for API requests; downloads use a copy that keeps
	// the transport but never the Authorization header. When nil, a client
	// with a two-minute overall timeout is built.
	HTTPClient *http.Client
	// MaxDownloadBytes bounds one downloaded file. Zero means the 64 MiB
	// default, far beyond any KNMI radar product; it is a defence bound,
	// lowered by tests that feed oversized responses.
	MaxDownloadBytes int64
	// Deprecations, when set, collects the X-KNMI-Deprecation statements every
	// answer carries, so that an operator can be told what the provider said about
	// the product and how much traffic that silence was measured over. A nil log
	// reads the header as nothing happened to, which is how a one-off command
	// differs from a cache that has to report.
	Deprecations *DeprecationLog
	// RefusedHosts names hosts no request of this client may ever reach,
	// redirect included, host case aside. Direct mode passes the RainVector
	// services the device knows here: a personal-key refresh that a
	// provider-side handoff steered onto one of them would be a RainVector
	// request made on direct mode's behalf, and criterion 3 of issue #18
	// says there are zero of those, on success and on failure alike. API
	// calls cannot reach any other host anyway (stayOnAPIHost); these are
	// the signed-download handoffs, the one hop whose next address the
	// provider chooses.
	RefusedHosts []string
}

// ListNewest lists the newest files of one dataset version whose names start
// with prefix, newest first, at most limit records. The provider sorts by
// filename, which for its fixed-width YYYYMMDDHHMM names sorts by time.
func (c *Client) ListNewest(ctx context.Context, dataset, version, prefix string, limit int) ([]File, error) {
	query := url.Values{
		"orderBy": {"filename"},
		"sorting": {"desc"},
		"maxKeys": {fmt.Sprint(limit)},
		"begin":   {prefix},
		"end":     {prefix + "\xff"},
	}
	var response struct {
		Files []struct {
			Filename     string `json:"filename"`
			Size         int64  `json:"size"`
			Created      string `json:"created"`
			LastModified string `json:"lastModified"`
		} `json:"files"`
	}
	if err := c.getJSON(ctx, c.filesURL(dataset, version)+"?"+query.Encode(), &response); err != nil {
		return nil, fmt.Errorf("list %s %s: %w", dataset, version, err)
	}
	files := make([]File, 0, len(response.Files))
	for _, record := range response.Files {
		file, err := parseFile(record.Filename, record.Size, record.Created, record.LastModified)
		if err != nil {
			return nil, fmt.Errorf("list %s %s: %w", dataset, version, err)
		}
		// The range parameters already ask for the prefix; keeping the
		// promise of the signature does not depend on the server honouring
		// it.
		if len(file.Name) >= len(prefix) && file.Name[:len(prefix)] == prefix {
			files = append(files, file)
		}
	}
	return files, nil
}

// Lookup resolves one file's current record by exact name, or reports
// NotFoundError.
func (c *Client) Lookup(ctx context.Context, dataset, version, name string) (File, error) {
	query := url.Values{
		"orderBy": {"filename"},
		"sorting": {"asc"},
		"maxKeys": {"1"},
		"begin":   {name},
	}
	var response struct {
		Files []struct {
			Filename     string `json:"filename"`
			Size         int64  `json:"size"`
			Created      string `json:"created"`
			LastModified string `json:"lastModified"`
		} `json:"files"`
	}
	if err := c.getJSON(ctx, c.filesURL(dataset, version)+"?"+query.Encode(), &response); err != nil {
		return File{}, fmt.Errorf("look up %s: %w", name, err)
	}
	if len(response.Files) == 0 || response.Files[0].Filename != name {
		return File{}, &NotFoundError{Name: name}
	}
	file, err := parseFile(response.Files[0].Filename, response.Files[0].Size,
		response.Files[0].Created, response.Files[0].LastModified)
	if err != nil {
		return File{}, fmt.Errorf("look up %s: %w", name, err)
	}
	return file, nil
}

// Download resolves a fresh provider-issued URL for one file and fetches its
// bytes, which must fit the client's size bound. The key is not offered to
// the download URL: it carries its own temporary credential. A dropped
// connection or expired link is retried, re-resolving the URL each time;
// authentication and quota refusals are passed through untouched.
func (c *Client) Download(ctx context.Context, dataset, version, name string) ([]byte, error) {
	endpoint := c.filesURL(dataset, version) + "/" + url.PathEscape(name) + "/url"
	link, err := c.resolve(ctx, endpoint, name)
	if err != nil {
		return nil, err
	}
	var wait time.Duration
	var lastErr error = fmt.Errorf("download %s: the connection kept failing", name)
	for attempt := range maxAttempts {
		if attempt > 0 {
			// A Retry-After from the content host is honoured as it is from
			// the API; its absence leaves the exponential backoff.
			if err := sleepContext(ctx, wait); err != nil {
				return nil, err
			}
			// An expired temporary credential is answered by a fresh one,
			// not by replaying the stale link.
			if link, err = c.resolve(ctx, endpoint, name); err != nil {
				return nil, err
			}
		}
		data, advice, retryable, err := fetch(ctx, c.client(), link, name, c.downloadLimit(), c.RefusedHosts, c.Deprecations)
		if err == nil {
			return data, nil
		}
		if !retryable {
			return nil, err
		}
		lastErr = err
		wait = backoffDelay(attempt)
		if advice > wait {
			// The content host's advice lifts the wait; it never shortens
			// the curve (#51).
			wait = advice
		}
	}
	return nil, lastErr
}

func (c *Client) resolve(ctx context.Context, endpoint, name string) (string, error) {
	var link struct {
		TemporaryDownloadURL string `json:"temporaryDownloadUrl"`
	}
	if err := c.apiRequest(ctx, endpoint, decodeJSON(&link)); err != nil {
		return "", fmt.Errorf("resolve the download URL of %s: %w", name, err)
	}
	if link.TemporaryDownloadURL == "" {
		return "", fmt.Errorf("the KNMI Open Data API gave no download URL for %s", name)
	}
	if err := validateDownloadURL(link.TemporaryDownloadURL); err != nil {
		return "", fmt.Errorf("the download URL for %s: %w", name, err)
	}
	return link.TemporaryDownloadURL, nil
}

// fetch asks a signed URL for its bytes. The second result is a Retry-After
// worth sleeping for before another attempt, the third says whether the
// failure could plausibly answer differently at all.
func fetch(ctx context.Context, base *http.Client, link, name string, limit int64, refused []string, deprecations *DeprecationLog) ([]byte, time.Duration, bool, error) {
	// The refusal holds for the link the provider just handed out as well,
	// not only for where a redirect would go next: refusing at the dial is
	// the point, whoever named the address.
	if parsed, err := url.Parse(link); err == nil {
		for _, host := range refused {
			if sameHost(parsed.Hostname(), host) {
				return nil, 0, false, fmt.Errorf("download %s: the signed link reaches %s, which direct mode never contacts", name, host)
			}
		}
	}
	downloads := *base
	downloads.CheckRedirect = downloadRedirect(refused)
	response, err := downloads.Do(newRequest(ctx, link, ""))
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, 0, false, ctx.Err()
		}
		return nil, 0, true, fmt.Errorf("download %s: %w: %w", name, ErrTransport, transportReason(err))
	}
	defer response.Body.Close()
	// The content host is a different machine from the API and carries the notice
	// on its own answers, so the download counts toward the same evidence.
	deprecations.Observe(response.Header.Get(DeprecationHeader), time.Now())
	switch {
	case response.StatusCode == http.StatusOK:
	case response.StatusCode == http.StatusTooManyRequests:
		// The content host says the key's quota is spent: the same kind
		// the API's own 429 is, whichever host the wait was named by, so
		// the app can wait by it (issue #18 criterion 2).
		after := retryAdvice(response)
		if after > retryGrace {
			return nil, 0, false, fmt.Errorf("download %s: %w; the provider asks to wait %v before retrying", name, &QuotaError{RetryAfter: after}, after)
		} else if after > 0 {
			return nil, after, true, fmt.Errorf("download %s: %w: retrying in %v", name, &QuotaError{RetryAfter: after}, after)
		}
		return nil, 0, true, fmt.Errorf("download %s: HTTP %d: %w", name, response.StatusCode, &QuotaError{})
	case response.StatusCode >= http.StatusInternalServerError:
		// A transient CDN fault: it can answer differently next time. A
		// long named wait, though, is the host's answer for the whole
		// round, and it travels as advice rather than as a retry this
		// process sleeps through — and a fault outlasting the retries
		// names itself as one too, so the round behind it holds back as
		// well (#51).
		if after := retryAdvice(response); after > retryGrace {
			return nil, 0, false, fmt.Errorf("download %s: HTTP %d: %w", name, response.StatusCode, &BusyError{RetryAfter: after})
		} else if after > 0 {
			return nil, after, true, fmt.Errorf("download %s: HTTP %d: %w; retrying in %v", name, response.StatusCode, &BusyError{RetryAfter: after}, after)
		}
		return nil, 0, true, fmt.Errorf("download %s: HTTP %d: %w", name, response.StatusCode, &BusyError{})
	case response.StatusCode == http.StatusForbidden:
		// An expired signature: the next resolve answers differently, so
		// an unadvised refusal is retried untyped. A named wait is
		// different company: honoured between attempts, and by the
		// fourth refusal that asks in a row the service is rationing
		// access however it dresses it — the wait travels out with the
		// error, so the round behind it does not spend the next
		// candidate inside it (#51).
		if after := retryAdvice(response); after > retryGrace {
			return nil, 0, false, fmt.Errorf("download %s: HTTP %d: %w", name, response.StatusCode, &BusyError{RetryAfter: after})
		} else if after > 0 {
			return nil, after, true, fmt.Errorf("download %s: HTTP %d: %w; retrying in %v", name, response.StatusCode, &QuotaError{RetryAfter: after}, after)
		}
		return nil, 0, true, fmt.Errorf("download %s: HTTP %d", name, response.StatusCode)
	default:
		// Only the code: the reason phrase is server-chosen text.
		return nil, 0, false, fmt.Errorf("download %s: HTTP %d", name, response.StatusCode)
	}
	if response.ContentLength > limit {
		return nil, 0, false, fmt.Errorf("download %s: the server offers %d bytes, more than the %d byte limit",
			name, response.ContentLength, limit)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, 0, false, ctx.Err()
		}
		return nil, 0, true, fmt.Errorf("download %s: %w: %w", name, ErrTransport, transportReason(err))
	}
	if int64(len(data)) > limit {
		return nil, 0, false, fmt.Errorf("download %s: the response exceeded the %d byte limit", name, limit)
	}
	return data, 0, false, nil
}

func (c *Client) downloadLimit() int64 {
	if c.MaxDownloadBytes > 0 {
		return c.MaxDownloadBytes
	}
	return maxDownloadBytes
}

func (c *Client) filesURL(dataset, version string) string {
	return c.BaseURL + "/open-data/v1/datasets/" + url.PathEscape(dataset) +
		"/versions/" + url.PathEscape(version) + "/files"
}

func (c *Client) client() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 2 * time.Minute}
}

func (c *Client) getJSON(ctx context.Context, endpoint string, out any) error {
	return c.apiRequest(ctx, endpoint, decodeJSON(out))
}

// decodeJSON answers a 200 by unmarshalling its bounded body.
func decodeJSON(out any) func(*http.Response) error {
	return func(response *http.Response) error {
		raw, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
		if err != nil {
			return fmt.Errorf("%w: %w", ErrTransport, transportReason(err))
		}
		if int64(len(raw)) > maxResponseBytes {
			return errors.New("the response exceeded the 1 MiB response limit")
		}
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("the response is not valid JSON: %v", err)
		}
		return nil
	}
}

// apiRequest asks the API one question and hands a 200 body to handle.
// Transient failures — transport trouble, 429, 5xx — are retried within the
// bound above; a malformed body, a refused key, and an unknown name are
// final answers, repeated only by a caller who insists.
func (c *Client) apiRequest(ctx context.Context, endpoint string, handle func(*http.Response) error) error {
	apiHost, insecure := endpointPolicy(endpoint)
	base := c.client()
	// The key rides along to wherever a redirect points, so an
	// authenticated request never leaves the API host — and never leaves
	// it over plaintext (DESIGN.md 4.3). The guard wraps whatever the
	// injected client already had rather than being replaced by it.
	guarded := *base
	inner := base.CheckRedirect
	guarded.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if err := stayOnAPIHost(apiHost, insecure)(request, via); err != nil {
			return err
		}
		if inner != nil {
			return inner(request, via)
		}
		return nil
	}
	client := &guarded
	var lastErr error = errors.New("the KNMI Open Data API did not answer")
	var wait time.Duration
	for attempt := range maxAttempts {
		if attempt > 0 {
			if err := sleepContext(ctx, wait); err != nil {
				return err
			}
		}
		response, err := client.Do(newRequest(ctx, endpoint, c.APIKey))
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return ctx.Err()
			}
			lastErr = fmt.Errorf("%w: %w", ErrTransport, transportReason(err))
			wait = backoffDelay(attempt)
			continue
		}
		// Every answer is read for the notice, whatever it says about the
		// request: a retired product still answers a listing with its files, and
		// a notice travels with the answer rather than with the outcome.
		c.Deprecations.Observe(response.Header.Get(DeprecationHeader), time.Now())
		switch {
		case response.StatusCode == http.StatusOK:
			err := handle(response)
			response.Body.Close()
			return err
		case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
			response.Body.Close()
			return &AuthError{Status: response.StatusCode}
		case response.StatusCode == http.StatusTooManyRequests:
			after := retryAdvice(response)
			response.Body.Close()
			if after > retryGrace {
				return &QuotaError{RetryAfter: after}
			}
			lastErr = &QuotaError{RetryAfter: after}
			wait = backoffDelay(attempt)
			if after > wait {
				// Advice raises the floor of the next attempt; the curve
				// itself is never skipped (#51).
				wait = after
			}
			continue
		case response.StatusCode >= http.StatusInternalServerError:
			response.Body.Close()
			// The key did nothing wrong; the server is failing. A named
			// wait is honoured as advice above the curve, and exhausting
			// the retries reports a BusyError so a loop can space its
			// whole next round, not just its next request (#51).
			wait = backoffDelay(attempt)
			lastErr = &BusyError{}
			if after := retryAdvice(response); after > 0 {
				if after > retryGrace {
					return &BusyError{RetryAfter: after}
				}
				lastErr = &BusyError{RetryAfter: after}
				if after > wait {
					wait = after
				}
			}
			continue
		default:
			response.Body.Close()
			// Only the code: the reason phrase is server-chosen text.
			return fmt.Errorf("the KNMI Open Data API answered HTTP %d", response.StatusCode)
		}
	}
	return lastErr
}

// retryAdvice reads a Retry-After header, in seconds or as an HTTP date.
func retryAdvice(response *http.Response) time.Duration {
	seconds, err := strconv.Atoi(response.Header.Get("Retry-After"))
	if err == nil {
		if seconds < 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(response.Header.Get("Retry-After")); err == nil {
		if until := time.Until(at); until > 0 {
			return until
		}
	}
	return 0
}

// sleepContext waits out a retry delay unless the command is cancelled.
func sleepContext(ctx context.Context, wait time.Duration) error {
	if wait <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// UserAgent identifies this client to the platform. KNMI's fair-use policy asks
// every client to send a descriptive User-Agent naming the application and a way
// to reach whoever wrote it
// (https://developer.dataplatform.knmi.nl/fair-use); the project repository is
// that way, and stays true longer than any one person's address would. The
// version stamp lets a support conversation name the build that knocked, and an
// unstamped development build says so honestly.
func UserAgent() string {
	stamp := version.Version
	if stamp == "" {
		stamp = "dev"
	}
	return "RainVector/" + stamp + " (+https://github.com/Jasper-Ben/RainVector)"
}

func newRequest(ctx context.Context, endpoint, key string) *http.Request {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		// Every endpoint here is built by this package from URL pieces.
		panic("opendata: refused to build a request for " + endpoint + ": " + err.Error())
	}
	request.Header.Set("User-Agent", UserAgent())
	if key != "" {
		request.Header.Set("Authorization", key)
	}
	return request
}

func parseFile(name string, size int64, created, modified string) (File, error) {
	if name == "" {
		return File{}, errors.New("a file record carries no name")
	}
	createdTime, err := time.Parse(time.RFC3339, created)
	if err != nil {
		return File{}, fmt.Errorf("file %s declares an unreadable creation time", show(name))
	}
	modifiedTime, err := time.Parse(time.RFC3339, modified)
	if err != nil {
		return File{}, fmt.Errorf("file %s declares an unreadable modification time", show(name))
	}
	return File{Name: name, Size: size, Created: createdTime, LastModified: modifiedTime}, nil
}

// show quotes a provider-supplied string for a diagnostic: the value is a
// file name the caller must be able to recognise, so it is bounded and
// escaped — but no other network-supplied text is repeated at all
// (DESIGN.md 4.3 keeps diagnostics free of whatever a response carries).
func show(value string) string {
	const limit = 64
	if len(value) > limit {
		value = value[:limit] + "…"
	}
	return strconv.Quote(value)
}

// endpointPolicy reports the host an authenticated request must stay on, and
// whether http:// is tolerated for it. Plaintext is tolerated only on
// loopback, where the fake provider of the tests lives; the real endpoint is
// reachable over HTTPS only.
func endpointPolicy(endpoint string) (host string, insecureLocal bool) {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", false
	}
	switch parsed.Scheme {
	case "https":
		return parsed.Host, false
	case "http":
		return parsed.Host, isLoopback(parsed.Hostname())
	default:
		return "", false
	}
}

// isLoopback trusts loopback ADDRESS literals only: names — "localhost"
// included — are whatever some /etc/hosts file says they are, and a prefix
// test would let "127.example.com" through.
func isLoopback(host string) bool {
	// Literals only, root dot included not even tolerated as a spelling:
	// what the transport dials is this string, and an address that needs
	// a lookup first is not a literal whatever it resolves to.
	address, err := netip.ParseAddr(host)
	return err == nil && address.IsLoopback()
}

// validateDownloadURL accepts only an HTTPS URL without embedded credentials,
// so a signed link cannot be replayed over plaintext or with a key in its
// authority. Loopback HTTP is accepted for the same test seam as the API URL.
func validateDownloadURL(raw string) error {
	// A url.Parse error quotes the whole URL it was given, temporary
	// credential query included, so the reason is not repeated here.
	parsed, err := url.Parse(raw)
	if err != nil {
		return errors.New("cannot be parsed as a URL")
	}
	if parsed.User != nil {
		return errors.New("the URL embeds credentials")
	}
	if parsed.Host == "" {
		return errors.New("the URL has no host")
	}
	switch parsed.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopback(parsed.Hostname()) {
			return nil
		}
		return fmt.Errorf("scheme %q to %s is plaintext", parsed.Scheme, parsed.Hostname())
	default:
		return fmt.Errorf("scheme %q is not https", parsed.Scheme)
	}
}

// stayOnAPIHost keeps an authenticated request on one host, because the API
// key rides along to whatever a redirect points at. The host is named in the
// refusal without anything the URL carried beyond it.
func stayOnAPIHost(host string, insecureLocal bool) func(*http.Request, []*http.Request) error {
	return func(request *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if request.URL.User != nil {
			return errors.New("a redirect offered credentials in its URL")
		}
		request.Header.Set("Referer", "")
		if request.URL.Host != host {
			return fmt.Errorf("redirected to %s, which would receive the API key", request.URL.Hostname())
		}
		if request.URL.Scheme == "https" {
			return nil
		}
		if request.URL.Scheme == "http" && insecureLocal {
			return nil
		}
		return fmt.Errorf("redirected to %s over plaintext", request.URL.Hostname())
	}
}

// downloadRedirect guards the fetch of a signed link: the provider may hand
// the download to another host over HTTPS, but never over plaintext, where
// its temporary credential would be visible, and never onto a host the
// caller refused — which is where direct mode keeps its RainVector services
// out of reach of any handoff (issue #18 criterion 3). Loopback HTTP is
// tolerated for the fake provider's benefit. Go sets Referer to the URL
// redirected *from* — the signed URL, credential query included — before
// this callback runs, so the header is emptied on the way out.
func downloadRedirect(refused []string) func(*http.Request, []*http.Request) error {
	return func(request *http.Request, via []*http.Request) error {
		if err := stayOnHTTPS(request, via); err != nil {
			return err
		}
		for _, host := range refused {
			if sameHost(request.URL.Hostname(), host) {
				return fmt.Errorf("a download redirect reaches %s, which direct mode never contacts", host)
			}
		}
		return nil
	}
}

// sameHost compares a URL's host with a refused-host entry, which the app
// may state with or without a port: a service refused by name is refused
// however it is addressed.
func sameHost(urlHost, refused string) bool {
	if host, _, err := net.SplitHostPort(refused); err == nil {
		refused = host
	}
	// A root-dot name is the same host spelled formally; EqualFold alone
	// would let that spelling walk past a refusal.
	return strings.EqualFold(strings.TrimSuffix(urlHost, "."), strings.TrimSuffix(refused, "."))
}

// stayOnHTTPS is the host and plaintext half of that rule.
func stayOnHTTPS(request *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if request.URL.User != nil {
		return errors.New("a redirect offered credentials in its URL")
	}
	request.Header.Set("Referer", "")
	if request.URL.Scheme == "https" {
		return nil
	}
	if request.URL.Scheme == "http" {
		host := request.URL.Hostname()
		if isLoopback(host) {
			return nil
		}
	}
	return fmt.Errorf("redirected to %s over plaintext", request.URL.Hostname())
}

// transportReason describes a failed request without repeating the URL it was
// made for, which Go quotes into the error message — and which for a download
// carries a temporary credential in its query string. The URL lives in the
// url.Error wrapper, so the reason is whatever that wrapper carries inside:
// one less place where a URL can escape by way of string surgery.
func transportReason(err error) error {
	var request *url.Error
	if errors.As(err, &request) {
		err = request.Unwrap()
	}
	return err
}
