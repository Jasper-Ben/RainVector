// SPDX-License-Identifier: MIT

package mobile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
// and installs one that proves itself. This is the binding's only function
// that reaches the network, and the app calls it only as the result of an
// explicit refresh action (DESIGN.md 4.3; issue #14 criterion 1 and 3).
//
// The answer is a status, not an exception, for every way a refresh can end:
// "refreshed", "current" or "keeping" beside what the machine now holds, or
// "failed" beside the kind of failure and what the failure left untouched.
// A failure never changes the selection and never moves the age (issue #1
// stories 40 and 41).
func RefreshFromCache(request string) (string, error) {
	var req struct {
		Base string `json:"base"`
		Dir  string `json:"dir"`
	}
	if err := decodeRequest(request, &req); err != nil {
		return "", err
	}
	if req.Base == "" || req.Dir == "" {
		return "", errors.New("a refresh names the cache base to ask and the directory to install into")
	}
	client, err := protocol.NewClient(req.Base, protocol.Credential{})
	if err != nil {
		return answer(map[string]any{
			"status":  "failed",
			"kind":    "address",
			"message": err.Error(),
		}), nil
	}
	result, err := cacheclient.Refresh(context.Background(), client, req.Dir)
	if err != nil {
		out := map[string]any{
			"status":  "failed",
			"kind":    failureKind(err),
			"message": err.Error(),
		}
		if result.State.File != "" {
			out["installed"] = stateObject(result.State)
		}
		appendNotes(out, result.Notes)
		return answer(out), nil
	}
	out := map[string]any{"status": result.Verb}
	if result.State.File != "" {
		out["snapshot"] = stateObject(result.State)
	}
	appendNotes(out, result.Notes)
	return answer(out), nil
}

// SnapshotStatus says what the machine holds for a directory, without asking
// anybody anything: the installed snapshot's reference time and age, whether
// that age passes the freshness limit, the predicted and measured spans, the
// provenance, and which cache it came from. An empty directory says
// installed=false — an absence, never a zero-rain forecast.
func SnapshotStatus(request string) (string, error) {
	var req struct {
		Dir               string `json:"dir"`
		Now               string `json:"now"`
		StaleAfterSeconds int64  `json:"staleAfterSeconds"`
	}
	if err := decodeRequest(request, &req); err != nil {
		return "", err
	}
	if req.Dir == "" {
		return "", errors.New("a status asks about a directory")
	}
	now, err := parseInstant(req.Now, time.Now())
	if err != nil {
		return "", fmt.Errorf("now: %w", err)
	}
	staleAfter, err := staleAfterDuration(req.StaleAfterSeconds)
	if err != nil {
		return "", err
	}
	out := snapshotStatus(req.Dir, now, staleAfter)
	// The limit the answer was judged against travels with it, so a screen
	// that recomputes the age against its own clock calls stale and fresh
	// by the same rule the binding used.
	out["staleAfterSeconds"] = int64(staleAfter / time.Second)
	return answer(out), nil
}

// snapshotStatus reads the directory's own record and the payload it names.
// Nothing here answers about a snapshot from a listing: the payload itself
// carries the spans, the provenance and the reference time (#9's rule, that
// a payload says what a forecast is).
func snapshotStatus(dir string, now time.Time, staleAfter time.Duration) map[string]any {
	book, _ := cacheclient.ReadBook(dir)
	state := book.Answer()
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
	if len(notes) > 0 {
		out["notes"] = notes
	}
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
