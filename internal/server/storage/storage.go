// SPDX-License-Identifier: MIT

// Package storage is a RainVector cache's shelf: the payloads it can hand out,
// named by the digest of their bytes, and one pointer per region saying which
// of them is current. What a cache tells a client is derived from these files
// and from nothing else, so an answer that names a forecast the shelf does not
// hold cannot be written down at all (DESIGN.md 5.2).
//
// # Layout
//
// Under the store's root — a directory, or a key prefix in a bucket:
//
//	objects/<sha256>.bin.zz
//		One payload, in the name docs/protocol.md gives it. Written once and
//		never changed: the digest of a payload is its address, so two different
//		files can never share a name and a client that cached an object is never
//		told its copy is wrong.
//	state/latest/<provider>/<region>.json
//		The region's current manifest. This key is the pointer Publish moves,
//		and it is the only thing that says what is current.
//	state/superseded/<moment>-<sha256>.json
//		One line of bookkeeping: that a payload stopped being current at that
//		moment, which is what retention is measured from (ADR 0005).
//	state/ingest.json, state/leases/<name>.json
//		The ingestion loop's report, and the leases by which one publisher at a
//		time is decided.
//
// Nothing else, deliberately: there is no index to have fallen out of step with
// the files, the catalog is whatever a listing of state/latest says it is, and a
// document's ETag is derived from the publication it names rather than from the
// bytes of a rendered document, so it survives a restart, a reformatted
// document, and a cache moved to another address alike.
//
// # Two shelves
//
// Everything above this line is written once against backend, which is a
// shelf that holds bytes under names and can take a turn at a time: either a
// directory (filesystem.go) or an S3-compatible bucket (s3.go). The two are
// interchangeable by configuration and nothing a client can observe says which
// one a cache is standing on (ADR 0003). What differs is how each keeps this
// package's promises, so the differences are recorded where they are paid for:
// a rename versus a whole-object PUT for a pointer, a kernel lock versus a
// conditional create and a renewal for a lease.
//
// # Publication order
//
// A payload is installed before it is pointed at (docs/protocol.md): written
// under its digest, read back and verified — the digest of the whole file
// against its address — and only then does the pointer move. Anything that
// fails before that move leaves the previous forecast exactly as reachable as
// it was; there is no failure after it to hide. An object whose name is already
// taken is proved against the bytes rather than replaced, which is the same
// promise from the other side: two different files cannot occupy one name.
//
// Several publishers may share a store. A shelf cannot leave a half-written key
// for a reader, so they cannot corrupt one another; the publishers may then race
// each other, in which case the one whose turn the lock settled decides and the
// other publication is simply not what is current. Serving itself never writes.
//
// # Retention
//
// docs/protocol.md permits deleting an object once no current manifest points
// at it and a grace period has passed. This store takes none of that licence by
// itself: it never deletes an object on its own initiative, so a client
// mid-download or holding an older manifest always finds the bytes its manifest
// named. The cost is bounded and predictable — a payload measured 0.03 MB on a
// dry day and 0.83 MB on a wet one (docs/feasibility/knmi-snapshot-encoding.md),
// and KNMI publishes one per five minutes at the finest — so an operator who
// would rather have the space back runs Prune, or configures a lifecycle rule
// that keeps the same promise (docs/protocol.md: retention).
package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// ValidityHorizon is how long past its publication a snapshot stays the answer
// to "what is current", and is what a manifest and the catalog name in their
// `expires` fields. It is the same provisional span the CLI calls stale —
// three five-minute forecast steps, with no measured threshold behind it yet
// (cmd/rainvector/compare.go's --stale-after default) — measured from the
// publication rather than the reference time, because it is a promise about how
// long this cache keeps answering for the forecast rather than about the age of
// the provider's file. A client that finds the horizon passed asks again; it
// loses nothing but the freshness (docs/protocol.md).
const ValidityHorizon = 20 * time.Minute

// ErrLeaseHeld says another process already holds the named lease. It is not
// retried here: a lease is how a deployment says "one of you" — an ingestion
// publisher, say (DESIGN.md 4.2) — and whoever is second should say so and
// stop, not queue unseen.
var ErrLeaseHeld = errors.New("storage: another process holds that lease")

// Lease takes the non-blocking ingest lease and claims the status document
// before handing back its counters. Release it even if the work already ended.
func (s *Store) Lease(ctx context.Context) (*IngestLease, error) {
	held, err := s.b.hold(ctx, ingestLeaseName, false)
	if err != nil {
		return nil, err
	}
	initial, record, err := held.status()
	if err != nil {
		cause := context.Cause(held.work)
		held.release()
		if errors.Is(cause, ErrLeaseHeld) {
			return nil, cause
		}
		return nil, err
	}
	return &IngestLease{work: held.work, release: held.release, initial: initial, record: record}, nil
}

// ErrNothingPublished says a store holds no current forecast for what was
// asked. It is not a fault: a cache nobody has published to is a working cache,
// and the answer to the client is that there is nothing here and no reason to
// change what it holds (docs/protocol.md).
var ErrNothingPublished = errors.New("storage: nothing is published for that region")

// ErrCorrupt says a file in the store is not what its name and place promise.
// Nothing here repairs or routes around one: a cache that guessed would publish
// a forecast it cannot account for, so the operator is told instead.
var ErrCorrupt = errors.New("storage: the store is corrupt")

// Options says how a store stamps what it publishes.
type Options struct {
	// Now is the clock a publication is stamped with. It defaults to the wall
	// clock; a test passes a fixed one so that a promise about `expires` can be
	// checked rather than compared with a moving target.
	Now func() time.Time

	// BaseURL is the address the deployment publishes under, and is what a
	// manifest names as its own URL. It is optional because a store does not
	// need to know where it is reachable in order to hold a forecast; a handler
	// that is told one (see internal/server/distribution) serves that instead,
	// so an operator who moves a cache does not have to republish.
	BaseURL string

	// Logf receives the shelf's own operational lines while the store runs:
	// what a bucket says about a lease it lost, which is the one thing about a
	// bucket that an operator has to hear after startup rather than at it.
	// A directory never needs it, because the kernel releases its locks.
	Logf func(format string, args ...any)
}

// Store is a shelf of published forecasts and the clock they are stamped by.
// The state is the shelf's keys, so two Stores over one shelf are the same
// store.
type Store struct {
	b    backend
	now  func() time.Time
	base string
}

// Open prepares a store directory and reads what already stands in it. This is
// the filesystem shelf of ADR 0003: the same cache, the same protocol, the
// forecasts resting on a directory this host owns.
func Open(root string, options *Options) (*Store, error) {
	if root == "" {
		return nil, errors.New("storage: no store directory: pass --root")
	}
	return open(&filesystem{root: root}, options)
}

// open is the startup both shelves share: make the shelf ready, then read what
// is on it. Reading is not optional: a cache that discovered halfway through its
// first request that the pointer it is about to hand out is nonsense would have
// been better off refusing to start. What is checked is the pointers, not the
// shelf: a store whose object went missing must still open, because refusing to
// start would make the only two ways of healing it — republishing the forecast,
// and serving the 503 that tells clients to keep what they hold — impossible. A
// hole is reported where a client asks (Manifest, Catalog), not by holding the
// door shut (docs/protocol.md: status codes).
func open(b backend, options *Options) (*Store, error) {
	store := &Store{b: b, now: time.Now}
	if options != nil {
		if options.Now != nil {
			store.now = options.Now
		}
		if options.BaseURL != "" {
			base, err := BaseURL(options.BaseURL)
			if err != nil {
				return nil, err
			}
			store.base = base
		}
	}
	if err := b.ensure(context.Background()); err != nil {
		return nil, err
	}
	if _, err := store.pointers(context.Background()); err != nil {
		return nil, err
	}
	return store, nil
}

// pointer is one region's current answer as the store's own keys name it.
type pointer struct {
	provider string
	region   string
	manifest protocol.Manifest
}

// pointers lists the pointers and decodes every one it finds. This is what
// startup checks and what the catalog is built from: a pointer that cannot be
// decoded, or names a region this protocol cannot address, is a corrupt store,
// whatever else is on the shelf.
func (s *Store) pointers(ctx context.Context) ([]pointer, error) {
	keys, err := s.b.list(ctx, manifestPrefix())
	if err != nil {
		return nil, err
	}
	var found []pointer
	for _, key := range keys {
		rest, named := strings.CutPrefix(key, manifestPrefix())
		if !named {
			continue // not under the pointer prefix, so not one
		}
		provider, regionFile, split := strings.Cut(rest, "/")
		if !split || !strings.HasSuffix(regionFile, documentSuffix) {
			continue // a stray key cannot lie about what is served
		}
		region := strings.TrimSuffix(regionFile, documentSuffix)
		// A name this protocol cannot address could not have been written by
		// this store, and a store whose names are not names it can serve is
		// corrupt rather than merely odd.
		if _, err := protocol.ManifestPath(provider, region); err != nil {
			return nil, fmt.Errorf("storage: %s: %w", key, ErrCorrupt)
		}
		manifest, err := s.manifestFile(ctx, provider, region)
		if err != nil {
			return nil, err
		}
		found = append(found, pointer{provider: provider, region: region, manifest: manifest})
	}
	return found, nil
}

// BaseURL normalizes the address a deployment publishes under. HTTPS is
// required everywhere except loopback, which is where the tests' own server
// lives: a forecast is redistributable data, so there is no reason to hand it
// over in plaintext to anyone who can watch the wire (docs/protocol.md,
// ADR 0003). A path is kept, because a cache mounted under a prefix answers at
// <prefix>/api/v1/… (DESIGN.md 5.2) and its documents must say the same.
func BaseURL(raw string) (string, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("storage: the cache base URL %q is not a URL: %w", raw, err)
	}
	switch parsed.Scheme {
	case "https":
	case "http":
		if !isLoopback(parsed.Hostname()) {
			return "", fmt.Errorf("storage: the cache base URL %q sends a forecast in plaintext to anyone watching; use https", raw)
		}
	default:
		return "", fmt.Errorf("storage: the cache base URL %q speaks %q, and a cache is reachable over https", raw, parsed.Scheme)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("storage: the cache base URL %q names no host", raw)
	}
	if parsed.User != nil {
		return "", fmt.Errorf("storage: the cache base URL %q carries credentials, which this cache asks for none of", raw)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("storage: the cache base URL %q carries a query or fragment, which every client would then send on every request", raw)
	}
	base := parsed.Scheme + "://" + parsed.Host
	if path := strings.TrimSuffix(parsed.Path, "/"); path != "" && path != "/" {
		base += path
	}
	return base, nil
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Manifest is one region's current answer, and the validator with which a
// client asks whether it still is. The pointer key is the only thing that
// states it, so there is no second place for a stale forecast to hide.
func (s *Store) Manifest(ctx context.Context, provider, region string) (protocol.Manifest, string, error) {
	if _, err := protocol.ManifestPath(provider, region); err != nil {
		return protocol.Manifest{}, "", err
	}
	raw, err := s.b.get(ctx, manifestKey(provider, region))
	if errors.Is(err, fs.ErrNotExist) {
		return protocol.Manifest{}, "", fmt.Errorf("%s/%s: %w", provider, region, ErrNothingPublished)
	}
	if err != nil {
		return protocol.Manifest{}, "", err
	}
	manifest, err := decodeManifest(raw, provider, region)
	if err != nil {
		return protocol.Manifest{}, "", err
	}
	// Answering with a pointer whose payload is not on the shelf would send a
	// client to a 404 of its own, where it cannot tell a hole in this cache from
	// a region with no forecast. Saying so here is what turns that into a 503,
	// which every client already reads as "keep what you have"
	// (docs/protocol.md: publication order).
	if _, held, err := s.b.size(ctx, objectKey(manifest.Snapshot.SHA256)); err != nil {
		return protocol.Manifest{}, "", err
	} else if !held {
		return protocol.Manifest{}, "", fmt.Errorf("storage: the manifest of %s/%s names %s, which is not on the shelf: %w",
			provider, region, manifest.Snapshot.SHA256, ErrCorrupt)
	}
	return manifest, validator(provider, region, manifest.Snapshot.PublishedAt, manifest.Snapshot.SHA256), nil
}

// Catalog is what this store can serve right now, derived from the pointers it
// holds: a region appears while its manifest key exists and not otherwise, so
// the document cannot name a forecast that is not on the shelf and no
// configuration can add one (DESIGN.md 5.2).
func (s *Store) Catalog() (protocol.Catalog, string, error) {
	pointed, err := s.pointers(context.Background())
	if err != nil {
		return protocol.Catalog{}, "", err
	}
	var (
		entries []protocol.CatalogEntry
		newest  time.Time
	)
	for _, one := range pointed {
		provider, region, manifest := one.provider, one.region, one.manifest
		href, err := protocol.ManifestPath(provider, region)
		if err != nil {
			return protocol.Catalog{}, "", err
		}
		// A pointer naming an object the shelf no longer holds is corrupt, not a
		// region worth listing: a catalog entry that 404s when asked is worse than
		// no entry, because a client would conclude the region has no forecast and
		// stop asking a cache that has one to give
		// (docs/protocol.md: publication order).
		if _, held, err := s.b.size(context.Background(), objectKey(manifest.Snapshot.SHA256)); err != nil {
			return protocol.Catalog{}, "", err
		} else if !held {
			return protocol.Catalog{}, "", fmt.Errorf("storage: %s names %s, which is not on the shelf: %w",
				href, manifest.Snapshot.SHA256, ErrCorrupt)
		}
		entries = append(entries, protocol.CatalogEntry{
			ETag:              validator(provider, region, manifest.Snapshot.PublishedAt, manifest.Snapshot.SHA256),
			Href:              href,
			LatestPublication: manifest.Snapshot.PublishedAt,
			Region:            region,
			Provider:          provider,
			SchemaVersion:     1,
		})
		if manifest.Snapshot.PublishedAt.After(newest) {
			newest = manifest.Snapshot.PublishedAt
		}
	}
	if len(entries) == 0 {
		return protocol.Catalog{}, "", ErrNothingPublished
	}
	body := protocol.CatalogBody{
		ETag: catalogValidator(entries),
		// docs/protocol.md says this document's publishedAt is when it was
		// derived, and this is that instant for a store whose contents just
		// changed. The wall clock would not be: a cache that stamped the moment
		// of the request would hand out a different document every time it is
		// asked while telling the asker that nothing changed, and a validator
		// promises those two things agree.
		PublishedAt: newest,
		UpdatedAt:   newest,
		Expires:     newest.Add(ValidityHorizon),
	}
	return protocol.Catalog{ProtocolVersion: protocol.Version, Catalog: body, Forecasts: entries}, body.ETag, nil
}

// Object opens one payload so a request can read it, and proves on the way out
// what publication proved on the way in: that the bytes behind the name hash to
// the name. The reader starts at the first byte and the caller closes it; the
// size is what a response may promise.
//
// Checking on the way out is what buys an object its `immutable` cache header.
// Telling a client never to ask again is only honest if a wrong byte can never
// be served under a right name (docs/protocol.md: served forever unchanged or
// not at all), and a store that found out later would learn it from a device
// that had been told to keep the bad bytes for a year. The cost is one hash of
// a payload that measures a few hundred kilobytes, which is not the reason a
// download takes as long as it does.
func (s *Store) Object(digest string) (io.ReadCloser, int64, error) {
	return s.ObjectContext(context.Background(), digest)
}

// ObjectContext is Object with a say: a reader that is giving up — a
// shutdown, a lost lease — stops the read instead of waiting for the
// storage to answer (the ingest loop reads payloads through this while it
// holds the lock that releases it) (#51).
func (s *Store) ObjectContext(ctx context.Context, digest string) (io.ReadCloser, int64, error) {
	if !protocol.IsDigest(digest) {
		return nil, 0, fmt.Errorf("storage: %q is not an object address, which is 64 lower-case hex digits", digest)
	}
	key := objectKey(digest)
	size, held, err := s.b.size(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	if !held {
		return nil, 0, fmt.Errorf("storage: %s: %w", key, fs.ErrNotExist)
	}
	if size > snapshot.MaxPayloadBytes {
		return nil, 0, fmt.Errorf("storage: %s holds %s bytes, past the %s a payload may be: %w",
			key, sizeText(size), sizeText(snapshot.MaxPayloadBytes), ErrCorrupt)
	}
	raw, err := s.b.get(ctx, key)
	if err != nil {
		return nil, 0, err
	}
	if got := digestOf(raw); got != digest {
		return nil, 0, fmt.Errorf("storage: %s holds bytes that hash to %s: %w: %w",
			key, got, ErrCorrupt, protocol.ErrDigest)
	}
	return io.NopCloser(bytes.NewReader(raw)), int64(len(raw)), nil
}

// digestOf is the content address docs/protocol.md puts in an object's name: the
// digest of exactly these bytes, lower-case hex.
func digestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// manifestFile reads and validates one pointer found during a shelf walk.
func (s *Store) manifestFile(ctx context.Context, provider, region string) (protocol.Manifest, error) {
	raw, err := s.b.get(ctx, manifestKey(provider, region))
	if errors.Is(err, fs.ErrNotExist) {
		// The listing named the key a moment ago and it is gone: the store is
		// being edited under us, which is corrupt rather than empty.
		return protocol.Manifest{}, fmt.Errorf("storage: %s vanished: %w", manifestKey(provider, region), ErrCorrupt)
	}
	if err != nil {
		return protocol.Manifest{}, err
	}
	return decodeManifest(raw, provider, region)
}

// decodeManifest reads a pointer and proves it says what its place in the store
// claims it says, so a manifest filed under one region while naming another is
// refused rather than served.
func decodeManifest(raw []byte, provider, region string) (protocol.Manifest, error) {
	var manifest protocol.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return protocol.Manifest{}, fmt.Errorf("storage: the manifest of %s/%s is unreadable: %w: %w",
			provider, region, err, ErrCorrupt)
	}
	if err := manifest.Check(provider, region); err != nil {
		return protocol.Manifest{}, fmt.Errorf("storage: the manifest of %s/%s is not what it claims: %w: %w",
			provider, region, err, ErrCorrupt)
	}
	return manifest, nil
}

// validator is the strong ETag of one region's manifest: 16 hex of SHA-256 over
// the facts that make it a different answer — which region, which payload,
// which publication. It is not a hash of the document, because a document says
// two things that can change while the answer stays the same: the absolute URL
// of the manifest, which belongs to the deployment rather than to the forecast,
// and the moment this store happened to write it down. Same publication, same
// validator, forever (docs/protocol.md's HTTP rules).
func validator(provider, region string, publishedAt time.Time, digest string) string {
	hash := sha256.New()
	for _, field := range []string{provider, region, digest, publishedAt.UTC().Format(time.RFC3339)} {
		hash.Write([]byte(field))
		hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))[:documentETagBytes]
}

// catalogValidator is the catalog's own validator: what the store can publish,
// which is the set of publications its entries name and nothing else. Two
// requests to an unchanged shelf answer with the same validator even though the
// document beside it was rendered twice.
func catalogValidator(entries []protocol.CatalogEntry) string {
	hash := sha256.New()
	for _, entry := range entries {
		hash.Write([]byte(entry.ETag))
		hash.Write([]byte{0})
	}
	return hex.EncodeToString(hash.Sum(nil))[:documentETagBytes]
}

// manifestURL is where this store says its own manifests live, or empty when it
// was never told where it is reachable.
func (s *Store) manifestURL(provider, region string) string {
	path, err := protocol.ManifestPath(provider, region)
	if err != nil || s.base == "" {
		return ""
	}
	return s.base + "/" + path
}

// Shelf says where this store's bytes actually live, for the one line a command
// prints when it starts: an operator reading a log should be able to tell a
// directory cache from a bucket cache without opening a configuration file
// (ADR 0003).
func (s *Store) Shelf() string { return s.b.shelf() }

// publicationTime is the instant a publication is stamped with: UTC, whole
// seconds, because the protocol writes instants that way and a manifest whose
// time needs a fraction of a second to round-trip is a manifest a client cannot
// compare with what it stored.
func publicationTime(at time.Time) time.Time {
	return at.UTC().Truncate(time.Second)
}

// sizeText is a byte count for an error message.
func sizeText(bytes int64) string { return strconv.FormatInt(bytes, 10) }
