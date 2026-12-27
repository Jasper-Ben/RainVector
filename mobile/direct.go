// SPDX-License-Identifier: MIT

package mobile

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/direct"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi/opendata"
)

// RefreshDirect asks KNMI itself for a newer forecast, with the personal
// Open Data key the traveler typed and saved beside this one source, and
// installs one normalized snapshot under the same rules the CLI's direct
// refresh follows (internal/direct; DESIGN.md 4.3; issue #18). It is the
// binding's third function that reaches the network — with RefreshFromCache
// and TestCache — and the app calls it only as the result of an explicit
// refresh.
//
// The key is offered to the KNMI API host and nowhere else: not to the
// signed download URL the API hands back, not to any redirect, and never to
// a RainVector service — the endpoint itself is refused unless it is KNMI's
// or the tests' loopback (opendata.EndpointAllowed; issue #18 criterion 3).
// An answer about any failure states what the failure left untouched: direct
// mode has no fallback, and a refused key, a quota wall, a dead network or a
// malformed file changes no selection and moves no age, exactly as the
// cache path promises (issue #1 stories 40 and 41).
//
// The answer carries the same verbs as a cache refresh — "refreshed",
// "current" or "keeping" beside what the machine now holds, or "failed"
// beside a kind the app can say something about: "credential", "quota",
// "network", "invalid", or "other". What direct mode retains is one
// snapshot payload and the provider's publication records it was normalized
// from — never the provider's HDF5 pair (ADR 0005's direct-access retention
// rule, issue #26's cutover), so the phone's offline reader opens exactly
// the file the cache path installs.
func RefreshDirect(request string) (string, error) {
	var req struct {
		Base string `json:"base"`
		Dir  string `json:"dir"`
		Key  string `json:"key"`
		// Endpoint replaces the provider's API origin for the test fake
		// that speaks exactly as KNMI (opendata.EndpointAllowed
		// decides); never a stand-in for a RainVector service, because
		// the traveler's key travels only where KNMI's key belongs.
		Endpoint string `json:"endpoint"`
		// BlockHosts names the RainVector services this device knows
		// (DESIGN.md 4.3): no request of this refresh, and no redirect of
		// one, may reach them (issue #18 criterion 3).
		BlockHosts []string `json:"blockHosts"`
	}
	if err := decodeRequest(request, &req); err != nil {
		return "", err
	}
	if req.Base == "" || req.Dir == "" {
		return "", errors.New("a direct refresh names the source it asks and the directory to install into")
	}
	_, endpoint, fail := directAddress(req.Base, req.Endpoint)
	if fail != nil {
		return answer(fail), nil
	}
	if req.Key == "" {
		// Not a traveler's typo but the vault's honest no: the key was
		// never saved, or was deleted. The answer says so as the kind the
		// screen explains, and asks the provider nothing.
		return answer(map[string]any{
			"status":  "failed",
			"kind":    "credential",
			"message": "no KNMI Open Data key is saved for direct mode: enter one and save it before refreshing",
		}), nil
	}
	client := &opendata.Client{BaseURL: endpoint, APIKey: req.Key, RefusedHosts: req.BlockHosts}
	result, err := direct.Refresh(context.Background(), client, req.Dir)
	out := map[string]any{}
	if err != nil {
		out["status"] = "failed"
		out["kind"] = directFailureKind(err)
		out["message"] = err.Error()
		// What the failure left untouched, said from the record a failed
		// refresh never rewrote: the answer's "installed" is the same
		// machine state the next evaluation will read.
		if record, _ := direct.ReadRecord(req.Dir); record.Snapshot.File != "" {
			out["installed"] = stateObject(directState(record))
		}
		return answer(out), nil
	}
	out["status"] = result.Verb
	out["snapshot"] = stateObject(cacheclient.State{
		Base:      direct.SourceName,
		File:      result.Snapshot.File,
		Digest:    result.Snapshot.SHA256,
		Reference: result.Snapshot.Reference,
		Revision:  result.Forecast,
	})
	appendNotes(out, result.Notes)
	return answer(out), nil
}

// TestKNMI asks whether a refresh with one key could work, by listing the
// newest file of the forecast dataset and nothing else: one authenticated
// request, no download, no install, no source moved — a question, not a
// commitment, and the binding's fourth and last network path (DESIGN.md 4.3;
// issue #18 criterion 1, "validate" by the provider's own answer and by no
// RainVector service at all). Like a direct refresh, the key is offered to
// the KNMI host or the tests' loopback and to nothing else.
func TestKNMI(request string) (string, error) {
	var req struct {
		Base string `json:"base"`
		Key  string `json:"key"`
		// Endpoint replaces the provider's API origin for the test fake
		// that speaks exactly as KNMI (opendata.EndpointAllowed
		// decides); never a stand-in for a RainVector service, because
		// the traveler's key travels only where KNMI's key belongs.
		Endpoint string `json:"endpoint"`
	}
	if err := decodeRequest(request, &req); err != nil {
		return "", err
	}
	if req.Base == "" {
		return answer(map[string]any{
			"status":  "failed",
			"kind":    "address",
			"message": "no source address was given",
		}), nil
	}
	base, endpoint, fail := directAddress(req.Base, req.Endpoint)
	if fail != nil {
		return answer(fail), nil
	}
	if req.Key == "" {
		return answer(map[string]any{
			"status":  "failed",
			"kind":    "credential",
			"message": "no KNMI Open Data key was given: a test asks the provider about a key, never about nothing",
		}), nil
	}
	client := &opendata.Client{BaseURL: endpoint, APIKey: req.Key}
	files, err := client.ListNewest(context.Background(), knmi.RadarForecastDataset, knmi.RadarForecastVersion, "", 1)
	if err != nil {
		return answer(map[string]any{
			"status":  "failed",
			"kind":    directFailureKind(err),
			"message": err.Error(),
		}), nil
	}
	out := map[string]any{"status": "ok", "base": base}
	if len(files) > 0 {
		// The newest file's name is the answer a traveler wants beside the
		// ok: the key reached the product a refresh would read. Its name is
		// a publication label, not weather and not a secret.
		out["latestFile"] = files[0].Name
	}
	return answer(out), nil
}

// directAddress states the two addresses a direct-mode call answers for: the
// source must be direct access itself — the KNMI Open Data API and no cache,
// which is how a password stays out of the direct path and a key out of the
// cache's — and the endpoint to dial must be that API or a fake that speaks
// exactly as it. The refusal map is the caller's answer when either fails.
func directAddress(base, endpoint string) (canonical, dial string, fail map[string]any) {
	failure := func(err error) (string, string, map[string]any) {
		return "", "", map[string]any{"status": "failed", "kind": "address", "message": err.Error()}
	}
	canonical, err := canonicalBase(base)
	if err != nil {
		return failure(err)
	}
	if canonical != direct.SourceName {
		return failure(errNotDirectSource{base})
	}
	if endpoint == "" {
		endpoint = opendata.DefaultAPIURL
	}
	if err := opendata.EndpointAllowed(endpoint); err != nil {
		return failure(err)
	}
	return canonical, endpoint, nil
}

// errNotDirectSource names the refusal both direct calls give a cache.
type errNotDirectSource struct{ base string }

func (e errNotDirectSource) Error() string {
	return fmt.Sprintf("that source is not direct access: only the KNMI Open Data API speaks for the personal key, and this is how a cache stays out of the direct path (issue #18 criterion 3): %s", e.base)
}

// directFailureKind names a failed direct refresh by the kind of thing that
// stopped it, in the taxonomy the app can say something about: a refused
// key, a quota wall, a request that never arrived, or provider files that
// refused to become a snapshot (issue #18 criterion 2 — the four ways a
// credential, a limit, a wire, or bytes can end a refresh, each answered
// without any source switching).
func directFailureKind(err error) string {
	var auth *opendata.AuthError
	var quota *opendata.QuotaError
	var evidence *direct.EvidenceFailure
	switch {
	case errors.As(err, &auth):
		return "credential"
	case errors.As(err, &quota):
		return "quota"
	case errors.Is(err, opendata.ErrTransport), errors.Is(err, context.DeadlineExceeded):
		return "network"
	case errors.As(err, &evidence):
		return "invalid"
	default:
		return "other"
	}
}

// namesKNMIEndpoint reports whether a canonical address is the provider's
// own host under any spelling — host case, an explicit port, or a mount
// under that host are spellings, not servers — so no cache password can
// reach the place a key belongs (DESIGN.md 4.3; issue #18 criterion 3).
func namesKNMIEndpoint(base *url.URL) bool {
	// Root-dot aside: the endpoint spelled formally is the same endpoint,
	// and a password guard cannot let one spelling past what the other is
	// refused for.
	return strings.EqualFold(strings.TrimSuffix(base.Hostname(), "."), opendata.DefaultAPIHost)
}

// directState is direct access's record in the fields every source's answer
// reads: the installed file, its digest, the reference time, and the
// provider's forecast file as "revision", the field the cache path states
// its source file in. There is one serialization of a snapshot's identity,
// and it is the cache's (ADR 0005; issue #18 criterion 4).
func directState(record direct.Record) cacheclient.State {
	state := cacheclient.State{Base: direct.SourceName}
	if record.Snapshot.File != "" {
		state.File = record.Snapshot.File
		state.Digest = record.Snapshot.SHA256
		state.Reference = record.Snapshot.Reference
		if name := record.ForecastName(); name != "" {
			state.Revision = name
		}
	}
	return state
}

// sourceRecord is the record one source's answer reads: a cache's own page
// in the directory's book, or — for the name direct access is — direct
// mode's install record, which is that source's record in full. The rule
// does not bend for the second file: a directory that holds another
// source's snapshot still says nothing is installed for this one, because
// this source was never asked for it (issue #1 story 40; issue #17
// criterion 3; issue #18 criterion 3).
func sourceRecord(dir, base string) (cacheclient.State, string) {
	if base == direct.SourceName {
		record, note := direct.ReadRecord(dir)
		return directState(record), note
	}
	book, note := cacheclient.ReadBook(dir)
	return book.Record(base), note
}
