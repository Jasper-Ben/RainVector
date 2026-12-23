// SPDX-License-Identifier: MIT

// Package storage is a RainVector cache's shelf: the payloads it can hand out,
// named by the digest of their bytes, and one pointer per region saying which
// of them is current. What a cache tells a client is derived from these files
// and from nothing else, so an answer that names a forecast the shelf does not
// hold cannot be written down at all (DESIGN.md 5.2).
//
// # Layout
//
// Under the root directory:
//
//	objects/<sha256>.bin.zz
//		One payload, in the name docs/protocol.md gives it. Written once and
//		never changed: the digest of a payload is its address, so two different
//		files can never share a name and a client that cached an object is never
//		told its copy is wrong.
//	state/latest/<provider>/<region>.json
//		The region's current manifest. This file is the pointer Publish moves,
//		atomically, and it is the only thing that says what is current.
//
// Nothing else, deliberately: there is no index to have fallen out of step with
// the files, the catalog is whatever a walk of state/latest says it is, and a
// document's ETag is derived from the publication it names rather than from the
// bytes of a rendered document, so it survives a restart, a reformatted
// document, and a cache moved to another address alike.
//
// # Publication order
//
// A payload is installed before it is pointed at (docs/protocol.md): written to
// a temporary name in the same directory, fsynced, put in place under its
// digest, read back and verified — the digest of the whole file against its
// address — and only then does the pointer move, by rename. Anything that fails
// before that rename leaves the previous forecast exactly as reachable as it
// was; there is no failure after it to hide. An object whose name is already
// taken is proved against the bytes rather than replaced, which is the same
// promise from the other side: two different files cannot occupy one name.
//
// Several publishers may share a store directory. Every write is atomic, so they
// cannot leave a half-written file for a reader, and a reader always sees one
// complete generation; the publishers may then race each other, in which case
// the later rename wins and the other publication is simply not what is current.
// Serving itself never writes.
//
// # Retention
//
// docs/protocol.md permits deleting an object once no current manifest points
// at it and a grace period has passed. This store takes none of that licence: it
// never deletes an object, so a client mid-download or holding an older
// manifest always finds the bytes its manifest named. The cost is bounded and
// predictable — a payload measured 0.03 MB on a dry day and 0.83 MB on a wet one
// (docs/feasibility/knmi-snapshot-encoding.md), and KNMI publishes one per five
// minutes at the finest — so an operator who would rather have the disk back
// removes objects no manifest names, which is a file operation outside this
// package rather than a reaper that could delete something still reachable.
package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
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

// The layout's own names, so that the walk of a store and the write into one
// cannot drift apart.
const (
	objectsDir     = "objects"
	stateDir       = "state"
	latestDir      = "latest"
	locksDir       = "locks"
	documentSuffix = ".json"

	directoryPermissions = 0o755
	objectPermissions    = 0o644 // the weather itself is CC BY, so the shelf is not a secret
	documentPermissions  = 0o644

	// maxDocumentBytes bounds a manifest this store reads. A manifest is names,
	// digests and times; anything larger is not a manifest, and a store that
	// parsed it anyway would be guessing at what its pointer says.
	maxDocumentBytes = 1 << 20

	// documentETagBytes is how much of a digest the protocol's examples use as a
	// validator: enough to distinguish one publication from another, short
	// enough to be a header a device wants to send on every refresh.
	documentETagBytes = 16
)

// ErrLeaseHeld says another process already holds the named lease. It is not
// retried here: a lease is how a deployment says "one of you" — an ingestion
// publisher, say (DESIGN.md 4.2) — and whoever is second should say so and
// stop, not queue unseen.
var ErrLeaseHeld = errors.New("storage: another process holds that lease")

// Lease takes an exclusive, non-blocking advisory lock under one name for as
// long as the returned function is not called. Unlike the publication lock —
// which publishers take and release seconds apart, hundreds of times a day —
// a lease spans a whole run of a long-lived process, and a holder that dies
// releases it with the kernel's help.
func (s *Store) Lease(name string) (func(), error) {
	directory := filepath.Join(s.root, stateDir, locksDir)
	if err := os.MkdirAll(directory, directoryPermissions); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(filepath.Join(directory, name+".lock"), os.O_CREATE|os.O_RDWR, documentPermissions)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			// The one answer that means "someone else is here": contention,
			// stated as contention. Anything else — a read-only mount, a
			// filesystem that cannot do locks — is an error about this
			// store, and an operator needs to hear it as that rather than
			// being pointed at a competitor who does not exist.
			return nil, fmt.Errorf("%w: %s", ErrLeaseHeld, name)
		}
		return nil, fmt.Errorf("storage: the %s lease could not be taken: %w", name, err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
			file.Close()
		})
	}, nil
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
}

// Store is a directory of published forecasts. It is a value holding a path and
// a clock: the state is the files, so two Stores over one directory are the
// same store.
type Store struct {
	root string
	now  func() time.Time
	base string
}

// Open prepares a store directory and reads what already stands in it. The
// directories are created when missing, because an empty cache is a legitimate
// state and a first publish should not depend on a scaffold someone remembered
// to make. Reading what is there is not optional: a cache that discovered
// halfway through its first request that the pointer it is about to hand out is
// nonsense would have been better off refusing to start.
func Open(root string, options *Options) (*Store, error) {
	if root == "" {
		return nil, errors.New("storage: no store directory: pass --root")
	}
	store := &Store{root: root, now: time.Now}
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
	for _, dir := range []string{filepath.Join(store.root, objectsDir), filepath.Join(store.root, stateDir, latestDir)} {
		if err := os.MkdirAll(dir, directoryPermissions); err != nil {
			return nil, err
		}
	}
	// What is checked at startup is the pointers, not the shelf: a store whose
	// object went missing must still open, because refusing to start would make
	// the only two ways of healing it — republishing the forecast, and serving the
	// 503 that tells clients to keep what they hold — impossible. A hole is
	// reported where a client asks (Manifest, Catalog), not by holding the door
	// shut (docs/protocol.md: status codes).
	if _, err := store.pointers(); err != nil {
		return nil, err
	}
	return store, nil
}

// pointer is one region's current answer as the store's own directory names it.
type pointer struct {
	provider string
	region   string
	manifest protocol.Manifest
}

// pointers walks state/latest and decodes every pointer it finds. This is what
// startup checks and what the catalog is built from: a pointer that cannot be
// decoded, or names a region this protocol cannot address, is a corrupt store,
// whatever else is on the shelf.
func (s *Store) pointers() ([]pointer, error) {
	providers, err := os.ReadDir(filepath.Join(s.root, stateDir, latestDir))
	if err != nil {
		return nil, err
	}
	var found []pointer
	for _, providerDir := range providers {
		// A stray file is not a pointer and cannot lie about what is served; a
		// stray directory could only be a provider name, and a store whose names
		// are not names this protocol can address is corrupt.
		if !providerDir.IsDir() {
			continue
		}
		provider := providerDir.Name()
		if _, err := protocol.ManifestPath(provider, "x"); err != nil {
			return nil, fmt.Errorf("storage: %s: %w", filepath.Join(stateDir, latestDir, provider), ErrCorrupt)
		}
		regions, err := os.ReadDir(filepath.Join(s.root, stateDir, latestDir, provider))
		if err != nil {
			return nil, err
		}
		for _, regionFile := range regions {
			if regionFile.IsDir() || !strings.HasSuffix(regionFile.Name(), documentSuffix) {
				continue // as above: not shaped like a pointer, so not one
			}
			region := strings.TrimSuffix(regionFile.Name(), documentSuffix)
			if _, err := protocol.ManifestPath(provider, region); err != nil {
				return nil, fmt.Errorf("storage: %s: %w", filepath.Join(stateDir, latestDir, provider, regionFile.Name()), ErrCorrupt)
			}
			manifest, err := s.manifestFile(provider, region)
			if err != nil {
				return nil, err
			}
			found = append(found, pointer{provider: provider, region: region, manifest: manifest})
		}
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
		return "", fmt.Errorf("storage: the cache base URL %q carries credentials, and this cache asks for none", raw)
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
// client asks whether it still is. The pointer file is the only thing that
// states it, so there is no second place for a stale forecast to hide.
func (s *Store) Manifest(provider, region string) (protocol.Manifest, string, error) {
	if _, err := protocol.ManifestPath(provider, region); err != nil {
		return protocol.Manifest{}, "", err
	}
	raw, err := s.readManifest(provider, region)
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
	if _, err := os.Stat(s.objectPath(manifest.Snapshot.SHA256)); err != nil {
		return protocol.Manifest{}, "", fmt.Errorf("storage: the manifest of %s/%s names %s, which is not on the shelf: %w",
			provider, region, manifest.Snapshot.SHA256, ErrCorrupt)
	}
	return manifest, validator(provider, region, manifest.Snapshot.PublishedAt, manifest.Snapshot.SHA256), nil
}

// Catalog is what this store can serve right now, derived from the pointers it
// holds: a region appears while its manifest file exists and not otherwise, so
// the document cannot name a forecast that is not on the shelf and no
// configuration can add one (DESIGN.md 5.2).
func (s *Store) Catalog() (protocol.Catalog, string, error) {
	pointed, err := s.pointers()
	if errors.Is(err, fs.ErrNotExist) {
		return protocol.Catalog{}, "", ErrNothingPublished
	}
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
		if _, err := os.Stat(s.objectPath(manifest.Snapshot.SHA256)); err != nil {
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
// the name. The reader is rewound to the start of the file and the caller closes
// it; the size is what a response may promise.
//
// Checking on the way out is what buys an object its `immutable` cache header.
// Telling a client never to ask again is only honest if a wrong byte can never
// be served under a right name (docs/protocol.md: served forever unchanged or
// not at all), and a store that found out later would learn it from a device
// that had been told to keep the bad bytes for a year. The cost is one hash of
// a payload that measures a few hundred kilobytes, which is not the reason a
// download takes as long as it does.
func (s *Store) Object(digest string) (*os.File, int64, error) {
	if !protocol.IsDigest(digest) {
		return nil, 0, fmt.Errorf("storage: %q is not an object address, which is 64 lower-case hex digits", digest)
	}
	name := s.objectPath(digest)
	file, err := os.Open(name)
	if err != nil {
		return nil, 0, err
	}
	release := func() { file.Close() }
	info, err := file.Stat()
	if err != nil {
		release()
		return nil, 0, err
	}
	if info.IsDir() {
		release()
		return nil, 0, fmt.Errorf("storage: %s is a directory: %w", name, ErrCorrupt)
	}
	if info.Size() > snapshot.MaxPayloadBytes {
		release()
		return nil, 0, fmt.Errorf("storage: %s holds %s bytes, past the %s a payload may be: %w",
			name, sizeText(info.Size()), sizeText(snapshot.MaxPayloadBytes), ErrCorrupt)
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		release()
		return nil, 0, err
	}
	if got := digestOf(raw); got != digest {
		release()
		return nil, 0, fmt.Errorf("storage: %s holds bytes that hash to %s: %w: %w",
			name, got, ErrCorrupt, protocol.ErrDigest)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		release()
		return nil, 0, err
	}
	return file, info.Size(), nil
}

// digestOf is the content address docs/protocol.md puts in an object's name: the
// digest of exactly these bytes, lower-case hex.
func digestOf(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// readManifest returns a pointer file's bytes, and errors that name the file
// when it is more than a manifest can be.
func (s *Store) readManifest(provider, region string) ([]byte, error) {
	name := s.manifestPath(provider, region)
	info, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxDocumentBytes {
		return nil, fmt.Errorf("storage: %s is %d bytes, past the %d a manifest can need: %w",
			name, info.Size(), maxDocumentBytes, ErrCorrupt)
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// manifestFile reads and validates one pointer, for the catalog's walk, which
// has no caller waiting for a specific region and so no tolerance for a pointer
// that says something else.
func (s *Store) manifestFile(provider, region string) (protocol.Manifest, error) {
	raw, err := s.readManifest(provider, region)
	if errors.Is(err, fs.ErrNotExist) {
		// The catalog's walk listed the file a moment ago and it is gone: the
		// store is being edited under us, which is corrupt rather than empty.
		return protocol.Manifest{}, fmt.Errorf("storage: %s vanished: %w", s.manifestPath(provider, region), ErrCorrupt)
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

func (s *Store) objectPath(digest string) string {
	return filepath.Join(s.root, objectsDir, digest+protocol.ObjectExt)
}

func (s *Store) manifestPath(provider, region string) string {
	return filepath.Join(s.root, stateDir, latestDir, provider, region+documentSuffix)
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

// publicationTime is the instant a publication is stamped with: UTC, whole
// seconds, because the protocol writes instants that way and a manifest whose
// time needs a fraction of a second to round-trip is a manifest a client cannot
// compare with what it stored.
func publicationTime(at time.Time) time.Time {
	return at.UTC().Truncate(time.Second)
}

// sizeText is a byte count for an error message.
func sizeText(bytes int64) string { return strconv.FormatInt(bytes, 10) }
