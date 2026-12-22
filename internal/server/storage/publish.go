// SPDX-License-Identifier: MIT

package storage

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
	"syscall"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// Publication is one forecast a publisher wants this cache to offer.
//
// Everything a manifest says about the forecast is read from the payload itself,
// so the publisher cannot state a region, a horizon or a source that the bytes
// do not agree with. What it does supply — the publication time and, when it
// knows it, the publication being superseded — is the one thing the payload
// cannot know, because a snapshot says when the provider measured the weather,
// not when somebody decided to offer it (ADR 0002).
type Publication struct {
	// Payload is the encoded snapshot, byte for byte what a client will fetch.
	Payload []byte

	// PublishedAt is when this publication was made. Zero means now, in whole
	// seconds UTC, which is what the protocol can round-trip.
	PublishedAt time.Time

	// Replaces names the publication this one supersedes. Zero asks the store
	// to fill in whatever it currently points at, which is the honest answer
	// for a publisher that fetched the region's manifest before publishing and
	// saw a previous generation there.
	Replaces time.Time
}

// Publish writes a payload and only then moves a region's pointer to it.
//
// The order is the whole of the failure story (docs/protocol.md: publication
// order). Writing an object cannot damage the forecast already being served: the
// name is new, and nothing points at it until the manifest says so. Writing the
// manifest is a rename. So every way this function can fail — a payload that
// does not open, a disk that is full, a process killed halfway — leaves a client
// reading the forecast it read yesterday, and never a manifest naming bytes that
// are not there. The reverse order would advertise weather the cache cannot
// deliver, which is the one thing a cache must never do.
func (s *Store) Publish(ctx context.Context, publication Publication) (*protocol.Manifest, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(publication.Payload) == 0 {
		return nil, errors.New("storage: nothing to publish: the payload is empty")
	}
	opened, err := snapshot.Open(publication.Payload)
	if err != nil {
		return nil, fmt.Errorf("storage: refusing to publish a payload this cache could not itself read: %w", err)
	}
	region := opened.Region()
	metadata := opened.Metadata()
	from, until := opened.Validity()

	at := publication.PublishedAt
	if at.IsZero() {
		at = s.now()
	}
	at = publicationTime(at)
	digest := snapshot.PayloadDigest(publication.Payload)

	// From here the store's pointers are being decided, so they are decided with the
	// lock held. What is settled below — that this payload is not older than what the
	// region points at — is a claim about a file another publisher can be renaming at
	// the same moment, and a check that does not span the rename is a check the older
	// forecast can win (ADR 0005's single-writer ordering). The lock is the store's,
	// not the region's: objects are shared by region, and reclamation has to be able
	// to ask the same question nobody else is answering while it asks it.
	unlock, err := s.lock(publicationLockName)
	if err != nil {
		return nil, err
	}
	defer unlock()

	// An object already on the shelf is left exactly as it is: its name is its
	// content, so these bytes are that object, and an older manifest naming it
	// must keep working (DESIGN.md 5.2: retain prior objects).
	object := s.objectPath(digest)
	switch existing, err := os.Stat(object); {
	case err == nil && existing.IsDir():
		return nil, fmt.Errorf("storage: %s is a directory where an object belongs: %w", object, ErrCorrupt)
	case err == nil:
		if err := sameBytes(object, digest); err != nil {
			return nil, err
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	wrote := false
	if _, err := os.Stat(object); errors.Is(err, os.ErrNotExist) {
		wrote = true
		if err := writeAtomic(object, publication.Payload, objectPermissions); err != nil {
			return nil, err
		}
		// Read it back before anything points at it. On filesystems that lie
		// about durability this is the only way to know the bytes arrived, and
		// a manifest published over bytes that did not would be a promise this
		// cache cannot keep for a year.
		if err := sameBytes(object, digest); err != nil {
			return nil, err
		}
	}

	current, hadCurrent, err := s.currentManifest(region.Provider, region.ID)
	if err != nil {
		return nil, err
	}
	if hadCurrent && current.Snapshot.SHA256 == digest {
		if !wrote {
			return nil, fmt.Errorf("storage: %s is already the published forecast of %s/%s: %w",
				shortDigest(digest), region.Provider, region.ID, ErrNothingNew)
		}
		// The pointer already named these bytes, and the shelf had lost them. The
		// object is now where the pointer says it is, which is the whole of the
		// repair this run was for: report what is served rather than that there
		// was nothing to do, because there was, and an operator who just healed a
		// hole should not be told the cache was fine all along
		// (docs/protocol.md: publication order).
		return &current, nil
	}
	if hadCurrent && metadata.ReferenceTime.Before(current.Snapshot.UpdatedFrom) {
		// A late arrival: the provider republished, or a publisher retried an old
		// file after a restart, and the payload describes weather measured
		// earlier than the forecast already being served. Pointing at it would
		// make every client's forecast older, which no client can detect from the
		// document alone (issue #1 story 51; ADR 0002). A correction of the same
		// reference time stays publishable, which is what story 52 asks for.
		return nil, fmt.Errorf("storage: %s/%s already serves a forecast measured at %s; publishing %s would move the reference time backwards",
			region.Provider, region.ID, current.Snapshot.UpdatedFrom.Format(time.RFC3339),
			metadata.ReferenceTime.Format(time.RFC3339))
	}
	replaces := publication.Replaces
	if replaces.IsZero() && hadCurrent {
		// The instant the superseded snapshot was published, not the moment its
		// pointer happened to be written down: docs/protocol.md defines replaces
		// as the publication a client may have missed, and those two times are
		// only the same as long as nobody restates a pointer.
		replaces = current.Snapshot.PublishedAt
	}

	manifest := &protocol.Manifest{
		ProtocolVersion: protocol.Version,
		Snapshot: protocol.Publication{
			BodyBytes:   int64(metadata.Body.Bytes),
			BodySHA256:  metadata.Body.SHA256,
			Bytes:       int64(len(publication.Payload)),
			Expires:     at.Add(ValidityHorizon),
			Format:      metadata.Format,
			Href:        objectReference(digest),
			PublishedAt: at,
			Region:      region.ID,
			Replaces:    publicationTime(replaces),
			SHA256:      digest,
			Steps:       len(metadata.Steps),
			UpdatedFrom: metadata.ReferenceTime,
			ValidFrom:   from,
			ValidTo:     until,
		},
		Source:    sourceOf(metadata),
		UpdatedAt: at,
	}
	if reference, err := protocol.ManifestPath(region.Provider, region.ID); err == nil && s.base != "" {
		manifest.Snapshot.URL = s.base + "/" + reference
	}
	// The check is the same one a client applies and the same one a later read
	// applies, so a pointer that would be refused when fetched is never written
	// in the first place.
	if err := manifest.Check(region.Provider, region.ID); err != nil {
		return nil, fmt.Errorf("storage: the publication is not publishable: %w", err)
	}

	// The moment this publication moves the pointer is the moment the other object
	// stops being reachable from a current manifest, and ADR 0005 counts the grace
	// period from there rather than from whenever the bytes were first written: a
	// forecast that stayed current for a month and is replaced today is a forecast
	// somebody may have fetched minutes ago. The clock here is the store's own, not
	// the publication time below — an operator may restate a manifest with an older
	// publication time, which says something about when the forecast was assembled and
	// must not be read as saying that its predecessor was replaced three days ago.
	// Writing the moment down before the rename means reclamation never has to guess,
	// and a rename that then fails leaves only a record about an object that is still
	// referenced, which prune checks for before it removes anything.
	if hadCurrent && current.Snapshot.SHA256 != digest {
		if err := s.noteSuperseded(current.Snapshot.SHA256, publicationTime(s.now())); err != nil {
			return nil, err
		}
	}

	// Last, and by rename: a reader sees either the forecast it knew or this
	// one, never a half-written promise.
	pointer := s.manifestPath(region.Provider, region.ID)
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeAtomic(pointer, append(raw, '\n'), documentPermissions); err != nil {
		return nil, err
	}
	return manifest, nil
}

// ErrNothingNew says the payload is already what this region points at, which is
// a publisher that has fetched nothing since its last run rather than a cache
// with a problem. Nothing changes on disk in that case, including the validator
// clients hold.
var ErrNothingNew = errors.New("storage: that payload is already published")

// lockRegion takes the publication lock for one region. It is a file, and the
// lock is the one the kernel keeps for a process: publishers are separate runs of
// a scheduler rather than threads, and a publisher that dies halfway cannot wedge
// the cache behind it (ADR 0005). Blocking rather than trying and failing: two
// publishers of one region are a normal thing to happen, and one of them waiting
// a second is what ordering costs.
// publicationLockName is the lock every publication and every reclamation takes:
// one writer over the store's pointers and objects at a time.
const publicationLockName = "publish"

// lock takes an advisory lock under one name, which is how publication and
// reclamation agree on one writer at a time without a server to coordinate them:
// the store is a directory, and a directory already knows how to serialise two
// processes that agree to ask first.
func (s *Store) lock(name string) (func(), error) {
	directory := filepath.Join(s.root, stateDir, locksDir)
	if err := os.MkdirAll(directory, directoryPermissions); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(directory, name+".lock"), os.O_CREATE|os.O_RDWR, documentPermissions)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		lock.Close()
		return nil, err
	}
	return func() {
		syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		lock.Close()
	}, nil
}

// currentManifest reads a region's pointer without the checks a request needs,
// for publication, which wants to know what it is superseding and whether the
// same forecast is already there.
func (s *Store) currentManifest(provider, region string) (protocol.Manifest, bool, error) {
	raw, err := s.readManifest(provider, region)
	if errors.Is(err, os.ErrNotExist) {
		return protocol.Manifest{}, false, nil
	}
	if err != nil {
		return protocol.Manifest{}, false, err
	}
	manifest, err := decodeManifest(raw, provider, region)
	if err != nil {
		return protocol.Manifest{}, false, err
	}
	return manifest, true, nil
}

// sameBytes proves an object against the name it is filed under, at the one
// moment when a wrong byte is still cheap to fix: before anything points at it.
// The read side checks the same digest again (see Object), because publication
// day is not the only day a file can go wrong.
func sameBytes(path, digest string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return err
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != digest {
		return fmt.Errorf("storage: %s holds bytes that hash to %s, not the %s its name promises: %w",
			path, got, digest, ErrCorrupt)
	}
	return nil
}

// sourceOf names the provider files the payload says it was made from. The
// manifest repeats what the payload already states rather than taking the
// publisher's word for it, so a cache cannot advertise a source it did not use
// (DESIGN.md 5.2, ADR 0001).
// The payload names one forecast file and Open has already refused any other count,
// so the first match is the only match: the manifest and the client that later reads
// this payload are looking at the same record rather than at whichever one their
// iteration happened to reach (ADR 0005).
func sourceOf(metadata snapshot.Metadata) protocol.Source {
	source := protocol.Source{}
	for _, one := range metadata.Provenance.Sources {
		if one.Role != snapshot.RoleForecast {
			continue
		}
		// The provider's record of the file: its name, the moment it was last
		// modified, and its digest as the validator. The digest rather than a
		// provider-supplied token, because the provider offers none that
		// survives a file being overwritten after publication — and an
		// overwriting is exactly what this field exists to detect (ADR 0002).
		// Not the download link, which is signed, expires, and would turn this
		// cache's documents into a route into a provider's bucket
		// (docs/feasibility/knmi-domain-mask.md: the signed URLs are not
		// provenance and must not be logged).
		source.Revision = one.File
		source.LastModified = one.LastModified
		source.ETag = one.SHA256
		if one.File != "" && metadata.Provenance.PlatformURL != "" && one.Dataset != "" && one.DatasetVersion != "" {
			source.URL = metadata.Provenance.PlatformURL + "/datasets/" + one.Dataset + "/" +
				one.DatasetVersion + "/files/" + one.File
		}
	}
	return source
}

// writeAtomic puts a file in place through a temporary in the same directory, so
// a reader never sees a partial document, and syncs the directory so the rename
// outlives the machine.
func writeAtomic(path string, content []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), directoryPermissions); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".publish-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name()) // a no-op once the rename succeeds
	if _, err := temp.Write(content); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Chmod(mode); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return err
	}
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil // the file is in place; a durability check cannot undo that
	}
	defer directory.Close()
	_ = directory.Sync()
	return nil
}

// objectReference is how an object appears inside a document rather than in a
// path: relative to the cache's own base, so a deployment mounted under a prefix
// keeps working without rewriting the pointers (DESIGN.md 5.2).
func objectReference(digest string) string {
	return protocol.Prefix + "/objects/" + digest + protocol.ObjectExt
}

func shortDigest(digest string) string {
	if len(digest) > documentETagBytes*2 {
		return digest[:documentETagBytes*2]
	}
	return digest
}
