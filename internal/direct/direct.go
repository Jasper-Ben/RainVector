// SPDX-License-Identifier: MIT

// Package direct is the direct-access half of a refresh: the candidate loop
// that asks the KNMI Open Data API with a personal key, pairs a forecast
// with the accumulation that masks it, and installs one normalized snapshot
// (DESIGN.md 4.3, GLOSSARY "Direct access"). It is shared by every adapter
// that holds a key — the CLI and the Android binding are two callers of one
// set of rules, because a machine holding two opinions about which snapshot
// answers for the provider is two machines (DESIGN.md 9).
//
// Nothing here prints, and nothing here chooses a weather source: a Result
// says what happened and every adapter says it in its own voice. What an
// explicit refresh leaves behind is one payload addressed by the digest of
// its own bytes, plus the provider's publication records those bytes were
// normalized from: the provider's pair is the input to the normalization,
// never what this machine retains (ADR 0005's direct-access retention rule,
// issue #26 — direct mode keeps snapshots and nothing else, so the phone's
// weather and the server's are one format read the same offline reader).
//
// Failure never touches what stands installed: the payload proves itself in
// staging before it is renamed into place, the record is written last, and
// every refusal names what it refused.
package direct

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/fsutil"
	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

const (
	// RecordName is direct mode's install record: the one snapshot payload
	// that answers for this directory's weather, and the provider
	// publication records those bytes were normalized from. The full
	// provenance — dataset names and versions, file identifiers, provider
	// revision records, source content hashes and the normalization
	// version — lives inside the payload itself; the record adds only the
	// local bookkeeping that lets a refresh answer "current" or "keeping"
	// without reading the weather (ADR 0005, issue #26). A pre-cutover
	// revisions.json is not read: direct-mode caches are not migrated, and
	// one explicit refresh populates the new layout.
	RecordName = "direct.json"

	discoveryPage        = 1000
	maxCandidates        = 4
	forecastNamePrefix   = "RAD_NL25_RAC_FM_"
	installedPermissions = 0o644 // the weather itself is CC BY; the record is ordinary
	maxRecordBytes       = 1 << 20
)

// SourceName is the canonical spelling of the source direct access is: the
// KNMI Open Data endpoint read the way every cache address is read, so the
// source has one name wherever a record or an answer names it, and that
// name is no cache's to be confused with (issue #1 story 40's canonical
// rule applied to a source nobody types an address for).
var SourceName = func() string {
	parsed, err := protocol.Address(opendata.DefaultAPIURL)
	if err != nil {
		// The endpoint is a constant of this module; an address it cannot
		// read is a bug in this file, not something a caller can cause.
		panic("direct: the KNMI Open Data endpoint is not an address: " + err.Error())
	}
	return parsed.String()
}()

var forecastFileName = regexp.MustCompile(`^RAD_NL25_RAC_FM_(\d{12})\.h5$`)

// Snapshot is the installed snapshot: named after its own digest, and
// weighed against that digest before a refresh calls it current or sound.
type Snapshot struct {
	File      string    `json:"file"`
	SHA256    string    `json:"sha256"`
	Reference time.Time `json:"reference"`
}

// Source is one provider file's publication record, kept beside the
// snapshot it was made from so a refresh can tell an unchanged listing from
// a correction without downloading. Bracketed attests that a corrected
// file's bytes were fetched between two unchanged record reads — the same
// fact the payload's provenance states (#11).
type Source struct {
	Size         int64     `json:"size"`
	Created      time.Time `json:"created"`
	LastModified time.Time `json:"lastModified"`
	Bracketed    bool      `json:"bracketed,omitempty"`
}

// Record is direct mode's install record: what stands installed, and the
// provider records it was normalized from.
type Record struct {
	Snapshot Snapshot          `json:"snapshot"`
	Sources  map[string]Source `json:"sources"`
}

func newSource(file opendata.File) Source {
	return Source{
		Size:         file.Size,
		Created:      file.Created,
		LastModified: file.LastModified,
		Bracketed:    !file.Original(),
	}
}

// ReadRecord loads what a directory remembers of its direct install, and
// says what it could not make of while trying.
func ReadRecord(dir string) (Record, string) {
	raw, err := fsutil.ReadLimited(filepath.Join(dir, RecordName), maxRecordBytes)
	if os.IsNotExist(err) {
		return Record{}, ""
	}
	if err != nil {
		return Record{}, fmt.Sprintf("%s could not be read (%v); installed files will be verified again", RecordName, err)
	}
	var record Record
	if err := json.Unmarshal(raw, &record); err != nil {
		return Record{}, fmt.Sprintf("%s could not be parsed (%v); installed files will be verified again", RecordName, err)
	}
	return record, ""
}

func writeRecord(dir string, record Record) error {
	raw, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	staged := fsutil.StagingName(dir, RecordName)
	defer os.Remove(staged)
	if err := os.WriteFile(staged, raw, installedPermissions); err != nil {
		return err
	}
	return os.Rename(staged, filepath.Join(dir, RecordName))
}

// Result is a refresh's answer as data: the verb every adapter has printed
// with ("refreshed", "current", "keeping"), the snapshot the answer
// describes, the provider files it was made from, and the notes beside it.
// A refresh that failed returns no Result: its error is the answer, and the
// installed snapshot is whatever ReadRecord still names.
type Result struct {
	Verb         string
	Snapshot     Snapshot
	Forecast     string
	Accumulation string
	Notes        []string
}

// Refresh installs the newest forecast-and-mask pair whose publication
// records are originals and whose bytes pair cleanly, normalized into a
// snapshot payload: the pair's own bytes are not retained (ADR 0005). A
// candidate that fails on evidence leaves the installed snapshot untouched
// and sends the search one file back in time; a network failure ends the
// run, keeping the last usable forecast (DESIGN.md 4.2,
// docs/feasibility/knmi-domain-mask.md).
func Refresh(ctx context.Context, client *opendata.Client, dir string) (Result, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Result{}, err
	}
	unlock, err := fsutil.LockDir(dir)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	pruneProviderStages(dir)
	record, note := ReadRecord(dir)
	var notes []string
	if note != "" {
		notes = append(notes, note)
	}
	// The floor a new snapshot must clear is the age of the one this
	// directory's direct record answers with; a cache refresh's payloads
	// may share the directory but form their own source namespace (ADR
	// 0005's staleness rule, issue #26).
	installedReference := record.Snapshot.Reference
	haveInstalled := record.Snapshot.File != ""
	candidates, err := client.ListNewest(ctx, knmi.RadarForecastDataset, knmi.RadarForecastVersion, forecastNamePrefix, discoveryPage)
	if err != nil {
		return Result{}, err
	}
	considered := 0
	for _, candidate := range candidates {
		if considered == maxCandidates {
			break
		}
		considered++
		reference, ok := forecastTime(candidate.Name)
		if !ok {
			continue // not a file of this product; nothing was listed to guess about
		}
		if !installedReference.IsZero() && reference.Before(installedReference) {
			// Never move the installed snapshot back in time (ADR 0005):
			// an older file, however sound, is not what this command is
			// for once a newer one stands installed.
			continue
		}
		companion := companionName(reference)
		mask, err := client.Lookup(ctx, knmi.DomainMaskDataset, knmi.DomainMaskVersion, companion)
		var missing *opendata.NotFoundError
		if errors.As(err, &missing) {
			notes = append(notes, fmt.Sprintf("%s: KNMI no longer lists accumulation %s", candidate.Name, companion))
			continue
		}
		if err != nil {
			return Result{}, err
		}
		if installedCurrent(dir, record, candidate, mask) {
			verb := "current"
			if len(notes) > 0 {
				verb = "keeping" // newer files exist but none of them is sound evidence
			}
			return Result{Verb: verb, Snapshot: record.Snapshot, Forecast: candidate.Name, Accumulation: mask.Name, Notes: notes}, nil
		}
		if !candidate.Original() || !mask.Original() {
			// A corrected file proves nothing from its record's history, so
			// the install below has to prove the pairing from what it can
			// see: records that do not move across the download, and bytes
			// whose own times and cells bind the pair to the minutes their
			// names claim (#11, the fog #9 left).
			for _, name := range correctedNames(candidate, mask) {
				notes = append(notes, fmt.Sprintf("%s: KNMI corrected this file after publication; installing it on this retrieval's bracketed records", name))
			}
		}
		installed, err := installPair(ctx, client, dir, record.Snapshot.File, candidate, mask)
		if err == nil {
			pruneReplaced(dir, record.Snapshot.File, installed.File)
			return Result{Verb: "refreshed", Snapshot: installed, Forecast: candidate.Name, Accumulation: mask.Name, Notes: notes}, nil
		}
		var refused *EvidenceFailure
		if errors.As(err, &refused) {
			notes = append(notes, err.Error())
			continue
		}
		return Result{}, err
	}
	if haveInstalled {
		if sound, reason := installedSound(dir, record); !sound {
			return Result{}, fmt.Errorf("no newer KNMI file could be installed and the installed snapshot is not sound: %s", reason)
		}
		return Result{Verb: "keeping", Snapshot: record.Snapshot,
			Forecast:     record.ForecastName(),
			Accumulation: companionName(record.Snapshot.Reference),
			Notes:        notes}, nil
	}
	reasons := "KNMI listed no file of this product"
	if len(notes) > 0 {
		reasons = strings.Join(notes, "; ")
	}
	return Result{}, &EvidenceFailure{fmt.Sprintf("none of the newest KNMI files can become a snapshot: %s", reasons)}
}

// installPair downloads one candidate pair, proves it before installing:
// the provider's records unchanged across the retrieval, the forecast
// naming the downloaded accumulation as its mask, and the pair surviving
// the domain-mask pairing the evaluator demands. Only then is the pair
// normalized with the publisher's own encoder and moved to its digest-
// addressed name before updating the record (DESIGN.md 4.2 step 3, ADR
// 0005's rule of content before manifest and its direct-access retention
// rule). It returns what the install put in place.
func installPair(ctx context.Context, client *opendata.Client, dir, previousFile string, forecast, mask opendata.File) (Snapshot, error) {
	forecastBytes, err := client.Download(ctx, knmi.RadarForecastDataset, knmi.RadarForecastVersion, forecast.Name)
	if err != nil {
		return Snapshot{}, err
	}
	maskBytes, err := client.Download(ctx, knmi.DomainMaskDataset, knmi.DomainMaskVersion, mask.Name)
	if err != nil {
		return Snapshot{}, err
	}
	// A file that the provider overwrote during the download has no
	// identity at all: both records are re-read and compared.
	for _, ask := range []struct {
		dataset, version string
		want             opendata.File
	}{{knmi.RadarForecastDataset, knmi.RadarForecastVersion, forecast}, {knmi.DomainMaskDataset, knmi.DomainMaskVersion, mask}} {
		now, err := client.Lookup(ctx, ask.dataset, ask.version, ask.want.Name)
		if err != nil {
			return Snapshot{}, err
		}
		if !now.Created.Equal(ask.want.Created) || !now.LastModified.Equal(ask.want.LastModified) || now.Size != ask.want.Size {
			return Snapshot{}, evidencef("%s: KNMI published a different revision of this file while it was downloading", ask.want.Name)
		}
	}

	// The provider's bytes are read from staging and never kept: they are
	// the input to the normalization, not what this machine retains.
	staged := fsutil.StagingName(dir, forecast.Name)
	if err := os.WriteFile(staged, forecastBytes, installedPermissions); err != nil {
		return Snapshot{}, err
	}
	defer os.Remove(staged)
	stagedMask := fsutil.StagingName(dir, mask.Name)
	if err := os.WriteFile(stagedMask, maskBytes, installedPermissions); err != nil {
		return Snapshot{}, err
	}
	defer os.Remove(stagedMask)

	product, err := knmi.Open(staged)
	if err != nil {
		return Snapshot{}, evidencef("%v", err)
	}
	// The provenance must name its files by the names KNMI publishes them
	// under, not by the staging paths this install happened to open.
	product.Source.Name = forecast.Name
	companion, err := product.DomainMaskFilename()
	if err != nil {
		return Snapshot{}, evidencef("%s: %v", forecast.Name, err)
	}
	if companion != mask.Name {
		return Snapshot{}, evidencef("%s says its accumulation is %s, but KNMI supplied %s", forecast.Name, companion, mask.Name)
	}
	observation, err := knmi.Open(stagedMask)
	if err != nil {
		return Snapshot{}, evidencef("%v", err)
	}
	observation.Source.Name = mask.Name
	masked, err := product.WithDomainMask(observation, providerRevision(forecast), providerRevision(mask))
	if err != nil {
		return Snapshot{}, evidencef("%s and %s cannot be paired: %v", forecast.Name, mask.Name, err)
	}
	// One normalization with the cache publisher: these bytes are what an
	// ingestion run would have published for this same pair (ADR 0005).
	normalized, err := snapshot.KNMI(product, masked)
	if err != nil {
		return Snapshot{}, evidencef("%s cannot become a snapshot: %v", forecast.Name, err)
	}
	payload, err := snapshot.Encode(normalized)
	if err != nil {
		return Snapshot{}, evidencef("%s cannot become a snapshot: %v", forecast.Name, err)
	}
	digest := snapshot.PayloadDigest(payload)
	name := snapshot.PayloadFileName(digest)
	stagedPayload := fsutil.StagingName(dir, name)
	if err := os.WriteFile(stagedPayload, payload, installedPermissions); err != nil {
		return Snapshot{}, err
	}
	defer os.Remove(stagedPayload)
	// The staged payload proves itself before anything points at it:
	// opening it re-checks the body digest it declares, and every step
	// must decode — the same rule the cache path applies to a payload it
	// downloaded. A snapshot that cannot be read back is a refused
	// candidate, never an installed surprise.
	raw, err := fsutil.ReadLimited(stagedPayload, snapshot.MaxPayloadBytes)
	if err != nil {
		return Snapshot{}, err
	}
	opened, err := snapshot.Open(raw)
	if err != nil {
		return Snapshot{}, evidencef("the snapshot made from %s cannot be read back: %v", forecast.Name, err)
	}
	// V1 requires the whole Netherlands domain and horizon. A shortened
	// forecast can pass its internal checks without replacing a full one.
	if err := snapshot.KNMIRadarDomain.Check(opened); err != nil {
		return Snapshot{}, evidencef("the snapshot made from %s is not what this region publishes: %v", forecast.Name, err)
	}
	grid := opened.Weather()
	for step := range grid.Steps {
		if _, err := grid.Steps[step].Values(); err != nil {
			return Snapshot{}, evidencef("the snapshot made from %s cannot decode step %d: %v", forecast.Name, step+1, err)
		}
	}

	// Reading back a valid snapshot alone does not prove that the bytes
	// on disk are the ones this digest-addressed name promises.
	got, err := fsutil.FileDigest(stagedPayload)
	if err != nil {
		return Snapshot{}, err
	}
	if got != digest {
		return Snapshot{}, evidencef("the snapshot made from %s has a digest mismatch on disk: got %s, want %s", forecast.Name, got, digest)
	}

	// A crash between renaming the payload and writing the record leaves
	// the old snapshot named and usable. Without a record, the new file
	// is indistinguishable from a user's copy; a later install of the
	// same bytes can adopt it under the same name.
	path := filepath.Join(dir, name)
	_, statErr := os.Lstat(path)
	if err := os.Rename(stagedPayload, path); err != nil {
		return Snapshot{}, err
	}
	next := Record{
		Snapshot: Snapshot{
			File:      name,
			SHA256:    digest,
			Reference: opened.ReferenceTime(),
		},
		Sources: map[string]Source{
			forecast.Name: newSource(forecast),
			mask.Name:     newSource(mask),
		},
	}
	if err := writeRecord(dir, next); err != nil {
		// A returned failure can undo this rename only if it introduced
		// a file no record needs. A copy already at this name is not ours
		// to remove, and a same-digest reinstall may have repaired a file.
		if name != previousFile && os.IsNotExist(statErr) && !cacheMayNeedPayload(dir, name) {
			os.Remove(path)
		}
		return Snapshot{}, err
	}
	return next.Snapshot, nil
}

// ProtectPayloads hands a cache refresh the check that keeps a direct
// install out of its pruning: the previous direct record is our only
// evidence that a payload reached this directory by way of a direct
// refresh, and a cache must not reclaim what another source's record names
// (issue #1 story 40). An unreadable record may still own a payload, so
// the refusal is kept even when the record cannot be read.
func ProtectPayloads(dir string) func(string) bool {
	return func(file string) bool {
		record, note := ReadRecord(dir)
		if note != "" {
			_, named := snapshot.PayloadNameDigest(file)
			return named // an unreadable record may still own this payload
		}
		if record.Snapshot.File != file {
			return false
		}
		_, err := os.Stat(filepath.Join(dir, file))
		return err == nil
	}
}

// Only the two provider datasets' fsutil.StagingName files are ours to
// reclaim; the user's ordinary HDF5 files are not ours to touch.
var providerStagingName = regexp.MustCompile(`^\.RAD_NL25_RAC_(FM|RT)_[0-9]{12}\.h5\.[0-9]+-[0-9]+\.part$`)

// Under the directory lock, before any downloads, a provider stage can
// only belong to an interrupted refresh. It cannot belong to a cache book.
func pruneProviderStages(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.Type().IsRegular() && providerStagingName.MatchString(entry.Name()) {
			os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

func pruneReplaced(dir, replaced, keep string) {
	if replaced == keep {
		return
	}
	if _, named := snapshot.PayloadNameDigest(replaced); !named || !strings.HasPrefix(replaced, "snapshot-") {
		return
	}
	if cacheMayNeedPayload(dir, replaced) {
		return
	}
	path := filepath.Join(dir, replaced)
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		os.Remove(path)
	}
}

func cacheMayNeedPayload(dir, file string) bool {
	book, note := cacheclient.ReadBook(dir)
	return note != "" || book.References(file, "")
}

// installedCurrent compares the provider's current records with the
// installed ones, and asks the installed payload's file — not the source
// files, which are no longer here — whether it still matches its recorded
// digest.
func installedCurrent(dir string, record Record, forecast, mask opendata.File) bool {
	if record.Snapshot.File == "" || record.Snapshot.SHA256 == "" {
		return false
	}
	for _, ask := range []opendata.File{forecast, mask} {
		source, ok := record.Sources[ask.Name]
		if !ok || source.Size != ask.Size ||
			!source.Created.Equal(ask.Created) || !source.LastModified.Equal(ask.LastModified) {
			return false
		}
	}
	digest, err := fsutil.FileDigest(filepath.Join(dir, record.Snapshot.File))
	return err == nil && digest == record.Snapshot.SHA256
}

// ForecastName names the provider file the record says the installed
// snapshot was made from, so an answer can say what it is keeping the
// weather of, and a reader can name the file without opening the payload.
func (r Record) ForecastName() string {
	for name := range r.Sources {
		if forecastFileName.MatchString(name) {
			return name
		}
	}
	return ""
}

// installedSound checks that the recorded snapshot is still present and
// still the bytes it names — the claim "keeping" is only honest if it
// describes a snapshot that is really there.
func installedSound(dir string, record Record) (bool, string) {
	if record.Snapshot.File == "" {
		return false, "no snapshot is recorded here"
	}
	digest, err := fsutil.FileDigest(filepath.Join(dir, record.Snapshot.File))
	if err != nil {
		return false, fmt.Sprintf("%s is missing (%v)", record.Snapshot.File, err)
	}
	if digest != record.Snapshot.SHA256 {
		return false, fmt.Sprintf("%s no longer matches its recorded digest", record.Snapshot.File)
	}
	return true, ""
}

// providerRevision states a provider record as the pairing check reads it,
// attested by the bracket installPair just completed: installPair re-reads
// every record after every download and refuses the pair unless the records
// never moved, so the bytes at hand are what the provider served under these
// names throughout, original or corrected.
func providerRevision(file opendata.File) knmi.FileRevision {
	return knmi.FileRevision{Size: file.Size, Created: file.Created, LastModified: file.LastModified, Bracketed: true}
}

// EvidenceFailure marks a candidate that is refused on evidence, as opposed
// to a provider that failed to deliver one at all: the candidate loop
// records the reason and steps back in time, while a network failure ends
// the run where it is. When every candidate of the newest page was refused
// and nothing could be installed, the error an adapter receives is one of
// these, naming every refusal — which is how an answer can say "the
// provider's own files were not usable" apart from "the provider could not
// be reached" (issue #17 criterion 2).
type EvidenceFailure struct{ reason string }

func (e *EvidenceFailure) Error() string { return e.reason }

func evidencef(format string, args ...any) *EvidenceFailure {
	return &EvidenceFailure{fmt.Sprintf(format, args...)}
}

func correctedNames(forecast, mask opendata.File) []string {
	var names []string
	if !forecast.Original() {
		names = append(names, forecast.Name)
	}
	if !mask.Original() {
		names = append(names, mask.Name)
	}
	return names
}

func forecastTime(name string) (time.Time, bool) {
	match := forecastFileName.FindStringSubmatch(name)
	if match == nil {
		return time.Time{}, false
	}
	at, err := time.Parse("200601021504", match[1])
	if err != nil || !at.Equal(at.Truncate(5*time.Minute)) {
		return time.Time{}, false
	}
	return at.UTC(), true
}

func companionName(reference time.Time) string {
	return "RAD_NL25_RAC_RT_" + reference.UTC().Format("200601021504") + ".h5"
}
