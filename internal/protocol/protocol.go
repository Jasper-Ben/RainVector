// SPDX-License-Identifier: MIT

// Package protocol is the address book and the client for RainVector's own
// distribution protocol: what a cache's URLs look like, what the two JSON
// documents on them say, and how to ask for them without learning anything
// about the person asking. The bytes behind those addresses are the snapshot
// format, which internal/snapshot owns; nothing here interprets a sample.
//
// docs/protocol.md is the contract. Where a decision below is not obvious from
// it, the comment says which clause it serves.
package protocol

import (
	"encoding/hex"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// Version is the only protocol this client and this cache speak, and it is the
// snapshot format's own name: one string tells a client whether it can read
// what it is being offered at all.
const Version = snapshot.Format

// The three addresses, relative to the base URL an operator configures.
const (
	CatalogFile = "catalog.json"
	Filename    = "latest.json"
	ObjectExt   = ".bin.zz"
)

// Prefix is the versioned part of every path.
const Prefix = "api/v1"

var identifier = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)

// CatalogFile lists what a cache can serve. It is derived from the store rather
// than configured, so an entry that names a snapshot no longer present cannot
// survive a restart.
type Catalog struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Catalog         CatalogBody    `json:"catalog"`
	Forecasts       []CatalogEntry `json:"forecasts"`
}

type CatalogBody struct {
	ETag        string    `json:"etag"`
	Expires     time.Time `json:"expires"`
	PublishedAt time.Time `json:"publishedAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// CatalogEntry is one region a cache serves, with everything a client needs to
// decide whether to ask it for anything.
type CatalogEntry struct {
	ETag              string    `json:"etag"`
	Href              string    `json:"href"`
	LatestPublication time.Time `json:"latestPublication"`
	Region            string    `json:"region"`
	Provider          string    `json:"provider"`
	SchemaVersion     int       `json:"schemaVersion"`
}

// Manifest is the answer to "what is the current forecast for this region", and
// the document a client trusts when it decides to download anything.
type Manifest struct {
	ProtocolVersion string      `json:"protocolVersion"`
	Snapshot        Publication `json:"snapshot"`
	Source          Source      `json:"source"`
	UpdatedAt       time.Time   `json:"updatedAt"`
}

// Snapshot says which bytes to fetch and what they must turn out to be. Two
// digests, because they answer different questions: SHA256 addresses the file
// the cache promises to hand back, BodySHA256 is what the samples must hash to
// once inflated, which is what makes a truncated payload impossible to pass off
// as complete.
type Publication struct {
	BodyBytes   int64     `json:"bodyBytes"`
	BodySHA256  string    `json:"bodySha256"`
	Bytes       int64     `json:"bytes"`
	Expires     time.Time `json:"expires"`
	Format      string    `json:"format"`
	Href        string    `json:"href"`
	PublishedAt time.Time `json:"publishedAt"`
	Region      string    `json:"region"`
	Replaces    time.Time `json:"replaces"`
	SHA256      string    `json:"sha256"`
	Steps       int       `json:"steps"`
	UpdatedFrom time.Time `json:"updatedFrom"`
	URL         string    `json:"url"`
	ValidFrom   time.Time `json:"validFrom"`
	ValidTo     time.Time `json:"validTo"`
}

// Source records the provider record this snapshot was made from, so a client
// can tell which revision of the provider's data it is looking at without
// asking the provider again (DESIGN.md 5.2).
type Source struct {
	ETag         string    `json:"etag"`
	LastModified time.Time `json:"lastModified"`
	Revision     string    `json:"revision"`
	URL          string    `json:"url"`
}

// CatalogPath is the catalog's address under a base URL.
func CatalogPath() string { return Prefix + "/" + CatalogFile }

// ManifestPath is one region's latest-manifest address. An identifier that
// would not survive a URL path is refused here rather than escaped, because a
// cache that served it would not be the cache this client configured.
func ManifestPath(provider, region string) (string, error) {
	for _, one := range []struct {
		what, value string
	}{
		{"provider", provider}, {"region", region},
	} {
		if !identifier.MatchString(one.value) {
			return "", fmt.Errorf("protocol: %s %q is not an identifier this protocol can address", one.what, one.value)
		}
	}
	return Prefix + "/forecasts/" + provider + "/" + region + "/" + Filename, nil
}

// ObjectPath is where a payload of this digest lives.
func ObjectPath(digest string) (string, error) {
	if !isDigest(digest) {
		return "", fmt.Errorf("protocol: object digest %q is not 64 lower-case hex digits", digest)
	}
	return Prefix + "/objects/" + digest + ObjectExt, nil
}

// IsDigest reports whether a string is the content address the protocol uses.
func IsDigest(value string) bool { return isDigest(value) }

func isDigest(value string) bool {
	if len(value) != 2*sha256Bytes {
		return false
	}
	_, err := hex.DecodeString(value)
	if err != nil {
		return false
	}
	// Lower case only: the address appears in a URL, and two spellings of one
	// digest would be two objects.
	return value == strings.ToLower(value)
}

const sha256Bytes = 32

// EmptyCatalogError identifies a cache that has not published any forecast yet.
type EmptyCatalogError struct{}

func (*EmptyCatalogError) Error() string {
	return "protocol: the catalog lists no forecast: " + ErrIncompatible.Error()
}
func (*EmptyCatalogError) Unwrap() error { return ErrIncompatible }

// CheckVersions refuses a document this client cannot read. It is the first
// thing done with any response, before a single field is trusted.
func (c *Catalog) CheckVersions() error {
	if c.ProtocolVersion != Version {
		return fmt.Errorf("protocol: the catalog speaks %q and this client speaks %q: %w",
			c.ProtocolVersion, Version, ErrIncompatible)
	}
	if len(c.Forecasts) == 0 {
		return &EmptyCatalogError{}
	}
	for _, entry := range c.Forecasts {
		if !identifier.MatchString(entry.Provider) || !identifier.MatchString(entry.Region) {
			return fmt.Errorf("protocol: the catalog lists %s/%s, which is not addressable: %w",
				entry.Provider, entry.Region, ErrIncompatible)
		}
	}
	return nil
}

// Check states what a manifest must satisfy before a client downloads anything
// it names, for a request for provider/region.
func (m *Manifest) Check(provider, region string) error {
	if m.ProtocolVersion != Version {
		return fmt.Errorf("protocol: the manifest speaks %q and this client speaks %q: %w",
			m.ProtocolVersion, Version, ErrIncompatible)
	}
	if m.Snapshot.Format != Version {
		return fmt.Errorf("protocol: the snapshot is format %q, which this client cannot read: %w",
			m.Snapshot.Format, ErrIncompatible)
	}
	if m.Snapshot.Region != region {
		return fmt.Errorf("protocol: the manifest is for region %q, not the %q asked for",
			m.Snapshot.Region, region)
	}
	if !isDigest(m.Snapshot.SHA256) {
		return fmt.Errorf("protocol: the snapshot address %q is not a content digest: %w",
			m.Snapshot.SHA256, ErrIncompatible)
	}
	if want, err := ObjectPath(m.Snapshot.SHA256); err != nil {
		return err
	} else if got := referencePath(m.Snapshot.Href); got != want && got != "/"+want {
		// The manifest's own promise is the digest; its pointer must be the
		// address that digest is stored at, or a client would fetch one object
		// and check it against another.
		return fmt.Errorf("protocol: the snapshot hashes to %s but points at %s: %w",
			m.Snapshot.SHA256, showReference(m.Snapshot.Href), ErrIncompatible)
	}
	// The body digest is what a client checks the samples against rather than the
	// file's, and the length the inflated stream must have: a manifest without one
	// is a document whose promises cannot be checked, not a weaker promise.
	if m.Snapshot.BodySHA256 == "" {
		return fmt.Errorf("protocol: the manifest states no body digest: %w", ErrIncompatible)
	}
	if !isDigest(m.Snapshot.BodySHA256) {
		return fmt.Errorf("protocol: the body digest %q is not a content digest: %w",
			m.Snapshot.BodySHA256, ErrIncompatible)
	}
	if m.Snapshot.BodyBytes <= 0 {
		return fmt.Errorf("protocol: the snapshot declares %d body bytes: %w", m.Snapshot.BodyBytes, ErrIncompatible)
	}
	if m.Snapshot.Steps <= 0 || m.Snapshot.Steps > snapshot.MaxSteps {
		return fmt.Errorf("protocol: the snapshot declares %d steps: %w", m.Snapshot.Steps, ErrIncompatible)
	}
	if m.Snapshot.Bytes <= 0 || m.Snapshot.Bytes > snapshot.MaxPayloadBytes {
		return fmt.Errorf("protocol: the snapshot declares %d bytes, past the %d a client will hold: %w",
			m.Snapshot.Bytes, snapshot.MaxPayloadBytes, ErrIncompatible)
	}
	if !m.Snapshot.ValidFrom.Before(m.Snapshot.ValidTo) {
		return fmt.Errorf("protocol: the snapshot covers %s to %s, which is no time at all: %w",
			m.Snapshot.ValidFrom.UTC(), m.Snapshot.ValidTo.UTC(), ErrIncompatible)
	}
	if m.Snapshot.Expires.Before(m.UpdatedAt) {
		return fmt.Errorf("protocol: the manifest updated at %s expires at %s: %w",
			m.UpdatedAt.UTC(), m.Snapshot.Expires.UTC(), ErrIncompatible)
	}
	if m.Source.Revision == "" {
		return fmt.Errorf("protocol: the manifest names no provider revision: %w", ErrIncompatible)
	}
	return nil
}

// showReference is what a refused reference may be said out loud. The text a cache put
// in a document is not a secret of ours, but the reason for refusing one is often that
// it carries a password or a token, and an error travels to stderr, where anyone who can
// read the screen can read it (DESIGN.md 8). So the path and the host survive — they are
// what an operator needs to spot a cache mounted under the wrong name — and the
// credentials and the query do not.
func showReference(reference string) string {
	candidate, err := url.Parse(reference)
	if err != nil {
		return "a reference that cannot be parsed"
	}
	shown := candidate.EscapedPath()
	if candidate.User != nil {
		shown = "<credentials>@" + candidate.Host + shown
	} else if candidate.Host != "" {
		shown = candidate.Host + shown
	}
	if shown == "" {
		return "an empty path"
	}
	return shown
}

// Resolve turns a reference a cache handed over into a URL on this cache and
// nothing else: no other scheme, no other host, no path outside the base, no
// query. A cache holds no data and has no reason to point anywhere else, so a
// reference that does is refused rather than followed (DESIGN.md 5.2, ADR 0003).
func Resolve(base *url.URL, reference string) (*url.URL, error) {
	if reference == "" {
		return nil, fmt.Errorf("protocol: an empty reference")
	}
	candidate, err := url.Parse(reference)
	if err != nil {
		return nil, fmt.Errorf("protocol: a reference that cannot even be parsed was offered under %s", base)
	}
	if candidate.Opaque != "" || strings.HasPrefix(reference, "//") {
		return nil, fmt.Errorf("protocol: %s is not an addressable reference", showReference(reference))
	}
	if candidate.User != nil {
		return nil, fmt.Errorf("protocol: %s carries credentials, which are configured beside an address, never inside it",
			showReference(reference))
	}
	if candidate.Scheme != "" || candidate.Host != "" {
		// Relative only, whatever the host it names: ADR 0004 makes references
		// relative so a deployment can be mounted, moved or proxied without
		// asking every document it serves to be rewritten, and a reference that
		// spells out an origin also spells out a host this operator may no
		// longer control. Even a same-origin absolute URL is refused, because the
		// moment one is accepted a cache can pin a path that walks out from
		// under the prefix its own base was configured with.
		return nil, fmt.Errorf("protocol: %s names an origin; this protocol addresses a cache by relative reference, under %s",
			showReference(reference), base.String())
	}
	if candidate.RawQuery != "" || candidate.Fragment != "" {
		return nil, fmt.Errorf("protocol: %s carries a query or fragment, and a forecast address never needs one",
			showReference(reference))
	}
	// A derived address never needs to climb out of the directory it was given,
	// and cleaning a path that does would hide where it ended up.
	for _, segment := range strings.Split(candidate.Path, "/") {
		if segment == ".." {
			return nil, fmt.Errorf("protocol: %s reaches outside the cache's own directory", showReference(reference))
		}
	}
	// Resolution happens on the escaped spellings, and the answer keeps both: a base
	// mounted under a name containing an escape must stay that one directory, or the
	// request — and the credential configured beside it — goes somewhere the operator
	// did not point at.
	escaped := join(base.EscapedPath(), candidate.EscapedPath())
	plain, err := url.PathUnescape(escaped)
	if err != nil {
		return nil, fmt.Errorf("protocol: %s resolves to a path that cannot be spelled: %v", showReference(reference), err)
	}
	// A copy rather than the caller's base: this is a new address, and the base the
	// operator configured stays as it was spelled.
	absolute := *base
	absolute.Path, absolute.RawPath = plain, escaped
	// Every address this protocol defines lives under the versioned prefix of
	// the configured base, so that is the boundary a reference may not cross —
	// not merely the base directory, which would let a manifest name any file
	// the machine happens to serve (DESIGN.md 5.2: addresses are derived, never
	// handed over as arbitrary remote input). It is compared on the escaped
	// spelling, because that is the one a server matches locations with.
	if !strings.HasPrefix(absolute.EscapedPath(), escapedDirectoryOf(base)+Prefix+"/") {
		return nil, fmt.Errorf("protocol: %q resolves to %s, outside the %s/ directory of %s",
			reference, absolute.EscapedPath(), Prefix, base.Scheme+"://"+base.Host)
	}
	return &absolute, nil
}

// referencePath is where a reference would land, ignoring any host a cache may
// have spelled out, so two spellings of one address compare equal.
func referencePath(reference string) string {
	candidate, err := url.Parse(reference)
	if err != nil {
		return ""
	}
	return path.Clean(candidate.Path)
}

// escapedDirectoryOf is a base URL's path as the directory it is mounted under, in
// the spelling a server matches its locations with — which is why a boundary is
// compared in it: decoded, an escape standing for a separator and a real separator
// are one string.
func escapedDirectoryOf(base *url.URL) string {
	directory := base.EscapedPath()
	if directory == "" {
		return "/"
	}
	if strings.HasSuffix(directory, "/") {
		return directory
	}
	return directory + "/"
}
