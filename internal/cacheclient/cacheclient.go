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
	"sort"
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
	// Sources holds one record per cache address ever refreshed from, for the
	// product whose install record has always sat directly under the address.
	Sources map[string]State `json:"sources"`
	// Products holds the install records of every product beyond that first one,
	// keyed by cache address and then by product key.
	//
	// A record belongs to a product as much as to an address: the nowcast and the
	// longer-range forecast arrive from one cache on their own schedules, and a
	// directory that remembered only one of them would either refuse to install the
	// other or delete the one it forgot (issue #49 criterion 4). The first
	// product's records stay where they have always been, so a directory written by
	// any earlier release reads here unchanged — and one written by this release
	// still tells an older build where the nowcast it knows lives, which is worth
	// more than the extra record an older build would drop.
	Products map[string]map[string]State `json:"products,omitempty"`
}

// References reports whether a file is named by some cache's record other than the
// one about to be replaced. What another endpoint points at is not this refresh's to
// delete, even when this endpoint is finished with it (issue #1 story 40).
func (book Book) References(file, except string) bool {
	if file == "" {
		return false
	}
	for _, record := range book.everyRecord() {
		if record.base != except && record.state.File == file {
			return true
		}
	}
	return false
}

// Record is what this machine holds of one product from one cache address.
func (book Book) Record(base string, product snapshot.Product) State {
	if one, ok := book.recordsFor(product)[base]; ok {
		return one
	}
	return State{}
}

// Answer is the snapshot the answers describe for one product, which is the active
// cache's unless nothing was ever installed from it — a directory can hold another
// operator's forecast before this one is asked for anything.
func (book Book) Answer(product snapshot.Product) State {
	records := book.recordsFor(product)
	if one, ok := records[book.Active]; ok && one.File != "" {
		return one
	}
	var newest State
	for _, one := range records {
		if one.File != "" && one.Reference.After(newest.Reference) {
			newest = one
		}
	}
	return newest
}

// recordsFor is every install record of one product, by the address it came from.
// The first product's records are the book's own map; a later product's are
// gathered from under their key, so the rules that read records never have to know
// which shelf they came off.
func (book Book) recordsFor(product snapshot.Product) map[string]State {
	if product.Key == snapshot.NowcastProduct.Key {
		return book.Sources
	}
	found := map[string]State{}
	for base, per := range book.Products {
		if one, ok := per[product.Key]; ok {
			found[base] = one
		}
	}
	return found
}

// everyRecord is every install record in the directory with the cache address it is
// filed under. What any product of any other cache points at is not this refresh's
// to reclaim, and the two records of one address are two records rather than one
// hiding the other — which is why the address comes from where the record sits
// rather than from the record, so that a refresh can name the address it is
// replacing without naming a product as well.
func (book Book) everyRecord() []installRecord {
	records := make([]installRecord, 0, len(book.Sources))
	for base, one := range book.Sources {
		records = append(records, installRecord{base: base, state: one})
	}
	for base, per := range book.Products {
		for _, one := range per {
			records = append(records, installRecord{base: base, state: one})
		}
	}
	return records
}

// installRecord is an install record and the address it was filed under.
type installRecord struct {
	base  string
	state State
}

// putRecord replaces the install record of one product for one cache address.
func (book Book) putRecord(base string, product snapshot.Product, state State) {
	if product.Key == snapshot.NowcastProduct.Key {
		if book.Sources == nil {
			book.Sources = map[string]State{}
		}
		book.Sources[base] = state
		return
	}
	if book.Products == nil {
		book.Products = map[string]map[string]State{}
	}
	per := book.Products[base]
	if per == nil {
		per = map[string]State{}
		book.Products[base] = per
	}
	per[product.Key] = state
}

// NewestUsable is the freshest snapshot of one product in this directory that can
// still be read: the one that makes an answer honest. A record whose file has gone
// bad is not something this machine is keeping, whatever the record says, and
// "keeping" a file that will not decode would be the same lie the rollback guard
// exists to prevent. It names the address whose record won, because that record,
// not the file alone, is the provenance an answer prints: a search that chose
// between records has to say which one it stood on, and an answer that looked the
// address up afterwards could credit a record this search had just rejected
// (issue #40 criterion 2).
func (book Book) NewestUsable(dir string, product snapshot.Product) (State, string, bool) {
	records := book.recordsFor(product)
	bases := make([]string, 0, len(records))
	for base := range records {
		bases = append(bases, base)
	}
	sort.Strings(bases)
	var best State
	bestFromActive := false
	bestBase := ""
	for _, base := range bases {
		one := records[base]
		if one.File == "" || !usable(dir, one) {
			continue
		}
		// Newer weather wins. Two caches can hold the same reference time in
		// different files — a correction published twice, or a machine moved from
		// one cache to another with its directory intact — and then the cache this
		// machine selected is the answer rather than whichever record a map read
		// first, because the machine's choice is the only claim about provenance it
		// can still make (issue #49 criterion 5).
		fromActive := base == book.Active
		if one.Reference.After(best.Reference) || (one.Reference.Equal(best.Reference) && fromActive && !bestFromActive) {
			best, bestBase, bestFromActive = one, base, fromActive
		}
	}
	return best, bestBase, best.File != ""
}

// NewestReference is the freshest weather of one product anywhere in this
// directory, which is the floor a new snapshot of that product has to clear: no
// cache this machine asks, and no message that arrives out of order, may make its
// forecast older (issue #1 story 51).
//
// The floor is per product, and cannot be one moment for the whole directory. A
// model run is about two and a half hours old when it is published at all, while a
// radar nowcast is minutes old, so a shared floor would refuse every model
// installation against the nowcast beside it, and the combined forecast would lose
// the product that carries a trip past two hours (issue #49 criterion 3,
// docs/feasibility/knmi-longer-range-forecast.md).
func (book Book) NewestReference(product snapshot.Product) time.Time {
	var newest time.Time
	for _, one := range book.recordsFor(product) {
		if one.File != "" && one.Reference.After(newest) {
			newest = one.Reference
		}
	}
	return newest
}

// Notice carries the facts behind a refresh note without fixing its wording.
type Notice struct {
	Code string   `json:"code"`
	Args []string `json:"args,omitempty"`
}

// Result is a refresh's verdict, snapshot, and observations. Notes retain the
// CLI wording while Notices carry those observations as structured data.
type Result struct {
	// Verb is "current", "refreshed" or "keeping", or empty when the refresh
	// ended in a failure rather than an answer.
	Verb string
	// State names the snapshot the answer describes — and on a failure that
	// got far enough to see what it was leaving in place, the record of that,
	// which is how a caller can say what it kept without reading the directory
	// twice.
	//
	// An empty Verb means this attempt made no statement about the weather: it
	// either ended in a failure, which the caller's error carries, or it asked a
	// cache that does not publish this product, which is a note rather than a
	// verdict.
	State State
	// Notes are the observations that belong beside the answer or the failure.
	Notes   []string
	Notices []Notice
}

// Refresh asks the cache for one product's latest forecast and installs it
// if, and only if, it is newer than what stands here and proves itself.
func Refresh(ctx context.Context, client *protocol.Client, dir string, product snapshot.Product) (result Result, failure error) {
	var notices []Notice
	defer func() { result.Notices = notices }()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Result{}, err
	}
	unlock, err := fsutil.LockDir(dir)
	if err != nil {
		return Result{}, err
	}
	defer unlock()

	base := client.Base.String()
	book, bookErr := ReadBook(dir)
	var notes []string
	if bookErr != nil {
		notes = append(notes, fmt.Sprintf("%v; the cache will be asked as though nothing were installed", bookErr))
		notices = append(notices, Notice{Code: "record-unreadable"})
	}
	// The record this refresh reports with is this cache's own. Another
	// cache's snapshot may still be in this directory, and its age is this
	// machine's to honour — but its file is not this refresh's to call the
	// installed one, and an answer that said otherwise would substitute one
	// operator's forecast for another's the day the traveler switched
	// (issue #1 stories 40 and 41; issue #17 criterion 3).
	own := book.Record(base, product)
	state := own
	if state.File == "" {
		state = book.Answer(product)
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
		notices = append(notices, Notice{Code: "snapshot-unusable", Args: []string{state.File}})
		state = State{}
		own = State{}
	}
	if state.File != "" && state.Base != base {
		notices = append(notices, Notice{Code: "other-source-kept", Args: []string{state.Base}})
	}

	region := product.Region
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
	if newest := book.NewestReference(product); (err == nil || errors.Is(err, protocol.ErrNotModified)) && !newest.IsZero() && offered.Before(newest) {
		kept, _, found := book.NewestUsable(dir, product)
		if !found {
			notices = append(notices, Notice{Code: "older-forecast-unreadable", Args: []string{formatTime(offered), formatTime(newest)}})
			return Result{Notes: notes}, fmt.Errorf("%s: the cache offers a forecast measured at %s, before the freshest one this directory remembers (%s), and none of the snapshots recorded here can still be read",
				revision, formatTime(offered), formatTime(newest))
		}
		notes = append(notes, fmt.Sprintf("%s: the cache published a forecast measured at %s, before the freshest one here, %s",
			revision, formatTime(offered), formatTime(newest)))
		notices = append(notices, Notice{Code: "older-forecast", Args: []string{
			revision, formatTime(offered), formatTime(newest), formatTime(kept.Reference),
		}})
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
		if note, notice := keptNote(dir, own); note != "" {
			notes = append(notes, note)
			notices = append(notices, notice)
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
			recorded, err := recordHeld(dir, book, base, manifest, etag, state.File, product)
			if err != nil {
				return Result{Notes: notes}, err
			}
			held = recorded
		} else if err := activateSource(dir, book, base); err != nil {
			return Result{State: state, Notes: notes}, err
		}
		return Result{Verb: "current", State: held, Notes: notes}, nil
	}
	next, err := install(ctx, client, dir, manifest, etag, book, product)
	if err != nil {
		if note, notice := keptNote(dir, own); note != "" {
			notes = append(notes, note)
			notices = append(notices, notice)
		}
		return Result{State: own, Notes: notes}, err
	}
	return Result{Verb: "refreshed", State: next, Notes: notes}, nil
}

// Attempt is one product to fetch from one cache. Several attempts share one
// client in the ordinary case: a hosted address publishes both products, and one
// refresh asks that one cache for each of them (issue #49 criterion 4).
type Attempt struct {
	Product snapshot.Product
	Client  *protocol.Client
}

// Outcome is how one attempt ended. A failure is carried as an error rather than
// as a verb, because what a failed refresh left installed is a fact about the
// directory and not a statement about the weather.
type Outcome struct {
	Product snapshot.Product
	Result  Result
	Err     error
}

// RefreshAll asks for every product a machine is configured to hold, in the order
// an answer prefers them, and returns one outcome per attempt.
//
// The attempts are independent by construction: each is a Refresh of its own, with
// its own install record, its own rollback floor and its own payload, so a cache
// whose model publication is broken cannot cost a traveler their nowcast, and a
// nowcast that failed to publish cannot cost them the hours beyond two
// (issue #49 criterion 3). Nothing here prints: whoever reports says each outcome
// in its own voice, and says all of them.
//
// A cache that publishes nothing at a product's address is not a cache that failed
// at it, and the difference is read from the answer itself rather than looked up in
// a catalog first: a refresh that asked what a cache publishes before asking it for
// weather would cost a second request every time, and the promise that a refresh
// which finds nothing new costs one request is what keeps a device willing to ask
// often (DESIGN.md 5.2). Only a product the table calls Optional can be missing this
// way: the nowcast is what makes an address a RainVector cache, so its absence is
// the broken cache it sounds like.
func RefreshAll(ctx context.Context, dir string, attempts []Attempt) []Outcome {
	outcomes := make([]Outcome, 0, len(attempts))
	for _, attempt := range attempts {
		result, err := Refresh(ctx, attempt.Client, dir, attempt.Product)
		if err != nil && attempt.Product.Optional && errors.Is(err, protocol.ErrMissing) {
			// Nothing at that address, by the cache's right rather than by its
			// failure: no verdict and no error, and a note saying which product this
			// machine will have to do without. What it already holds of that product
			// stays stated by the record, because an older model run is still the
			// weather beyond the nowcast's horizon until it is not.
			result.Notes = append(result.Notes, fmt.Sprintf(
				"%s publishes no %s: nothing is offered for %s/%s",
				attempt.Client.Base, attempt.Product.Name,
				attempt.Product.Region.Provider, attempt.Product.Region.ID))
			result.Notices = append(result.Notices, Notice{Code: "product-not-published"})
			result.Verb = ""
			err = nil
		}
		outcomes = append(outcomes, Outcome{Product: attempt.Product, Result: result, Err: err})
	}
	return outcomes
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
func install(ctx context.Context, client *protocol.Client, dir string, manifest *protocol.Manifest, etag string, book Book, product snapshot.Product) (State, error) {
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
		// A 404 or 410 behind a manifest that was served is not the absence of a
		// product: the cache advertised these bytes and cannot deliver them, and a
		// caller that read that as "nothing offered for this product" would report a
		// configuration to the operator instead of a broken shelf.
		if errors.Is(err, protocol.ErrMissing) {
			// Stated rather than chained: a caller that asks this error whether the
			// cache publishes nothing must get "no", because the cache did publish
			// this, and an absence that answers to both questions turns whichever one
			// the caller happens to check into the truth.
			return State{}, fmt.Errorf("%w: %s was published and cannot be fetched (%v)",
				protocol.ErrBrokenPromise, manifest.Snapshot.SHA256, err)
		}
		return State{}, err
	}
	if closeErr != nil {
		os.Remove(staged)
		return State{}, closeErr
	}
	defer os.Remove(staged)

	opened, err := verifyPayload(staged, written, manifest, product)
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
	replaced := book.Record(client.Base.String(), product)
	book.Active = client.Base.String()
	book.putRecord(client.Base.String(), product, next)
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
	for _, record := range b.everyRecord() {
		if record.state.File == file && record.state.Owned {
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
func recordHeld(dir string, book Book, base string, manifest *protocol.Manifest, etag string, file string, product snapshot.Product) (State, error) {
	path := filepath.Join(dir, file)
	info, err := os.Stat(path)
	if err != nil {
		return State{}, err
	}
	opened, err := verifyPayload(path, info.Size(), manifest, product)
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
	book.Active = base
	book.putRecord(base, product, held)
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
func verifyPayload(path string, written int64, manifest *protocol.Manifest, product snapshot.Product) (*snapshot.Snapshot, error) {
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
	if want := product.Region; opened.Region() != want {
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
	if err := product.Domain.Check(opened); err != nil {
		return nil, fmt.Errorf("%w: %w", protocol.ErrIncompatible, err)
	}
	return opened, nil
}

// ReadBook loads what a directory remembers. A non-nil error says the record
// could not be read or parsed at all — a directory with broken memory, which
// is not a directory where nothing is installed. What to do about that is the
// caller's: a refresh asks the cache as though nothing were installed, while
// an offline evaluation has no cache to ask and refuses with the refresh that
// would rewrite the record (issue #40 criterion 6).
func ReadBook(dir string) (Book, error) {
	empty := Book{Sources: map[string]State{}, Products: map[string]map[string]State{}}
	raw, err := fsutil.ReadLimited(filepath.Join(dir, StateName), maxCacheStateByte)
	if os.IsNotExist(err) {
		return empty, nil
	}
	if err != nil {
		return empty, fmt.Errorf("%s could not be read (%v)", StateName, err)
	}
	// Both shelves are made before the file is read into them, and that is not
	// tidiness: the record-writing methods take the Book by value, which is only
	// safe because a write lands in a map that already exists. A book decoded from
	// a file with nothing under "products" would otherwise allocate its second
	// shelf inside a copy, and the install would report a snapshot it then never
	// recorded (#49 criterion 4).
	book := Book{Sources: map[string]State{}, Products: map[string]map[string]State{}}
	if err := json.Unmarshal(raw, &book); err != nil {
		return empty, fmt.Errorf("%s could not be parsed (%v)", StateName, err)
	}
	// A record that names no file or no digest cannot be checked, so it is no
	// record at all: the cache gets asked as though nothing were installed for
	// that address rather than answering 304 to a claim nobody can prove. This
	// applies to a product's record exactly as it does to the first product's,
	// because a record nobody can prove is the same liability whichever product it
	// describes.
	for base, one := range book.Sources {
		if one.File == "" || one.Digest == "" {
			delete(book.Sources, base)
		}
	}
	for base, per := range book.Products {
		for key, one := range per {
			if one.File == "" || one.Digest == "" {
				delete(per, key)
			}
		}
		if len(per) == 0 {
			delete(book.Products, base)
		}
	}
	if !book.holds(book.Active) {
		book.Active = ""
	}
	return book, nil
}

// holds says whether any record of any product names this address, which is what
// makes an address the directory's active one. An address whose records have all
// aged out of the file is no longer describing what this machine answers with.
func (book Book) holds(base string) bool {
	if base == "" {
		return false
	}
	if _, ok := book.Sources[base]; ok {
		return true
	}
	return len(book.Products[base]) > 0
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
func keptNote(dir string, state State) (string, Notice) {
	if state.File == "" {
		return "", Notice{}
	}
	digest, err := fsutil.FileDigest(filepath.Join(dir, state.File))
	if err != nil {
		return fmt.Sprintf("nothing usable is installed either: %s could not be read (%v)", state.File, err),
			Notice{Code: "kept-unreadable", Args: []string{state.File}}
	}
	if digest != state.Digest {
		return fmt.Sprintf("nothing usable is installed either: %s no longer matches its recorded digest", state.File),
			Notice{Code: "kept-unreadable", Args: []string{state.File}}
	}
	return fmt.Sprintf("the installed snapshot is unchanged and still usable: %s", state.File),
		Notice{Code: "kept-usable", Args: []string{state.File}}
}

// formatTime prints an instant with every nanosecond it carries, the same
// spelling the CLI answers with, so an error text moved here reads the way it
// always did.
func formatTime(at time.Time) string {
	return at.Format(time.RFC3339Nano)
}
