// SPDX-License-Identifier: MIT

package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
)

// The superseded notes are what makes reclamation safe to reason about: an
// object's arrival says when a forecast was published, and only these notes say
// when it stopped being the one on offer. They are one key each rather than one
// appended file because a bucket cannot append to an object it already has
// (ADR 0003) — and because a note that is its own key is a note that can be
// forgotten on its own, which is what reclamation does once its object has gone.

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
func (s *Store) noteSuperseded(ctx context.Context, digest string, at time.Time) error {
	if digest == "" {
		return nil
	}
	record, err := json.Marshal(supersession{Digest: digest, At: at.UTC()})
	if err != nil {
		return err
	}
	// Written before the pointer that replaces this object is moved into place,
	// so a note exists for every replacement that can happen — and a note whose
	// move then failed names an object that is still referenced, which is the
	// direction reclamation checks before it removes anything.
	if err := s.b.put(ctx, supersededKey(digest, at), append(record, '\n')); err != nil {
		return fmt.Errorf("storage: the superseded forecast could not be noted down on %s: %w", s.b.shelf(), err)
	}
	return nil
}

// supersessions reads the notes of what has been replaced, oldest moment first. A
// note that cannot be read is skipped rather than fatal: the note is a convenience
// for reclamation, and an unreadable one means an object is kept, which is the
// safe direction for a store whose objects are named by their content.
//
// The notes are one per replacement under state/superseded/, which is where
// DESIGN.md 8.1 puts its own documents. A directory store last written before
// that layout keeps the same history in one append-only file, which
// supersessions reads along with the notes so that reclamation keeps its promise
// across the change (ADR 0005).
func (s *Store) supersessions(ctx context.Context) ([]supersession, error) {
	keys, err := s.b.list(ctx, supersededPrefix())
	if err != nil {
		return nil, err
	}
	// The key begins with the moment it describes, so listing is already the
	// order reclamation wants; it is stated here rather than trusted.
	slices.Sort(keys)
	var found []supersession
	for _, key := range keys {
		raw, err := s.b.get(ctx, key)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue // a note the shelf will not give back keeps its object
		}
		var one supersession
		if err := json.Unmarshal(raw, &one); err != nil || one.Digest == "" || one.At.IsZero() {
			continue
		}
		found = append(found, one)
	}
	// A store that predates the one-note-per-key layout kept this history in one
	// appended file, which no note-keeping code reads any more. Reading it is not
	// nostalgia: ADR 0005's reclamation contract is that a replaced payload goes
	// when its grace period runs out, and a store upgraded from that layout has
	// payloads whose only record of replacement is in that file. Lines that do not
	// parse are skipped — a torn final line is what an interrupted publication
	// leaves behind — and the file is never rewritten, so a note whose object has
	// gone simply names nothing next time round.
	if older, ok := s.b.(legacyLedger); ok {
		legacy, err := older.legacySupersessions(ctx)
		if err != nil {
			return nil, err
		}
		found = append(found, legacy...)
	}
	slices.SortFunc(found, func(a, b supersession) int { return a.At.Compare(b.At) })
	return found, nil
}

// legacyLedger is the backend that once kept the ledger of replacements as one
// append-only file rather than as notes, and can still read what it wrote. Only a
// directory store ever had such a file: the bucket layout was written after the
// change, so a bucket has nothing older than its own notes to report.
type legacyLedger interface {
	legacySupersessions(ctx context.Context) ([]supersession, error)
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
// correction — is simply live again. The lock is the one publishers take: on a
// bucket it can expire while a prune walks the shelf, so every delete asks again
// whether this acquisition can still act on the manifests it read.
//
// Reclamation is a command an operator runs, not a job the store starts: a cache that
// deletes on its own initiative is a cache nobody can reason about at three in the
// morning, and a retention schedule belongs with the deployment that owns the disk
// (DESIGN.md: retention).
func (s *Store) Prune(ctx context.Context) ([]string, error) {
	lock, err := s.b.hold(ctx, publicationLockName, true)
	if err != nil {
		return nil, err
	}
	defer lock.release()
	work := lock.work

	referenced, grace, err := s.promises(work)
	if err != nil {
		return nil, err
	}
	if grace <= 0 {
		// A store with no manifest promises nothing, so nothing here says how long
		// a replaced object stays reachable, and deleting on a guess would be the
		// same mistake as a reaper with an invented number.
		return nil, nil
	}
	// One decision per payload, measured from the newest moment it was
	// replaced: a digest can be superseded, published again and superseded a
	// second time, and it is the second replacement that says when it stopped
	// being reachable — the first note's moment is history by then. The digests
	// are decided in sorted order so that a run reports the same list twice.
	replaced, err := s.supersessions(work)
	if err != nil {
		return nil, err
	}
	latest := make(map[string]time.Time, len(replaced))
	for _, one := range replaced {
		if !protocol.IsDigest(one.Digest) {
			continue // not a digest this store could have written: nothing to reclaim
		}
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
	gone := make(map[string]bool, len(digests))
	for _, digest := range digests {
		if referenced[digest] {
			continue // live again, and a later replacement will note it again
		}
		if s.now().Before(latest[digest].Add(grace)) {
			continue // still inside the promise that made it reachable
		}
		if err := lock.verify(work); err != nil {
			return removed, err
		}
		err := s.b.remove(work, objectKey(digest))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, fmt.Errorf("storage: reclaiming %s from %s: %w", digest, s.b.shelf(), err)
		}
		gone[digest] = true
		if err != nil {
			continue // the legacy ledger can still name an already reclaimed payload
		}
		// What an operator reads back is the payload's own name, which is the
		// same on either shelf and is what an ls or a bucket listing will show.
		removed = append(removed, digest+protocol.ObjectExt)
	}
	// The notes of reclaimed payloads go with them, so the store's memory of what
	// it replaced stays no longer than the shelf's memory of holding it.
	for _, one := range replaced {
		if !gone[one.Digest] {
			continue
		}
		if err := lock.verify(work); err != nil {
			return removed, err
		}
		if err := s.b.remove(work, supersededKey(one.Digest, one.At)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return removed, fmt.Errorf("storage: forgetting the supersession of %s: %w", one.Digest, err)
		}
	}
	return removed, nil
}

// promises are the objects the store's manifests name, by digest, and how long a
// promise of this store stays open: the widest span between publication and
// expiry that any manifest in it issues.
func (s *Store) promises(ctx context.Context) (map[string]bool, time.Duration, error) {
	current, err := s.pointers(ctx)
	if err != nil {
		return nil, 0, err
	}
	referenced := make(map[string]bool, len(current))
	var grace time.Duration
	for _, one := range current {
		referenced[one.manifest.Snapshot.SHA256] = true
		if open := one.manifest.Snapshot.Expires.Sub(one.manifest.Snapshot.PublishedAt); open > grace {
			grace = open
		}
	}
	return referenced, grace, nil
}
