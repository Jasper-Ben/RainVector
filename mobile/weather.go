// SPDX-License-Identifier: MIT

package mobile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/fsutil"
	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// decodeRequest reads one binding call's arguments and refuses any name it
// does not know, so a UI and a binding that drift apart fail loudly here
// rather than silently evaluating with a defaulted field.
func decodeRequest(raw string, into any) error {
	decoder := json.NewDecoder(bytes.NewReader([]byte(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return fmt.Errorf("the request is not what this module asks for: %w", err)
	}
	return nil
}

// RefreshFromCache asks one cache — always an HTTPS address the traveler
// typed or confirmed, never a default dial — whether it has a newer forecast
// and installs one that proves itself. This is one of the binding's two
// functions that reach the network — the other is TestCache — and the app
// calls them only as the result of an explicit refresh or connection-test
// action (DESIGN.md 4.3; issue #14 criterion 1 and 3).
//
// A private cache whose front door asks for a user is answered with the
// optional credential given beside this one address; the protocol client
// offers it to no other host, which is what keeps a traveler's password
// from walking into a stranger's cache (DESIGN.md 4.3; issue #1 story 36,
// issue #17 criterion 2).
//
// The answer is a status, not an exception, for every way a refresh can end.
// One action attempts every product this build knows — or the one product a
// "product" field names, which is how an app whose screen moved on between
// the two attempts asks only for what it may still publish (a gomobile call
// cannot be cancelled once it has begun, so the check has to live between
// calls; issue #50 criterion 1) — and every product reports its own outcome
// — "refreshed", "current", "keeping", "absent" for a cache that publishes
// none of it, or "failed" beside the kind of failure and what the failure
// left untouched — beside an aggregate "status" that says whether the whole
// action came off ("ok", "partial" or "failed"). A product that was not
// installed or updated stands where it was, and a failure never changes the
// selection or moves an age (issue #1 stories 40 and 41, issue #50 criterion
// 2). What the answer calls installed is what this cache's own record names:
// a snapshot another cache left in the same directory is stated as a note,
// never as this source's weather (issue #17 criterion 3).
func RefreshFromCache(request string) (string, error) {
	var req struct {
		Base     string `json:"base"`
		Dir      string `json:"dir"`
		User     string `json:"user"`
		Password string `json:"password"`
		Product  string `json:"product,omitempty"`
	}
	if err := decodeRequest(request, &req); err != nil {
		return "", err
	}
	if req.Base == "" || req.Dir == "" {
		return "", errors.New("a refresh names the cache base to ask and the directory to install into")
	}
	var asked []snapshot.Product
	if req.Product == "" {
		asked = snapshot.Products
	} else if one, ok := snapshot.ProductForKey(req.Product); ok {
		asked = []snapshot.Product{one}
	} else {
		return "", fmt.Errorf("no product this build knows is filed under %q", req.Product)
	}
	client, err := protocol.NewClient(req.Base, protocol.Credential{User: req.User, Password: req.Password})
	if err != nil {
		return answer(map[string]any{
			"status":  "failed",
			"kind":    "address",
			"message": err.Error(),
		}), nil
	}
	if cacheclient.NamesProviderAPI(client.Base) {
		// The KNMI endpoint speaks the provider's Open Data API, not the
		// RainVector protocol, and a cache password offered there would be
		// one credential handed to the wrong service (DESIGN.md 4.3; issue
		// #18 criterion 3, kept in place by issue #52). Host case, an
		// explicit port or a mount under that host change the spelling, not
		// whose servers the password would reach.
		return answer(map[string]any{
			"status":  "failed",
			"kind":    "address",
			"message": "that address is the KNMI Open Data API, not a RainVector cache; this app gets weather from a cache and holds no provider key",
		}), nil
	}
	// One attempt per product, from the one cache this call names — the same
	// rule the CLI's refresh follows: both products live behind the same
	// address, a broken publication of one cannot cost the traveler the
	// other, and every outcome is stated, not the pair's least common
	// denominator (issue #49 criteria 3 and 4, issue #50 criterion 2).
	attempts := make([]cacheclient.Attempt, 0, len(asked))
	for _, product := range asked {
		attempts = append(attempts, cacheclient.Attempt{Product: product, Client: client})
	}
	outcomes := cacheclient.RefreshAll(context.Background(), req.Dir, attempts)
	products := make([]any, 0, len(outcomes))
	failed := 0
	for _, outcome := range outcomes {
		one := map[string]any{"product": outcome.Product.Key}
		switch {
		case outcome.Err != nil:
			one["status"] = "failed"
			one["kind"] = failureKind(outcome.Err)
			one["message"] = outcome.Err.Error()
			reportRefreshState(one, client.Base.String(), outcome.Result.State)
		case outcome.Result.Verb == "":
			// Nothing published at this product's address, by the cache's
			// right rather than by its failure: the note in Notes says which
			// product this machine will have to do without.
			one["status"] = "absent"
		default:
			one["status"] = outcome.Result.Verb
			reportRefreshState(one, client.Base.String(), outcome.Result.State)
		}
		if outcome.Err != nil {
			failed++
		}
		appendNotes(one, outcome.Result.Notes)
		appendNotices(one, outcome.Result.Notices)
		products = append(products, one)
	}
	out := map[string]any{"products": products}
	switch failed {
	case 0:
		out["status"] = "ok"
	case len(outcomes):
		out["status"] = "failed"
	default:
		out["status"] = "partial"
	}
	return answer(out), nil
}

// reportRefreshState says what a refresh leaves the machine holding, and only
// ever from the record of the cache that was asked. A Result can describe a
// snapshot some other endpoint delivered — the rollback floor counts every
// record in the directory, and a "keeping" may name the freshest file no
// matter whose it is — and in a self-hosted mode that promises no hosted
// substitute, an answer that dressed that file up as this source's weather
// would be the substitution the traveler was told cannot happen
// (issue #1 story 40; issue #17 criterion 3).
func reportRefreshState(out map[string]any, base string, state cacheclient.State) {
	if state.File == "" {
		return
	}
	if state.Base != base {
		appendNotes(out, []string{fmt.Sprintf(
			"the newest snapshot this directory keeps came from %s, not from the cache you selected", state.Base)})
		appendNotices(out, []cacheclient.Notice{{Code: "other-source-kept", Args: []string{state.Base}}})
		return
	}
	key := "snapshot"
	if out["status"] == "failed" {
		key = "installed"
	}
	out[key] = stateObject(state)
}

// SnapshotStatus says what the machine holds for one weather source in a
// directory, without asking anybody anything: one block per product this
// build knows, each with its installed file and provenance, its reference
// time and age, its verdict against its own freshness limit, and its
// forecast interval, resolution and predicted and measured spans — and each
// product no record proves installed named as not installed rather than
// left out, so a short answer never has to be read as dry weather (issue
// #50 criterion 3, issue #48 criterion 1). The base names the source the
// screen stands on: each block answers from the newest usable payload any
// record proves — the same rule the CLI's installed snapshot reads by —
// so a payload left by an earlier source is named as coming from there
// rather than reported as this source's weather (issue #43 criterion 5;
// ADR 0012 as amended). Each product's own limit travels beside its own
// verdict: the model run is not stale for being older than the radar, and
// no screen may re-age one product against the other's clock.

func SnapshotStatus(request string) (string, error) {
	var req struct {
		Dir  string `json:"dir"`
		Base string `json:"base"`
		Now  string `json:"now"`
	}
	if err := decodeRequest(request, &req); err != nil {
		return "", err
	}
	if req.Dir == "" {
		return "", errors.New("a status asks about a directory")
	}
	base, err := canonicalBase(req.Base)
	if err != nil {
		return "", fmt.Errorf("base: %w", err)
	}
	now, err := parseInstant(req.Now, time.Now())
	if err != nil {
		return "", fmt.Errorf("now: %w", err)
	}
	products, notes, notices := installedForSource(req.Dir, base)
	out := map[string]any{
		"installed": products.anyInstalled(),
		"products":  products.statuses(now),
	}
	if parts := products.provenanceParts(); len(parts) > 0 {
		out["provenanceParts"] = parts
	}
	if where := products.provenances(); len(where) > 0 {
		// Where the weather on this machine came from, stated once for the
		// panel and not only inside each product (issue #43 criterion 4).
		out["provenance"] = where
	}
	appendNotes(out, notes)
	appendNotices(out, notices)
	return answer(out), nil
}

// openInstalled reads the payload one record names, bounded like every
// payload read.
func openInstalled(dir string, state cacheclient.State) (*snapshot.Snapshot, error) {
	path := dir + "/" + state.File
	raw, err := fsutil.ReadLimited(path, snapshot.MaxPayloadBytes)
	if err != nil {
		return nil, err
	}
	// The payload's name is its digest (ADR 0005), and reading it is the
	// moment to prove that: an answer is never built from bytes that do
	// not hash to the address the record named, whichever path installed
	// them (the CLI's --snapshot reader checks the same thing).
	if stated, named := snapshot.PayloadNameDigest(state.File); named {
		if got := snapshot.PayloadDigest(raw); got != stated {
			return nil, fmt.Errorf("the installed payload hashes to %s, not the %s its name states", got, stated)
		}
	}
	return snapshot.Open(raw)
}

// stateObject is a cache record as data — the same fields every layer of
// this product has printed since issue #9.
func stateObject(state cacheclient.State) map[string]any {
	out := map[string]any{"base": state.Base}
	if state.File != "" {
		out["file"] = state.File
	}
	if state.Digest != "" {
		out["digest"] = state.Digest
	}
	for name, at := range map[string]time.Time{
		"reference":   state.Reference,
		"publishedAt": state.PublishedAt,
		"expires":     state.Expires,
		"validFrom":   state.ValidFrom,
		"validTo":     state.ValidTo,
	} {
		if !at.IsZero() {
			out[name] = formatInstant(at)
		}
	}
	if state.Revision != "" {
		out["revision"] = state.Revision
	}
	return out
}

// failureKind names a failed refresh by the kind of thing that stopped it,
// the same taxonomy protocol classifies transport failures into — so the app
// can say "nothing at that address" or "that certificate is not trusted"
// instead of pasting an error string (issue #1 story 35).
func failureKind(err error) string {
	var missingRegion *protocol.MissingRegionError
	var emptyCatalog *protocol.EmptyCatalogError
	switch {
	case errors.As(err, &missingRegion), errors.As(err, &emptyCatalog):
		return "missing-region"
	case errors.Is(err, protocol.ErrNotModified):
		return "not-modified"
	case errors.Is(err, protocol.ErrUnknownHost):
		return "unknown-host"
	case errors.Is(err, protocol.ErrUntrusted):
		return "untrusted"
	case errors.Is(err, protocol.ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, protocol.ErrBrokenPromise):
		return "broken-promise"
	case errors.Is(err, protocol.ErrMissing):
		return "missing-product"
	case errors.Is(err, protocol.ErrIncompatible):
		return "incompatible"
	case errors.Is(err, protocol.ErrDigest):
		return "digest"
	case errors.Is(err, protocol.ErrTooLarge):
		return "too-large"
	case errors.Is(err, protocol.ErrUnavailable):
		return "unavailable"
	default:
		return "other"
	}
}

func appendNotices(out map[string]any, notices []cacheclient.Notice) {
	if len(notices) == 0 {
		return
	}
	held, _ := out["notices"].([]cacheclient.Notice)
	for _, notice := range notices {
		duplicate := false
		for _, existing := range held {
			if existing.Code == notice.Code && slices.Equal(existing.Args, notice.Args) {
				duplicate = true
				break
			}
		}
		if !duplicate {
			held = append(held, notice)
		}
	}
	out["notices"] = held
}

func appendNotes(out map[string]any, notes []string) {
	if len(notes) == 0 {
		return
	}
	if held, _ := out["notes"].([]string); len(held) > 0 {
		out["notes"] = append(held, notes...)
		return
	}
	out["notes"] = notes
}

// canonicalBase is the spelling a directory remembers an endpoint by: the
// same reading protocol.Address gives a request, so two spellings of one
// cache are one record and one credential (issue #1 story 40).
func canonicalBase(raw string) (string, error) {
	parsed, err := protocol.Address(raw)
	if err != nil {
		return "", err
	}
	// protocol.Address guards shape; these two guards guard dialability,
	// which is what the settings field promises: an authority shaped like
	// ":443" names no host to dial, and a port beyond 65535 ends no
	// connection anywhere (issue #17 criterion 1 — validated locally,
	// before saving).
	host := parsed.Host
	if h, port, err := net.SplitHostPort(parsed.Host); err == nil {
		host = h
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("the cache address %s names a port outside the range 1-65535 that no TCP connection can reach", parsed.String())
		}
	}
	if host == "" {
		return "", fmt.Errorf("the cache address %s names no host", parsed.String())
	}
	return parsed.String(), nil
}

func answer(out map[string]any) string {
	raw, err := json.Marshal(out)
	if err != nil {
		// Nothing in these answers can be unmarshalable; one that is would
		// be a bug in this file, not a caller error worth an error channel.
		panic(fmt.Sprintf("mobile: unmarshalable answer: %v", err))
	}
	return string(raw)
}

// parseInstant reads an RFC 3339 instant, with the empty string standing for
// the given default.
func parseInstant(value string, def time.Time) (time.Time, error) {
	if value == "" {
		return def, nil
	}
	return time.Parse(time.RFC3339, value)
}

func formatInstant(at time.Time) string {
	return at.Format(time.RFC3339Nano)
}
