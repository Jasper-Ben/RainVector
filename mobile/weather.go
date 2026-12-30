// SPDX-License-Identifier: MIT

package mobile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/fsutil"
	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// defaultStaleAfter is the provisional freshness limit the answers age
// against: three five-minute forecast steps, stated as provisional because no
// measured skill curve says how old the weather may get before the answer
// must say so (DESIGN.md 13, issue #6).
const defaultStaleAfter = 15 * time.Minute

// staleAfterDuration turns a request's staleAfterSeconds into a duration,
// defaulting to the provisional limit and refusing nonsense; both calls that
// age weather share it, so "stale" cannot mean one thing to evaluate and
// another to status.
func staleAfterDuration(seconds int64) (time.Duration, error) {
	staleAfter := time.Duration(seconds) * time.Second
	switch {
	case seconds == 0:
		return defaultStaleAfter, nil
	case staleAfter < 0:
		return 0, fmt.Errorf("staleAfterSeconds %d is not a duration", seconds)
	}
	return staleAfter, nil
}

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
// The answer is a status, not an exception, for every way a refresh can end:
// "refreshed", "current" or "keeping" beside what the machine now holds, or
// "failed" beside the kind of failure and what the failure left untouched.
// A failure never changes the selection and never moves the age (issue #1
// stories 40 and 41). What the answer calls installed is what this cache's
// own record names: a snapshot another cache left in the same directory is
// stated as a note, never as this source's weather (issue #17 criterion 3).
func RefreshFromCache(request string) (string, error) {
	var req struct {
		Base     string `json:"base"`
		Dir      string `json:"dir"`
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if err := decodeRequest(request, &req); err != nil {
		return "", err
	}
	if req.Base == "" || req.Dir == "" {
		return "", errors.New("a refresh names the cache base to ask and the directory to install into")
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
	// The nowcast, and only the nowcast: this binding answers from a single
	// product, and the longer-range forecast would cost a device a new 11 MB
	// every hour for weather nothing here asks about. The combined answer that
	// would want it belongs to the app's own contract, which is a change of its
	// own to make (issue #48, #49).
	result, err := cacheclient.Refresh(context.Background(), client, req.Dir, snapshot.NowcastProduct)
	out := map[string]any{}
	if err != nil {
		out["status"] = "failed"
		out["kind"] = failureKind(err)
		out["message"] = err.Error()
	} else {
		out["status"] = result.Verb
	}
	reportRefreshState(out, client.Base.String(), result.State)
	appendNotes(out, result.Notes)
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
		return
	}
	key := "snapshot"
	if out["status"] == "failed" {
		key = "installed"
	}
	out[key] = stateObject(state)
}

// SnapshotStatus says what the machine holds for one weather source in a
// directory, without asking anybody anything: the installed snapshot's
// reference time and age, whether that age passes the freshness limit, the
// predicted and measured spans, the provenance, and which cache it came
// from. The base names the source the answer is about, and the answer is
// read from that source's record alone — a directory that holds another
// operator's forecast says nothing is installed for this one, because the
// traveler's source was never asked for it (issue #1 story 40; issue #17
// criterion 3).
func SnapshotStatus(request string) (string, error) {
	var req struct {
		Dir               string `json:"dir"`
		Base              string `json:"base"`
		Now               string `json:"now"`
		StaleAfterSeconds int64  `json:"staleAfterSeconds"`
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
	staleAfter, err := staleAfterDuration(req.StaleAfterSeconds)
	if err != nil {
		return "", err
	}
	out := snapshotStatus(req.Dir, base, now, staleAfter)
	// The limit the answer was judged against travels with it, so a screen
	// that recomputes the age against its own clock calls stale and fresh
	// by the same rule the binding used.
	out["staleAfterSeconds"] = int64(staleAfter / time.Second)
	return answer(out), nil
}

// snapshotStatus reads the record one source has in this directory and the
// payload that record names. Nothing here answers about a snapshot from a
// listing: the payload itself carries the spans, the provenance and the
// reference time (#9's rule, that a payload says what a forecast is).
func snapshotStatus(dir, base string, now time.Time, staleAfter time.Duration) map[string]any {
	state, _ := sourceRecord(dir, base)
	if state.File == "" {
		return map[string]any{"installed": false}
	}
	opened, err := openInstalled(dir, state)
	if err != nil {
		return map[string]any{
			"installed": true,
			"usable":    false,
			"file":      state.File,
			"reason":    err.Error(),
			"base":      state.Base,
		}
	}
	out := map[string]any{
		"installed": true,
		"usable":    true,
		"file":      state.File,
		"base":      state.Base,
	}
	fillSnapshot(out, opened, state, now, staleAfter)
	return out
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

// fillSnapshot says everything the payload answers about itself: reference,
// age, stale status, both spans, provenance, and the cache facts the record
// adds. The age is measured from the provider's reference time — downloading
// an old forecast never makes it newly issued (issue #1 story 26).
func fillSnapshot(out map[string]any, opened *snapshot.Snapshot, state cacheclient.State, now time.Time, staleAfter time.Duration) {
	age := now.Sub(opened.ReferenceTime())
	out["reference"] = formatInstant(opened.ReferenceTime())
	out["ageSeconds"] = int64(age / time.Second)
	out["stale"] = age > staleAfter
	from, to := opened.Validity()
	out["validFrom"], out["validTo"] = formatInstant(from), formatInstant(to)
	steps := opened.Metadata().Steps
	out["measuredFrom"], out["measuredTo"] = formatInstant(steps[0].From), formatInstant(steps[0].To)
	out["provenance"] = opened.Provenance()
	out["digest"] = state.Digest
	if !state.Expires.IsZero() {
		out["expires"] = formatInstant(state.Expires)
	}
}

// sourceRecord is the record one source's answer reads: that cache's own page
// in the directory's book. A directory that holds another operator's snapshot
// still says nothing is installed for this one, because this source was never
// asked for it (issue #1 story 40; issue #17 criterion 3).
func sourceRecord(dir, base string) (cacheclient.State, string) {
	book, note := cacheclient.ReadBook(dir)
	// The product this binding answers from, which is the one its refresh installs
	// rather than a rule about what a directory may hold.
	return book.Record(base, snapshot.NowcastProduct), note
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
	switch {
	case errors.Is(err, protocol.ErrNotModified):
		return "not-modified"
	case errors.Is(err, protocol.ErrUnknownHost):
		return "unknown-host"
	case errors.Is(err, protocol.ErrUntrusted):
		return "untrusted"
	case errors.Is(err, protocol.ErrUnauthorized):
		return "unauthorized"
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
