// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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
	// cacheTimeout bounds one refresh's worth of reading. A payload is at most
	// what a reader may hold, so an hour of silence is a dead cache, not a slow
	// one, and a dead cache must stop holding a refresh open.
	cacheTimeout = 60 * time.Second
)

// cacheState is what this machine holds and how it asks whether that is still
// current. The ETag is the whole of the revalidation: with it a refresh that
// finds nothing new costs one request and no bytes, which is what keeps a
// device willing to ask often (DESIGN.md 5.2).
type cacheState struct {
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

	state, note := readCacheState(dir)
	var notes []string
	if note != "" {
		notes = append(notes, note)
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

	// What the cache calls current is only worth fetching if it is newer than
	// what stands here, and a forecast whose horizon has already closed is not
	// newer in any sense a traveller would notice (ADR 0005: an installed
	// snapshot never moves backwards).
	if state.File != "" {
		switch {
		case manifest.Snapshot.ValidTo.Before(state.ValidFrom):
			printCacheAnswer("keeping", out, dir, state)
			printNotes(out, append(notes, fmt.Sprintf("%s: the cache published a forecast ending at %s, before the installed one began",
				manifest.Source.Revision, formatTime(manifest.Snapshot.ValidTo))))
			return nil
		case !manifest.Snapshot.PublishedAt.After(state.PublishedAt):
			printCacheAnswer("current", out, dir, state)
			printNotes(out, notes)
			return nil
		}
	}

	next, err := installFromCache(ctx, client, dir, manifest, etag)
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
func installFromCache(ctx context.Context, client *protocol.Client, dir string, manifest *protocol.Manifest, etag string) (cacheState, error) {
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
	if err := writeCacheState(dir, next); err != nil {
		return cacheState{}, err
	}
	prunePayload(dir, next)
	return next, nil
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
	body := opened.Metadata().Body
	if manifest.Snapshot.BodySHA256 != "" && body.SHA256 != manifest.Snapshot.BodySHA256 {
		return nil, fmt.Errorf("the payload's samples hash to %s, not the %s the manifest promised: %w",
			body.SHA256, manifest.Snapshot.BodySHA256, protocol.ErrDigest)
	}
	if manifest.Snapshot.BodyBytes != 0 && manifest.Snapshot.BodyBytes != int64(body.Bytes) {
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
	return opened, nil
}

// payloadFileName names a payload by what it is rather than by when it arrived,
// so two refreshes of one forecast agree on the file and a stale one can be
// recognised without reading it.
func payloadFileName(digest string) string {
	return "snapshot-" + digest + protocol.ObjectExt
}

// prunePayload removes the payload the new one replaced. Only a snapshot-shaped
// name this directory holds is touched, and only after the new one is recorded,
// so a failure here leaves a surplus file and never a missing one.
func prunePayload(dir string, keep cacheState) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == keep.File || !payloadFileNameMatches(name) {
			continue
		}
		os.Remove(filepath.Join(dir, name))
	}
}

func payloadFileNameMatches(name string) bool {
	return strings.HasPrefix(name, "snapshot-") && strings.HasSuffix(name, protocol.ObjectExt) &&
		protocol.IsDigest(name[len("snapshot-"):len(name)-len(protocol.ObjectExt)])
}

func readCacheState(dir string) (cacheState, string) {
	raw, err := readLimited(filepath.Join(dir, cacheStateName), maxCacheStateByte)
	if os.IsNotExist(err) {
		return cacheState{}, ""
	}
	if err != nil {
		return cacheState{}, fmt.Sprintf("%s could not be read (%v); the cache will be asked as though nothing were installed", cacheStateName, err)
	}
	state := cacheState{}
	if err := json.Unmarshal(raw, &state); err != nil {
		return cacheState{}, fmt.Sprintf("%s could not be parsed (%v); the cache will be asked as though nothing were installed", cacheStateName, err)
	}
	if state.File == "" || state.Digest == "" {
		return cacheState{}, fmt.Sprintf("%s records no installed snapshot; the cache will be asked as though nothing were installed", cacheStateName)
	}
	return state, ""
}

func writeCacheState(dir string, state cacheState) error {
	raw, err := json.MarshalIndent(state, "", "  ")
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

// cacheClient is the one HTTP client a cache refresh needs: no credentials are
// configured, so none can leak, and the whole conversation is bounded by one
// timeout rather than by a retry policy this protocol does not need.
func cacheClient(address string) (*protocol.Client, error) {
	return protocol.NewClient(address, &http.Client{Timeout: cacheTimeout})
}
