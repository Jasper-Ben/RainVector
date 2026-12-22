// SPDX-License-Identifier: MIT

package storage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
)

// supersededFile is the store's note of what it replaced and when, which is what
// makes reclamation safe to reason about: an object's arrival says when a forecast
// was published, and only this record says when it stopped being the one on offer.
const supersededFile = "superseded.jsonl"

// supersession is one forecast replaced by another, at the moment of replacement.
type supersession struct {
	Digest string    `json:"digest"`
	At     time.Time `json:"at"`
}

// noteSuperseded records that a publication moved a region's pointer off these
// bytes at the given moment. It runs before the rename, under the publication lock,
// so a record exists for every replacement that can happen; the reverse — a record
// for a replacement whose rename then failed — is harmless, because the object it
// names is still referenced and the reference is checked again before anything is
// removed (ADR 0005).
func (s *Store) noteSuperseded(digest string, at time.Time) error {
	if digest == "" {
		return nil
	}
	record, err := json.Marshal(supersession{Digest: digest, At: at.UTC()})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(s.root, stateDir), directoryPermissions); err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(s.root, stateDir, supersededFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, documentPermissions)
	if err != nil {
		return err
	}
	if _, err := log.Write(append(record, '\n')); err != nil {
		log.Close()
		return fmt.Errorf("storage: the superseded forecast could not be noted down: %w", err)
	}
	// Closed, and so handed to the filesystem, before the pointer that replaces this
	// object is renamed into place.
	if err := log.Close(); err != nil {
		return fmt.Errorf("storage: the superseded forecast could not be noted down: %w", err)
	}
	return nil
}

// supersessions reads the record of what has been replaced. A line that cannot be
// read is skipped rather than fatal: the note is a convenience for reclamation, and
// an unreadable one means an object is kept, which is the safe direction for a store
// whose objects are named by their content.
func (s *Store) supersessions() ([]supersession, error) {
	raw, err := os.ReadFile(filepath.Join(s.root, stateDir, supersededFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var found []supersession
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var one supersession
		if err := json.Unmarshal([]byte(line), &one); err != nil || one.Digest == "" || one.At.IsZero() {
			continue
		}
		found = append(found, one)
	}
	return found, nil
}

// Prune removes the payloads this store has replaced once the grace period that kept
// them reachable has run out, and reports what it took.
//
// ADR 0005 counts that period from the replacement, so the store writes the moment of
// each replacement down (noteSuperseded) and measures from it. The length of the
// period is not a number an operator has to remember either: it is the span every
// manifest this store issues promises to be honoured for — the distance between its
// publication and its `expires` — which is exactly how long a client may still be
// acting on a document it was handed, cache included, and how long an in-flight fetch
// of the object it names may run.
//
// An object a manifest names is never removed, whatever the record says about it, so
// a payload that was replaced and then published again — the same bytes offered as a
// correction — is simply live again, and its supersession is retired. The lock is the
// one publishers take, so no object can be listed as unreachable and then reclaimed
// out from under a publication that is reusing it.
//
// Reclamation is a command an operator runs, not a job the store starts: a cache that
// deletes on its own initiative is a cache nobody can reason about at three in the
// morning, and a retention schedule belongs with the deployment that owns the disk
// (DESIGN.md: retention).
func (s *Store) Prune() ([]string, error) {
	unlock, err := s.lock(publicationLockName)
	if err != nil {
		return nil, err
	}
	defer unlock()

	referenced, grace, err := s.promises()
	if err != nil {
		return nil, err
	}
	if grace <= 0 {
		// A store with no manifest promises nothing, so nothing here says how long
		// a replaced object stays reachable, and deleting on a guess would be the
		// same mistake as a reaper with an invented number.
		return nil, nil
	}
	replaced, err := s.supersessions()
	if err != nil {
		return nil, err
	}
	// One entry per object, at the latest moment it was replaced: a digest can be
	// superseded, published again and superseded a second time, and it is the second
	// replacement that says when it stopped being reachable, not the first. The
	// digests are walked in order so that a run reports the same list twice.
	latest := make(map[string]time.Time, len(replaced))
	for _, one := range replaced {
		if at, known := latest[one.Digest]; !known || one.At.After(at) {
			latest[one.Digest] = one.At
		}
	}
	digests := make([]string, 0, len(latest))
	for digest := range latest {
		digests = append(digests, digest)
	}
	slices.Sort(digests)

	var removed []string
	var kept []supersession
	for _, digest := range digests {
		name, err := protocol.ObjectPath(digest)
		if err != nil {
			continue // not a digest this store could have written: nothing to reclaim
		}
		object := filepath.Base(name)
		if referenced[object] {
			continue // live again, and a later replacement will note it again
		}
		at := latest[digest]
		if s.now().Before(at.Add(grace)) {
			// Still inside the promise that made it reachable. The note is rewritten
			// with the one moment that matters rather than every supersession it has
			// been through.
			kept = append(kept, supersession{Digest: digest, At: at})
			continue
		}
		if err := os.Remove(filepath.Join(s.root, objectsDir, object)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, fmt.Errorf("storage: reclaiming %s: %w", digest, err)
		}
		removed = append(removed, object)
	}
	if len(kept) != len(replaced) {
		if err := s.rewriteSuperseded(kept); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// rewriteSuperseded replaces the note with what still matters: entries whose object is
// in service again are retired, and entries already reclaimed are gone, so the note
// stays no longer than the store's own memory requires.
func (s *Store) rewriteSuperseded(kept []supersession) error {
	var raw []byte
	for _, one := range kept {
		record, err := json.Marshal(one)
		if err != nil {
			return err
		}
		raw = append(raw, append(record, '\n')...)
	}
	return writeAtomic(filepath.Join(s.root, stateDir, supersededFile), raw, documentPermissions)
}

// promises are the objects the store's manifests name and how long a promise of
// this store stays open: the widest span between publication and expiry that any
// manifest in it issues.
func (s *Store) promises() (map[string]bool, time.Duration, error) {
	current, err := s.pointers()
	if err != nil {
		return nil, 0, err
	}
	referenced := make(map[string]bool, len(current))
	var grace time.Duration
	for _, one := range current {
		name, err := protocol.ObjectPath(one.manifest.Snapshot.SHA256)
		if err != nil {
			return nil, 0, err
		}
		referenced[filepath.Base(name)] = true
		if open := one.manifest.Snapshot.Expires.Sub(one.manifest.Snapshot.PublishedAt); open > grace {
			grace = open
		}
	}
	return referenced, grace, nil
}
