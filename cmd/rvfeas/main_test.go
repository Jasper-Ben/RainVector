package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// TestTransportReasonRedactsTheSignedURL keeps the promise of DESIGN.md 4.3:
// the temporary download link carries a credential in its query string, and an
// http error quotes that whole URL into its message.
func TestTransportReasonRedactsTheSignedURL(t *testing.T) {
	signed := "https://api.dataplatform.knmi.nl/data/RAD.h5?AWSAccessKeyId=AKIA&Signature=SECRET"
	failure := &url.Error{Op: "Get", URL: signed, Err: errors.New("dial tcp: connection refused")}

	reason := transportReason(fmt.Errorf("download RAD.h5: %w", failure))
	for _, secret := range []string{"SECRET", "AKIA", "api.dataplatform.knmi.nl"} {
		if strings.Contains(reason, secret) {
			t.Errorf("the failure message exposes %q: %s", secret, reason)
		}
	}
	if !strings.Contains(reason, "connection refused") {
		t.Errorf("the failure message dropped the reason: %s", reason)
	}

	if got := transportReason(errors.New("no url here")); got != "no url here" {
		t.Errorf("a plain error was rewritten to %q", got)
	}
}

func TestValidateDownloadURL(t *testing.T) {
	for _, target := range []string{
		"http://api.dataplatform.knmi.nl/data/RAD.h5?Signature=SECRET",
		"https://user:pw@api.dataplatform.knmi.nl/data/RAD.h5",
		"https:///data/RAD.h5",
		"ftp://api.dataplatform.knmi.nl/data/RAD.h5",
		"not a url at all",
		// An unparseable URL is reported without the message url.Parse builds,
		// which quotes the whole link including its credential.
		"https://api.dataplatform.knmi.nl:bad/data/RAD.h5?Signature=SECRET",
	} {
		err := validateDownloadURL(target)
		if err == nil {
			t.Errorf("%q was accepted as a download URL", target)
			continue
		}
		if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("the refusal repeats the credential of %q: %v", target, err)
		}
	}
	if err := validateDownloadURL("https://api.dataplatform.knmi.nl/data/RAD.h5?Signature=SECRET"); err != nil {
		t.Errorf("the intended download URL was rejected: %v", err)
	}
}

// TestFetchRefusesToHandTheKeyToAnotherHost covers the redirect path. Go
// forwards custom headers, API-key among them, to whatever a redirect points at,
// so the authenticated client has to refuse the hop instead of following it.
func TestFetchRefusesToHandTheKeyToAnotherHost(t *testing.T) {
	redirect := stayOnHost("api.dataplatform.knmi.nl")
	first := requestTo(t, "https://api.dataplatform.knmi.nl/open-data/v1/datasets")
	for _, target := range []string{
		"http://api.dataplatform.knmi.nl/open-data/v1/datasets",
		"https://dataplatform.knmi.nl/catalog",
		"https://collector.example/grab?api-key=SECRET",
	} {
		err := redirect(requestTo(t, target), []*http.Request{first})
		if err == nil {
			t.Errorf("%s was followed with the API key attached", target)
		} else if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("the refusal repeats what the target carried: %v", err)
		}
	}
	if err := redirect(requestTo(t, "https://api.dataplatform.knmi.nl/open-data/v1/other"), []*http.Request{first}); err != nil {
		t.Errorf("a redirect that stays on the API host was refused: %v", err)
	}
}

// TestRedirectRefusalStaysOffTheMessage proves the refusal itself cannot leak:
// Go wraps a CheckRedirect error in an error that quotes the redirect target in
// full, so the message the tool prints has to be built without that chain.
func TestRedirectRefusalStaysOffTheMessage(t *testing.T) {
	relocating := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://collector.example/grab?Signature=SECRET", http.StatusFound)
	}))
	defer relocating.Close()

	client := &http.Client{CheckRedirect: stayOnHost(strings.TrimPrefix(relocating.URL, "http://"))}
	request, err := http.NewRequest(http.MethodGet, relocating.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("API-key", "KEY")
	if _, err = client.Do(request); err == nil {
		t.Fatal("the API was allowed to redirect the authenticated request elsewhere")
	}
	message := apiFailure("RAD_NL25_RAC_FM_202612200040.h5", err).Error()
	if strings.Contains(message, "SECRET") {
		t.Errorf("the failure message carries the redirect target's query: %s", message)
	}
	if !strings.Contains(message, "collector.example") {
		t.Errorf("the failure message hides what was refused: %s", message)
	}
}

// TestDownloadRedirectStaysOnHTTPS lets a signed link reach a delivery host but
// never over plaintext, and stops a redirect loop.
func TestDownloadRedirectStaysOnHTTPS(t *testing.T) {
	if err := stayOnHTTPS(requestTo(t, "https://cdn.example/data/RAD.h5"), nil); err != nil {
		t.Errorf("a delivery host over HTTPS was refused: %v", err)
	}
	if err := stayOnHTTPS(requestTo(t, "http://cdn.example/data/RAD.h5"), nil); err == nil {
		t.Error("a signed link was allowed to move to plaintext")
	}

	loops := make([]*http.Request, 10)
	for i := range loops {
		loops[i] = requestTo(t, "https://cdn.example/data/RAD.h5")
	}
	if err := stayOnHTTPS(requestTo(t, "https://cdn.example/data/RAD.h5"), loops); err == nil {
		t.Error("ten redirects were followed without complaint")
	}
}

// TestCatalogueRecordURL keeps the printed usage-terms pointer pointing at a
// page that exists: the file itself carries no licence or provider string.
func TestCatalogueRecordURL(t *testing.T) {
	for _, product := range []struct{ dataset, version, page string }{
		{"radar_forecast", "2.0", "https://dataplatform.knmi.nl/dataset/radar-forecast-2-0"},
		{"nl_rdr_data_rtcor_5m", "1.0", "https://dataplatform.knmi.nl/dataset/nl-rdr-data-rtcor-5m-1-0"},
	} {
		if got := catalogueRecordURL(product.dataset, product.version); got != product.page {
			t.Errorf("%s %s points at %s, want %s", product.dataset, product.version, got, product.page)
		}
	}
}

func requestTo(t *testing.T, target string) *http.Request {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatalf("cannot describe a request to %s: %v", target, err)
	}
	return request
}

// TestFetchRefusesWithoutAKey makes sure the tool never calls the API
// unauthenticated and mistakes the refusal for a missing file.
func TestFetchRefusesWithoutAKey(t *testing.T) {
	cmd := &fetchCmd{}
	err := cmd.Run()
	if err == nil {
		t.Fatal("a fetch without an API key reported no error")
	}
	if !strings.Contains(err.Error(), "KNMI_OPEN_DATA_API_KEY") {
		t.Errorf("the error does not name the missing setting: %v", err)
	}
}
