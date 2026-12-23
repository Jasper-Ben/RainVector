// SPDX-License-Identifier: MIT

// Command rvtestprovider is the controlled KNMI of the deployment smoke
// checks: it answers exactly the surface internal/provider/knmi/opendata
// speaks, over the committed fixtures in testdata/knmi and the revision
// records published beside them, and it changes what it serves only when a
// smoke check tells it to. It is a test double, not a product command: it
// holds no real credential, reaches no real provider, and refuses to serve a
// pair it cannot prove with a committed record — a provider that invented its
// own provenance would certify a smoke check that real ingestion would fail.
//
// It exists because the deployment checks of ADR 0003 and the spec's testing
// decisions say the Compose path must be exercised with a controlled provider
// and no real credentials: ingestion must run for real, through a network
// namespace and a store lease, against something that answers like KNMI.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alecthomas/kong"
)

// The datasets a KNMI radar_forecast snapshot is proven by, spelled as
// ingestion asks for them.
const (
	forecastDataset     = "radar_forecast"
	forecastVersion     = "2.0"
	accumulationDataset = "nl_rdr_data_rtcor_5m"
	accumulationVersion = "1.0"
)

// maxRecordsFile bounds the committed revision records.
const maxRecordsFile = 1 << 20

// serveCmd is the whole program: one provider, listening until told to stop.
//
// A deployment may bind an interface — a smoke container binds 0.0.0.0 and
// shares its namespace with the ingest loop — but only loopback peers are
// answered about weather: the listings, the resolved URLs and the bytes all
// refuse anyone else. A provider whose listing answered a stranger would be
// a door with a paper lock, because the key it checks is a fiction. The
// control and status endpoints answer anyone who reaches the socket: they
// are the smoke script's leash, and confining them to it is the deployment's
// job, which is why this command belongs to a smoke overlay and to no
// operator's file.
type serveCmd struct {
	Listen   string   `default:"127.0.0.1:8071" help:"Address to listen on; any address may bind, because the answer to a stranger is a refusal."`
	Fixtures string   `type:"existingdir" default:"testdata/knmi" help:"Directory of the committed KNMI fixtures and their revision records."`
	Key      string   `default:"fake-open-data-key" help:"The API key the provider accepts. Always a fiction: this command ships no real credential."`
	Pairs    []string `name:"pair" default:"202602150000" help:"Fixture pairs (the YYYYMMDDHHMM stamp of a forecast and its accumulation) the listing holds at start."`
}

func (cmd *serveCmd) Run() error {
	provider := &providerState{key: cmd.Key, fixture: cmd.Fixtures, files: map[string]*listedFile{}}
	if err := provider.publishPairs(cmd.Pairs...); err != nil {
		return err
	}
	server := &http.Server{
		Addr:              cmd.Listen,
		Handler:           provider.handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	errs := make(chan error, 1)
	go func() { errs <- server.ListenAndServe() }()
	fmt.Printf("test provider serving pairs %s for %s on %s\n",
		strings.Join(provider.published(), ", "), cmd.Fixtures, cmd.Listen)
	select {
	case err := <-errs:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}

// listedFile is one fixture file with the record its dataset listing must
// answer with.
type listedFile struct {
	name         string
	dataset      string
	version      string
	body         []byte
	created      time.Time
	lastModified time.Time
}

// providerState is the listing, the outage switch, and the pair registry.
type providerState struct {
	key     string
	fixture string

	mu            sync.Mutex
	files         map[string]*listedFile // dataset/version/name
	publishedList []string
	outage        string // body an outage answers with, empty when healed
}

// publishPairs admits fixture pairs to the listing. Both files of a pair must
// exist and both must have a committed provider record: those records are the
// provenance ingestion verifies against, and a listing without one could only
// be a fiction.
func (p *providerState) publishPairs(stamps ...string) error {
	records, err := p.records()
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, stamp := range stamps {
		if !pairStamp(stamp) {
			return fmt.Errorf("%s is not a fixture pair stamp (YYYYMMDDHHMM)", stamp)
		}
		for _, file := range []fixtureFile{
			{"RAD_NL25_RAC_FM_" + stamp + ".h5", forecastDataset, forecastVersion},
			{"RAD_NL25_RAC_RT_" + stamp + ".h5", accumulationDataset, accumulationVersion},
		} {
			key := file.dataset + "/" + file.version + "/" + file.name
			if _, done := p.files[key]; done {
				continue
			}
			record, known := records[file.name]
			if !known {
				return fmt.Errorf("the committed records name no file %s: refusing to publish pair %s with invented provenance", file.name, stamp)
			}
			body, err := os.ReadFile(filepath.Join(p.fixture, file.name))
			if err != nil {
				return fmt.Errorf("fixture pair %s: %w", stamp, err)
			}
			if int64(len(body)) != record.Size {
				return fmt.Errorf("fixture %s holds %d bytes, the committed record declares %d", file.name, len(body), record.Size)
			}
			p.files[key] = &listedFile{
				name: file.name, dataset: file.dataset, version: file.version,
				body: body, created: record.Created, lastModified: record.LastModified,
			}
		}
		p.publishedList = append(p.publishedList, stamp)
	}
	return nil
}

// fixtureFile names one committed file and the dataset version it belongs to.
type fixtureFile struct {
	name    string
	dataset string
	version string
}

func pairStamp(stamp string) bool {
	if len(stamp) != 12 {
		return false
	}
	for _, c := range stamp {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// record is what the committed records say about one file: the identity a
// listing must agree on, named once so its schema changes in one place.
type record struct {
	Size         int64     `json:"size"`
	Created      time.Time `json:"created"`
	LastModified time.Time `json:"lastModified"`
}

// records reads the committed provider records beside the fixtures.
func (p *providerState) records() (map[string]record, error) {
	raw, err := os.ReadFile(filepath.Join(p.fixture, "domain-mask-revisions.json"))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxRecordsFile {
		return nil, errors.New("the committed records file is past any records file")
	}
	var records map[string]record
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil, fmt.Errorf("read the committed records: %w", err)
	}
	return records, nil
}

func (p *providerState) published() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.publishedList...)
}

func (p *providerState) handler() http.Handler {
	serve := http.NewServeMux()
	serve.HandleFunc("/control/outage", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST the outage on", http.StatusMethodNotAllowed)
			return
		}
		// FormValue, so a curl --data-urlencode body and a plain query
		// parameter both reach the same switch.
		p.mu.Lock()
		p.outage = r.FormValue("body")
		if p.outage == "" {
			p.outage = `{"message":"test outage"}`
		}
		p.mu.Unlock()
	})
	serve.HandleFunc("/control/heal", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST the healing on", http.StatusMethodNotAllowed)
			return
		}
		p.mu.Lock()
		p.outage = ""
		p.mu.Unlock()
	})
	serve.HandleFunc("/control/publish", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST the pair on", http.StatusMethodNotAllowed)
			return
		}
		if err := p.publishPairs(r.URL.Query().Get("pair")); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	})
	serve.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		outage := p.outage != ""
		p.mu.Unlock()
		response := struct {
			Published []string `json:"published"`
			Outage    bool     `json:"outage"`
		}{Published: p.published(), Outage: outage}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
	})
	serve.HandleFunc("/signed/", func(w http.ResponseWriter, r *http.Request) {
		if !loopbackPeer(r) {
			http.Error(w, "the test provider's bytes answer loopback peers only", http.StatusForbidden)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/signed/")
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, file := range p.files {
			if file.name == name {
				w.Header().Set("Content-Type", "application/x-hdf5")
				w.Write(file.body)
				return
			}
		}
		http.NotFound(w, r)
	})
	serve.HandleFunc("/open-data/v1/", p.api)
	serve.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	})
	return serve
}

// api answers the Open Data endpoints — the listings and the URL resolution —
// after the key check and the outage switch, in that order: the outage of a
// real provider fails authenticated calls too, and a listing that answered
// around its own 503 would test the wrong recovery.
func (p *providerState) api(w http.ResponseWriter, r *http.Request) {
	if !loopbackPeer(r) {
		http.Error(w, "the test provider's listings answer loopback peers only", http.StatusForbidden)
		return
	}
	if r.Header.Get("Authorization") != p.key {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	p.mu.Lock()
	outage := p.outage
	p.mu.Unlock()
	if outage != "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, outage)
		return
	}
	host := "http://" + r.Host
	switch {
	case strings.HasSuffix(r.URL.Path, "/url"):
		name := strings.TrimSuffix(strings.TrimSuffix(r.URL.Path, "/url"), "/")
		name = name[strings.LastIndex(name, "/")+1:]
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, file := range p.files {
			if file.name == name {
				fmt.Fprintf(w, `{"contentType":"application/x-hdf5","size":"%d","temporaryDownloadUrl":"%s/signed/%s?signature=knmi-test-token"}`,
					len(file.body), host, name)
				return
			}
		}
		http.NotFound(w, r)
	case strings.HasSuffix(r.URL.Path, "/files"):
		path := strings.TrimPrefix(r.URL.Path, "/open-data/v1/datasets/")
		cut := strings.Index(path, "/versions/")
		if cut < 0 {
			http.NotFound(w, r)
			return
		}
		dataset, rest := path[:cut], path[cut+len("/versions/"):]
		version := strings.TrimSuffix(rest, "/files")
		query := r.URL.Query()
		p.mu.Lock()
		defer p.mu.Unlock()
		var kept []*listedFile
		for _, file := range p.files {
			if file.dataset != dataset || file.version != version {
				continue
			}
			if begin := query.Get("begin"); begin != "" && file.name < begin {
				continue
			}
			if end := query.Get("end"); end != "" && file.name > end {
				continue
			}
			kept = append(kept, file)
		}
		descending := query.Get("sorting") == "desc"
		for i := range kept {
			for j := i + 1; j < len(kept); j++ {
				if (kept[i].name < kept[j].name) == descending {
					kept[i], kept[j] = kept[j], kept[i]
				}
			}
		}
		if limit := query.Get("maxKeys"); limit != "" {
			if max, err := strconv.Atoi(limit); err == nil && max >= 0 && len(kept) > max {
				kept = kept[:max]
			}
		}
		parts := make([]string, 0, len(kept))
		for _, file := range kept {
			parts = append(parts, fmt.Sprintf(`{"filename":%q,"size":%d,"created":%q,"lastModified":%q}`,
				file.name, len(file.body),
				file.created.Format(time.RFC3339), file.lastModified.Format(time.RFC3339)))
		}
		w.Write([]byte(`{"isTruncated":false,"resultCount":` + fmt.Sprint(len(kept)) +
			`,"maxResults":` + fmt.Sprint(len(kept)) + `,"startAfterFilename":"","nextPageToken":"","files":[` +
			strings.Join(parts, ",") + `]}`))
	default:
		http.NotFound(w, r)
	}
}

// loopbackPeer reports whether the request arrived over this machine's own
// address — the only peer a provider with a fictional key may answer about
// weather.
func loopbackPeer(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func main() {
	var cli struct {
		Serve serveCmd `cmd:"" default:"withargs" help:"Answer the KNMI Open Data surface over the committed fixtures."`
	}
	context := kong.Parse(&cli,
		kong.Name("rvtestprovider"),
		kong.Description("A controlled KNMI Open Data provider for the deployment smoke checks."),
		kong.UsageOnError(),
	)
	if err := context.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "rvtestprovider:", err)
		os.Exit(1)
	}
}
