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
	revisionsFileName    = "revisions.json"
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
	// A commit interrupted between replacing the pair's files and writing
	// their records leaves its staging copies behind — a finished install
	// removes them. Before this run reads or trusts anything in the
	// directory, the sweep below decides from the committed records
	// whether each survivor heals the pair or is the debris of a commit
	// that already completed (#11).
	// Recovery news is told when it is learned, before anything is
	// returned: a provider outage, or a sweep that died halfway, must not
	// bury what already changed on disk — including which copies this run
	// restored and which it left standing (#11).
	sweepNotes, sweepErr := recoverInterruptedCommit(dir, state)
	for _, s := range sweepNotes {
		fmt.Fprintln(out, s)
	}
	if sweepErr != nil {
		return sweepErr
	}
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
			// A corrected file proves nothing from its record's history, so
			// the install below has to prove the pairing from what it can
			// see: records that do not move across the download, and bytes
			// whose own times and cells bind the pair to the minutes their
			// names claim (#11, the fog #9 left).
			for _, name := range correctedNames(candidate, mask) {
				notes = append(notes, fmt.Sprintf("%s: KNMI corrected this file after publication; installing it on this retrieval's bracketed records", name))
			}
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

	// The install commits as one act. What the pair replaces is first
	// moved aside under a staging name, so any failure below can put the
	// previous pair back exactly as it was — ADR 0005's promise that a
	// failed refresh preserves what worked, honoured for same-name
	// corrections too. A crash (rather than a returned error) between the
	// moves leaves a named file simply missing, which every check refuses
	// and the next refresh heals: the window pays for the promise in a
	// gap, never in a silently mismatched pair.
	installed := map[string]installedFile{
		forecast.Name: newInstalledFile(forecast, forecastBytes),
		mask.Name:     newInstalledFile(mask, maskBytes),
	}
	if err := commitPair(dir, []pairSwap{{mask.Name, stagedMask}, {forecast.Name, staged}}, func() error {
		return writeInstalled(dir, installed)
	}); err != nil {
		return err
	}
	pruneReplaced(dir, state, installed)
	return nil
}

// pairSwap names one file the commit moves into place and the staged bytes
// that carry it.
type pairSwap struct {
	name, staged string
}

// commitPair copies whatever each swap replaces into a staging copy,
// moves the staged bytes into place over the live file — an atomic
// replace, so a reader never sees the file missing — runs the commit
// step, and on any failure renames the copies back over the new bytes.
// The live pair is therefore always readable: briefly of two generations
// during the commit, fully old again after a returned error, and mixed
// only across a crash — which the next refresh sweeps back at its start
// (recoverInterruptedCommit), needing no provider, because the copies a
// completed install removes are exactly what an interrupted one leaves.
// An evaluation that happens to straddle the rename pair may refuse once
// and succeed on its next read.
func commitPair(dir string, swaps []pairSwap, commit func() error) error {
	type kept struct {
		live, copy string
		added      bool // no previous file: rollback removes, not restores
	}
	var done []kept
	fail := func(problem error) error {
		var lost []string
		for i := len(done) - 1; i >= 0; i-- {
			k := done[i]
			if k.added {
				if err := os.Remove(k.live); err != nil && !errors.Is(err, os.ErrNotExist) {
					lost = append(lost, k.live)
				}
				continue
			}
			if err := os.Rename(k.copy, k.live); err != nil {
				lost = append(lost, k.copy)
			}
		}
		if len(lost) > 0 {
			return fmt.Errorf("%w; and the previous bytes did not go back: they remain at %s, where a copy of this directory can restore them by hand", problem, strings.Join(lost, ", "))
		}
		return problem
	}
	for _, f := range swaps {
		live := filepath.Join(dir, f.name)
		k := kept{live: live, added: true}
		if _, err := os.Stat(live); err == nil {
			k.copy = stagingName(dir, f.name+".previous")
			k.added = false
			if err := copyFile(live, k.copy); err != nil {
				return fail(err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fail(err)
		}
		if err := os.Rename(f.staged, live); err != nil {
			if k.copy != "" {
				// Nothing was replaced, so the copy guards
				// bytes still in place; it is not a rollback
				// subject and must not linger.
				_ = os.Remove(k.copy)
			}
			return fail(err)
		}
		done = append(done, k)
	}
	if err := commit(); err != nil {
		return fail(err)
	}
	for _, k := range done {
		if k.copy != "" {
			_ = os.Remove(k.copy)
		}
	}
	return nil
}

// copyFile duplicates a file under a new name, for a commit that must be
// able to put the old bytes back.
func copyFile(from, to string) error {
	source, err := os.Open(from)
	if err != nil {
		return err
	}
	defer source.Close()
	// O_EXCL is safe because the name is unique per attempt, and it is
	// what keeps a recovery-preserved backup of another process from
	// being truncated here, symlink tricks included.
	destination, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NONBLOCK, installedPermissions)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(destination, source)
	closeErr := destination.Close()
	if copyErr != nil {
		os.Remove(to)
		return copyErr
	}
	return closeErr
}

// stagedCommitName matches the staging copies commitPair writes while an
// install is in flight.
var stagedCommitName = regexp.MustCompile(`^\.(.+\.h5)\.previous\.\d+(?:-\d+)?\.part$`)

// recoverInterruptedCommit decides what each surviving staging copy means
// against the committed records, before this run trusts any file in the
// directory. A completed install removes its copies, so a survivor is
// residue of a crash — but which crash decides the treatment:
//
//   - The live file already answers the records: the commit completed and
//     only cleanup died, so the copy is stale, whatever bytes it holds,
//     and is removed rather than restored over good content.
//   - The live file does not answer the records but the copy does: the
//     commit died between the file replacement and the record write (or
//     left the file corrupted), and the copy — the bytes the records
//     describe as this installation's predecessor — is renamed back,
//     atomically, needing no provider.
//   - Neither answers the records: a torn copy beside bytes the records
//     already disown. Nothing local can be trusted; the copy is removed
//     and the provider re-download, if one can be had, is the healer.
//
// Nothing is deleted or renamed that a digest comparison has not
// positively established, and a directory whose records state no digests
// at all is left entirely as found: an unattested copy cannot be told
// from a torn one, and a wrong guess could replace complete bytes with
// half ones.
//
// A copy from a directory other than this one cannot appear, because the
// sweep lists this directory literally rather than through a pattern that
// a --dir containing glob metacharacters could widen (#11).
func recoverInterruptedCommit(dir string, state installedState) ([]string, error) {
	var notes []string
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		match := stagedCommitName.FindStringSubmatch(entry.Name())
		if match == nil || !entry.Type().IsRegular() {
			continue
		}
		name, piece := match[1], filepath.Join(dir, entry.Name())
		live := filepath.Join(dir, name)
		record, known := state[name]
		if !known || record.SHA256 == "" {
			// No committed digest to decide by — the state file is
			// absent or predates local attestation. A torn copy and a
			// whole one are indistinguishable from here, and restoring
			// the wrong guess could replace complete bytes with half
			// ones, so the sweep leaves everything as found and says
			// what it left.
			notes = append(notes, fmt.Sprintf("%s: a previous install left %s behind, and no recorded digest can tell its bytes from a torn copy; neither file was touched", name, entry.Name()))
			continue
		}
		liveDigest, liveErr := fileDigest(live)
		pieceDigest, pieceErr := fileDigest(piece)
		switch {
		case liveErr == nil && liveDigest == record.SHA256:
			_ = os.Remove(piece) // the commit completed; the copy is debris
		case pieceErr == nil && pieceDigest == record.SHA256:
			if err := os.Rename(piece, live); err != nil {
				return notes, fmt.Errorf("recovering the interrupted install of %s: %w", name, err)
			}
			notes = append(notes, fmt.Sprintf("%s: an interrupted install was rolled back from its backup", name))
		case liveErr == nil && pieceErr == nil:
			_ = os.Remove(piece) // neither answers the records: a torn write
		default:
			// A file that could not be read is not established stale:
			// a transient error must not destroy the one copy that
			// might still heal this pair.
			notes = append(notes, fmt.Sprintf("%s: a previous install left %s behind and its bytes could not be read to decide; nothing was removed, and a later refresh will compare them again", name, entry.Name()))
			continue
		}
	}
	return notes, nil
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

	// Bracketed attests that this file's bytes were fetched between two
	// unchanged record reads — the fact a corrected file's offline evaluation
	// runs on, because its record alone can no longer speak for its bytes.
	Bracketed bool `json:"bracketed,omitempty"`
}

type installedState = map[string]installedFile

func newInstalledFile(file opendata.File, bytes []byte) installedFile {
	digest := sha256.Sum256(bytes)
	return installedFile{
		Size:         file.Size,
		Created:      file.Created,
		LastModified: file.LastModified,
		SHA256:       hex.EncodeToString(digest[:]),
		Bracketed:    !file.Original(),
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
	// The instant names each attempt uniquely: a later process that
	// reuses a crashed one's PID can neither collide with nor truncate
	// a backup the recovery sweep deliberately left standing.
	return filepath.Join(dir, "."+name+"."+strconv.Itoa(os.Getpid())+
		"-"+strconv.FormatInt(time.Now().UnixNano(), 10)+".part")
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
