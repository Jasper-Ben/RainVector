// SPDX-License-Identifier: MIT

package opendata_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
)

// TestClientListsLooksUpAndDownloads is the contract skeleton: the client
// lists a dataset newest-first within a name prefix, looks one file up by
// exact name, and fetches its bytes through a provider-issued URL. The API
// key rides on API requests only: the signed download URL carries its own
// temporary credential, and a second key on that request is a bug DESIGN.md
// 4.3 calls out explicitly.
func TestClientListsLooksUpAndDownloads(t *testing.T) {
	const key = "knmi-test-key-42"
	body := bytes.Repeat([]byte("hdf5"), 103)
	apiRequests := 0
	downloadAuthorizations := []string(nil)
	var apiQueries []string
	userAgents := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userAgents[r.Header.Get("User-Agent")]++
		switch {
		case strings.HasSuffix(r.URL.Path, "/url"):
			if got := r.Header.Get("Authorization"); got != key {
				t.Errorf("url request Authorization = %q, want the key", got)
			}
			json := fmt.Sprintf(`{"contentType":"application/x-hdf5","size":"%d","temporaryDownloadUrl":"http://%s/signed/file.h5"}`,
				len(body), r.Host)
			w.Write([]byte(json))
		case r.URL.Path == "/signed/file.h5":
			downloadAuthorizations = append(downloadAuthorizations, r.Header.Get("Authorization"))
			w.Write(body)
		case strings.HasSuffix(r.URL.Path, "/files"):
			apiRequests++
			if got := r.Header.Get("Authorization"); got != key {
				t.Errorf("list request Authorization = %q, want the key", got)
			}
			apiQueries = append(apiQueries, r.URL.RawQuery)
			w.Write([]byte(listAll(t, r)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := &opendata.Client{BaseURL: srv.URL, APIKey: key, HTTPClient: srv.Client()}
	ctx := context.Background()

	files, err := client.ListNewest(ctx, "radar_forecast", "2.0", "RAD_NL25_RAC_FM_", 1000)
	if err != nil {
		t.Fatalf("ListNewest: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("got %d files, want 2", len(files))
	}
	want := opendata.File{
		Name:         "RAD_NL25_RAC_FM_202612130600.h5",
		Size:         412,
		Created:      time.Date(2026, 12, 13, 6, 1, 48, 0, time.UTC),
		LastModified: time.Date(2026, 12, 13, 6, 1, 48, 0, time.UTC),
	}
	if got := files[0]; got != want {
		t.Errorf("newest file = %+v, want %+v", got, want)
	}
	if !files[0].Original() {
		t.Error("a file whose created equals its lastModified is not an original publication")
	}
	for _, query := range apiQueries {
		for _, param := range []string{"orderBy=filename", "sorting=desc", "maxKeys=1000", "begin=RAD_NL25_RAC_FM_"} {
			if !strings.Contains(query, param) {
				t.Errorf("listing query %q misses %q", query, param)
			}
		}
	}

	got, err := client.Lookup(ctx, "nl_rdr_data_rtcor_5m", "1.0", "RAD_NL25_RAC_FM_202612130555.h5")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if got.Name != "RAD_NL25_RAC_FM_202612130555.h5" {
		t.Errorf("Lookup returned %q", got.Name)
	}

	data, err := client.Download(ctx, "radar_forecast", "2.0", want.Name)
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	if !bytes.Equal(data, body) {
		t.Errorf("downloaded %d bytes, want the %d served", len(data), len(body))
	}
	if apiRequests == 0 {
		t.Error("the client never asked the API anything")
	}
	for i, authorization := range downloadAuthorizations {
		if authorization != "" {
			t.Errorf("download request %d carried Authorization %q; the key must stay on the API host", i, authorization)
		}
	}
	// Every request names the client: KNMI's fair-use policy asks for a
	// descriptive User-Agent on everything, the signed download included
	// (https://developer.dataplatform.knmi.nl/fair-use).
	if len(userAgents) != 1 {
		t.Errorf("the client sent %d distinct User-Agent headers, want one: %v", len(userAgents), userAgents)
	}
	for agent := range userAgents {
		if !strings.HasPrefix(agent, "RainVector/") || !strings.Contains(agent, "github.com/Jasper-Ben/RainVector") {
			t.Errorf("User-Agent %q does not name this application and where it lives", agent)
		}
	}
}

// TestLookupReportsTheMissingFile: a companion file the provider no longer
// keeps is a named absence, not a page of noise. The caller has to tell
// "KNMI has no such file" apart from "the API is broken".
func TestLookupReportsTheMissingFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"isTruncated":false,"resultCount":0,"maxResults":0,"startAfterFilename":"","nextPageToken":"","files":[]}`))
	}))
	defer srv.Close()
	client := &opendata.Client{BaseURL: srv.URL, APIKey: "k", HTTPClient: srv.Client()}
	_, err := client.Lookup(context.Background(), "nl_rdr_data_rtcor_5m", "1.0", "RAD_NL25_RAC_RT_202001010000.h5")
	var missing *opendata.NotFoundError
	if !errorAs(err, &missing) {
		t.Fatalf("err = %v, want a NotFoundError", err)
	}
	if !strings.Contains(err.Error(), "RAD_NL25_RAC_RT_202001010000.h5") {
		t.Errorf("the refusal does not name the file: %v", err)
	}
}

// listAll answers a listing request the way the KNMI API is documented to:
// filtered to [begin, end], sorted by filename, truncated to maxKeys.
func listAll(t *testing.T, r *http.Request) string {
	all := []opendata.File{
		{Name: "RAD_NL25_RAC_FM_202612130555.h5", Size: 410,
			Created: time.Date(2026, 12, 13, 5, 57, 2, 0, time.UTC), LastModified: time.Date(2026, 12, 13, 5, 57, 2, 0, time.UTC)},
		{Name: "RAD_NL25_RAC_FM_202612130600.h5", Size: 412,
			Created: time.Date(2026, 12, 13, 6, 1, 48, 0, time.UTC), LastModified: time.Date(2026, 12, 13, 6, 1, 48, 0, time.UTC)},
	}
	query := r.URL.Query()
	desc := query.Get("sorting") == "desc"
	var kept []opendata.File
	for _, file := range all {
		if begin := query.Get("begin"); begin != "" && file.Name < begin {
			continue
		}
		if end := query.Get("end"); end != "" && file.Name > end {
			continue
		}
		kept = append(kept, file)
	}
	for i := range kept {
		for j := i + 1; j < len(kept); j++ {
			if (kept[i].Name < kept[j].Name) == desc {
				kept[i], kept[j] = kept[j], kept[i]
			}
		}
	}
	if max, err := strconv.Atoi(query.Get("maxKeys")); err == nil && len(kept) > max {
		kept = kept[:max]
	}
	return listingResponse(t, kept...)
}

// errorAs keeps the test free of errors.As's reflection while checking the
// classification the caller branches on.
func errorAs(err error, target **opendata.NotFoundError) bool {
	for err != nil {
		if typed, ok := err.(*opendata.NotFoundError); ok {
			*target = typed
			return true
		}
		unwrapped, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = unwrapped.Unwrap()
	}
	return false
}

// listingResponse renders a fake file listing so tests state records as data.
func listingResponse(t *testing.T, files ...opendata.File) string {
	t.Helper()
	type entry struct {
		Filename     string `json:"filename"`
		Size         int64  `json:"size"`
		Created      string `json:"created"`
		LastModified string `json:"lastModified"`
	}
	response := struct {
		IsTruncated        bool    `json:"isTruncated"`
		Files              []entry `json:"files"`
		ResultCount        int     `json:"resultCount"`
		MaxResults         int     `json:"maxResults"`
		StartAfterFilename string  `json:"startAfterFilename"`
		NextPageToken      string  `json:"nextPageToken"`
	}{Files: []entry{}}
	for _, file := range files {
		response.Files = append(response.Files, entry{
			Filename: file.Name, Size: file.Size,
			Created:      file.Created.Format(time.RFC3339),
			LastModified: file.LastModified.Format(time.RFC3339),
		})
	}
	response.ResultCount = len(response.Files)
	raw, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
