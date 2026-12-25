// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// refreshCmd asks KNMI directly for a newer forecast with the user's own
// Open Data key. It is the one command that reaches the network, and it
// reaches exactly one endpoint: no route, GPS position or travel schedule
// leaves this machine here, and no RainVector service is contacted or
// required (DESIGN.md 4.3, GLOSSARY "Direct access"). What it leaves behind
// are ordinary files that trip and compare evaluate fully offline.
type refreshCmd struct {
	Dir      string `help:"Directory the refreshed forecast is installed into. Defaults to rainvector/knmi inside the OS cache directory." type:"path"`
	APIURL   string `name:"api-url" default:"https://api.dataplatform.knmi.nl" help:"KNMI Open Data API endpoint. Reachable over HTTPS only, except a loopback URL for tests."`
	KeyFile  string `help:"File holding the personal KNMI Open Data API key, readable by nobody but its owner. Defaults to rainvector/knmi-open-data-api-key inside the OS configuration directory; KNMI_OPEN_DATA_API_KEY is honoured when no file is configured." type:"path"`
	Cache    string `help:"Refresh from a RainVector cache at this HTTPS address instead of from KNMI directly: one anonymous fetch of a forecast somebody else already verified and published (ADR 0003). Takes the place of the endpoint and the key, never in addition to them."`
	AuthFile string `name:"auth-file" type:"path" help:"File holding user:password for a cache whose reverse proxy asks for Basic Auth, readable by nobody but its owner. A cache credential belongs to the cache named by --cache and is never offered to KNMI or to another cache."`
}

// directAPIURL is the endpoint above spelled as a value, so the two ways of
// running this command can tell whether an endpoint was merely defaulted or
// actually named alongside --cache.
const directAPIURL = "https://api.dataplatform.knmi.nl"

// Discovery looks at the newest files the API lists (its page limit) and
// refuses to dig deeper than maxCandidates into them: a refresh that cannot
// find a sound pair in the newest few files has a provider problem, not a
// needle to hunt for (DESIGN.md 4.2).
const (
	discoveryPage        = 1000
	maxCandidates        = 4
	forecastNamePrefix   = "RAD_NL25_RAC_FM_"
	directStateFileName  = "direct.json"
	maxSecretFileBytes   = 4096
	maxStateFileBytes    = 1 << 20
	defaultKeyFileName   = "knmi-open-data-api-key"
	installedPermissions = 0o644 // the weather itself is CC BY; the key file is stricter
)

var forecastFileName = regexp.MustCompile(`^RAD_NL25_RAC_FM_(\d{12})\.h5$`)

func (cmd *refreshCmd) Run(host runContext) error {
	dir := cmd.Dir
	if dir == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return fmt.Errorf("no default directory for refreshed weather: pass --dir (%w)", err)
		}
		dir = filepath.Join(cache, "rainvector", "knmi")
	}
	ctx := context.Background()
	if cmd.Cache != "" {
		// A cache needs no provider key, so asking for one here would be a
		// needless secret in a path that does not need it — and naming a KNMI
		// endpoint beside --cache is a contradiction rather than a preference.
		if cmd.APIURL != directAPIURL || cmd.KeyFile != "" {
			return errors.New("--cache replaces direct access: name either a cache or a KNMI endpoint and key, not both")
		}
		credential, err := cacheCredential(cmd.AuthFile)
		if err != nil {
			return err
		}
		client, err := protocol.NewClient(cmd.Cache, credential)
		if err != nil {
			return err
		}
		// Only the CLI has a direct record, but it can name the same
		// bytes as a cache. Check it while cacheclient holds the lock.
		result, err := cacheclient.Refresh(ctx, client, dir, func(file string) bool {
			state, note := readInstalled(dir)
			if note != "" {
				return digestAddressedPayloadName.MatchString(file) // an unreadable record may still own this payload
			}
			if state.Snapshot.File != file {
				return false
			}
			_, err := os.Stat(filepath.Join(dir, file))
			return err == nil
		})
		if result.Verb != "" {
			printCacheAnswer(result.Verb, host.stdout, dir, result.State)
		}
		if result.Reported {
			printNotes(host.stdout, result.Notes)
		}
		return err
	}
	// A personal key is only ever offered to KNMI itself (or to a loopback
	// fake in the tests); an override that names any other endpoint is a
	// misconfiguration, not a feature (DESIGN.md 4.3).
	if err := opendata.EndpointAllowed(cmd.APIURL); err != nil {
		return err
	}
	key, err := providerKey(cmd.KeyFile)
	if err != nil {
		return err
	}
	client := &opendata.Client{BaseURL: cmd.APIURL, APIKey: key}
	return cmd.refresh(ctx, client, dir, host.stdout)
}

// refresh installs the newest forecast-and-mask pair whose publication
// records are originals and whose bytes pair cleanly, normalized into a
// snapshot payload: the pair's own bytes are not retained (ADR 0005). A
// candidate that fails on evidence leaves the installed snapshot untouched
// and sends the search one file back in time; a network failure ends the
// run, keeping the last usable forecast (DESIGN.md 4.2,
// docs/feasibility/knmi-domain-mask.md).
func (cmd *refreshCmd) refresh(ctx context.Context, client *opendata.Client, dir string, out io.Writer) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	unlock, err := fsutil.LockDir(dir)
	if err != nil {
		return err
	}
	defer unlock()
	pruneProviderStages(dir)
	state, note := readInstalled(dir)
	var notes []string
	if note != "" {
		notes = append(notes, note)
	}
	// The floor a new snapshot must clear is the age of the one this
	// directory's direct record answers with; a cache refresh's payloads
	// may share the directory but form their own source namespace (ADR
	// 0005's staleness rule, issue #26).
	installedReference := state.Snapshot.Reference
	haveInstalled := state.Snapshot.File != ""
	candidates, err := client.ListNewest(ctx, knmi.RadarForecastDataset, knmi.RadarForecastVersion, forecastNamePrefix, discoveryPage)
	if err != nil {
		return err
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
			return err
		}
		if installedCurrent(dir, state, candidate, mask) {
			verb := "current"
			if len(notes) > 0 {
				verb = "keeping" // newer files exist but none of them is sound evidence
			}
			printAnswer(verb, out, dir, state.Snapshot, candidate.Name, companion)
			printNotes(out, notes)
			return nil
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
		installed, err := installPair(ctx, client, dir, state.Snapshot.File, candidate, mask)
		if err == nil {
			pruneReplaced(dir, state.Snapshot.File, installed.File)
			printAnswer("refreshed", out, dir, installed, candidate.Name, companion)
			printNotes(out, notes)
			return nil
		}
		var refused *evidenceFailure
		if errors.As(err, &refused) {
			notes = append(notes, err.Error())
			continue
		}
		return err
	}
	if haveInstalled {
		if sound, reason := installedSound(dir, state); !sound {
			return fmt.Errorf("no newer KNMI file could be installed and the installed snapshot is not sound: %s", reason)
		}
		printAnswer("keeping", out, dir, state.Snapshot, installedForecastName(state), companionName(state.Snapshot.Reference))
		printNotes(out, notes)
		return nil
	}
	reasons := "KNMI listed no file of this product"
	if len(notes) > 0 {
		reasons = strings.Join(notes, "; ")
	}
	return fmt.Errorf("none of the newest KNMI files can become a snapshot: %s", reasons)
}

// installPair downloads one candidate pair, proves it before installing:
// the provider's records unchanged across the retrieval, the forecast
// naming the downloaded accumulation as its mask, and the pair surviving
// the domain-mask pairing the evaluator demands. Only then is the pair
// normalized with the publisher's own encoder and moved to its digest-
// addressed name before updating the record (DESIGN.md 4.2 step 3, ADR
// 0005's rule of content before manifest and its direct-access retention
// rule). It returns what the install put in place.
func installPair(ctx context.Context, client *opendata.Client, dir, previousFile string, forecast, mask opendata.File) (installedSnapshot, error) {
	forecastBytes, err := client.Download(ctx, knmi.RadarForecastDataset, knmi.RadarForecastVersion, forecast.Name)
	if err != nil {
		return installedSnapshot{}, err
	}
	maskBytes, err := client.Download(ctx, knmi.DomainMaskDataset, knmi.DomainMaskVersion, mask.Name)
	if err != nil {
		return installedSnapshot{}, err
	}
	// A file that the provider overwrote during the download has no
	// identity at all: both records are re-read and compared.
	for _, ask := range []struct {
		dataset, version string
		want             opendata.File
	}{{knmi.RadarForecastDataset, knmi.RadarForecastVersion, forecast}, {knmi.DomainMaskDataset, knmi.DomainMaskVersion, mask}} {
		now, err := client.Lookup(ctx, ask.dataset, ask.version, ask.want.Name)
		if err != nil {
			return installedSnapshot{}, err
		}
		if !now.Created.Equal(ask.want.Created) || !now.LastModified.Equal(ask.want.LastModified) || now.Size != ask.want.Size {
			return installedSnapshot{}, evidencef("%s: KNMI published a different revision of this file while it was downloading", ask.want.Name)
		}
	}

	// The provider's bytes are read from staging and never kept: they are
	// the input to the normalization, not what this machine retains.
	staged := fsutil.StagingName(dir, forecast.Name)
	if err := os.WriteFile(staged, forecastBytes, installedPermissions); err != nil {
		return installedSnapshot{}, err
	}
	defer os.Remove(staged)
	stagedMask := fsutil.StagingName(dir, mask.Name)
	if err := os.WriteFile(stagedMask, maskBytes, installedPermissions); err != nil {
		return installedSnapshot{}, err
	}
	defer os.Remove(stagedMask)

	product, err := knmi.Open(staged)
	if err != nil {
		return installedSnapshot{}, evidencef("%v", err)
	}
	// The provenance must name its files by the names KNMI publishes them
	// under, not by the staging paths this install happened to open.
	product.Source.Name = forecast.Name
	companion, err := product.DomainMaskFilename()
	if err != nil {
		return installedSnapshot{}, evidencef("%s: %v", forecast.Name, err)
	}
	if companion != mask.Name {
		return installedSnapshot{}, evidencef("%s says its accumulation is %s, but KNMI supplied %s", forecast.Name, companion, mask.Name)
	}
	observation, err := knmi.Open(stagedMask)
	if err != nil {
		return installedSnapshot{}, evidencef("%v", err)
	}
	observation.Source.Name = mask.Name
	masked, err := product.WithDomainMask(observation, providerRevision(forecast), providerRevision(mask))
	if err != nil {
		return installedSnapshot{}, evidencef("%s and %s cannot be paired: %v", forecast.Name, mask.Name, err)
	}
	// One normalization with the cache publisher: these bytes are what an
	// ingestion run would have published for this same pair (ADR 0005).
	normalized, err := snapshot.KNMI(product, masked)
	if err != nil {
		return installedSnapshot{}, evidencef("%s cannot become a snapshot: %v", forecast.Name, err)
	}
	payload, err := snapshot.Encode(normalized)
	if err != nil {
		return installedSnapshot{}, evidencef("%s cannot become a snapshot: %v", forecast.Name, err)
	}
	digest := snapshot.PayloadDigest(payload)
	name := snapshot.PayloadFileName(digest)
	stagedPayload := fsutil.StagingName(dir, name)
	if err := os.WriteFile(stagedPayload, payload, installedPermissions); err != nil {
		return installedSnapshot{}, err
	}
	defer os.Remove(stagedPayload)
	// The staged payload proves itself before anything points at it:
	// opening it re-checks the body digest it declares, and every step
	// must decode — the same rule the cache path applies to a payload it
	// downloaded. A snapshot that cannot be read back is a refused
	// candidate, never an installed surprise.
	raw, err := fsutil.ReadLimited(stagedPayload, snapshot.MaxPayloadBytes)
	if err != nil {
		return installedSnapshot{}, err
	}
	opened, err := snapshot.Open(raw)
	if err != nil {
		return installedSnapshot{}, evidencef("the snapshot made from %s cannot be read back: %v", forecast.Name, err)
	}
	// V1 requires the whole Netherlands domain and horizon. A shortened
	// forecast can pass its internal checks without replacing a full one.
	if err := snapshot.KNMIRadarDomain.Check(opened); err != nil {
		return installedSnapshot{}, evidencef("the snapshot made from %s is not what this region publishes: %v", forecast.Name, err)
	}
	grid := opened.Weather()
	for step := range grid.Steps {
		if _, err := grid.Steps[step].Values(); err != nil {
			return installedSnapshot{}, evidencef("the snapshot made from %s cannot decode step %d: %v", forecast.Name, step+1, err)
		}
	}

	// Reading back a valid snapshot alone does not prove that the bytes
	// on disk are the ones this digest-addressed name promises.
	got, err := fsutil.FileDigest(stagedPayload)
	if err != nil {
		return installedSnapshot{}, err
	}
	if got != digest {
		return installedSnapshot{}, evidencef("the snapshot made from %s has a digest mismatch on disk: got %s, want %s", forecast.Name, got, digest)
	}

	// A crash between renaming the payload and writing the record leaves
	// the old snapshot named and usable. Without a record, the new file
	// is indistinguishable from a user's copy; a later install of the
	// same bytes can adopt it under the same name.
	path := filepath.Join(dir, name)
	_, statErr := os.Lstat(path)
	if err := os.Rename(stagedPayload, path); err != nil {
		return installedSnapshot{}, err
	}
	next := directRecord{
		Snapshot: installedSnapshot{
			File:      name,
			SHA256:    digest,
			Reference: opened.ReferenceTime(),
		},
		Sources: map[string]installedSource{
			forecast.Name: newInstalledSource(forecast),
			mask.Name:     newInstalledSource(mask),
		},
	}
	if err := writeInstalled(dir, next); err != nil {
		// A returned failure can undo this rename only if it introduced
		// a file no record needs. A copy already at this name is not ours
		// to remove, and a same-digest reinstall may have repaired a file.
		if name != previousFile && os.IsNotExist(statErr) && !cacheMayNeedPayload(dir, name) {
			os.Remove(path)
		}
		return installedSnapshot{}, err
	}
	return next.Snapshot, nil
}

// Both publisher objects and files installed by refresh name the digest
// of their bytes. The prefix tells the formats apart, not who owns a file.
var digestAddressedPayloadName = regexp.MustCompile(`^(?:snapshot-)?([0-9a-f]{64})\.bin\.zz$`)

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

// The previous direct record is our only evidence that a payload reached
// this directory by way of a direct refresh. A cache can still need that
// file, even if its book is unreadable (issue #1 story 40).
func pruneReplaced(dir, replaced, keep string) {
	if replaced == keep || !strings.HasPrefix(replaced, "snapshot-") || !digestAddressedPayloadName.MatchString(replaced) {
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

// directRecord is direct mode's install record: the one snapshot payload
// that answers for this directory's weather, and the provider publication
// records those bytes were normalized from. The full provenance — dataset
// names and versions, file identifiers, provider revision records, source
// content hashes and the normalization version — lives inside the payload
// itself; the record adds only the local bookkeeping that lets a refresh
// answer "current" or "keeping" without reading the weather (ADR 0005,
// issue #26). A pre-cutover revisions.json is not read: direct-mode caches
// are not migrated, and one explicit refresh populates the new layout.
type directRecord struct {
	Snapshot installedSnapshot          `json:"snapshot"`
	Sources  map[string]installedSource `json:"sources"`
}

// installedSnapshot is the installed snapshot: named after its own digest,
// and weighed against that digest before a refresh calls it current or
// sound.
type installedSnapshot struct {
	File      string    `json:"file"`
	SHA256    string    `json:"sha256"`
	Reference time.Time `json:"reference"`
}

// installedSource is one provider file's publication record, kept beside
// the snapshot it was made from so a refresh can tell an unchanged listing
// from a correction without downloading. Bracketed attests that a
// corrected file's bytes were fetched between two unchanged record reads —
// the same fact the payload's provenance states (#11).
type installedSource struct {
	Size         int64     `json:"size"`
	Created      time.Time `json:"created"`
	LastModified time.Time `json:"lastModified"`
	Bracketed    bool      `json:"bracketed,omitempty"`
}

func newInstalledSource(file opendata.File) installedSource {
	return installedSource{
		Size:         file.Size,
		Created:      file.Created,
		LastModified: file.LastModified,
		Bracketed:    !file.Original(),
	}
}

// installedCurrent compares the provider's current records with the
// installed ones, and asks the installed payload's file — not the source
// files, which are no longer here — whether it still matches its recorded
// digest.
func installedCurrent(dir string, state directRecord, forecast, mask opendata.File) bool {
	if state.Snapshot.File == "" || state.Snapshot.SHA256 == "" {
		return false
	}
	for _, ask := range []opendata.File{forecast, mask} {
		record, ok := state.Sources[ask.Name]
		if !ok || record.Size != ask.Size ||
			!record.Created.Equal(ask.Created) || !record.LastModified.Equal(ask.LastModified) {
			return false
		}
	}
	digest, err := fsutil.FileDigest(filepath.Join(dir, state.Snapshot.File))
	return err == nil && digest == state.Snapshot.SHA256
}

func readInstalled(dir string) (directRecord, string) {
	raw, err := fsutil.ReadLimited(filepath.Join(dir, directStateFileName), maxStateFileBytes)
	if os.IsNotExist(err) {
		return directRecord{}, ""
	}
	if err != nil {
		return directRecord{}, fmt.Sprintf("%s could not be read (%v); installed files will be verified again", directStateFileName, err)
	}
	var state directRecord
	if err := json.Unmarshal(raw, &state); err != nil {
		return directRecord{}, fmt.Sprintf("%s could not be parsed (%v); installed files will be verified again", directStateFileName, err)
	}
	return state, ""
}

func writeInstalled(dir string, state directRecord) error {
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	staged := fsutil.StagingName(dir, directStateFileName)
	defer os.Remove(staged)
	if err := os.WriteFile(staged, raw, installedPermissions); err != nil {
		return err
	}
	return os.Rename(staged, filepath.Join(dir, directStateFileName))
}

// installedForecastName names the provider file the record says the
// installed snapshot was made from, so a keeping answer can say what it is
// keeping the weather of.
func installedForecastName(state directRecord) string {
	for name := range state.Sources {
		if forecastFileName.MatchString(name) {
			return name
		}
	}
	return ""
}

// installedSound checks that the recorded snapshot is still present and
// still the bytes it names — the claim "keeping" is only honest if it
// describes a snapshot that is really there.
func installedSound(dir string, state directRecord) (bool, string) {
	if state.Snapshot.File == "" {
		return false, "no snapshot is recorded here"
	}
	digest, err := fsutil.FileDigest(filepath.Join(dir, state.Snapshot.File))
	if err != nil {
		return false, fmt.Sprintf("%s is missing (%v)", state.Snapshot.File, err)
	}
	if digest != state.Snapshot.SHA256 {
		return false, fmt.Sprintf("%s no longer matches its recorded digest", state.Snapshot.File)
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

// evidenceFailure marks a candidate that is refused on evidence, as opposed
// to a provider that failed to deliver one at all: the candidate loop
// records the reason and steps back in time, while a network failure ends
// the run where it is.
type evidenceFailure struct{ reason string }

func (e *evidenceFailure) Error() string { return e.reason }

func evidencef(format string, args ...any) *evidenceFailure {
	return &evidenceFailure{fmt.Sprintf(format, args...)}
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

func printAnswer(verb string, out io.Writer, dir string, payload installedSnapshot, forecast, mask string) {
	fmt.Fprintf(out, "%s snapshot reference=%s age=%s\n", verb, formatTime(payload.Reference), wallClock().Sub(payload.Reference).Truncate(time.Second))
	fmt.Fprintf(out, "snapshot=%s\n", filepath.Join(dir, payload.File))
	fmt.Fprintf(out, "sources=%s %s\n", forecast, mask)
	fmt.Fprintf(out, "record=%s\n", filepath.Join(dir, directStateFileName))
}

func printNotes(out io.Writer, notes []string) {
	for _, note := range notes {
		fmt.Fprintf(out, "note: %s\n", note)
	}
}

// providerKey resolves the personal key from protected local configuration:
// an explicit file, the conventional file in the user configuration
// directory, or the environment (DESIGN.md 4.3: CLI users may use an
// environment variable or a protected credential file — never an embedded
// or shared credential).
func providerKey(keyFile string) (string, error) {
	if keyFile == "" {
		if config, err := os.UserConfigDir(); err == nil {
			candidate := filepath.Join(config, "rainvector", defaultKeyFileName)
			if _, err := os.Stat(candidate); err == nil {
				keyFile = candidate
			}
		}
	}
	if keyFile != "" {
		// A key is one token, so the whitespace a hand-edited file tends to carry at
		// its ends is stripped here rather than in the reader, which also serves
		// credentials whose spaces are part of the secret.
		key, err := readSecretFile(keyFile)
		if err != nil {
			return "", err
		}
		if key = strings.TrimSpace(key); key == "" {
			return "", fmt.Errorf("%s holds no key", keyFile)
		}
		return key, nil
	}
	if key := strings.TrimSpace(os.Getenv("KNMI_OPEN_DATA_API_KEY")); key != "" {
		return key, nil
	}
	return "", fmt.Errorf("no KNMI Open Data API key: set KNMI_OPEN_DATA_API_KEY, write the key to $XDG_CONFIG_HOME/rainvector/%s readable only by you, or pass --key-file", defaultKeyFileName)
}
