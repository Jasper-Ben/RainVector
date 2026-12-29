// SPDX-License-Identifier: MIT

// Package cacheclient keeps what a machine holds from RainVector caches:
// which snapshot came from which address, how that cache is asked whether
// anything is newer, and what a refresh may and may not replace on its way
// in. It is the record-keeping half of a cache refresh, shared by every
// adapter — the CLI and the Android binding are two callers of one set of
// rules, because a machine holding two opinions about which snapshot answers
// for which cache is two machines (DESIGN.md 4.3; issue #1 stories 40 and 51).
//
// Nothing here prints. A Refresh returns the answer it would have made — a
// verb, the snapshot it describes, and the notes beside it — and every
// caller says it in its own voice.
package cacheclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/fsutil"
	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// refreshFromCache is the way a device gets a forecast that somebody else
// already pulled from the provider, verified and published (ADR 0003). The
// device then holds a snapshot rather than a provider pair — one file,
// decoded without HDF5 — and the request that produced it says no more than
// "the current forecast for this region". No route, no departure, no
// position, no key (DESIGN.md 4.3, 5.2).
//
// Every failure path here ends with the previously installed snapshot still
// in place and still readable: the payload is verified in a staging file
// before it is renamed into place, and the record of what is installed is
// written last (DESIGN.md 4.2, ADR 0005's rule that content precedes the
// manifest).
const (
	// StateName is the record a cache directory keeps of itself.
	StateName         = "cache.json"
	maxCacheStateByte = 1 << 20

	installedPermissions = 0o644 // the weather itself is CC BY; the record is ordinary
)

// State is what one cache has taught this machine to hold, and how it asks
// that cache whether that is still current. The ETag is the whole of the
// revalidation: with it a refresh that finds nothing new costs one request and
// no bytes, which is what keeps a device willing to ask often (DESIGN.md 5.2).
type State struct {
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
	// Owned says the payload named by File is one this program wrote into a place
	// where nothing stood before, or inherited that claim from another record here
	// that did. It is what makes a record the owner of bytes rather than merely
	// their describer: content addressing gives one forecast one name whoever
	// fetched it, so a file can stand here because an older release's installer put
	// it here, because a machine was restored from a backup, or because a person
	// copied it in — and none of those is this record's to reclaim. A payload no
	// record claims stays where it is, which is the cost of never deleting what was
	// not written here (issue #1 story 40; issue #52; ADR 0013).
	Owned bool `json:"owned,omitempty"`
}

// Book is what a cache directory knows: which cache's snapshot this machine
// answers with, and what every cache it has ever refreshed from last left here.
// One record would make switching operators cost a machine either its validator
// or the other operator's payload; an ETag belongs to the cache that issued it and
// a payload belongs to the cache that made it, so both are kept
// (DESIGN.md 4.3; issue #1 story 40).
type Book struct {
	// Active is the cache address whose snapshot the answers describe.
	Active string `json:"active"`
	// Sources holds one record per cache address ever refreshed from.
	Sources map[string]State `json:"sources"`
}

// References reports whether a file is named by some cache's record other than the
// one about to be replaced. What another endpoint points at is not this refresh's to
// delete, even when this endpoint is finished with it (issue #1 story 40).
func (book Book) References(file, except string) bool {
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

// Record is what this machine holds for one cache address.
func (book Book) Record(base string) State {
	if one, ok := book.Sources[base]; ok {
		return one
	}
	return State{}
}

// Answer is the snapshot the answers describe, which is the active cache's unless
// nothing was ever installed from it — a directory can hold another operator's
// forecast before this one is asked for anything.
func (book Book) Answer() State {
	if one, ok := book.Sources[book.Active]; ok && one.File != "" {
		return one
	}
	var newest State
	for _, one := range book.Sources {
		if one.File != "" && one.Reference.After(newest.Reference) {
			newest = one
		}
	}
	return newest
}

// NewestUsable is the freshest snapshot in this directory that can still be read: the
// one that makes an answer honest. A record whose file has gone bad is not something
// this machine is keeping, whatever the record says, and "keeping" a file that will
// not decode would be the same lie the rollback guard exists to prevent.
func (book Book) NewestUsable(dir string) (State, bool) {
	var best State
	for _, one := range book.Sources {
		if one.File == "" || one.Reference.Before(best.Reference) {
			continue
		}
		if usable(dir, one) {
			best = one
		}
	}
	return best, best.File != ""
}

// NewestReference is the freshest weather anywhere in this directory, which is
// the floor a new snapshot has to clear: no cache this machine asks, and no
// message that arrives out of order, may make its forecast older
// (issue #1 story 51).
func (book Book) NewestReference() time.Time {
	var newest time.Time
	for _, one := range book.Sources {
		if one.File != "" && one.Reference.After(newest) {
			newest = one.Reference
		}
	}
	return newest
}

// Result is a refresh's outcome as data: the verb the refresh answered with,
// the snapshot that answer describes, and the notes beside it. An adapter that
// prints says Verb, State and Notes in that order; an empty Verb means the
// refresh ended in a failure, and then the error text carries the answer and
// Notes holds only what that failure had to add beside it.
type Result struct {
	// Verb is "current", "refreshed" or "keeping", or empty when the refresh
	// ended in a failure rather than an answer.
	Verb string
	// State names the snapshot the answer describes — and on a failure that
	// got far enough to see what it was leaving in place, the record of that,
	// which is how a caller can say what it kept without reading the directory
	// twice.
	State State
	// Notes are the observations that belong beside the answer or the failure.
	Notes []string
}

// Refresh asks the cache for one region's latest forecast and installs it
// if, and only if, it is newer than what stands here and proves itself.
func Refresh(ctx context.Context, client *protocol.Client, dir string) (Result, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Result{}, err
	}
	unlock, err := fsutil.LockDir(dir)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	base := client.Base.String()
	book, note := ReadBook(dir)
	var notes []string
	if note != "" {
		notes = append(notes, note)
	}
	// The record this refresh reports with is this cache's own. Another
	// cache's snapshot may still be in this directory, and its age is this
	// machine's to honour — but its file is not this refresh's to call the
	// installed one, and an answer that said otherwise would substitute one
	// operator's forecast for another's the day the traveler switched
	// (issue #1 stories 40 and 41; issue #17 criterion 3).
	own := book.Record(base)
	state := own
	if state.File == "" {
		state = book.Answer()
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
			own = State{}
		}
	}
	// A record whose payload is gone, or is no longer the bytes it names, is not a
	// usable local copy — and a cache that answers 304 would leave this machine
	// with a promise and no weather. Ask as though nothing were installed.
	if state.File != "" && !usable(dir, state) {
		notes = append(notes, fmt.Sprintf("the recorded snapshot %s is not usable here", state.File))
		state = State{}
		own = State{}
	}

	region := snapshot.RegionKNMI
	manifest, etag, err := client.Forecast(ctx, region.Provider, region.ID, state.ETag)
	if err == nil && state.File != "" && manifest.Snapshot.SHA256 == state.Digest &&
		!manifest.Snapshot.UpdatedFrom.Equal(state.Reference) {
		return Result{State: state, Notes: notes}, fmt.Errorf("the cache assigns a different reference time to an already verified snapshot: %w", protocol.ErrIncompatible)
	}
	// Apply the freshness floor even when a cache revalidates an older
	// snapshot already installed here. A 304 does not make old weather new.
	var offered time.Time
	var revision string
	if errors.Is(err, protocol.ErrNotModified) {
		offered, revision = state.Reference, state.Revision
	} else if err == nil {
		offered, revision = manifest.Snapshot.UpdatedFrom, manifest.Source.Revision
	}
	if newest := book.NewestReference(); (err == nil || errors.Is(err, protocol.ErrNotModified)) && !newest.IsZero() && offered.Before(newest) {
		kept, found := book.NewestUsable(dir)
		if !found {
			return Result{Notes: notes}, fmt.Errorf("%s: the cache offers a forecast measured at %s, before the freshest one this directory remembers (%s), and none of the snapshots recorded here can still be read",
				revision, formatTime(offered), formatTime(newest))
		}
		notes = append(notes, fmt.Sprintf("%s: the cache published a forecast measured at %s, before the freshest one here, %s",
			revision, formatTime(offered), formatTime(newest)))
		return Result{Verb: "keeping", State: kept, Notes: notes}, nil
	}
	switch {
	case errors.Is(err, protocol.ErrNotModified):
		// The forecast and its age stay unchanged, but a successful explicit
		// switch must still become the directory's remembered source.
		if err := activateSource(dir, book, base); err != nil {
			return Result{State: state, Notes: notes}, err
		}
		return Result{Verb: "current", State: state, Notes: notes}, nil
	case err != nil:
		if note := keptNote(dir, own); note != "" {
			notes = append(notes, note)
		}
		return Result{State: own, Notes: notes}, err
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
				return Result{Notes: notes}, err
			}
			held = recorded
		} else if err := activateSource(dir, book, base); err != nil {
			return Result{State: state, Notes: notes}, err
		}
		return Result{Verb: "current", State: held, Notes: notes}, nil
	}
	next, err := install(ctx, client, dir, manifest, etag, book)
	if err != nil {
		if note := keptNote(dir, own); note != "" {
			notes = append(notes, note)
		}
		return Result{State: own, Notes: notes}, err
	}
	return Result{Verb: "refreshed", State: next, Notes: notes}, nil
}

// activateSource remembers a successfully revalidated cache without changing
// the forecast or rewriting the book when the source was already active.
func activateSource(dir string, book Book, base string) error {
	if book.Active == base {
		return nil
	}
	book.Active = base
	return writeBook(dir, book)
}

// install fetches the payload a manifest names into a staging file, verifies
// every promise the manifest and the payload make about it, decodes every
// step it holds, and only then renames it into place and records it.
func install(ctx context.Context, client *protocol.Client, dir string, manifest *protocol.Manifest, etag string, book Book) (State, error) {
	name := snapshot.PayloadFileName(manifest.Snapshot.SHA256)
	staged := fsutil.StagingName(dir, name)
	file, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, installedPermissions)
	if err != nil {
		return State{}, err
	}
	written, err := client.Payload(ctx, manifest.Snapshot.Href, manifest.Snapshot.SHA256, file)
	closeErr := file.Close()
	if err != nil {
		os.Remove(staged)
		return State{}, err
	}
	if closeErr != nil {
		os.Remove(staged)
		return State{}, closeErr
	}
	defer os.Remove(staged)

	opened, err := verifyPayload(staged, written, manifest)
	if err != nil {
		return State{}, err
	}
	// A step that cannot be decoded is a snapshot that cannot answer a question
	// halfway through a trip, so it is refused now, in the staging file, the
	// same rule the provider path applies to a pair (DESIGN.md 4.2).
	grid := opened.Weather()
	for index := range grid.Steps {
		if _, err := grid.Steps[index].Values(); err != nil {
			return State{}, fmt.Errorf("snapshot step %d cannot be decoded: %w", index+1, err)
		}
	}

	// Whether these bytes are ours to remove later is decided before they land.
	// Once the rename has happened the file is ours by any test that can be applied
	// to it, and the only question that matters — did something stand here that we
	// did not put there — has stopped being answerable. Absence is what has to be
	// proven: a directory this program cannot see is not a directory it may clean.
	var wasEmpty bool
	if _, err := os.Stat(filepath.Join(dir, name)); errors.Is(err, os.ErrNotExist) {
		wasEmpty = true
	}
	if err := os.Rename(staged, filepath.Join(dir, name)); err != nil {
		return State{}, err
	}
	next := State{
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
		Owned:       wasEmpty || book.claimsOwnership(name),
	}
	// The record for this cache address is replaced, and only the payload that
	// record named is this refresh's to remove: every other file here was made by
	// a different cache, and is that operator's to keep or reclaim
	// (issue #1 story 40).
	replaced := book.Record(client.Base.String())
	book.Active = client.Base.String()
	if book.Sources == nil {
		book.Sources = map[string]State{}
	}
	book.Sources[client.Base.String()] = next
	if err := writeBook(dir, book); err != nil {
		return State{}, err
	}
	// Content addressing lets another cache name the same file, so a record is not
	// deleted while any other cache's record still names its payload. And a record
	// that never claimed ownership is not a deletion order at all: the bytes it
	// describes may be shared with a source this build cannot enumerate, and a
	// forecast that stops being readable in the middle of someone's offline replay
	// is a worse failure than a payload that outlives its usefulness
	// (issue #52; ADR 0013).
	if replaced.File != "" && replaced.Owned && replaced.File != next.File &&
		!book.References(replaced.File, client.Base.String()) {
		os.Remove(filepath.Join(dir, replaced.File))
	}
	return next, nil
}

// claimsOwnership reports whether some record here already says these bytes were put
// down by this program. Ownership belongs to the payload rather than to whichever
// record happens to describe it: content addressing lets two caches name one file, and
// the day the first of them moves on cannot turn that file into one nobody may remove,
// any more than a record arriving second can make it removable when nothing here ever
// wrote it (issue #1 story 40; issue #52; ADR 0013).
func (b Book) claimsOwnership(file string) bool {
	for _, state := range b.Sources {
		if state.File == file && state.Owned {
			return true
		}
	}
	return false
}

// recordHeld notes, for the endpoint being refreshed, that the payload already in
// this directory is the one it offered. Nothing is downloaded and nothing is removed;
// what is written is a record, and a record is written from the bytes rather than from
// whoever is describing them, so the manifest on offer is checked against the file
// before any of it is remembered. Reusing bytes is not the same as trusting a
// document over them: a cache that restates a digest with a later reference time would
// otherwise move this machine's rollback floor to a date no forecast was measured at,
// and the forecast after it would be the one refused (ADR 0002, issue #1 story 51).
func recordHeld(dir string, book Book, base string, manifest *protocol.Manifest, etag string, file string) (State, error) {
	path := filepath.Join(dir, file)
	info, err := os.Stat(path)
	if err != nil {
		return State{}, err
	}
	opened, err := verifyPayload(path, info.Size(), manifest)
	if err != nil {
		return State{}, fmt.Errorf("the snapshot already in this directory is not what this cache says it is: %w", err)
	}
	// The bytes were already here, so this record inherits whatever is known about
	// how they arrived rather than inventing a claim of its own: bytes this program
	// installed through one cache stay its to reclaim when a second cache offers the
	// same file, and bytes it never wrote stay nobody's
	// (issue #1 story 40; issue #52).
	held := State{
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
		Owned:       book.claimsOwnership(file),
	}
	if book.Sources == nil {
		book.Sources = map[string]State{}
	}
	book.Active = base
	book.Sources[base] = held
	if err := writeBook(dir, book); err != nil {
		return State{}, err
	}
	return held, nil
}

// usable is whether the file a record names is still there and still the
// bytes it names. A 304 is only a good answer for a machine that can read what
// it is holding, and "keeping" is only honest about a file that decodes
// (DESIGN.md 4.2, the same rule installedSound applies to a provider pair).
func usable(dir string, state State) bool {
	if state.File == "" || state.Digest == "" {
		return false
	}
	digest, err := fsutil.FileDigest(filepath.Join(dir, state.File))
	return err == nil && digest == state.Digest
}

// verifyPayload proves a staged file is the forecast it claims before anything
// points at it: the whole-file digest was already checked while streaming, so
// here the payload proves its own body digest, its region, and that its header
// agrees with the manifest that sent us here.
func verifyPayload(path string, written int64, manifest *protocol.Manifest) (*snapshot.Snapshot, error) {
	raw, err := fsutil.ReadLimited(path, snapshot.MaxPayloadBytes)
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

// ReadBook loads what a directory remembers, and says what it could not make
// of while trying.
func ReadBook(dir string) (Book, string) {
	empty := Book{Sources: map[string]State{}}
	raw, err := fsutil.ReadLimited(filepath.Join(dir, StateName), maxCacheStateByte)
	if os.IsNotExist(err) {
		return empty, ""
	}
	if err != nil {
		return empty, fmt.Sprintf("%s could not be read (%v); the cache will be asked as though nothing were installed", StateName, err)
	}
	book := Book{Sources: map[string]State{}}
	if err := json.Unmarshal(raw, &book); err != nil {
		return empty, fmt.Sprintf("%s could not be parsed (%v); the cache will be asked as though nothing were installed", StateName, err)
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

func writeBook(dir string, book Book) error {
	raw, err := json.MarshalIndent(book, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	staged := fsutil.StagingName(dir, StateName)
	if err := os.WriteFile(staged, raw, installedPermissions); err != nil {
		return err
	}
	return os.Rename(staged, filepath.Join(dir, StateName))
}

// keptNote says what a failed refresh is leaving in place, and only says it
// when the file really is there and really is the bytes recorded: "keeping"
// that turns out to be unreadable would be the worst kind of reassurance.
func keptNote(dir string, state State) string {
	if state.File == "" {
		return ""
	}
	digest, err := fsutil.FileDigest(filepath.Join(dir, state.File))
	if err != nil {
		return fmt.Sprintf("nothing usable is installed either: %s could not be read (%v)", state.File, err)
	}
	if digest != state.Digest {
		return fmt.Sprintf("nothing usable is installed either: %s no longer matches its recorded digest", state.File)
	}
	return fmt.Sprintf("the installed snapshot is unchanged and still usable: %s", state.File)
}

// formatTime prints an instant with every nanosecond it carries, the same
// spelling the CLI answers with, so an error text moved here reads the way it
// always did.
func formatTime(at time.Time) string {
	return at.Format(time.RFC3339Nano)
}
