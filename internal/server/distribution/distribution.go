// SPDX-License-Identifier: MIT

// Package distribution answers the three questions a RainVector client may ask
// a cache, and refuses every question it may not.
//
// The handler is a thin shell over internal/server/storage: it turns a request
// path into a region name or a digest, asks the store for that, and states the
// caching rules that make a refresh cheap (docs/protocol.md: HTTP rules). It
// keeps no state of its own, because a cache that remembered what it had
// published could disagree with its own directory, and the directory is what the
// payloads are made of.
package distribution

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"strconv"
	"strings"

	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/server/storage"
)

// Handler serves one store under one path prefix. Prefix exists because a
// deployment may sit behind a reverse proxy that adds a path segment; matching is
// anchored at it, so a cache mounted under /rainvector answers /rainvector/api/v1
// and nothing else.
type Handler struct {
	Store  *storage.Store
	Prefix string
	// Logf, when set, receives what went wrong on the server's side: the path
	// and the failure. Never a client's identity, and never a restatement of
	// what the response already says (DESIGN.md 4.3). Ordinary, successful
	// requests are never logged at all — the operator learns what this cache
	// is doing from the aggregates at /metrics instead of from a diary of
	// strangers (story 56), and that silence is also what keeps client
	// identities out of every log line this process writes.
	Logf func(format string, args ...any)

	tally counts
}

// New returns a handler for a store under protocol.Prefix.
func New(store *storage.Store) *Handler {
	return &Handler{Store: store, Prefix: protocol.Prefix}
}

func (h *Handler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		// A cache has no state a client may change. This is not "method not
		// allowed for this resource": writing is not part of this protocol at
		// all, so no verb other than reading is offered anywhere (ADR 0003).
		response.Header().Set("Allow", "GET, HEAD")
		http.Error(response, "a RainVector cache only serves GET", http.StatusMethodNotAllowed)
		return
	}
	if request.URL.RawQuery != "" {
		// Nothing here is a parameter, so a query is either a broken client or
		// something trying to look like one — and a cache that answered it would
		// be guessing what a stranger meant, which is how a fixed-path protocol
		// turns into a weather query about somebody's trip (DESIGN.md 4.3).
		http.Error(response, "a RainVector cache serves fixed paths, not queries", http.StatusBadRequest)
		return
	}
	// The operational paths answer at the root, outside the protocol's
	// prefix: probes and scrapers are not protocol clients, and a proxy
	// that forwards only the mounted prefix reaches them at the upstream's
	// root without rewriting probe URLs.
	switch request.URL.Path {
	case pathHealth:
		h.health(response, request)
		return
	case pathReady:
		h.ready(response, request)
		return
	case pathMetrics:
		h.metrics(response, request)
		return
	}
	path, ok := h.relative(request.URL.Path)
	if !ok {
		http.NotFound(response, request)
		return
	}
	switch {
	case path == protocol.CatalogFile:
		h.catalog(response, request)
	case strings.HasPrefix(path, "forecasts/"):
		h.manifest(response, request, strings.TrimPrefix(path, "forecasts/"))
	case strings.HasPrefix(path, "objects/"):
		h.object(response, request, strings.TrimPrefix(path, "objects/"))
	default:
		http.NotFound(response, request)
	}
}

// relative strips the mount prefix and says when the path is not under it, or is
// not a clean path at all. Go has already cleaned what it reports, so a dot or a
// dot-dot still standing here arrived encoded: a traversal that survived
// decoding is refused rather than interpreted, and nothing is ever resolved
// against the store's root by this package (issue #9: what a stranger may ask
// for is a region name or a digest, both validated before they touch a path).
func (h *Handler) relative(urlPath string) (string, bool) {
	prefix := "/" + strings.Trim(h.Prefix, "/")
	if !strings.HasPrefix(urlPath, prefix+"/") {
		return "", false
	}
	rest := strings.TrimPrefix(urlPath, prefix+"/")
	if rest == "" || strings.HasSuffix(rest, "/") {
		return "", false
	}
	for _, segment := range strings.Split(rest, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", false
		}
	}
	return rest, true
}

func (h *Handler) catalog(response http.ResponseWriter, request *http.Request) {
	catalog, token, err := h.Store.Catalog()
	if errors.Is(err, storage.ErrNothingPublished) {
		// A cache nobody has published to is a working cache with an empty
		// answer, which the protocol states as a document rather than a failure:
		// 404 would read as "this cache is not there" to a client deciding
		// whether to keep the forecast it holds.
		catalog = protocol.Catalog{
			ProtocolVersion: protocol.Version,
			Forecasts:       []protocol.CatalogEntry{},
		}
		token = validatorOf(catalog)
	} else if err != nil {
		h.unavailable(response, request, err)
		return
	}
	if h.document(response, request, token) {
		h.tally.add("catalog", "notmodified")
		return
	}
	h.tally.add("catalog", "served")
	h.json(response, catalog)
}

// manifest serves one region's latest manifest. A region nothing was published
// for is a plain 404: an empty document would be a lie about a forecast, and a
// client that believed it might stop asking a cache that would have answered.
func (h *Handler) manifest(response http.ResponseWriter, request *http.Request, rest string) {
	provider, region, ok := splitRegion(rest)
	if !ok {
		http.NotFound(response, request)
		return
	}
	manifest, token, err := h.Store.Manifest(request.Context(), provider, region)
	if errors.Is(err, storage.ErrNothingPublished) {
		h.tally.add("manifest", "notfound")
		http.NotFound(response, request)
		return
	}
	if err != nil {
		h.tally.add("manifest", "unavailable")
		h.unavailable(response, request, err)
		return
	}
	if h.document(response, request, token) {
		h.tally.add("manifest", "notmodified")
		return
	}
	h.tally.add("manifest", "served")
	h.json(response, manifest)
}

// object serves one immutable payload. The store proved the name when it
// published, and the client proves the bytes against its manifest, so this
// function's job is the transfer: the whole file, the length it promises, and a
// header that says it will never change (docs/protocol.md's publication order).
func (h *Handler) object(response http.ResponseWriter, request *http.Request, rest string) {
	digest, ok := strings.CutSuffix(rest, protocol.ObjectExt)
	if !ok || !protocol.IsDigest(digest) {
		// A malformed address is a request for something this protocol cannot
		// name, which is the same answer as a name nothing was published under.
		// It is refused before any validator is stated, because answering 304 to
		// a client that guessed a digest would tell it it already holds a file
		// that no cache would ever serve.
		http.NotFound(response, request)
		return
	}
	file, size, err := h.Store.Object(digest)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			h.tally.add("object", "notfound")
			http.NotFound(response, request)
			return
		}
		h.tally.add("object", "unavailable")
		h.unavailable(response, request, err)
		return
	}
	defer file.Close()
	if h.document(response, request, digest) {
		h.tally.add("object", "notmodified")
		return
	}
	h.tally.add("object", "served")
	response.Header().Set("Content-Type", "application/octet-stream")
	response.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	response.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	response.WriteHeader(http.StatusOK)
	if request.Method != http.MethodHead {
		written, _ := io.Copy(response, file)
		// A counter of bytes the cache put on the wire, not of bytes the
		// shelf holds: a HEAD asks the question and pays nothing, and an
		// interrupted download reports what it carried, not what it meant
		// to (story 56 asks for metrics that say what this cache did).
		h.tally.addBytes(written)
	}
}

// document states the validator every response carries and reports whether the
// client already holds these bytes. The comparison is exact rather than a
// parser, because this protocol has one validator form: a strong ETag, quoted as
// RFC 9110 requires so that a client sends back precisely what it was given.
func (h *Handler) document(response http.ResponseWriter, request *http.Request, token string) bool {
	etag := quote(token)
	response.Header().Set("ETag", etag)
	response.Header().Set("Cache-Control", "no-cache")
	switch request.Header.Get("If-None-Match") {
	case etag, "*":
		response.WriteHeader(http.StatusNotModified)
		return true
	default:
		return false
	}
}

func (h *Handler) json(response http.ResponseWriter, document any) {
	raw, err := json.Marshal(document)
	if err != nil {
		h.unavailable(response, nil, err)
		return
	}
	response.Header().Set("Content-Type", "application/json")
	response.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	_, _ = response.Write(raw)
}

// unavailable is the honest answer for a cache that cannot serve: 503, so a
// client keeps what it has and does not mistake a failing disk for a region with
// no forecast. The detail goes to the operator's log; a path in an error message
// is this service's own business, not a stranger's.
func (h *Handler) unavailable(response http.ResponseWriter, request *http.Request, err error) {
	if h.Logf != nil {
		if request == nil {
			h.Logf("serving a document failed: %v", err)
		} else {
			h.Logf("%s: %v", request.URL.Path, err)
		}
	}
	http.Error(response, "the cache cannot serve this right now", http.StatusServiceUnavailable)
}

// splitRegion takes a manifest reference apart. protocol.ManifestPath is called
// on the result and must reproduce the same reference: a name that only looks
// like an identifier once decoded, or one that would step outside the store's
// tree, fails that round trip and is refused by the same check a client applies
// to a reference it was handed.
func splitRegion(rest string) (provider, region string, ok bool) {
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || parts[2] != protocol.Filename {
		return "", "", false
	}
	reference, err := protocol.ManifestPath(parts[0], parts[1])
	if err != nil || reference != protocol.Prefix+"/forecasts/"+rest {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// validatorOf is the fallback validator for a document this package had to
// render itself, which is only the empty catalog. It is quoted like any other.
func validatorOf(document any) string {
	raw, err := json.Marshal(document)
	if err != nil {
		return "unavailable"
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16]
}

func quote(token string) string {
	if strings.HasPrefix(token, `"`) && strings.HasSuffix(token, `"`) && len(token) > 1 {
		return token
	}
	return `"` + token + `"`
}
