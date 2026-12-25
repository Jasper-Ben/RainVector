// SPDX-License-Identifier: MIT

package storage

import (
	"context"
	"path"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
)

// backend is the shelf a store stands on, and it knows nothing about forecasts:
// bytes under a name, the names under a prefix, and one turn at a time. Two
// things satisfy it — a directory, and an S3-compatible bucket — and everything
// that makes a RainVector cache a RainVector cache (a payload proved before it
// is pointed at, a pointer that never moves backwards, an object kept until its
// promise runs out) is written once above this seam, against the promise that
// both shelves keep: a reader of a name sees whole bytes, either the ones it
// saw yesterday or the ones written since, and never a mixture (ADR 0003,
// ADR 0005).
//
// What the shelves do *not* promise in common is why the seam is this small and
// not merely a filesystem interface: a directory renames and locks with the
// kernel's help, a bucket PUTs a whole object and can refuse a write to a name
// that has been taken. A backend therefore exposes both, and the store chooses
// which to ask. Anything a backend cannot do on its own is not pretended to:
// see hold for what a bucket's lease has to give up.
type backend interface {
	// get returns the bytes stored under one key. A name nothing holds
	// answers with an error matching fs.ErrNotExist, which is how "no
	// forecast here" reaches the caller as itself rather than as a failure.
	get(ctx context.Context, key string) ([]byte, error)

	// size says how many bytes a name holds and whether it is there at all.
	// Asking without fetching is what keeps a catalog walk over a hundred
	// payloads from fetching a hundred payloads.
	size(ctx context.Context, key string) (int64, bool, error)

	// put stores raw under one key whole. A reader of that name sees the old
	// bytes or these, never a prefix of either.
	put(ctx context.Context, key string, raw []byte) error

	// remove deletes a key. If the shelf reports that the key was already
	// absent, remove returns an error matching fs.ErrNotExist. A bucket may
	// report success whether or not the key existed.
	remove(ctx context.Context, key string) error

	// list names the keys under one prefix, in a stable order, and nothing
	// else. There is no second index to have fallen out of step: the catalog
	// is a list, and a store that could name a pointer without listing it
	// could name one that is already gone.
	list(ctx context.Context, prefix string) ([]string, error)

	// ensure makes the shelf ready to hold keys and says why it cannot. This
	// is where a bucket that does not exist, an endpoint nothing answers, and
	// a key that is refused are heard about: at startup, in one sentence,
	// rather than in the middle of a client's request.
	ensure(ctx context.Context) error

	// hold acquires a named lease. If the name is taken, block says whether
	// to wait or return ErrLeaseHeld.
	hold(ctx context.Context, name string, block bool) (lease, error)

	// shelf is the one word an error message needs to say which of the two
	// this store is standing on, so that a reason never has to be guessed
	// from the shape of a path.
	shelf() string
}

// A lease must be released when its work is done. Its work context ends when
// the acquisition is lost or released. Before changing the shelf, verify asks
// whether this acquisition, not just its process, still holds the lease.
type lease struct {
	work    context.Context
	release func()
	verify  func(context.Context) error
	status  func() (IngestStatus, func(IngestStatus) error, error)
}

// The keys of one store, named once so that the shelf's layout and the writing
// into it cannot drift apart. They are relative and slash-separated, whichever
// shelf holds them: under a filesystem the prefix is the --root directory, and
// under a bucket it is the configured key prefix.
const (
	objectsDir = "objects"
	stateDir   = "state"
	latestDir  = "latest"
	// supersededDir is DESIGN.md 8.1's state/superseded/: the notes live with the
	// rest of the store's own state, not beside it. Under a bucket each note is
	// one object, because a bucket has no append; under a directory the notes are
	// written one file each as well, so that both shelves spell their layout the
	// same way and one reader serves both.
	supersededDir  = stateDir + "/superseded"
	leasesDir      = "leases"
	documentSuffix = ".json"

	// ingestStatusFile is the ingestion loop's own page of the store: not part
	// of what any client is served, but written into the store because the
	// ingest process and the serving process share a shelf and nothing else
	// (ADR 0003), and the shelf is the only channel they have.
	ingestStatusFile = "ingest.json"

	directoryPermissions = 0o755
	objectPermissions    = 0o644 // the weather itself is CC BY, so the shelf is not a secret
	documentPermissions  = 0o644

	// maxDocumentBytes bounds a manifest or status this store reads. These are
	// names, digests and times; anything larger is not one, and a store that
	// parsed it anyway would be guessing at what its pointer says.
	maxDocumentBytes = 1 << 20

	// documentETagBytes is how much of a digest the protocol's examples use as a
	// validator: enough to distinguish one publication from another, short
	// enough to be a header a device wants to send on every refresh.
	documentETagBytes = 16
)

// objectKey is where a payload lives: the name docs/protocol.md gives it, under
// the objects directory. Its digest is the whole of its identity, so two
// different files can never want one key.
func objectKey(digest string) string {
	return objectsDir + "/" + digest + protocol.ObjectExt
}

// manifestKey is one region's pointer.
func manifestKey(provider, region string) string {
	return stateDir + "/" + latestDir + "/" + provider + "/" + region + documentSuffix
}

// manifestPrefix is what a pointer walk lists.
func manifestPrefix() string {
	return stateDir + "/" + latestDir + "/"
}

// supersededKey is one note that a payload stopped being the current one at one
// moment. The moment is in the name as well as in the note because a digest can
// be superseded twice, and the second note must not overwrite the first.
func supersededKey(digest string, at time.Time) string {
	return supersededDir + "/" + formatKeyTime(at) + "-" + digest + documentSuffix
}

// supersededPrefix is what reading the notes lists.
func supersededPrefix() string {
	return supersededDir + "/"
}

func statusKey() string { return stateDir + "/" + ingestStatusFile }

func leaseKey(name string) string { return stateDir + "/" + leasesDir + "/" + name + ".json" }

// formatKeyTime is an instant in the one form a key may hold: whole seconds
// UTC, so that a note sorts by the moment it describes and a key never depends
// on a locale or a fraction of a second that a shelf would not echo back.
func formatKeyTime(at time.Time) string {
	return at.UTC().Format("20060102T150405Z")
}

// parseSupersededKey reads back what supersededKey wrote. A key under the
// superseded prefix that is not of that shape is not a note: it is somebody
// else's file in this prefix, and it is skipped rather than acted on.
func parseSupersededKey(key string) (digest string, at time.Time, ok bool) {
	name := strings.TrimPrefix(key, supersededPrefix())
	if name == key || !strings.HasSuffix(name, documentSuffix) {
		return "", time.Time{}, false
	}
	stamp, digest, found := strings.Cut(strings.TrimSuffix(name, documentSuffix), "-")
	if !found {
		return "", time.Time{}, false
	}
	at, err := time.Parse("20060102T150405Z", stamp)
	if err != nil || digest == "" {
		return "", time.Time{}, false
	}
	return digest, at, true
}

// cleanKey refuses a composed key that would name something else than it
// says. The identifiers that reach a key come from a request path that
// internal/server/distribution has already validated, and from a payload's own
// region name; this is the last gate before a name becomes a path or a bucket
// key, so it does not clean a name — it declines it.
func cleanKey(key string) error {
	if key == "" || path.Clean(key) != key {
		return ErrCorrupt
	}
	if strings.HasPrefix(key, "/") || strings.Contains(key, "//") || strings.HasSuffix(key, "/") {
		return ErrCorrupt
	}
	return nil
}
