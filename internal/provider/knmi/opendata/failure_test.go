// SPDX-License-Identifier: MIT

package opendata_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
)

// TestInvalidCredentialsFailImmediatelyWithoutRetry: a refused key is not a
// transient condition. Hammering the endpoint with a key it has just refused
// is how quotas get revoked, so the client must say "the key is refused"
// once, in terms the user can act on, and stop.
func TestInvalidCredentialsFailImmediatelyWithoutRetry(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		var requests int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&requests, 1)
			w.WriteHeader(status)
		}))
		client := &opendata.Client{BaseURL: srv.URL, APIKey: "expired-key", HTTPClient: srv.Client()}
		_, err := client.Lookup(context.Background(), "radar_forecast", "2.0", "x.h5")
		srv.Close()
		if err == nil {
			t.Fatalf("HTTP %d was accepted", status)
		}
		var refused *opendata.AuthError
		if !errors.As(err, &refused) {
			t.Errorf("HTTP %d: err = %v, want an AuthError", status, err)
		}
		if !strings.Contains(err.Error(), "key") {
			t.Errorf("HTTP %d: refusal %q does not name the key as the suspect", status, err)
		}
		if got := atomic.LoadInt32(&requests); got != 1 {
			t.Errorf("HTTP %d: %d requests, want the refusal heard once", status, got)
		}
	}
}

// TestQuotaRespectsRetryAfterAdvice: KNMI fair use asks callers to back off
// on HTTP 429. A short Retry-After is honoured by waiting exactly it and
// retrying within the attempt bound; a long one is turned into advice
// ("come back in an hour") instead of the process parking itself for an
// hour or hammering past the quota.
func TestQuotaRespectsRetryAfterAdvice(t *testing.T) {
	t.Run("short wait then succeed", func(t *testing.T) {
		var requests int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if atomic.AddInt32(&requests, 1) == 1 {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Write([]byte(listingResponse(t, originalFile("a.h5", 1, time.Unix(0, 0).UTC()))))
		}))
		defer srv.Close()
		client := &opendata.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()}
		file, err := client.Lookup(context.Background(), "radar_forecast", "2.0", "a.h5")
		if err != nil {
			t.Fatalf("Lookup after a short Retry-After: %v", err)
		}
		if file.Name != "a.h5" {
			t.Errorf("got %q", file.Name)
		}
		if got := atomic.LoadInt32(&requests); got != 2 {
			t.Errorf("%d requests, want the retry after the Retry-After", got)
		}
	})

	t.Run("long wait becomes advice without further requests", func(t *testing.T) {
		var requests int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&requests, 1)
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()
		client := &opendata.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()}
		_, err := client.Lookup(context.Background(), "radar_forecast", "2.0", "a.h5")
		var quota *opendata.QuotaError
		if !errors.As(err, &quota) {
			t.Fatalf("err = %v, want a QuotaError", err)
		}
		if quota.RetryAfter < time.Minute {
			t.Errorf("RetryAfter = %v, want the hour the provider named", quota.RetryAfter)
		}
		if !strings.Contains(err.Error(), "1h0m0s") {
			t.Errorf("advice %q does not say when to return", err)
		}
		if got := atomic.LoadInt32(&requests); got != 1 {
			t.Errorf("%d requests, want the quota heard once and honoured by staying away", got)
		}
	})

	t.Run("429 without advice is retried a bounded number of times", func(t *testing.T) {
		var requests int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&requests, 1)
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()
		client := &opendata.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()}
		_, err := client.Lookup(context.Background(), "radar_forecast", "2.0", "a.h5")
		var quota *opendata.QuotaError
		if !errors.As(err, &quota) {
			t.Fatalf("err = %v, want a QuotaError", err)
		}
		if got := atomic.LoadInt32(&requests); got < 2 || got > 6 {
			t.Errorf("%d requests: retries must happen but stay bounded", got)
		}
	})

	t.Run("server failures are retried, then reported", func(t *testing.T) {
		var requests int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&requests, 1)
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer srv.Close()
		client := &opendata.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()}
		_, err := client.Lookup(context.Background(), "radar_forecast", "2.0", "a.h5")
		if err == nil {
			t.Fatal("a permanently failing server was accepted")
		}
		if got := atomic.LoadInt32(&requests); got < 2 || got > 6 {
			t.Errorf("%d requests: retries must happen but stay bounded", got)
		}
	})
}

// TestTimeoutsAreReportedWithoutRepeatingTheURL: every request is bounded by
// the client's own deadline, and the refusal to wait must not quote a URL
// into a log — for a download that URL carries a temporary credential.
func TestTimeoutsAreReportedWithoutRepeatingTheURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(2 * time.Second)
	}))
	defer srv.Close()
	httpClient := srv.Client()
	httpClient.Timeout = 25 * time.Millisecond
	client := &opendata.Client{BaseURL: srv.URL + "/open-data/slow-path", APIKey: "k", HTTPClient: httpClient}
	_, err := client.ListNewest(context.Background(), "radar_forecast", "2.0", "RAD_", 10)
	if err == nil {
		t.Fatal("the slow API was accepted")
	}
	if strings.Contains(err.Error(), "slow-path") {
		t.Errorf("the refusal quotes the request URL: %v", err)
	}
	if !strings.Contains(err.Error(), "timeout") && !strings.Contains(err.Error(), "deadline") {
		t.Errorf("err = %v, want the deadline named as the reason", err)
	}
}

// TestAPIRedirectCannotCarryTheKeyElsewhere: the API key rides the
// Authorization header, so an API redirect off the endpoint is refused
// before anything is asked of the new host — and the refusal must not quote
// the original URL, which for the key-holding client is already half a
// secret path.
func TestAPIRedirectCannotCarryTheKeyElsewhere(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the redirected request arrived at the other host with %q", r.Header.Get("Authorization"))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Redirected") != "" {
			t.Error("a redirect was followed")
		}
		w.Header().Set("Location", other.URL+"/open-data/stolen")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	client := &opendata.Client{BaseURL: srv.URL, APIKey: "secret-key-9", HTTPClient: srv.Client()}
	_, err := client.ListNewest(context.Background(), "radar_forecast", "2.0", "RAD_", 10)
	if err == nil {
		t.Fatal("a redirect off the endpoint was accepted")
	}
	for _, leak := range []string{"secret-key-9", srv.URL, "/open-data"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("the refusal leaks %q: %v", leak, err)
		}
	}
	if !strings.Contains(err.Error(), "redirect") {
		t.Errorf("err = %v, want the redirect named as the reason", err)
	}
}

// TestDownloadRedirectStaysOnHTTPS: a signed link may hand off to a content
// delivery host, but a handoff down to plaintext would expose the temporary
// credential in the clear, so it is refused without following it. A loopback
// handoff stays allowed for the fake provider's sake.
func TestDownloadRedirectStaysOnHTTPS(t *testing.T) {
	body := []byte("hdf5 bytes")
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/downgrade":
			w.Header().Set("Location", "http://knmi.example.invalid/file.h5")
			w.WriteHeader(http.StatusFound)
		case r.URL.Path == "/hop":
			w.Header().Set("Location", "/file")
			w.WriteHeader(http.StatusFound)
		case r.URL.Path == "/file":
			if got := r.Header.Get("Authorization"); got != "" {
				t.Errorf("the download carried Authorization %q", got)
			}
			w.Write(body)
		case strings.HasSuffix(r.URL.Path, "/url"):
			target := "/downgrade"
			if strings.Contains(r.URL.Path, "hop.") {
				target = "/hop"
			}
			w.Write([]byte(`{"temporaryDownloadUrl":"` + srv.URL + target + `"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client := &opendata.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()}
	if _, err := client.Download(context.Background(), "radar_forecast", "2.0", "a.h5"); err == nil {
		t.Error("a download that steps down to plaintext elsewhere was accepted")
	} else if strings.Contains(err.Error(), "temporaryDownloadUrl") {
		t.Errorf("the refusal echoes the link body: %v", err)
	}
	data, err := client.Download(context.Background(), "radar_forecast", "2.0", "hop.h5")
	if err != nil {
		t.Fatalf("a loopback handoff should serve the file: %v", err)
	}
	if !bytes.Equal(data, body) {
		t.Errorf("got %q after the hop", data)
	}
}

// TestDownloadIsBounded: an oversized response is refused — declared or
// observed — because a provider mistake must not fill the machine's disk or
// memory (DESIGN.md 4.2).
func TestDownloadIsBounded(t *testing.T) {
	t.Run("declared", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/url"):
				w.Write([]byte(`{"temporaryDownloadUrl":"http://` + r.Host + `/"}`))
			case r.URL.Path == "/":
				w.Header().Set("Content-Length", "999999")
				w.Write(bytes.Repeat([]byte("x"), 40))
			}
		}))
		defer srv.Close()
		client := &opendata.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client(), MaxDownloadBytes: 4096}
		_, err := client.Download(context.Background(), "radar_forecast", "2.0", "a.h5")
		if err == nil || !strings.Contains(err.Error(), "4096") {
			t.Fatalf("err = %v, want the limit named", err)
		}
	})
	t.Run("observed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/url"):
				w.Write([]byte(`{"temporaryDownloadUrl":"http://` + r.Host + `/"}`))
			case r.URL.Path == "/":
				w.Write(bytes.Repeat([]byte("x"), 8192))
			}
		}))
		defer srv.Close()
		client := &opendata.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client(), MaxDownloadBytes: 4096}
		_, err := client.Download(context.Background(), "radar_forecast", "2.0", "a.h5")
		if err == nil || !strings.Contains(err.Error(), "4096") {
			t.Fatalf("err = %v, want the limit named", err)
		}
	})
}

// originalFile is a file record the provider published once and never touched.
func originalFile(name string, size int64, at time.Time) opendata.File {
	return opendata.File{Name: name, Size: size, Created: at, LastModified: at}
}

// listingResponseMissingTime is a listing whose records no reader can trust.
func listingResponseMissingTime(t *testing.T, name string) string {
	t.Helper()
	return `{"isTruncated":false,"resultCount":1,"maxResults":1,"startAfterFilename":"","nextPageToken":"","files":[` +
		`{"filename":"` + name + `","size":7,"created":"","lastModified":""}]}`
}

// TestMalformedProviderAnswersRefused: a listing that is not JSON, a link
// answer without a URL, and a listing record without readable times are all
// answers to a different question, and each must be refused rather than
// decoded into a guess.
func TestMalformedProviderAnswersRefused(t *testing.T) {
	cases := []struct {
		what   string
		body   string
		needle string
		dl     bool
	}{
		{"listing", "not json at all", "JSON", false},
		{"link", `{"contentType":"application/x-hdf5"}`, "no download URL", true},
		{"record", listingResponseMissingTime(t, "a.h5"), "unreadable", false},
	}
	for _, test := range cases {
		t.Run(test.what, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(test.body))
			}))
			defer srv.Close()
			client := &opendata.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()}
			var err error
			if test.dl {
				_, err = client.Download(context.Background(), "radar_forecast", "2.0", "a.h5")
			} else {
				_, err = client.Lookup(context.Background(), "radar_forecast", "2.0", "a.h5")
			}
			if err == nil || !strings.Contains(err.Error(), test.needle) {
				t.Fatalf("err = %v, want it to name %q", err, test.needle)
			}
		})
	}
}

// TestDownloadRedirectCarriesNoCredentialReferrer: Go fills Referer with the
// URL it redirected from — a signed link, temporary credential query
// included — before any callback runs, so the redirect guard empties the
// header on the way out (DESIGN.md 4.3: redact temporary URLs).
func TestDownloadRedirectCarriesNoCredentialReferrer(t *testing.T) {
	body := []byte("hdf5 bytes")
	content := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ref := r.Header.Get("Referer"); strings.Contains(ref, "signature") {
			t.Errorf("the redirect forwarded the signed URL as Referer: %q", ref)
		}
		w.Write(body)
	}))
	defer content.Close()
	var api *httptest.Server
	api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/url"):
			w.Write([]byte(`{"temporaryDownloadUrl":"` + api.URL + `/signed/file.h5?signature=SECRET-REFERRER"}`))
		case r.URL.Path == "/signed/file.h5":
			w.Header().Set("Location", content.URL+"/file")
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	client := &opendata.Client{BaseURL: api.URL, APIKey: "k", HTTPClient: api.Client()}
	data, err := client.Download(context.Background(), "radar_forecast", "2.0", "a.h5")
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if !bytes.Equal(data, body) {
		t.Errorf("got %q, want the served bytes", data)
	}
}

// countingListener ticks the counter for every connection, so an attempt
// that dies before the first byte — a TLS handshake with no certificate to
// trust, say — still leaves evidence the guard had better have stopped.
type countingListener struct {
	net.Listener
	hits *int32
}

func (l countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		atomic.AddInt32(l.hits, 1)
	}
	return conn, err
}

// TestEndpointAllowedLocksTheKeyToKNMI: an endpoint override may name the
// KNMI API or a loopback test server, nothing else: a personal key must
// never ride to another host (DESIGN.md 4.3).
func TestEndpointAllowedLocksTheKeyToKNMI(t *testing.T) {
	for _, allowed := range []string{opendata.DefaultAPIURL, "https://" + opendata.DefaultAPIHost + "/", "http://127.0.0.1:8080", "http://[::1]:9", "http://127.0.0.2:1"} {
		if err := opendata.EndpointAllowed(allowed); err != nil {
			t.Errorf("%s refused: %v", allowed, err)
		}
	}
	// "localhost" is a name an /etc/hosts entry could hand to anyone; only
	// loopback address literals are trusted.
	for _, refused := range []string{"http://weather.example.org", "https://rainvector.example/api", "https://api.dataplatform.knmi.nl.evil.example", "http://example.org:8080", "https://user@api.dataplatform.knmi.nl", "http://localhost:9", "http://127.example.com"} {
		if err := opendata.EndpointAllowed(refused); err == nil {
			t.Errorf("%s accepted, but a personal key may never go there", refused)
		}
	}
}

// TestDownloadRedirectToRefusedHostIsNeverDialed: the app names its own
// RainVector services in RefusedHosts, and a provider-side handoff steered
// at one of them is refused at the redirect — the client never sends the
// request, so direct mode's promise of zero RainVector requests holds even
// when the content host lies (issue #18 criterion 3).
func TestDownloadRedirectToRefusedHostIsNeverDialed(t *testing.T) {
	// The refused service is a decoy that really answers, and counts: a
	// test that passed only because the open internet refused instead
	// would prove nothing.
	var hits int32
	decoyListener, listenErr := net.Listen("tcp", "[::1]:0")
	if listenErr != nil {
		t.Skip("no IPv6 loopback for the decoy:", listenErr)
	}
	decoy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	decoy.Listener.Close()
	decoy.Listener = countingListener{decoyListener, &hits} // connections count too:
	decoy.StartTLS()                                        // a TLS failure is still an attempt
	defer decoy.Close()
	var api *httptest.Server
	api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/url"):
			w.Write([]byte(`{"temporaryDownloadUrl":"` + api.URL + `/signed/a.h5?signature=x"}`))
		case r.URL.Path == "/signed/a.h5":
			w.Header().Set("Location", "https://"+decoyListener.Addr().String()+"/stolen.h5")
			w.WriteHeader(http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	// The API answers at 127.0.0.1; the decoy is handed out under its
	// other loopback name, so the signed link itself clears the refusal
	// and it is the redirect the guard must stop.
	decoyHost := decoyListener.Addr().String()
	client := &opendata.Client{BaseURL: api.URL, APIKey: "k", RefusedHosts: []string{decoyHost}}
	_, err := client.Download(context.Background(), "radar_forecast", "2.0", "a.h5")
	if err == nil {
		t.Fatal("the download followed a redirect onto a refused host")
	}
	if !strings.Contains(err.Error(), decoyHost) {
		t.Errorf("err = %v, want it to name the refused host %s", err, decoyHost)
	}
	if n := atomic.LoadInt32(&hits); n != 0 {
		t.Errorf("the refused host was dialed %d times", n)
	}
}

// TestDownloadQuotaWallIsAFailureOfKindQuota: a 429 from the content host,
// not the API, is the same quota wall — the app must be able to wait by the
// named interval whichever host stated it (issue #18 criterion 2).
func TestDownloadQuotaWallIsAFailureOfKindQuota(t *testing.T) {
	body := []byte("hdf5 bytes")
	var api *httptest.Server
	api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/url"):
			w.Write([]byte(`{"temporaryDownloadUrl":"` + api.URL + `/signed/a.h5?signature=x"}`))
		case r.URL.Path == "/signed/a.h5":
			if r.Header.Get("Authorization") != "" {
				t.Errorf("the download request carried Authorization")
			}
			w.Header().Set("Retry-After", "7200")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.Write(body)
		}
	}))
	defer api.Close()
	client := &opendata.Client{BaseURL: api.URL, APIKey: "k"}
	_, err := client.Download(context.Background(), "radar_forecast", "2.0", "a.h5")
	var quota *opendata.QuotaError
	if !errors.As(err, &quota) {
		t.Fatalf("err = %v, want it to state a quota failure", err)
	}
	if quota.RetryAfter != 2*time.Hour {
		t.Errorf("the wait is %v, want the 7200 seconds the content host named", quota.RetryAfter)
	}
}

// TestSignedLinkToRefusedHostIsNeverDialed: the refusal holds for the link
// the provider hands out, not only for a redirect's next hop, and a refused
// entry stated with a port refuses the service however it is addressed.
func TestSignedLinkToRefusedHostIsNeverDialed(t *testing.T) {
	var api *httptest.Server
	api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/url") {
			w.Write([]byte(`{"temporaryDownloadUrl":"http://127.0.0.1:1/signed/a.h5?signature=x"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer api.Close()
	client := &opendata.Client{BaseURL: api.URL, APIKey: "k", RefusedHosts: []string{"127.0.0.1:8080"}}
	_, err := client.Download(context.Background(), "radar_forecast", "2.0", "a.h5")
	if err == nil || !strings.Contains(err.Error(), "never contacts") {
		t.Fatalf("err = %v, want the refused address refused before any dial", err)
	}
}
