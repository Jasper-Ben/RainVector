// SPDX-License-Identifier: MIT

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

// TestRefreshInstallsForOfflineEvaluation is the ticket in one test: an
// explicit command with a personal key downloads the newest forecast and the
// accumulation that carries its domain mask, records the provider's revision
// evidence with the bytes, and the result evaluates offline through the
// ordinary trip command with no network at all.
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
	for _, want := range []string{"refreshed " + fmName, "reference=2026-12-13T06:00:00Z"} {
		if !strings.Contains(out, want) {
			t.Errorf("output misses %q:\n%s", want, out)
		}
	}
	for _, leak := range []string{key, "knmi-test-token"} {
		if strings.Contains(out, leak) {
			t.Errorf("output leaks %q:\n%s", leak, out)
		}
	}

	state := readStateFile(t, filepath.Join(dir, "revisions.json"))
	fmState := state[fmName]
	if !fmState.Created.Equal(fmCreated) || !fmState.LastModified.Equal(fmModified) || fmState.Size != int64(len(fmBytes)) {
		t.Errorf("forecast record %+v does not match the provider's %+v", fmState, fake.datasets["radar_forecast@2.0"][fmName])
	}
	for name, body := range map[string][]byte{fmName: fmBytes, rtName: rtBytes} {
		sum := sha256.Sum256(body)
		if state[name].SHA256 != hex.EncodeToString(sum[:]) {
			t.Errorf("%s: recorded digest %q is not the bytes installed", name, state[name].SHA256)
		}
		digest := sha256File(t, filepath.Join(dir, name))
		if digest != hex.EncodeToString(sum[:]) {
			t.Errorf("%s on disk was not the bytes downloaded", name)
		}
	}

	// The same files, the same answer as any offline evaluation.
	var tripOut strings.Builder
	if err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		filepath.Join(dir, fmName),
		"--accumulation", filepath.Join(dir, rtName),
		"--revisions", filepath.Join(dir, "revisions.json"),
	}, &tripOut); err != nil {
		t.Fatalf("trip on refreshed files: %v\n%s", err, tripOut.String())
	}
	if !strings.Contains(tripOut.String(), "coverage=100.0%") || !strings.Contains(tripOut.String(), "complete") {
		t.Errorf("the refreshed snapshot does not evaluate as complete:\n%s", tripOut.String())
	}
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
	if !strings.Contains(out, "refreshed "+fmName) {
		t.Errorf("a verified corrected pair was not installed:\n%s", out)
	}
	if !strings.Contains(out, rtName) || !strings.Contains(out, "corrected") {
		t.Errorf("the corrected companion went unmentioned:\n%s", out)
	}
	state := readStateFile(t, filepath.Join(dir, "revisions.json"))
	if !state[rtName].LastModified.Equal(corrected) || !state[rtName].Bracketed {
		t.Errorf("the corrected file's installation record %+v does not attest the bracketed retrieval", state[rtName])
	}
	if !state[fmName].Bracketed {
		t.Errorf("the corrected forecast's installation record %+v does not attest the bracketed retrieval either", state[fmName])
	}
	if digest := sha256File(t, filepath.Join(dir, rtName)); digest != hashOf(rtBytes) {
		t.Errorf("the corrected companion on disk is not the provider's current bytes")
	}

	// The attestation the installation recorded is what the offline
	// evaluation runs on: a corrected pair that verified once must evaluate
	// offline, or installing it would have bought nothing.
	var tripOut strings.Builder
	if err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		filepath.Join(dir, fmName),
		"--accumulation", filepath.Join(dir, rtName),
		"--revisions", filepath.Join(dir, "revisions.json"),
	}, &tripOut); err != nil {
		t.Fatalf("trip on a verified corrected pair: %v\n%s", err, tripOut.String())
	}
	if !strings.Contains(tripOut.String(), "coverage=100.0%") {
		t.Errorf("the verified corrected snapshot does not evaluate as complete:\n%s", tripOut.String())
	}

	// KNMI now corrects the forecast file of the installed pair too. The
	// bytes on disk cannot answer whether they are still current once the
	// record moved, so the corrected file is fetched, re-verified, and
	// reinstalled; the snapshot's minutes do not change.
	fake.datasets["radar_forecast@2.0"][fmName].lastModified = fmModified.Add(2 * time.Hour)
	downloadsBefore := fake.downloadHits()
	var again strings.Builder
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &again); err != nil {
		t.Fatalf("refresh after the installed pair was corrected: %v\n%s", err, again.String())
	}
	if fake.downloadHits() == downloadsBefore {
		t.Errorf("a corrected installed file was not re-fetched:\n%s", again.String())
	}
	if !strings.Contains(again.String(), "refreshed "+fmName) {
		t.Errorf("the reinstalled correction went unmentioned:\n%s", again.String())
	}
	if digest := sha256File(t, filepath.Join(dir, fmName)); digest != hashOf(fmBytes) {
		t.Errorf("the installed forecast bytes changed")
	}
	if state := readStateFile(t, filepath.Join(dir, "revisions.json")); !state[fmName].Bracketed {
		t.Errorf("the reinstalled forecast's record does not attest the bracketed retrieval")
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
// source and the last usable forecast exactly as they were — never half a
// new pair, never a fallback.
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
	fmDigest := sha256File(t, filepath.Join(dir, fmName))
	stateDigest := sha256File(t, filepath.Join(dir, "revisions.json"))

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
		if sha256File(t, filepath.Join(dir, fmName)) != fmDigest {
			t.Error("the installed forecast changed despite the newer file being refused")
		}
		if sha256File(t, filepath.Join(dir, "revisions.json")) != stateDigest {
			t.Error("the revision records changed despite the newer file being refused")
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
		if sha256File(t, filepath.Join(dir, fmName)) != fmDigest {
			t.Error("a file that changed during download was installed anyway")
		}
	})

	t.Run("keeping demands the installed files", func(t *testing.T) {
		// The installed file is gone from disk and the provider no longer
		// lists the pair, so this run can neither reinstall nor honestly say
		// it is keeping anything. (A corrected installed file that is merely
		// missing gets re-fetched instead — see
		// TestRefreshInstallsVerifiedCorrections.)
		os.Remove(filepath.Join(dir, fmName))
		delete(fake.datasets["radar_forecast@2.0"], fmName)
		delete(fake.datasets["nl_rdr_data_rtcor_5m@1.0"], rtName)
		defer func() {
			if err := os.WriteFile(filepath.Join(dir, fmName), fmBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			fake.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
			fake.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
		}()
		err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{})
		if err == nil || !strings.Contains(err.Error(), fmName) {
			t.Fatalf("err = %v, want the missing installed file reported as a failure", err)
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
		if digest := sha256File(t, filepath.Join(dir, fmName)); digest != fmDigest {
			t.Errorf("the installed bytes changed while the correction ran")
		}
		if _, err := os.Stat(filepath.Join(dir, "RAD_NL25_RAC_FM_202612130555.h5")); !os.IsNotExist(err) {
			t.Errorf("the older candidate was installed over a newer snapshot: %v", err)
		}
	})

	t.Run("credentials refused", func(t *testing.T) {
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
		if sha256File(t, filepath.Join(dir, fmName)) != fmDigest {
			t.Error("an authentication failure changed the installed forecast")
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
		if sha256File(t, filepath.Join(dir, fmName)) != fmDigest {
			t.Error("a quota failure changed the installed forecast")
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

func readStateFile(t *testing.T, path string) map[string]struct {
	Size         int64     `json:"size"`
	Created      time.Time `json:"created"`
	LastModified time.Time `json:"lastModified"`
	SHA256       string    `json:"sha256"`
	Bracketed    bool      `json:"bracketed"`
} {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]struct {
		Size         int64     `json:"size"`
		Created      time.Time `json:"created"`
		LastModified time.Time `json:"lastModified"`
		SHA256       string    `json:"sha256"`
		Bracketed    bool      `json:"bracketed"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("revisions.json: %v\n%s", err, raw)
	}
	return state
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

// TestAFileChangedInPlaceCannotHideBehindItsRecord closes the one thing a
// size-and-timestamp check cannot see: bytes replaced after installation,
// byte for byte, under a record whose timestamps still seem to fit them.
// The installation's own digest is what refuses it (#11).
func TestAFileChangedInPlaceCannotHideBehindItsRecord(t *testing.T) {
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

	// The accumulation is swapped in place: same name, same size, other
	// bytes. Nothing the listing says about it has changed.
	tampered := append([]byte(nil), rtBytes...)
	tampered[len(tampered)/2] ^= 0x01
	if err := os.WriteFile(filepath.Join(dir, rtName), tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		filepath.Join(dir, fmName),
		"--accumulation", filepath.Join(dir, rtName),
		"--revisions", filepath.Join(dir, "revisions.json"),
	}, &out)
	if err == nil {
		t.Fatal("bytes replaced in place passed the record they were installed under")
	} else if !strings.Contains(err.Error(), "replaced after installation") {
		t.Errorf("the refusal says %q, want it to name the replacement", err)
	}
}

// TestACrashedCommitIsSweptBeforeTheNextRefreshLooks: an interrupt between
// replacing the pair's files and writing their records leaves the live
// files of one generation and their records of another, with the previous
// bytes only in staging copies. The next refresh must heal that from the
// disk alone — a provider call is something an outage can deny, and the
// last good pair must not depend on winning one.
func TestACrashedCommitIsSweptBeforeTheNextRefreshLooks(t *testing.T) {
	const key = "knmi-crash-key"
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	fake := newKNMIFake(t, key)
	fake.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
	fake.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{}); err != nil {
		t.Fatalf("baseline refresh: %v", err)
	}

	// Stage the wreckage: the commit's copies of the previous bytes under
	// their staging names, and live files rewritten to something else.
	for _, f := range []struct {
		name string
		body []byte
	}{{fmName, fmBytes}, {rtName, rtBytes}} {
		copy := filepath.Join(dir, fmt.Sprintf(".%s.previous.%d-1.part", f.name, os.Getpid()))
		if err := os.WriteFile(copy, f.body, 0o600); err != nil {
			t.Fatal(err)
		}
		corrupted := append([]byte(nil), f.body...)
		corrupted[len(corrupted)/3] ^= 0x01
		if err := os.WriteFile(filepath.Join(dir, f.name), corrupted, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// The provider is now unreachable: if the sweep heals anything, it
	// heals it from the disk, because nothing else is available.
	fake.server.Close()
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{}); err == nil {
		t.Fatal("refresh claimed success with the provider unreachable")
	}
	var out strings.Builder
	if err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		filepath.Join(dir, fmName),
		"--accumulation", filepath.Join(dir, rtName),
		"--revisions", filepath.Join(dir, "revisions.json"),
	}, &out); err != nil {
		t.Fatalf("the swept pair does not evaluate: %v", err)
	}
}

// TestACommitBackupOutlivedItsCommitIsRemovedNotRestored covers the two
// shapes of a copy that survives a commit which completed — killed during
// the backup copy itself, or after the records were written but before
// cleanup. In both the live pair answers the records and the copy must be
// removed, never renamed over good bytes: restoring it would turn a
// working install into a refused one.
func TestACommitBackupOutlivedItsCommitIsRemovedNotRestored(t *testing.T) {
	const key = "knmi-stalecopy-key"
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	fake := newKNMIFake(t, key)
	fake.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
	fake.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{}); err != nil {
		t.Fatalf("baseline refresh: %v", err)
	}
	downloads := fake.downloadHits()

	for _, f := range []struct {
		name string
		body []byte
	}{{fmName, fmBytes}, {rtName, rtBytes}} {
		stale := append([]byte(nil), f.body...)
		stale[len(stale)/7] ^= 0x01 // whole-length, wrong bytes: a torn copy looks no different to the sweep
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf(".%s.previous.%d-1.part", f.name, os.Getpid())), stale, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{}); err != nil {
		t.Fatalf("refresh beside stale copies: %v", err)
	}
	for _, f := range []struct{ name string }{{fmName}, {rtName}} {
		if _, err := os.Stat(filepath.Join(dir, fmt.Sprintf(".%s.previous.%d-1.part", f.name, os.Getpid()))); !os.IsNotExist(err) {
			t.Errorf("%s: the stale copy survived the sweep to something else", f.name)
		}
	}
	if got := fake.downloadHits(); got != downloads {
		t.Errorf("the committed pair was intact, yet the refresh downloaded it again (%d, was %d)", got, downloads)
	}
	var out strings.Builder
	if err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		filepath.Join(dir, fmName),
		"--accumulation", filepath.Join(dir, rtName),
		"--revisions", filepath.Join(dir, "revisions.json"),
	}, &out); err != nil {
		t.Fatalf("the committed pair no longer evaluates: %v", err)
	}
}

// TestBackupsWithoutRecordsLeftAlone: with no committed digest to decide
// by — the revisions file gone — a torn copy and a whole one are
// indistinguishable, and the sweep must resist guessing with them.
func TestBackupsWithoutRecordsLeftAlone(t *testing.T) {
	const key = "knmi-estate-key"
	fmName, rtName, fmBytes, rtBytes, fmCreated, fmModified, rtCreated, rtModified, _, _ := knmiFixturePair(t)
	fake := newKNMIFake(t, key)
	fake.set("radar_forecast", "2.0", fmName, &fakeFile{body: fmBytes, created: fmCreated, lastModified: fmModified})
	fake.set("nl_rdr_data_rtcor_5m", "1.0", rtName, &fakeFile{body: rtBytes, created: rtCreated, lastModified: rtModified})
	t.Setenv("KNMI_OPEN_DATA_API_KEY", key)
	dir := t.TempDir()
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &strings.Builder{}); err != nil {
		t.Fatalf("baseline refresh: %v", err)
	}
	torn := fmBytes[:len(fmBytes)/8]
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf(".%s.previous.%d-1.part", fmName, os.Getpid())), torn, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "revisions.json")); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run([]string{"refresh", "--dir", dir, "--api-url", fake.server.URL}, &out); err != nil {
		t.Fatalf("refresh without records: %v", err)
	}
	if !strings.Contains(out.String(), "neither file was touched") {
		t.Errorf("the sweep passed in silence; it says %q", out.String())
	}
	var tripOut strings.Builder
	if err := run([]string{
		"trip", "--gpx", writeStraightGPX(t), "--speed", "15",
		"--depart", "2026-12-13T06:00:00Z", "--now", "2026-12-13T06:00:00Z",
		filepath.Join(dir, fmName),
		"--accumulation", filepath.Join(dir, rtName),
		"--revisions", filepath.Join(dir, "revisions.json"),
	}, &tripOut); err != nil {
		t.Fatalf("the reinstalled pair does not evaluate: %v", err)
	}
}
