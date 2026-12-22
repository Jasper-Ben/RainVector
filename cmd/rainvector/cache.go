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
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// refreshFromCache is the second way this command can be run: fetch a forecast
// that somebody else already pulled from the provider, verified and published
// (ADR 0003). The device then holds a snapshot rather than a provider pair — one
// file, decoded without HDF5 — and the request that produced it says no more
// than "the current forecast for this region". No route, no departure, no
// position, no key (DESIGN.md 4.3, 5.2).
//
// Every failure path here ends with the previously installed snapshot still in
// place and still readable: the payload is verified in a staging file before it
// is renamed into place, and the record of what is installed is written last
// (DESIGN.md 4.2, ADR 0005's rule that content precedes the manifest).
const (
	cacheStateName    = "cache.json"
	maxCacheStateByte = 1 << 20
)

// cacheBook is what a cache directory knows: which cache's snapshot this machine
// answers with, and what every cache it has ever refreshed from last left here.
// One record would make switching operators cost a machine either its validator
// or the other operator's payload; an ETag belongs to the cache that issued it and
// a payload belongs to the cache that made it, so both are kept
// (DESIGN.md 4.3; issue #1 story 40).
type cacheBook struct {
	// Active is the cache address whose snapshot the answers describe.
	Active string `json:"active"`
	// Sources holds one record per cache address ever refreshed from.
	Sources map[string]cacheState `json:"sources"`
}

// record is what this machine holds for one cache address.
// references reports whether a file is named by some cache's record other than the
// one about to be replaced. What another endpoint points at is not this refresh's to
// delete, even when this endpoint is finished with it (issue #1 story 40).
func (book cacheBook) references(file, except string) bool {
	if file == "" {
		return false
	}
	for base, one := range book.Sources {
		if base != except && one.File == file {
			return true
		}
	}
	return false
}

func (book cacheBook) record(base string) cacheState {
	if one, ok := book.Sources[base]; ok {
		return one
	}
	return cacheState{}
}

// answer is the snapshot the answers describe, which is the active cache's unless
// nothing was ever installed from it — a directory can hold another operator's
// forecast before this one is asked for anything.
func (book cacheBook) answer() cacheState {
	if one, ok := book.Sources[book.Active]; ok && one.File != "" {
		return one
	}
	var newest cacheState
	for _, one := range book.Sources {
		if one.File != "" && one.Reference.After(newest.Reference) {
			newest = one
		}
	}
	return newest
}

// newestUsable is the freshest snapshot in this directory that can still be read: the
// one that makes an answer honest. A record whose file has gone bad is not something
// this machine is keeping, whatever the record says, and "keeping" a file that will
// not decode would be the same lie the rollback guard exists to prevent.
func (book cacheBook) newestUsable(dir string) (cacheState, bool) {
	var best cacheState
	for _, one := range book.Sources {
		if one.File == "" || one.Reference.Before(best.Reference) {
			continue
		}
		if snapshotUsable(dir, one) {
			best = one
		}
	}
	return best, best.File != ""
}

// newestReference is the freshest weather anywhere in this directory, which is
// the floor a new snapshot has to clear: no cache this machine asks, and no
// message that arrives out of order, may make its forecast older
// (issue #1 story 51).
func (book cacheBook) newestReference() time.Time {
	var newest time.Time
	for _, one := range book.Sources {
		if one.File != "" && one.Reference.After(newest) {
			newest = one.Reference
		}
	}
	return newest
}

// cacheState is what one cache has taught this machine to hold, and how it asks
// that cache whether that is still current. The ETag is the whole of the
// revalidation: with it a refresh that finds nothing new costs one request and no
// bytes, which is what keeps a device willing to ask often (DESIGN.md 5.2).
type cacheState struct {
	// Base is the cache these facts came from, so that a directory holding one
	// operator's forecast can be pointed at another without either quietly
	// becoming the other's (issue #1 story 40).
	Base        string    `json:"base"`
	ETag        string    `json:"etag"`
	Digest      string    `json:"digest"`
	BodyDigest  string    `json:"bodyDigest"`
	File        string    `json:"file"`
	Reference   time.Time `json:"reference"`
	PublishedAt time.Time `json:"publishedAt"`
	Expires     time.Time `json:"expires"`
	ValidFrom   time.Time `json:"validFrom"`
	ValidTo     time.Time `json:"validTo"`
	Revision    string    `json:"revision"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// refreshCache asks the cache for one region's latest forecast and installs it
// if, and only if, it is newer than what stands here and proves itself.
func refreshCache(ctx context.Context, client *protocol.Client, dir string, out io.Writer) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	unlock, err := lockDir(dir)
	if err != nil {
		return err
	}
	defer unlock()

	base := client.Base.String()
	var notes []string
	if note := plaintextNote(base); note != "" {
		notes = append(notes, note)
	}
	book, note := readCacheBook(dir)
	if note != "" {
		notes = append(notes, note)
	}
	state := book.record(base)
	if state.File == "" {
		state = book.answer()
		if state.Base != base {
			// A record from another cache. Its validator is not ours to send — an
			// ETag means nothing to a different cache, and offering one could buy
			// a 304 for weather this machine does not hold from here — but its age
			// is ours to keep: switching operators must not be a way to make a
			// machine's forecast older, which is the one thing a reader can never
			// see for itself (DESIGN.md 4.3; issue #1 stories 40 and 51).
			if state.File != "" {
				notes = append(notes, fmt.Sprintf("this directory also holds a snapshot from %s, which stays untouched", state.Base))
			}
			state.ETag = ""
		}
	}
	// A record whose payload is gone, or is no longer the bytes it names, is not a
	// usable local copy — and a cache that answers 304 would leave this machine
	// with a promise and no weather. Ask as though nothing were installed.
	if state.File != "" && !snapshotUsable(dir, state) {
		notes = append(notes, fmt.Sprintf("the recorded snapshot %s is not usable here", state.File))
		state = cacheState{}
	}

	region := snapshot.RegionKNMI
	manifest, etag, err := client.Forecast(ctx, region.Provider, region.ID, state.ETag)
	switch {
	case errors.Is(err, protocol.ErrNotModified):
		// The cache has nothing new, so nothing here changes — least of all the
		// age, which is a property of the forecast and not of when it was last
		// asked about. A refresh that moved the age would make a device look
		// better informed than it is (DESIGN.md 6).
		printCacheAnswer("current", out, dir, state)
		printNotes(out, notes)
		return nil
	case err != nil:
		if note := keptNote(dir, state); note != "" {
			notes = append(notes, note)
		}
		printNotes(out, notes)
		return err
	}

	// Which forecast is newer is settled by what it is, not by when somebody
	// offered it: the digest, and the time the weather was measured at. A
	// publication time is a fact about the cache, and two caches that publish at
	// different clocks, or in the same second, would otherwise decide the answer
	// for the traveller (ADR 0002, ADR 0005).
	if state.File != "" && manifest.Snapshot.SHA256 == state.Digest {
		// The very bytes this machine holds. A newer publication time for the same
		// digest says nothing about the weather, and re-fetching a file by its own
		// digest would be a re-download dressed up as a refresh.
		held := state
		if state.Base != base {
			// Bytes another cache delivered, now offered here as well. The file
			// stays where it is; what is missing is a record saying that *this*
			// endpoint offered them. Without it the directory remembers only the
			// first operator's kindness, and the day that operator moves on, the
			// payload this endpoint was the one to hand over is tidied away as
			// though nobody had asked for it (issue #1 story 40).
			recorded, err := recordHeld(dir, book, base, manifest, etag, state.File)
			if err != nil {
				return err
			}
			held = recorded
		}
		printCacheAnswer("current", out, dir, held)
		printNotes(out, notes)
		return nil
	}
	// A forecast measured before the freshest thing in this directory, arriving
	// late: the cache calls it newest, and the traveller's question is about the
	// weather ahead, which this one knows less about. Age must not move backwards
	// because a message arrived out of order, or because somebody repointed the
	// directory at a mirror that has not caught up. The floor belongs to the
	// directory rather than to the endpoint being refreshed, so it is read from
	// every record: a local copy that turned out to be unreadable must not lower the
	// bar for older weather, which is the one thing a reader cannot see for itself
	// (ADR 0002, ADR 0005; issue #1 stories 40 and 51).
	if newest := book.newestReference(); !newest.IsZero() && manifest.Snapshot.UpdatedFrom.Before(newest) {
		kept, found := book.newestUsable(dir)
		if !found {
			// Nothing here can be read, and what is on offer is older than the
			// freshest thing this directory remembers. Refusing is still the right
			// answer — installing it would move the age backwards the moment a
			// reader trusted it — but saying "keeping" about a file that will not
			// decode would claim a forecast this machine does not have.
			return fmt.Errorf("%s: the cache offers a forecast measured at %s, before the freshest one this directory remembers (%s), and none of the snapshots recorded here can still be read",
				manifest.Source.Revision, formatTime(manifest.Snapshot.UpdatedFrom), formatTime(newest))
		}
		printCacheAnswer("keeping", out, dir, kept)
		printNotes(out, append(notes, fmt.Sprintf("%s: the cache published a forecast measured at %s, before the freshest one here, %s",
			manifest.Source.Revision, formatTime(manifest.Snapshot.UpdatedFrom), formatTime(newest))))
		return nil
	}

	next, err := installFromCache(ctx, client, dir, manifest, etag, book)
	if err != nil {
		if note := keptNote(dir, state); note != "" {
			notes = append(notes, note)
		}
		printNotes(out, notes)
		return err
	}
	printCacheAnswer("refreshed", out, dir, next)
	printNotes(out, notes)
	return nil
}

// installFromCache fetches the payload a manifest names into a staging file,
// verifies every promise the manifest and the payload make about it, decodes
// every step it holds, and only then renames it into place and records it.
func installFromCache(ctx context.Context, client *protocol.Client, dir string, manifest *protocol.Manifest, etag string, book cacheBook) (cacheState, error) {
	name := payloadFileName(manifest.Snapshot.SHA256)
	staged := stagingName(dir, name)
	file, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, installedPermissions)
	if err != nil {
		return cacheState{}, err
	}
	written, err := client.Payload(ctx, manifest.Snapshot.Href, manifest.Snapshot.SHA256, file)
	closeErr := file.Close()
	if err != nil {
		os.Remove(staged)
		return cacheState{}, err
	}
	if closeErr != nil {
		os.Remove(staged)
		return cacheState{}, closeErr
	}
	defer os.Remove(staged)

	opened, err := verifyPayload(staged, written, manifest)
	if err != nil {
		return cacheState{}, err
	}
	// A step that cannot be decoded is a snapshot that cannot answer a question
	// halfway through a trip, so it is refused now, in the staging file, the
	// same rule the provider path applies to a pair (DESIGN.md 4.2).
	grid := opened.Weather()
	for index := range grid.Steps {
		if _, err := grid.Steps[index].Values(); err != nil {
			return cacheState{}, fmt.Errorf("snapshot step %d cannot be decoded: %w", index+1, err)
		}
	}

	if err := os.Rename(staged, filepath.Join(dir, name)); err != nil {
		return cacheState{}, err
	}
	next := cacheState{
		Base:        client.Base.String(),
		ETag:        etag,
		Digest:      manifest.Snapshot.SHA256,
		BodyDigest:  manifest.Snapshot.BodySHA256,
		File:        name,
		Reference:   opened.ReferenceTime(),
		PublishedAt: manifest.Snapshot.PublishedAt,
		Expires:     manifest.Snapshot.Expires,
		ValidFrom:   manifest.Snapshot.ValidFrom,
		ValidTo:     manifest.Snapshot.ValidTo,
		Revision:    manifest.Source.Revision,
		UpdatedAt:   manifest.UpdatedAt,
	}
	// The record for this cache address is replaced, and only the payload that
	// record named is this refresh's to remove: every other file here was made by
	// a different cache, and is that operator's to keep or reclaim
	// (issue #1 story 40).
	replaced := book.record(client.Base.String())
	book.Active = client.Base.String()
	if book.Sources == nil {
		book.Sources = map[string]cacheState{}
	}
	book.Sources[client.Base.String()] = next
	if err := writeCacheBook(dir, book); err != nil {
		return cacheState{}, err
	}
	// Two caches can converge on the same digest, in which case this endpoint's
	// record is not the only one naming the file it replaces.
	if replaced.File != "" && replaced.File != next.File && !book.references(replaced.File, client.Base.String()) {
		os.Remove(filepath.Join(dir, replaced.File))
	}
	return next, nil
}

// recordHeld notes, for the endpoint being refreshed, that the payload already in
// this directory is the one it offered. Nothing is downloaded and nothing is removed;
// what is written is a record, and a record is written from the bytes rather than from
// whoever is describing them, so the manifest on offer is checked against the file
// before any of it is remembered. Reusing bytes is not the same as trusting a
// document over them: a cache that restates a digest with a later reference time would
// otherwise move this machine's rollback floor to a date no forecast was measured at,
// and the forecast after it would be the one refused (ADR 0002, issue #1 story 51).
func recordHeld(dir string, book cacheBook, base string, manifest *protocol.Manifest, etag string, file string) (cacheState, error) {
	path := filepath.Join(dir, file)
	info, err := os.Stat(path)
	if err != nil {
		return cacheState{}, err
	}
	opened, err := verifyPayload(path, info.Size(), manifest)
	if err != nil {
		return cacheState{}, fmt.Errorf("the snapshot already in this directory is not what this cache says it is: %w", err)
	}
	held := cacheState{
		Base:        base,
		ETag:        etag,
		Digest:      manifest.Snapshot.SHA256,
		BodyDigest:  manifest.Snapshot.BodySHA256,
		File:        file,
		Reference:   opened.ReferenceTime(),
		PublishedAt: manifest.Snapshot.PublishedAt,
		Expires:     manifest.Snapshot.Expires,
		ValidFrom:   manifest.Snapshot.ValidFrom,
		ValidTo:     manifest.Snapshot.ValidTo,
		Revision:    manifest.Source.Revision,
		UpdatedAt:   manifest.UpdatedAt,
	}
	if book.Sources == nil {
		book.Sources = map[string]cacheState{}
	}
	book.Active = base
	book.Sources[base] = held
	if err := writeCacheBook(dir, book); err != nil {
		return cacheState{}, err
	}
	return held, nil
}

// snapshotUsable is whether the file a record names is still there and still the
// bytes it names. A 304 is only a good answer for a machine that can read what it
// is holding, and "keeping" is only honest about a file that decodes
// (DESIGN.md 4.2, the same rule installedSound applies to a provider pair).
func snapshotUsable(dir string, state cacheState) bool {
	if state.File == "" || state.Digest == "" {
		return false
	}
	digest, err := fileDigest(filepath.Join(dir, state.File))
	return err == nil && digest == state.Digest
}

// verifyPayload proves a staged file is the forecast it claims before anything
// points at it: the whole-file digest was already checked while streaming, so
// here the payload proves its own body digest, its region, and that its header
// agrees with the manifest that sent us here.
func verifyPayload(path string, written int64, manifest *protocol.Manifest) (*snapshot.Snapshot, error) {
	raw, err := readLimited(path, snapshot.MaxPayloadBytes)
	if err != nil {
		return nil, err
	}
	if written != int64(len(raw)) {
		return nil, fmt.Errorf("the payload read back as %d bytes, which is not the %d written", len(raw), written)
	}
	opened, err := snapshot.Open(raw)
	if err != nil {
		return nil, err
	}
	if want := snapshot.RegionKNMI; opened.Region() != want {
		return nil, fmt.Errorf("the cache published region %+v, not the %+v this command refreshes: %w",
			opened.Region(), want, protocol.ErrIncompatible)
	}
	// Both fields the manifest promises about the body were required when the
	// document arrived (protocol.Manifest.Check); here the payload answers for
	// them, which is where a lie about the samples is actually caught.
	body := opened.Metadata().Body
	if body.SHA256 != manifest.Snapshot.BodySHA256 {
		return nil, fmt.Errorf("the payload's samples hash to %s, not the %s the manifest promised: %w",
			body.SHA256, manifest.Snapshot.BodySHA256, protocol.ErrDigest)
	}
	if manifest.Snapshot.BodyBytes != int64(body.Bytes) {
		return nil, fmt.Errorf("the payload's body is %d bytes, not the %d the manifest promised: %w",
			body.Bytes, manifest.Snapshot.BodyBytes, protocol.ErrIncompatible)
	}
	if from, to := opened.Validity(); !from.Equal(manifest.Snapshot.ValidFrom) || !to.Equal(manifest.Snapshot.ValidTo) {
		return nil, fmt.Errorf("the payload covers %s..%s, not the %s..%s the manifest promised: %w",
			formatTime(from), formatTime(to),
			formatTime(manifest.Snapshot.ValidFrom), formatTime(manifest.Snapshot.ValidTo),
			protocol.ErrIncompatible)
	}
	if steps := len(opened.Metadata().Steps); steps != manifest.Snapshot.Steps {
		return nil, fmt.Errorf("the payload holds %d steps, not the %d the manifest promised: %w",
			steps, manifest.Snapshot.Steps, protocol.ErrIncompatible)
	}
	if bytes := int64(len(raw)); bytes != manifest.Snapshot.Bytes {
		return nil, fmt.Errorf("the payload is %d bytes, not the %d the manifest promised: %w",
			bytes, manifest.Snapshot.Bytes, protocol.ErrIncompatible)
	}
	// The reference time is what an age is measured from, so a manifest that
	// disagrees with the payload about it would make every later answer about
	// freshness wrong, and the decision above about whether this is newer than
	// what is installed would have been made on a lie (ADR 0002).
	if reference := opened.ReferenceTime(); !reference.Equal(manifest.Snapshot.UpdatedFrom) {
		return nil, fmt.Errorf("the payload was measured at %s, not the %s the manifest promised: %w",
			formatTime(reference), formatTime(manifest.Snapshot.UpdatedFrom), protocol.ErrIncompatible)
	}
	// The payload has to name the file its samples came from, because that is the line
	// this command prints as the source of the weather and the one record a later
	// reader can check a manifest against. Open has already settled that exactly one
	// record claims the role; whether it names a file at all is still the payload's
	// business (docs/protocol.md, ADR 0005).
	source := opened.ForecastSource()
	if source.File == "" {
		return nil, fmt.Errorf("the payload names no forecast file it came from, so the %s the manifest names cannot be checked: %w",
			manifest.Source.Revision, protocol.ErrIncompatible)
	}
	if source.File != manifest.Source.Revision {
		return nil, fmt.Errorf("the payload came from %s, not the %s the manifest named: %w",
			source.File, manifest.Source.Revision, protocol.ErrIncompatible)
	}
	if manifest.Source.LastModified.IsZero() {
		// The manifest is what a device checks without opening the payload, and a
		// source it cannot date is a source it cannot check against the provider's
		// listing afterwards (ADR 0002, ADR 0005).
		return nil, fmt.Errorf("the manifest states no time for %s, so the copy these samples came from cannot be dated: %w",
			manifest.Source.Revision, protocol.ErrIncompatible)
	}
	if !source.LastModified.Equal(manifest.Source.LastModified) {
		return nil, fmt.Errorf("the payload's copy of %s is dated %s, not the %s the manifest named: %w",
			source.File, formatTime(source.LastModified), formatTime(manifest.Source.LastModified), protocol.ErrIncompatible)
	}
	if source.SHA256 == "" {
		// Provenance that identifies a file by name alone cannot outlive the file:
		// the content hash is what says whether the file the manifest names is the
		// one these samples came from (ADR 0005: source content hashes).
		return nil, fmt.Errorf("the payload does not hash the file it names, %s, so its provenance cannot be checked against the provider's listing: %w",
			source.File, protocol.ErrIncompatible)
	}
	if manifest.Source.ETag != source.SHA256 {
		// The digest of the provider's file, which is the one thing in the manifest
		// that can be checked against these bytes without trusting either document's
		// word for it. A cache that repeats the payload's provenance has nothing to
		// fear here; one that states its own opinion does (docs/protocol.md: the
		// manifest repeats the payload's source).
		return nil, fmt.Errorf("the manifest credits %s by digest %s, not the %s the payload carries: %w",
			source.File, manifest.Source.ETag, source.SHA256, protocol.ErrIncompatible)
	}
	// The fixed region and the whole horizon, which no label expresses: a payload can
	// name the Netherlands and hold a corner of it, and a manifest that agrees with its
	// own payload agrees with a cropped one just as happily. The numbers are the
	// protocol's, and the publisher refuses them too, so a cache never offers what this
	// client would have to refuse (DESIGN.md 4.1 and 4.2; issue #9 criterion 1).
	if err := snapshot.KNMIRadarDomain.Check(opened); err != nil {
		return nil, fmt.Errorf("%w: %w", protocol.ErrIncompatible, err)
	}
	return opened, nil
}

// payloadFileName names a payload by what it is rather than by when it arrived,
// so two refreshes of one forecast agree on the file and a stale one can be
// recognised without reading it.
func payloadFileName(digest string) string {
	return "snapshot-" + digest + protocol.ObjectExt
}

func readCacheBook(dir string) (cacheBook, string) {
	empty := cacheBook{Sources: map[string]cacheState{}}
	raw, err := readLimited(filepath.Join(dir, cacheStateName), maxCacheStateByte)
	if os.IsNotExist(err) {
		return empty, ""
	}
	if err != nil {
		return empty, fmt.Sprintf("%s could not be read (%v); the cache will be asked as though nothing were installed", cacheStateName, err)
	}
	book := cacheBook{Sources: map[string]cacheState{}}
	if err := json.Unmarshal(raw, &book); err != nil {
		return empty, fmt.Sprintf("%s could not be parsed (%v); the cache will be asked as though nothing were installed", cacheStateName, err)
	}
	// A record that names no file or no digest cannot be checked, so it is no
	// record at all: the cache gets asked as though nothing were installed for
	// that address rather than answering 304 to a claim nobody can prove.
	for base, one := range book.Sources {
		if one.File == "" || one.Digest == "" {
			delete(book.Sources, base)
		}
	}
	if _, ok := book.Sources[book.Active]; !ok {
		book.Active = ""
	}
	return book, ""
}

func writeCacheBook(dir string, book cacheBook) error {
	raw, err := json.MarshalIndent(book, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	staged := stagingName(dir, cacheStateName)
	if err := os.WriteFile(staged, raw, installedPermissions); err != nil {
		return err
	}
	return os.Rename(staged, filepath.Join(dir, cacheStateName))
}

// keptNote says what a failed refresh is leaving in place, and only says it
// when the file really is there and really is the bytes recorded: "keeping"
// that turns out to be unreadable would be the worst kind of reassurance.
func keptNote(dir string, state cacheState) string {
	if state.File == "" {
		return ""
	}
	digest, err := fileDigest(filepath.Join(dir, state.File))
	if err != nil {
		return fmt.Sprintf("nothing usable is installed either: %s could not be read (%v)", state.File, err)
	}
	if digest != state.Digest {
		return fmt.Sprintf("nothing usable is installed either: %s no longer matches its recorded digest", state.File)
	}
	return fmt.Sprintf("the installed snapshot is unchanged and still usable: %s", state.File)
}

func printCacheAnswer(verb string, out io.Writer, dir string, state cacheState) {
	if state.File == "" {
		fmt.Fprintf(out, "%s: nothing is installed yet\n", verb)
		return
	}
	fmt.Fprintf(out, "%s snapshot reference=%s age=%s\n", verb, formatTime(state.Reference),
		wallClock().Sub(state.Reference).Truncate(time.Second))
	fmt.Fprintf(out, "snapshot=%s\n", filepath.Join(dir, state.File))
	if state.Revision != "" {
		fmt.Fprintf(out, "source=%s published=%s\n", state.Revision, formatTime(state.PublishedAt))
	}
	fmt.Fprintf(out, "valid=%s..%s\n", formatTime(state.ValidFrom), formatTime(state.ValidTo))
	fmt.Fprintf(out, "cache=%s\n", filepath.Join(dir, cacheStateName))
}
