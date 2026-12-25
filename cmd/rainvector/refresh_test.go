// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// A KNMI Open Data fake that answers like the documented API: listings
// filtered by name range and sorted, signed download links, and byte bodies.
type knmiFake struct {
	t          *testing.T
	server     *httptest.Server
	datasets   map[string]map[string]*fakeFile // "dataset@version" → name → file
	key        string
	downloads  int32
	mutateOnce func() // runs at the first link resolution, once
}

type fakeFile struct {
	body               []byte
	created            time.Time
	lastModified       time.Time
	reportsNoCompanion bool
}

func newKNMIFake(t *testing.T, key string) *knmiFake {
	fake := &knmiFake{t: t, datasets: map[string]map[string]*fakeFile{}, key: key}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(fake.server.Close)
	return fake
}

func (fake *knmiFake) set(dataset, version, name string, file *fakeFile) {
	d := dataset + "@" + version
	if fake.datasets[d] == nil {
		fake.datasets[d] = map[string]*fakeFile{}
	}
	fake.datasets[d][name] = file
}

func (fake *knmiFake) downloadHits() int { return int(atomic.LoadInt32(&fake.downloads)) }

func (fake *knmiFake) serve(w http.ResponseWriter, r *http.Request) {
	fake.t.Helper()
	if strings.HasPrefix(r.URL.Path, "/signed/") {
		if got := r.Header.Get("Authorization"); got != "" {
			fake.t.Errorf("the download request carried Authorization %q", got)
		}
		atomic.AddInt32(&fake.downloads, 1)
		name := strings.TrimPrefix(r.URL.Path, "/signed/")
		for _, files := range fake.datasets {
			if file, ok := files[name]; ok {
				w.Write(file.body)
				return
			}
		}
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Authorization") != fake.key {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case strings.HasSuffix(r.URL.Path, "/url"):
		if fake.mutateOnce != nil {
			mutate := fake.mutateOnce
			fake.mutateOnce = nil
			mutate()
		}
		stripped := strings.TrimSuffix(r.URL.Path, "/url")
		name := stripped[strings.LastIndex(stripped, "/")+1:]
		for _, files := range fake.datasets {
			if _, ok := files[name]; ok {
				fmt.Fprintf(w, `{"contentType":"application/x-hdf5","size":"%d","temporaryDownloadUrl":"%s/signed/%s?signature=knmi-test-token"}`,
					0, fake.server.URL, name)
				return
			}
		}
		http.NotFound(w, r)
	case strings.HasSuffix(r.URL.Path, "/files"):
		path := strings.TrimPrefix(r.URL.Path, "/open-data/v1/datasets/")
		cut := strings.Index(path, "/versions/")
		dataset, version := path[:cut], path[cut+len("/versions/"):len(path)-len("/files")]
		files := fake.datasets[dataset+"@"+version]
		query := r.URL.Query()
		var kept []*namedFile
		for name, file := range files {
			if begin := query.Get("begin"); begin != "" && name < begin {
				continue
			}
			if end := query.Get("end"); end != "" && name > end {
				continue
			}
			kept = append(kept, &namedFile{name, file})
		}
		for i := range kept {
			for j := i + 1; j < len(kept); j++ {
				desc := query.Get("sorting") == "desc"
				if (kept[i].name < kept[j].name) == desc {
					kept[i], kept[j] = kept[j], kept[i]
				}
			}
		}
		if max, err := strconv.Atoi(query.Get("maxKeys")); err == nil && len(kept) > max {
			kept = kept[:max]
		}
		w.Write([]byte(`{"isTruncated":false,"resultCount":` + strconv.Itoa(len(kept)) + `,"maxResults":` + strconv.Itoa(len(kept)) + `,"startAfterFilename":"","nextPageToken":"","files":[` +
			fake.listingBody(kept) + `]}`))
	default:
		http.NotFound(w, r)
	}
}

type namedFile struct {
	name string
	file *fakeFile
}

func (fake *knmiFake) listingBody(kept []*namedFile) string {
	parts := make([]string, 0, len(kept))
	for _, entry := range kept {
		parts = append(parts, fmt.Sprintf(`{"filename":%q,"size":%d,"created":%q,"lastModified":%q}`,
			entry.name, len(entry.file.body),
			entry.file.created.Format(time.RFC3339), entry.file.lastModified.Format(time.RFC3339)))
	}
	return strings.Join(parts, ",")
}

// KNMI fixture files and the publication records that the revision-guarded
// pairing already trusts, taken from the committed provenance fixture rather
// than restated here.
func knmiFixturePair(t *testing.T) (fmName, rtName string, fmBytes, rtBytes []byte, fmCreated, fmModified, rtCreated, rtModified time.Time, fmSize, rtSize int64) {
	t.Helper()
	raw, err := os.ReadFile(testdata + "domain-mask-revisions.json")
	if err != nil {
		t.Fatal(err)
	}
	var records map[string]struct {
		Size         int64     `json:"size"`
		Created      time.Time `json:"created"`
		LastModified time.Time `json:"lastModified"`
	}
	if err := json.Unmarshal(raw, &records); err != nil {
		t.Fatal(err)
	}
	fmName, rtName = "RAD_NL25_RAC_FM_202612130600.h5", "RAD_NL25_RAC_RT_202612130600.h5"
	fmBytes, err = os.ReadFile(testdata + fmName)
	if err != nil {
		t.Fatal(err)
	}
	rtBytes, err = os.ReadFile(testdata + rtName)
	if err != nil {
		t.Fatal(err)
	}
	fm, rt := records[fmName], records[rtName]
	if fm.Size != int64(len(fmBytes)) || rt.Size != int64(len(rtBytes)) {
		t.Fatal("the revision records and the committed bytes disagree; the fixture drifted")
	}
	return fmName, rtName, fmBytes, rtBytes, fm.Created, fm.LastModified, rt.Created, rt.LastModified, fm.Size, rt.Size
}

// TestRefreshInstallsForOfflineEvaluation is the #26 ticket in one test: an
// explicit command with a personal key downloads the newest forecast and the
// accumulation that carries its domain mask, installs them normalized into a
// snapshot payload — the raw pair itself is not retained — records the
// provider's revision evidence as provenance, and the result evaluates
// offline through the ordinary trip command with no network at all
// (ADR 0005, issue #26).
func TestRefreshInstallsForOfflineEvaluation(t *testing.T) {
	const key = "secret-key-never-printed"
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	fake := newKNMIFake(t, key)
	fake.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
	fake.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()

	var stdout strings.Builder
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &stdout); err != nil {
		t.Fatalf("refresh: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{"refreshed snapshot", fmName, rtName, "reference=2026-12-13T06:00:00Z"} {
		if !strings.Contains(out, want) {
			t.Errorf("output misses %q:\n%s", want, out)
		}
	}
	for _, leak := range []string{key, "knmi-test-token"} {
		if strings.Contains(out, leak) {
			t.Errorf("output leaks %q:\n%s", leak, out)
		}
	}

	// The weather direct mode keeps is the normalized snapshot: the provider's
	// own bytes are gone from the directory, and one payload stands in their
	// place, addressed by the digest of its own bytes.
	for _, name := range []string{fmName, rtName} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("the raw pair file %s was retained (err = %v); direct mode installs snapshots", name, err)
		}
	}
	record := readDirectRecord(t, filepath.Join(dir, directStateFileName))
	if record.Snapshot.File == "" {
		t.Fatal("the install record names no snapshot payload")
	}
	rawPayload, err := os.ReadFile(filepath.Join(dir, record.Snapshot.File))
	if err != nil {
		t.Fatalf("the installed payload: %v", err)
	}
	if got := hashOf(rawPayload); got != record.Snapshot.SHA256 {
		t.Errorf("the payload on disk hashes to %s, not the recorded %s", got, record.Snapshot.SHA256)
	}
	if want := "snapshot-" + hashOf(rawPayload) + ".bin.zz"; record.Snapshot.File != want {
		t.Errorf("the payload is named %s, want it addressed by its own bytes as %s", record.Snapshot.File, want)
	}
	// The direct client and the cache publisher are one normalization: this
	// payload is byte for byte what ingesting the same pair for a cache would
	// have written.
	if want := payloadOfPair(t, fmName, rtName); !bytes.Equal(rawPayload, want) {
		t.Errorf("the installed payload is not the publisher's encoding of the same pair: %d bytes against %d", len(rawPayload), len(want))
	}
	reference := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	if !record.Snapshot.Reference.Equal(reference) {
		t.Errorf("the record's reference %s is not the forecast reference %s", record.Snapshot.Reference, reference)
	}

	// The provider's publication records survive as provenance beside the
	// snapshot that was made from them (ADR 0005).
	if s := record.Sources[fmName]; s.Size != int64(len(fmBytes)) || !s.Created.Equal(fmCreated) || !s.LastModified.Equal(fmModified) {
		t.Errorf("forecast record %+v does not match the provider's record", s)
	}
	if s := record.Sources[rtName]; s.Size != int64(len(rtBytes)) || !s.Created.Equal(rtCreated) || !s.LastModified.Equal(rtModified) {
		t.Errorf("accumulation record %+v does not match the provider's record", s)
	}

	// The installed snapshot, the same answer as any offline evaluation.
	var tripOut strings.Builder
	if err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		"--snapshot", filepath.Join(dir, record.Snapshot.File),
	}, &tripOut); err != nil {
		t.Fatalf("trip on the refreshed snapshot: %v\n%s", err, tripOut.String())
	}
	if !strings.Contains(tripOut.String(), "coverage=100.0%") || !strings.Contains(tripOut.String(), "complete") {
		t.Errorf("the refreshed snapshot does not evaluate as complete:\n%s", tripOut.String())
	}
}

type directRecordOnDisk struct {
	Snapshot struct {
		File      string    `json:"file"`
		SHA256    string    `json:"sha256"`
		Reference time.Time `json:"reference"`
	} `json:"snapshot"`
	Sources map[string]struct {
		Size         int64     `json:"size"`
		Created      time.Time `json:"created"`
		LastModified time.Time `json:"lastModified"`
		Bracketed    bool      `json:"bracketed"`
	} `json:"sources"`
}

// readDirectRecord reads direct mode's install record: which payload answers
// for the weather, and which provider records it was normalized from.
func readDirectRecord(t *testing.T, path string) directRecordOnDisk {
	t.Helper()
	var record directRecordOnDisk
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatalf("%s: %v\n%s", filepath.Base(path), err, raw)
	}
	return record
}

// TestRefreshDeduplicatesUnchangedFiles: KNMI publishes a file per five
// minutes and fair use asks that a file already installed is never fetched
// again. An unchanged listing therefore downloads nothing.
func TestRefreshDeduplicatesUnchangedFiles(t *testing.T) {
	const key = "knmi-dedup-key"
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	fake := newKNMIFake(t, key)
	fmFile := &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified}
	rtFile := &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified}
	fake.set("radar_forecast", "2.0", fmName, fmFile)
	fake.set("nl_rdr_data_rtcor_5m", "1.0", rtName, rtFile)
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()

	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{}); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	downloadsAfterFirst := fake.downloadHits()
	if downloadsAfterFirst != 2 {
		t.Fatalf("%d downloads after the first refresh, want the pair", downloadsAfterFirst)
	}

	var stdout strings.Builder
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &stdout); err != nil {
		t.Fatalf("second refresh: %v\n%s", err, stdout.String())
	}
	if fake.downloadHits() != downloadsAfterFirst {
		t.Errorf("the second refresh downloaded %d files again", fake.downloadHits()-downloadsAfterFirst)
	}
	if !strings.Contains(stdout.String(), "current") {
		t.Errorf("an unchanged refresh did not say the files are current:\n%s", stdout.String())
	}
}

// TestRefreshInstallsVerifiedCorrections answers #11's fog item: KNMI can
// overwrite a published file, and a corrected record can no longer prove a
// pairing from its history alone — but a retrieval that bracketed the
// download with unchanged records, against bytes that still pair by content,
// is independent evidence. A verified correction is therefore installed, the
// installation records the attestation, and the offline evaluation accepts it.
// A file whose bytes contradict its name is refused on that evidence,
// downloaded or not.
func TestRefreshInstallsVerifiedCorrections(t *testing.T) {
	const key = "knmi-corrected-key"
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	fake := newKNMIFake(t, key)
	// The product was corrected after publication: forecast and accumulation
	// re-issued, their bytes KNMI's current answer under those names. (The
	// accumulation moving alone would be a one-sided mask correction over a
	// forecast that never saw it — refused by the provider, not installed;
	// the provider package pins that case.)
	corrected := rtModified.Add(time.Hour)
	fake.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified.Add(time.Hour)})
	fake.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: corrected})
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()

	var stdout strings.Builder
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &stdout); err != nil {
		t.Fatalf("refresh with a corrected companion: %v\n%s", err, stdout.String())
	}
	out := stdout.String()
	if !strings.Contains(out, "refreshed snapshot") || !strings.Contains(out, fmName) {
		t.Errorf("a verified corrected pair was not installed:\n%s", out)
	}
	if !strings.Contains(out, rtName) || !strings.Contains(out, "corrected") {
		t.Errorf("the corrected companion went unmentioned:\n%s", out)
	}
	record := readDirectRecord(t, filepath.Join(dir, directStateFileName))
	if !record.Sources[rtName].LastModified.Equal(corrected) || !record.Sources[rtName].Bracketed {
		t.Errorf("the corrected file's installation record %+v does not attest the bracketed retrieval", record.Sources[rtName])
	}
	if !record.Sources[fmName].Bracketed {
		t.Errorf("the corrected forecast's installation record %+v does not attest the bracketed retrieval either", record.Sources[fmName])
	}
	if digest := sha256File(t, filepath.Join(dir, record.Snapshot.File)); digest != record.Snapshot.SHA256 {
		t.Errorf("the installed payload is not the bytes the record names")
	}

	// The attestation the installation made lives inside the payload: a
	// corrected pair that verified once must evaluate offline, or
	// installing it would have bought nothing.
	var tripOut strings.Builder
	if err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		"--snapshot", filepath.Join(dir, record.Snapshot.File),
	}, &tripOut); err != nil {
		t.Fatalf("trip on a verified corrected pair: %v\n%s", err, tripOut.String())
	}
	if !strings.Contains(tripOut.String(), "coverage=100.0%") {
		t.Errorf("the verified corrected snapshot does not evaluate as complete:\n%s", tripOut.String())
	}

	// KNMI now corrects the forecast file of the installed pair too. The
	// record says the source of the installed snapshot moved, so the
	// corrected file is fetched, re-verified, and normalized into a new
	// payload — provenance moved, so the digest-addressed name moves with
	// it — and the superseded payload leaves with the install that
	// replaced it. The snapshot's minutes do not change.
	fake.datasets["radar_forecast@2.0"][fmName].lastModified = fmModified.Add(2 * time.Hour)
	downloadsBefore := fake.downloadHits()
	var again strings.Builder
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &again); err != nil {
		t.Fatalf("refresh after the installed pair was corrected: %v\n%s", err, again.String())
	}
	if fake.downloadHits() == downloadsBefore {
		t.Errorf("a corrected installed file was not re-fetched:\n%s", again.String())
	}
	if !strings.Contains(again.String(), "refreshed snapshot") {
		t.Errorf("the reinstalled correction went unmentioned:\n%s", again.String())
	}
	reinstalled := readDirectRecord(t, filepath.Join(dir, directStateFileName))
	if !reinstalled.Sources[fmName].Bracketed {
		t.Errorf("the reinstalled forecast's record does not attest the bracketed retrieval")
	}
	if !reinstalled.Snapshot.Reference.Equal(record.Snapshot.Reference) {
		t.Errorf("the correction moved the snapshot's minutes: %s was %s", reinstalled.Snapshot.Reference, record.Snapshot.Reference)
	}
	if reinstalled.Snapshot.File == record.Snapshot.File {
		t.Errorf("the correction restated the same payload although its provenance changed")
	}
	if names := payloadFiles(t, dir); len(names) != 1 || filepath.Base(names[0]) != reinstalled.Snapshot.File {
		t.Errorf("the superseded payload outlived its replacement: %v", names)
	}

	// A newer pair whose bytes contradict its name — the contents of one
	// five minutes shipped under another's filename — is refused on the
	// content evidence even though it downloads cleanly. The sound pair
	// stands; the refusal names both minutes.
	aliasFM, aliasRT := "RAD_NL25_RAC_FM_202612130605.h5", "RAD_NL25_RAC_RT_202612130605.h5"
	fake.set("radar_forecast", "2.0", aliasFM, &fakeFile{body: fmBytes, created: fmCreated.Add(5 * time.Minute), lastModified: fmCreated.Add(5 * time.Minute)})
	fake.set("nl_rdr_data_rtcor_5m", "1.0", aliasRT, &fakeFile{body: rtBytes, created: rtCreated.Add(5 * time.Minute), lastModified: rtModified.Add(10 * time.Minute)})
	var stepped strings.Builder
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &stepped); err != nil {
		t.Fatalf("refresh with a misnamed pair: %v\n%s", err, stepped.String())
	}
	out = stepped.String()
	if !strings.Contains(out, fmName) {
		t.Errorf("the sound pair was not kept:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, aliasFM)); !os.IsNotExist(err) {
		t.Errorf("the misnamed forecast was installed: %v", err)
	}
	if names := payloadFiles(t, dir); len(names) != 1 || filepath.Base(names[0]) != reinstalled.Snapshot.File {
		t.Errorf("the refused candidate changed what stands installed: %v", names)
	}
}

// TestRefreshRefusesASecondWriter: two refreshes of one directory must not
// commit in each other's wake, where the older download could still finish
// last and move the snapshot backwards.
func TestRefreshRefusesASecondWriter(t *testing.T) {
	const key = "knmi-lock-key"
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	fake := newKNMIFake(t, key)
	fake.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
	fake.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()

	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	err = run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "another refresh") {
		t.Fatalf("err = %v, want the held directory refused", err)
	}
	if fake.downloadHits() != 0 {
		t.Error("the second writer asked the provider anything")
	}
}

// TestRefreshFailuresKeepTheInstalledFiles: an authentication loss, a quota
// wall, or a newer file whose bytes are garbage must leave the selected
// source and the last installed snapshot exactly as they were — never half
// a new snapshot, never a fallback.
func TestRefreshFailuresKeepTheInstalledFiles(t *testing.T) {
	const key = "knmi-failure-key"
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	fake := newKNMIFake(t, key)
	fake.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
	fake.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{}); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	record := readDirectRecord(t, filepath.Join(dir, directStateFileName))
	payloadDigest := record.Snapshot.SHA256
	stateDigest := sha256File(t, filepath.Join(dir, directStateFileName))

	t.Run("newer malformed bytes", func(t *testing.T) {
		badName := "RAD_NL25_RAC_FM_202612140000.h5"
		badCompanion := "RAD_NL25_RAC_RT_202612140000.h5"
		fake.set("radar_forecast", "2.0", badName, &fakeFile{body: []byte("this is not HDF5"),
			created: fmCreated.AddDate(0, 0, 1), lastModified: fmCreated.AddDate(0, 0, 1)})
		// The companion is sound, so refusal can only come from the decoder.
		fake.set("nl_rdr_data_rtcor_5m", "1.0", badCompanion, &fakeFile{body: rtBytes,
			created: fmCreated.AddDate(0, 0, 1).Add(-12 * time.Second), lastModified: fmCreated.AddDate(0, 0, 1).Add(-12 * time.Second)})
		defer func() {
			delete(fake.datasets["radar_forecast@2.0"], badName)
			delete(fake.datasets["nl_rdr_data_rtcor_5m@1.0"], badCompanion)
		}()
		var stdout strings.Builder
		err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &stdout)
		out := stdout.String()
		if err == nil && !strings.Contains(out, "keeping") {
			t.Errorf("a malformed newest file ended in silence:\n%s", out)
		}
		if err != nil && !strings.Contains(err.Error(), badName) && !strings.Contains(out, badName) {
			t.Errorf("the refusal does not name the file: %v\n%s", err, out)
		}
		if installedPayloadDigest(t, dir) != payloadDigest {
			t.Error("the installed snapshot changed despite the newer file being refused")
		}
		if sha256File(t, filepath.Join(dir, directStateFileName)) != stateDigest {
			t.Error("the install record changed despite the newer file being refused")
		}
	})

	t.Run("revision changed during download", func(t *testing.T) {
		changing := &fakeFile{body: fmBytes, created: fmCreated.AddDate(0, 0, 2), lastModified: fmCreated.AddDate(0, 0, 2)}
		fake.set("radar_forecast", "2.0", "RAD_NL25_RAC_FM_202612150600.h5", changing)
		fake.set("nl_rdr_data_rtcor_5m", "1.0", "RAD_NL25_RAC_RT_202612150600.h5", &fakeFile{body: rtBytes,
			created: fmCreated.AddDate(0, 0, 2).Add(-12 * time.Second), lastModified: fmCreated.AddDate(0, 0, 2).Add(-12 * time.Second)})
		fake.mutateOnce = func() { changing.lastModified = changing.lastModified.Add(time.Hour) }
		defer func() {
			delete(fake.datasets["radar_forecast@2.0"], "RAD_NL25_RAC_FM_202612150600.h5")
			delete(fake.datasets["nl_rdr_data_rtcor_5m@1.0"], "RAD_NL25_RAC_RT_202612150600.h5")
		}()
		var stdout strings.Builder
		err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &stdout)
		out := stdout.String()
		if err == nil && !strings.Contains(out, "keeping") {
			t.Errorf("a file that changed during download ended in silence:\n%s", out)
		}
		if !strings.Contains(out, "RAD_NL25_RAC_FM_202612150600.h5") || !strings.Contains(out, "downloading") {
			t.Errorf("the changed-during-download refusal went unmentioned:\n%s", out)
		}
		if installedPayloadDigest(t, dir) != payloadDigest {
			t.Error("a file that changed during download was installed anyway")
		}
	})

	t.Run("keeping demands the installed snapshot", func(t *testing.T) {
		// The installed payload is gone from disk and the provider no longer
		// lists the pair, so this run can neither reinstall nor honestly say
		// it is keeping anything. (A corrected installed file whose record
		// merely moved gets re-fetched instead — see
		// TestRefreshInstallsVerifiedCorrections.)
		payloadBytes, err := os.ReadFile(filepath.Join(dir, record.Snapshot.File))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, record.Snapshot.File)); err != nil {
			t.Fatal(err)
		}
		delete(fake.datasets["radar_forecast@2.0"], fmName)
		delete(fake.datasets["nl_rdr_data_rtcor_5m@1.0"], rtName)
		defer func() {
			if err := os.WriteFile(filepath.Join(dir, record.Snapshot.File), payloadBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			fake.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
			fake.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
		}()
		err = run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{})
		if err == nil || !strings.Contains(err.Error(), record.Snapshot.File) {
			t.Fatalf("err = %v, want the missing installed snapshot reported as a failure", err)
		}
	})

	t.Run("never installs an older snapshot", func(t *testing.T) {
		fake.datasets["radar_forecast@2.0"][fmName].lastModified = fmModified.Add(time.Hour)
		fake.set("radar_forecast", "2.0", "RAD_NL25_RAC_FM_202612130555.h5", &fakeFile{body: fmBytes,
			created: fmCreated.Add(-5 * time.Minute), lastModified: fmCreated.Add(-5 * time.Minute)})
		fake.set("nl_rdr_data_rtcor_5m", "1.0", "RAD_NL25_RAC_RT_202612130555.h5", &fakeFile{body: rtBytes,
			created: fmCreated.Add(-5*time.Minute - 12*time.Second), lastModified: fmCreated.Add(-5*time.Minute - 12*time.Second)})
		defer func() {
			fake.datasets["radar_forecast@2.0"][fmName].lastModified = fmModified
			delete(fake.datasets["radar_forecast@2.0"], "RAD_NL25_RAC_FM_202612130555.h5")
			delete(fake.datasets["nl_rdr_data_rtcor_5m@1.0"], "RAD_NL25_RAC_RT_202612130555.h5")
		}()
		var stdout strings.Builder
		if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &stdout); err != nil {
			t.Fatalf("a corrected installed file with an older sound file listed: %v\n%s", err, stdout.String())
		}
		out := stdout.String()
		// The correction of the installed file is reinstalled; the older file
		// never is. The guard is that the snapshot's minutes do not move.
		if !strings.Contains(out, fmName) || !strings.Contains(out, "reference=2026-12-13T06:00:00Z") {
			t.Errorf("the snapshot moved despite the guard:\n%s", out)
		}
		if strings.Contains(out, "202612130555") {
			t.Errorf("the older candidate entered the answer:\n%s", out)
		}
		if names := payloadFiles(t, dir); len(names) != 1 {
			t.Errorf("the older candidate left a second payload behind: %v", names)
		}
		if after := readDirectRecord(t, filepath.Join(dir, directStateFileName)); !after.Snapshot.Reference.Equal(record.Snapshot.Reference) {
			t.Errorf("the snapshot moved to the older candidate's minutes: %s was %s", after.Snapshot.Reference, record.Snapshot.Reference)
		}
	})

	t.Run("credentials refused", func(t *testing.T) {
		before := installedPayloadDigest(t, dir)
		fake.key = "rotated-away"
		defer func() { fake.key = key }()
		stdout := &strings.Builder{}
		err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, stdout)
		if err == nil {
			t.Fatal("a refused key passed")
		}
		if strings.Contains(stdout.String(), key) || strings.Contains(err.Error(), key) {
			t.Errorf("the refusal echoes the key: %v", err)
		}
		if installedPayloadDigest(t, dir) != before {
			t.Error("an authentication failure changed the installed snapshot")
		}
	})

	t.Run("quota with advice", func(t *testing.T) {
		// The listing itself is rate limited, which is how quota usually lands.
		limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7200")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer limited.Close()
		err := run([]string{"refresh", "--dir", dir, "--api-url", limited.URL}, &strings.Builder{})
		if err == nil {
			t.Fatal("a quota wall passed")
		}
		if !strings.Contains(err.Error(), "retry after") || !strings.Contains(err.Error(), "2h0m0s") {
			t.Errorf("the quota refusal gives no advice: %v", err)
		}
		if names := payloadFiles(t, dir); len(names) != 1 {
			t.Errorf("the quota wall left %d payloads in the directory", len(names))
		}
	})
}

// TestRefreshKeySources: the key comes from protected local configuration —
// the environment, an explicit file, or the default private file in the user
// configuration directory — and a file that anyone on the machine can read
// is refused instead of used.
func TestRefreshKeySources(t *testing.T) {
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	const key = "knmi-source-key"
	fake := newKNMIFake(t, key)
	fake.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
	fake.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
	dir := t.TempDir()
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)
	t.Setenv("KNMI_OPEN_DATA_API_KEY", "")

	t.Run("no key at all", func(t *testing.T) {
		err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{})
		if err == nil || !strings.Contains(err.Error(), "KNMI Open Data API key") {
			t.Fatalf("err = %v, want a demand for the key", err)
		}
	})

	t.Run("default config file", func(t *testing.T) {
		keyFile := filepath.Join(config, "rainvector", "knmi-open-data-api-key")
		if err := os.MkdirAll(filepath.Dir(keyFile), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyFile, []byte(key+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{}); err != nil {
			t.Fatalf("the default key file was not used: %v", err)
		}
	})

	t.Run("endpoint locked to KNMI", func(t *testing.T) {
		t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
		err := run([]string{"refresh", "--dir", dir, "--api-url", "http://weather.example.org"}, &strings.Builder{})
		if err == nil || !strings.Contains(err.Error(), "KNMI") || !strings.Contains(err.Error(), "key") {
			t.Fatalf("err = %v, want the key's KNMI-only promise enforced", err)
		}
	})

	t.Run("world-readable key file refused", func(t *testing.T) {
		loose := filepath.Join(t.TempDir(), "loose-key")
		if err := os.WriteFile(loose, []byte(key), 0o644); err != nil {
			t.Fatal(err)
		}
		err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL, "--key-file", loose}, &strings.Builder{})
		if err == nil || !strings.Contains(err.Error(), "others") {
			t.Fatalf("err = %v, want the readable-by-other-people file refused", err)
		}
	})
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return hashOf(raw)
}

func hashOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// installedPayloadDigest weighs the payload a directory's record names.
func installedPayloadDigest(t *testing.T, dir string) string {
	t.Helper()
	record := readDirectRecord(t, filepath.Join(dir, directStateFileName))
	return sha256File(t, filepath.Join(dir, record.Snapshot.File))
}

// payloadFiles lists the snapshot payloads standing in a directory.
func payloadFiles(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "snapshot-*.bin.zz"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// TestATamperedPayloadCannotHideBehindItsRecord carries #11's rule from the
// provider's bytes to the snapshot's: bytes replaced after installation
// cannot pass for the forecast they were filed under. The payload proves
// its samples against its own stated digest on open, and the record proves
// the file against the install's digest on the next refresh — so the
// tampering both refuses to evaluate and heals itself by re-normalizing
// the provider's bytes, which land back on the same digest-addressed name.
func TestATamperedPayloadCannotHideBehindItsRecord(t *testing.T) {
	const key = "knmi-tampered-key"
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	fake := newKNMIFake(t, key)
	fake.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
	fake.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{}); err != nil {
		t.Fatalf("baseline refresh: %v", err)
	}
	record := readDirectRecord(t, filepath.Join(dir, directStateFileName))
	payloadPath := filepath.Join(dir, record.Snapshot.File)

	// The payload is swapped in place under its own name: nothing the
	// listing says about the provider has changed. One hex character of
	// the digest the payload states for its samples is bent.
	raw, err := os.ReadFile(payloadPath)
	if err != nil {
		t.Fatal(err)
	}
	at := bytes.Index(raw, []byte(`"sha256":"`))
	if at < 0 {
		t.Fatal("the payload header states no body digest")
	}
	at += len(`"sha256":"`) + 10
	if raw[at] == 'f' {
		raw[at] = 'e'
	} else {
		raw[at] = 'f'
	}
	if err := os.WriteFile(payloadPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	err = run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		"--snapshot", payloadPath,
	}, &out)
	if err == nil {
		t.Fatal("a payload whose samples no longer match its own digest evaluated")
	}
	if !strings.Contains(err.Error(), "digest") {
		t.Errorf("the refusal says %q, want it to name the digest that failed", err)
	}

	// The next refresh weighs the file against the install's digest, finds
	// it wanting, and asks the provider again rather than trusting the
	// bytes beside its record.
	downloadsBefore := fake.downloadHits()
	var again strings.Builder
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &again); err != nil {
		t.Fatalf("refresh beside a tampered payload: %v\n%s", err, again.String())
	}
	if fake.downloadHits() == downloadsBefore {
		t.Errorf("the tampered payload was accepted as current:\n%s", again.String())
	}
	if digest := sha256File(t, payloadPath); digest != record.Snapshot.SHA256 {
		t.Errorf("the re-normalized payload hashes to %s, want the installed %s", digest, record.Snapshot.SHA256)
	}
	if names := payloadFiles(t, dir); len(names) != 1 {
		t.Errorf("the healing left %d payloads standing: %v", len(names), names)
	}
	var tripOut strings.Builder
	if err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		"--snapshot", payloadPath,
	}, &tripOut); err != nil {
		t.Fatalf("the healed snapshot does not evaluate: %v", err)
	}
}

// TestDirectRefreshLeavesCacheSnapshotsAlone: the two acquisition paths
// share the default directory, and each names its own weather from its own
// record. When the two paths hold one and the same payload, a later direct
// install of different bytes must still leave the file the cache book
// points at standing — what another record names is not this refresh's to
// delete (issue #1 story 40, issue #26's source namespaces) — and it must
// rewrite nothing of the cache's records.
func TestDirectRefreshLeavesCacheSnapshotsAlone(t *testing.T) {
	const key = "knmi-namespaces-key"
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	fake := newKNMIFake(t, key)
	fake.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
	fake.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()

	// A snapshot from a cache refresh stands here first, addressed by its
	// own digest and named by a cache book — byte for byte what a direct
	// refresh of this pair will normalize, which is the case that tempts a
	// sweep to delete one file for two records.
	shared := payloadOfPair(t, fmName, rtName)
	sharedName := snapshot.PayloadFileName(snapshot.PayloadDigest(shared))
	if err := os.WriteFile(filepath.Join(dir, sharedName), shared, 0o644); err != nil {
		t.Fatal(err)
	}
	book := cacheclient.Book{
		Active: "https://cache.example",
		Sources: map[string]cacheclient.State{"https://cache.example": {
			Base:      "https://cache.example",
			Digest:    snapshot.PayloadDigest(shared),
			File:      sharedName,
			Reference: time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC),
		}},
	}
	raw, err := json.MarshalIndent(book, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	bookBytes := append(raw, '\n')
	if err := os.WriteFile(filepath.Join(dir, cacheclient.StateName), bookBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	bookDigest := hashOf(bookBytes)

	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{}); err != nil {
		t.Fatalf("direct refresh beside a cache snapshot: %v", err)
	}

	// A correction moves the direct snapshot's provenance, so its payload
	// moves to a new digest-addressed name and the old file becomes a
	// candidate for pruning. The cache book still names it: it stands.
	fake.datasets["radar_forecast@2.0"][fmName].lastModified = fmModified.Add(time.Hour)
	var again strings.Builder
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &again); err != nil {
		t.Fatalf("correction refresh beside a cache snapshot: %v\n%s", err, again.String())
	}
	if !strings.Contains(again.String(), "refreshed snapshot") {
		t.Errorf("the correction did not reinstall:\n%s", again.String())
	}
	record := readDirectRecord(t, filepath.Join(dir, directStateFileName))
	if record.Snapshot.File == sharedName {
		t.Error("the corrected snapshot names the cache's file, not its own")
	}
	if _, err := os.Stat(filepath.Join(dir, sharedName)); err != nil {
		t.Errorf("the correction pruned what the cache book points at: %v", err)
	}
	if names := payloadFiles(t, dir); len(names) != 2 {
		t.Errorf("%d payloads stand where the cache's and the direct one should both: %v", len(names), names)
	}
	if sha256File(t, filepath.Join(dir, cacheclient.StateName)) != bookDigest {
		t.Error("the direct refresh rewrote the cache book")
	}
}

func TestDirectRefreshKeepsTheFullHorizon(t *testing.T) {
	const (
		key    = "knmi-full-horizon-key"
		fmName = "RAD_NL25_RAC_FM_202610151200.h5"
		rtName = "RAD_NL25_RAC_RT_202610151200.h5"
	)
	read := func(path string) []byte {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	fmCreated := time.Date(2026, 10, 15, 12, 2, 23, 0, time.UTC)
	rtCreated := fmCreated.Add(-7 * time.Second)
	provider := newKNMIFake(t, key)
	provider.set("radar_forecast", "2.0", fmName, &fakeFile{
		body: read(testdata + fmName), created: fmCreated, lastModified: fmCreated,
	})
	provider.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{
		body: read(testdata + rtName), created: rtCreated, lastModified: rtCreated,
	})
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()
	args := []string{"refresh", "--dir", dir, "--api-url", provider.server.URL}

	var out strings.Builder
	if err := run(args, &out); err != nil {
		t.Fatalf("initial full-horizon refresh: %v\n%s", err, out.String())
	}
	before := installedPayloadDigest(t, dir)

	// The derived fixture keeps image1 and image2 from the archive and
	// adjusts the overview's group count and end time accordingly. It
	// agrees with both itself and the accumulation, but covers only 5 min.
	provider.set("radar_forecast", "2.0", fmName, &fakeFile{
		body: read("testdata/knmi-shortened-forecast.h5"), created: fmCreated, lastModified: fmCreated.Add(time.Hour),
	})
	out.Reset()
	if err := run(args, &out); err != nil {
		t.Fatalf("refresh with a shortened horizon: %v\n%s", err, out.String())
	}
	if !strings.HasPrefix(out.String(), "keeping snapshot") || !strings.Contains(out.String(), "this domain publishes") {
		t.Errorf("the refresh did not refuse the shortened horizon and explain why:\n%s", out.String())
	}
	if after := installedPayloadDigest(t, dir); after != before {
		t.Errorf("the shortened forecast replaced the full horizon: digest=%s, want %s", after, before)
	}
}

func TestDirectRefreshPreservesCachePayloadWhenBookIsUnreadable(t *testing.T) {
	const key = "knmi-unreadable-book-key"
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	provider := newKNMIFake(t, key)
	provider.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
	provider.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()
	cache := serveForecastPair(t, fmName, rtName)
	defer cache.close()

	var out strings.Builder
	if err := run([]string{"refresh", "--dir", dir, "--cache", cache.address()}, &out); err != nil {
		t.Fatalf("cache refresh: %v\n%s", err, out.String())
	}
	cached := recordFor(t, dir, cache.address())
	directArgs := []string{"refresh", "--dir", dir, "--api-url", provider.server.URL}
	out.Reset()
	if err := run(directArgs, &out); err != nil {
		t.Fatalf("first direct refresh: %v\n%s", err, out.String())
	}
	recordPath := filepath.Join(dir, directStateFileName)
	if before := readDirectRecord(t, recordPath); before.Snapshot.File != cached.File {
		t.Fatalf("direct and cache refreshes should share a payload: %q and %q", before.Snapshot.File, cached.File)
	}

	// The book still names real weather, even though its final byte makes
	// it unreadable. Recovering the record is only useful if the file stays.
	bookPath := filepath.Join(dir, cacheclient.StateName)
	raw, err := os.ReadFile(bookPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bookPath, append(raw, '!'), 0o644); err != nil {
		t.Fatal(err)
	}

	files := []struct {
		name  string
		swept bool
	}{
		{"." + fmName + ".123-1760000000000000000.part", true},
		{"." + rtName + ".123-1760000000000000001.part", true},
		{fmName, false},
		{rtName, false},
		{"." + fmName + ".backup.part", false},
		{".RAD_NL25_RAC_OTHER_202612130600.h5.123-1760000000000000000.part", false},
	}
	for _, file := range files {
		if err := os.WriteFile(filepath.Join(dir, file.name), []byte("leftover bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	provider.datasets["radar_forecast@2.0"][fmName].lastModified = fmModified.Add(time.Hour)
	out.Reset()
	if err := run(directArgs, &out); err != nil {
		t.Fatalf("direct refresh beside an unreadable book: %v\n%s", err, out.String())
	}
	record := readDirectRecord(t, recordPath)
	if record.Snapshot.File == "" || record.Snapshot.File == cached.File {
		t.Fatalf("direct refresh did not install its own payload: %+v", record.Snapshot)
	}
	if got, err := digestFile(filepath.Join(dir, cached.File)); err != nil || got != cached.Digest {
		t.Errorf("the refresh did not preserve the payload the damaged book still names: digest=%q, err=%v", got, err)
	}
	for _, file := range files {
		_, err := os.Stat(filepath.Join(dir, file.name))
		if file.swept && !os.IsNotExist(err) {
			t.Errorf("the refresh left raw staging file %s behind: %v", file.name, err)
		}
		if !file.swept && err != nil {
			t.Errorf("the refresh touched %s: %v", file.name, err)
		}
	}
}

func TestDirectRefreshRollsBackWhenTheRecordCannotBeWritten(t *testing.T) {
	const key = "knmi-record-write-key"
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	provider := newKNMIFake(t, key)
	provider.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
	provider.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()
	args := []string{"refresh", "--dir", dir, "--api-url", provider.server.URL}

	var out strings.Builder
	if err := run(args, &out); err != nil {
		t.Fatalf("baseline refresh: %v\n%s", err, out.String())
	}
	recordPath := filepath.Join(dir, directStateFileName)
	before := readDirectRecord(t, recordPath)
	oldPath := filepath.Join(dir, before.Snapshot.File)
	recordDigest := sha256File(t, recordPath)

	// A directory blocks the final record rename, not the new payload
	// write. Keep the old record to put back after clearing the obstruction.
	backup := filepath.Join(dir, "previous-"+directStateFileName)
	if err := os.Rename(recordPath, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(recordPath, 0o755); err != nil {
		t.Fatal(err)
	}
	provider.datasets["radar_forecast@2.0"][fmName].lastModified = fmModified.Add(time.Hour)
	out.Reset()
	err := run(args, &out)
	var renameErr *os.LinkError
	if !errors.As(err, &renameErr) || renameErr.Op != "rename" || renameErr.New != recordPath {
		t.Fatalf("want the failed rename of the direct record, got %v\n%s", err, out.String())
	}
	if names := payloadFiles(t, dir); len(names) != 1 || names[0] != oldPath {
		t.Errorf("a failed refresh should leave only the previous payload %s, got %v", oldPath, names)
	}
	if err := os.Remove(recordPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backup, recordPath); err != nil {
		t.Fatal(err)
	}
	if got := sha256File(t, recordPath); got != recordDigest {
		t.Errorf("the failed refresh changed the previous direct record: digest=%s, want %s", got, recordDigest)
	}
	out.Reset()
	if err := run([]string{"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z", "--snapshot", oldPath}, &out); err != nil {
		t.Errorf("the previous snapshot no longer answers a trip: %v\n%s", err, out.String())
	}
}

func TestDirectRefreshLeavesCopiedSnapshotsAlone(t *testing.T) {
	const key = "knmi-copied-payload-key"
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	provider := newKNMIFake(t, key)
	provider.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
	provider.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()
	args := []string{"refresh", "--dir", dir, "--api-url", provider.server.URL}

	var out strings.Builder
	if err := run(args, &out); err != nil {
		t.Fatalf("baseline refresh: %v\n%s", err, out.String())
	}
	recordPath := filepath.Join(dir, directStateFileName)
	replaced := readDirectRecord(t, recordPath).Snapshot.File
	copied := februaryPayload(t)
	digest := hashOf(copied)
	copiedPath := filepath.Join(dir, snapshot.PayloadFileName(digest))
	if err := os.WriteFile(copiedPath, copied, 0o644); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		verb     string
		modified time.Time
	}{
		{"current", fmModified},
		{"refreshed", fmModified.Add(time.Hour)},
	} {
		provider.datasets["radar_forecast@2.0"][fmName].lastModified = test.modified
		out.Reset()
		if err := run(args, &out); err != nil {
			t.Fatalf("%s refresh: %v\n%s", test.verb, err, out.String())
		}
		if !strings.HasPrefix(out.String(), test.verb+" snapshot") {
			t.Fatalf("want %s snapshot:\n%s", test.verb, out.String())
		}
		if got, err := digestFile(copiedPath); err != nil || got != digest {
			t.Errorf("%s refresh touched the copied snapshot: digest=%q, err=%v", test.verb, got, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, replaced)); !os.IsNotExist(err) {
		t.Errorf("the recorded replacement was not reclaimed: %v", err)
	}
}
