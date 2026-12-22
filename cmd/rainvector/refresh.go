// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
)

// refreshCmd asks KNMI directly for a newer forecast with the user's own
// Open Data key. It is the one command that reaches the network, and it
// reaches exactly one endpoint: no route, GPS position or travel schedule
// leaves this machine here, and no RainVector service is contacted or
// required (DESIGN.md 4.3, GLOSSARY "Direct access"). What it leaves behind
// are ordinary files that trip and compare evaluate fully offline.
type refreshCmd struct {
	Dir     string `help:"Directory the refreshed forecast is installed into. Defaults to rainvector/knmi inside the OS cache directory." type:"path"`
	APIURL  string `name:"api-url" default:"https://api.dataplatform.knmi.nl" help:"KNMI Open Data API endpoint. Reachable over HTTPS only, except a loopback URL for tests."`
	KeyFile string `help:"File holding the personal KNMI Open Data API key, readable by nobody but its owner. Defaults to rainvector/knmi-open-data-api-key inside the OS configuration directory; KNMI_OPEN_DATA_API_KEY is honoured when no file is configured." type:"path"`
	Cache   string `help:"Refresh from a RainVector cache at this HTTPS address instead of from KNMI directly: one anonymous fetch of a forecast somebody else already verified and published (ADR 0003). Takes the place of the endpoint and the key, never in addition to them."`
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
	revisionsFileName    = "revisions.json"
	maxKeyFileBytes      = 4096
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
		client, err := protocol.NewClient(cmd.Cache, protocol.Credential{})
		if err != nil {
			return err
		}
		return refreshCache(ctx, client, dir, host.stdout)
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
// records are originals and whose bytes pair cleanly. A candidate that fails
// on evidence leaves the installed files untouched and sends the search one
// file back in time; a network failure ends the run, keeping the last usable
// forecast (DESIGN.md 4.2, docs/feasibility/knmi-domain-mask.md).
func (cmd *refreshCmd) refresh(ctx context.Context, client *opendata.Client, dir string, out io.Writer) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	unlock, err := lockDir(dir)
	if err != nil {
		return err
	}
	defer unlock()
	state, note := readInstalled(dir)
	var notes []string
	if note != "" {
		notes = append(notes, note)
	}
	installed, installedReference, haveInstalled := installedPair(state)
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
		if installed != "" && reference.Before(installedReference) {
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
			printAnswer(verb, out, dir, candidate.Name, companion, reference)
			printNotes(out, notes)
			return nil
		}
		if !candidate.Original() || !mask.Original() {
			for _, name := range correctedNames(candidate, mask) {
				notes = append(notes, fmt.Sprintf("%s: KNMI corrected this file after publication; a corrected file can no longer prove a pairing", name))
			}
			continue
		}
		err = installPair(ctx, client, dir, state, candidate, mask)
		if err == nil {
			printAnswer("refreshed", out, dir, candidate.Name, companion, reference)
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
			return fmt.Errorf("no newer KNMI file could be installed and the installed weather is not sound: %s", reason)
		}
		printAnswer("keeping", out, dir, installed, companionName(installedReference), installedReference)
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
// naming the downloaded accumulation as its mask, and the pair surviving the
// domain-mask pairing the evaluator demands. Only then are the bytes put in
// place and the records recorded (DESIGN.md 4.2 step 3, ADR 0005's rule of
// content before manifest).
func installPair(ctx context.Context, client *opendata.Client, dir string, state installedState, forecast, mask opendata.File) error {
	forecastBytes, err := client.Download(ctx, knmi.RadarForecastDataset, knmi.RadarForecastVersion, forecast.Name)
	if err != nil {
		return err
	}
	maskBytes, err := client.Download(ctx, knmi.DomainMaskDataset, knmi.DomainMaskVersion, mask.Name)
	if err != nil {
		return err
	}
	// A file that the provider overwrote during the download has no
	// identity at all: both records are re-read and compared.
	for _, ask := range []struct {
		dataset, version string
		want             opendata.File
	}{{knmi.RadarForecastDataset, knmi.RadarForecastVersion, forecast}, {knmi.DomainMaskDataset, knmi.DomainMaskVersion, mask}} {
		now, err := client.Lookup(ctx, ask.dataset, ask.version, ask.want.Name)
		if err != nil {
			return err
		}
		if !now.Created.Equal(ask.want.Created) || !now.LastModified.Equal(ask.want.LastModified) || now.Size != ask.want.Size {
			return evidencef("%s: KNMI published a different revision of this file while it was downloading", ask.want.Name)
		}
	}

	staged := stagingName(dir, forecast.Name)
	if err := os.WriteFile(staged, forecastBytes, installedPermissions); err != nil {
		return err
	}
	defer os.Remove(staged)
	stagedMask := stagingName(dir, mask.Name)
	if err := os.WriteFile(stagedMask, maskBytes, installedPermissions); err != nil {
		return err
	}
	defer os.Remove(stagedMask)

	product, err := knmi.Open(staged)
	if err != nil {
		return evidencef("%v", err)
	}
	companion, err := product.DomainMaskFilename()
	if err != nil {
		return evidencef("%s: %v", forecast.Name, err)
	}
	if companion != mask.Name {
		return evidencef("%s says its accumulation is %s, but KNMI supplied %s", forecast.Name, companion, mask.Name)
	}
	observation, err := knmi.Open(stagedMask)
	if err != nil {
		return evidencef("%v", err)
	}
	masked, err := product.WithDomainMask(observation, providerRevision(forecast), providerRevision(mask))
	if err != nil {
		return evidencef("%s and %s cannot be paired: %v", forecast.Name, mask.Name, err)
	}
	// Decode every raster before publishing, so a damaged later step is a
	// refused candidate rather than a surprise in the middle of a trip
	// (DESIGN.md 4.2 step 3 decodes the staging snapshot whole).
	for step := range product.Steps {
		if _, err := masked.Values(step); err != nil {
			return evidencef("%s step %d cannot be decoded: %v", forecast.Name, step+1, err)
		}
	}

	if err := os.Rename(stagedMask, filepath.Join(dir, mask.Name)); err != nil {
		return err
	}
	if err := os.Rename(staged, filepath.Join(dir, forecast.Name)); err != nil {
		return err
	}
	installed := map[string]installedFile{
		forecast.Name: newInstalledFile(forecast, forecastBytes),
		mask.Name:     newInstalledFile(mask, maskBytes),
	}
	if err := writeInstalled(dir, installed); err != nil {
		return err
	}
	pruneReplaced(dir, state, installed)
	return nil
}

var providerFileName = regexp.MustCompile(`^RAD_NL25_RAC_(FM|RT)_\d{12}\.h5$`)

// pruneReplaced removes the files the previous snapshot was made of. Only
// provider-shaped names the state itself recorded are touched; the manifest
// was already replaced, so a failure here leaves surplus files, never
// missing ones.
func pruneReplaced(dir string, state installedState, installed map[string]installedFile) {
	for name := range state {
		if _, keep := installed[name]; keep || !providerFileName.MatchString(name) {
			continue
		}
		os.Remove(filepath.Join(dir, name))
	}
}

// installedFile is one file's entry in the local revisions record. It is
// readable by trip and compare's --revisions flag as-is (the extra digest is
// ignored there) and it is what lets a refresh recognise an unchanged
// listing without downloading anything.
type installedFile struct {
	Size         int64     `json:"size"`
	Created      time.Time `json:"created"`
	LastModified time.Time `json:"lastModified"`
	SHA256       string    `json:"sha256"`
}

type installedState = map[string]installedFile

func newInstalledFile(file opendata.File, bytes []byte) installedFile {
	digest := sha256.Sum256(bytes)
	return installedFile{
		Size:         file.Size,
		Created:      file.Created,
		LastModified: file.LastModified,
		SHA256:       hex.EncodeToString(digest[:]),
	}
}

// installedCurrent compares the provider's current records with the
// installed ones and checks the bytes still match their recorded digest.
func installedCurrent(dir string, state installedState, forecast, mask opendata.File) bool {
	forecastFile, okForecast := state[forecast.Name]
	maskFile, okMask := state[mask.Name]
	if !okForecast || !okMask || forecastFile.SHA256 == "" || maskFile.SHA256 == "" {
		return false
	}
	for _, pair := range []struct {
		file  opendata.File
		state installedFile
	}{{forecast, forecastFile}, {mask, maskFile}} {
		if pair.state.Size != pair.file.Size ||
			!pair.state.Created.Equal(pair.file.Created) ||
			!pair.state.LastModified.Equal(pair.file.LastModified) {
			return false
		}
		digest, err := fileDigest(filepath.Join(dir, pair.file.Name))
		if err != nil || digest != pair.state.SHA256 {
			return false
		}
	}
	return true
}

func readInstalled(dir string) (installedState, string) {
	raw, err := readLimited(filepath.Join(dir, revisionsFileName), maxStateFileBytes)
	if os.IsNotExist(err) {
		return installedState{}, ""
	}
	if err != nil {
		return installedState{}, fmt.Sprintf("%s could not be read (%v); installed files will be verified again", revisionsFileName, err)
	}
	var state installedState
	if err := json.Unmarshal(raw, &state); err != nil {
		return installedState{}, fmt.Sprintf("%s could not be parsed (%v); installed files will be verified again", revisionsFileName, err)
	}
	return state, ""
}

func writeInstalled(dir string, state installedState) error {
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	staged := stagingName(dir, revisionsFileName)
	if err := os.WriteFile(staged, raw, installedPermissions); err != nil {
		return err
	}
	return os.Rename(staged, filepath.Join(dir, revisionsFileName))
}

// stagingName keeps two refreshes sharing a directory from publishing
// through each other's half-written files.
func stagingName(dir, name string) string {
	return filepath.Join(dir, "."+name+"."+strconv.Itoa(os.Getpid())+".part")
}

// lockDir holds one exclusive lock so concurrent refreshes cannot commit in
// each other's wake — without it, the older writer could still finish last
// and move the snapshot backwards.
func lockDir(dir string) (func(), error) {
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("another refresh is using %s (%w)", dir, err)
	}
	return func() {
		syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		lock.Close()
	}, nil
}

// installedPair reports the forecast file a usable state installed, so a
// failing refresh can name what it is keeping and never install an older
// snapshot beside it.
func installedPair(state installedState) (name string, reference time.Time, ok bool) {
	for fileName := range state {
		if at, sound := forecastTime(fileName); sound {
			return fileName, at, true
		}
	}
	return "", time.Time{}, false
}

// installedSound checks that every file a state records is still present
// and still matches its digest — the claim "keeping" is only honest if it
// describes files that are really there.
func installedSound(dir string, state installedState) (bool, string) {
	for name, record := range state {
		digest, err := fileDigest(filepath.Join(dir, name))
		if err != nil {
			return false, fmt.Sprintf("%s is missing (%v)", name, err)
		}
		if digest != record.SHA256 {
			return false, fmt.Sprintf("%s no longer matches its recorded digest", name)
		}
	}
	return true, ""
}

func fileDigest(path string) (string, error) {
	raw, err := readLimited(path, maxProductBytesForState)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

// maxProductBytesForState bounds a digest read: a file beyond the bound of a
// real product cannot describe a snapshot whatever its record claims.
const maxProductBytesForState = 64 << 20

func providerRevision(file opendata.File) knmi.FileRevision {
	return knmi.FileRevision{Size: file.Size, Created: file.Created, LastModified: file.LastModified}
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

func printAnswer(verb string, out io.Writer, dir, forecast, mask string, reference time.Time) {
	fmt.Fprintf(out, "%s %s reference=%s age=%s\n", verb, forecast, formatTime(reference), wallClock().Sub(reference).Truncate(time.Second))
	fmt.Fprintf(out, "forecast=%s\n", filepath.Join(dir, forecast))
	fmt.Fprintf(out, "accumulation=%s\n", filepath.Join(dir, mask))
	fmt.Fprintf(out, "revisions=%s\n", filepath.Join(dir, revisionsFileName))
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
		return readAPIKeyFile(keyFile)
	}
	if key := strings.TrimSpace(os.Getenv("KNMI_OPEN_DATA_API_KEY")); key != "" {
		return key, nil
	}
	return "", fmt.Errorf("no KNMI Open Data API key: set KNMI_OPEN_DATA_API_KEY, write the key to $XDG_CONFIG_HOME/rainvector/%s readable only by you, or pass --key-file", defaultKeyFileName)
}

// readAPIKeyFile checks the file it has opened, not a name it hopes still
// points at the same inode: the mode guard and the bytes describe one and
// the same file (DESIGN.md 4.3 keeps credentials protected at rest).
func readAPIKeyFile(path string) (string, error) {
	// O_NONBLOCK matters: opening a FIFO blocking would hang the command
	// before the regular-file check below can refuse it.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s is readable by group or others; make it readable only by you (chmod go-rwx) before using it as a key file", path)
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxKeyFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxKeyFileBytes {
		return "", fmt.Errorf("%s is larger than any API key", path)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return "", fmt.Errorf("%s holds no key", path)
	}
	return key, nil
}
