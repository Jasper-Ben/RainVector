// SPDX-License-Identifier: MIT

package mobile

import (
	"context"
	"errors"

	"github.com/Jasper-Ben/RainVector/internal/cacheclient"
	"github.com/Jasper-Ben/RainVector/internal/protocol"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// ValidateCacheAddress is the settings screen's question "can this address
// even name a cache?", answered locally by the one reading every layer of
// this product shares — protocol.Address — so a traveler learns that an
// http:// URL, a password typed into the address, or a query string is
// refused before a button leading to the network is ever considered
// (DESIGN.md 4.3.1; issue #17 criterion 1). It reaches nothing: the answer
// is what the address says, never what is behind it.
func ValidateCacheAddress(request string) (string, error) {
	var req struct {
		Base string `json:"base"`
	}
	if err := decodeRequest(request, &req); err != nil {
		return "", err
	}
	if req.Base == "" {
		// An empty field is a traveler's keystroke, not a caller bug: it
		// gets the same kind of answer as any refused address.
		return answer(map[string]any{"ok": false, "error": "No cache address was given."}), nil
	}
	canonical, err := canonicalBase(req.Base)
	if err != nil {
		return answer(map[string]any{"ok": false, "error": err.Error()}), nil
	}
	return answer(map[string]any{"ok": true, "canonical": canonical}), nil
}

// TestCache asks one endpoint whether a refresh from it could work, by
// making one plain request to its catalog and reading the answer with the
// same rules a refresh reads it by, with the same kinds of failure named
// for action rather than pasted (issue #1 stories 33 and 35; issue #17
// criterion 1). It is the binding's second and last network path, and like
// a refresh it is called only on an explicit traveler action.
//
// What it tests is what a refresh would use: the address as the traveler
// spelled it, canonicalised the same way, and the credential given beside
// this address alone. Nothing is installed, nothing is remembered, and no
// choice of weather source moves — a test is a question, not a commitment
// (issue #1 story 41).
func TestCache(request string) (string, error) {
	var req struct {
		Base     string `json:"base"`
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if err := decodeRequest(request, &req); err != nil {
		return "", err
	}
	if req.Base == "" {
		return answer(map[string]any{
			"status":  "failed",
			"kind":    "address",
			"message": "No cache address was given.",
		}), nil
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
		// The same refusal a cache refresh makes, host spelled any way: a
		// test must not hand a cache password to the provider's API, which
		// speaks no RainVector protocol at all (issue #18 criterion 3, kept
		// in place by issue #52).
		return answer(map[string]any{
			"status":  "failed",
			"kind":    "address",
			"message": "that address is the KNMI Open Data API, not a RainVector cache; this app tests caches and holds no provider key",
		}), nil
	}
	report, err := client.Test(context.Background(), snapshot.RegionKNMI)
	if err != nil {
		kind := failureKind(err)
		if errors.Is(err, protocol.ErrMissing) {
			kind = "missing-catalog"
		}
		return answer(map[string]any{
			"status":  "failed",
			"kind":    kind,
			"message": err.Error(),
		}), nil
	}
	forecasts := make([]map[string]any, 0, len(report.Forecasts))
	for _, entry := range report.Forecasts {
		forecasts = append(forecasts, map[string]any{
			"provider":          entry.Provider,
			"region":            entry.Region,
			"schemaVersion":     entry.SchemaVersion,
			"latestPublication": formatInstant(entry.LatestPublication),
		})
	}
	return answer(map[string]any{
		"status":    "ok",
		"base":      report.Address,
		"protocol":  report.Protocol,
		"updatedAt": formatInstant(report.UpdatedAt),
		"forecasts": forecasts,
	}), nil
}
