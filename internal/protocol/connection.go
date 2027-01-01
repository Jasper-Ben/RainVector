// SPDX-License-Identifier: MIT

package protocol

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// SupportedSchema is the newest catalog entry this client can read. A catalog
// naming a newer schema for a region is describing packaging this client has never
// seen, and the payload behind it may say nothing recognisable at all: saying so
// now, when the answer costs one catalog, is kinder than decoding a header into a
// nonsense grid. An entry naming an older or no schema is still the same payload
// magic, which `snapshot.Open` checks against its own list, so it is served.
const SupportedSchema = 1

// Report is what one endpoint said about itself when it was asked whether a
// refresh would work: enough to answer that question and to name the endpoint the
// answer is about, and nothing that could only be true until the next request.
type Report struct {
	// Address is the canonical spelling of the endpoint tested, which is how a
	// traveler recognises the cache they configured.
	Address string
	// Protocol is the version the catalog says it speaks.
	Protocol string
	// ETag is the catalog's own validator, which is the one thing a connection
	// test can leave behind that a refresh can use: asking again with it costs no
	// bytes. It is not remembered anywhere, because a test does not choose a
	// cache — refreshing from it does.
	ETag string
	// UpdatedAt is the catalog's own, which is when the cache derived this answer
	// rather than when anything was published.
	UpdatedAt time.Time
	// Forecasts is everything this cache can serve, which is not necessarily what
	// this client came for. Whether a trip is covered by any of it is a different
	// question, answered by an evaluation (GLOSSARY: Coverage).
	Forecasts []CatalogEntry
}

// Covers is the entry naming one forecast region, or nil when the cache does not
// list it at all. Naming what a cache serves is one thing; whether a trip is covered
// by what it serves is another, and is answered by an evaluation
// (GLOSSARY: Coverage).
func (r *Report) Covers(region snapshot.Region) *CatalogEntry {
	for index := range r.Forecasts {
		if r.Forecasts[index].Provider == region.Provider && r.Forecasts[index].Region == region.ID {
			return &r.Forecasts[index]
		}
	}
	return nil
}

// MissingRegionError says the catalog does not offer the required forecast region.
type MissingRegionError struct {
	Address, Available, Provider, Region string
}

func (e *MissingRegionError) Error() string {
	return fmt.Sprintf("protocol: %s serves %s, and not the %s/%s this client refreshes: %s",
		e.Address, e.Available, e.Provider, e.Region, ErrIncompatible)
}

func (e *MissingRegionError) Unwrap() error { return ErrIncompatible }

// Test asks an endpoint the one question a connection test is entitled to ask —
// would a refresh work here? — by fetching its catalog and reading it as a refresh
// would (DESIGN.md 4.3.1, issue #1 story 35).
//
// It sends no validator, because a first look has nothing to ask about, and it
// asks for nothing else: no manifest and no payload, so the answer cannot be
// coloured by whichever forecast happens to be current, and an endpoint that is
// merely slow has one request to be slow on. Every failure a refresh can report
// comes back from here unchanged — TLS, DNS, the front door, an unreadable
// document, a cache that is not there — and nothing here touches an installed
// snapshot or the record of which cache was chosen.
func (c *Client) Test(ctx context.Context, want snapshot.Region) (*Report, error) {
	catalog, etag, err := c.Catalog(ctx, "")
	if err != nil {
		return nil, err
	}
	report := &Report{
		Address:   c.Base.String(),
		Protocol:  catalog.ProtocolVersion,
		ETag:      etag,
		UpdatedAt: catalog.Catalog.UpdatedAt,
		Forecasts: catalog.Forecasts,
	}
	entry := report.Covers(want)
	if entry == nil {
		return nil, &MissingRegionError{
			Address: c.Base.String(), Available: listing(catalog.Forecasts),
			Provider: want.Provider, Region: want.ID,
		}
	}
	if entry.SchemaVersion > SupportedSchema {
		return nil, fmt.Errorf("protocol: %s packages %s/%s in schema %d, past the %d this client can read: %w",
			c.Base, want.Provider, want.ID, entry.SchemaVersion, SupportedSchema, ErrIncompatible)
	}
	// What the listing says to ask for is compared with what a refresh would ask
	// for: the manifest address this protocol derives from the provider and region.
	// A refresh never follows this reference, so a catalog could name anything here
	// and no request would go there — and a listing that names somewhere else is a
	// cache mounted or published wrong, which is exactly what the traveler asked
	// whether it was (ADR 0004, DESIGN.md 5.2, docs/protocol.md: Catalog).
	listed, err := c.Resolve(entry.Href)
	if err != nil {
		return nil, fmt.Errorf("protocol: %s lists %s/%s at a reference this client cannot use (%v): %w",
			c.Base, want.Provider, want.ID, err, ErrIncompatible)
	}
	// This is the address a refresh would derive, so asking for it is asking the same
	// question the refresh will ask. The names were validated with the rest of the
	// document, and the base was validated when the client was made, so there is
	// nothing left here that can fail; the error is the invariant's receipt.
	wanted, err := c.ManifestAddress(want.Provider, want.ID)
	if err != nil {
		return nil, fmt.Errorf("protocol: %s lists %s/%s, where this client cannot address a manifest at all (%v): %w",
			c.Base, want.Provider, want.ID, bare(err), ErrIncompatible)
	}
	if listed.String() != wanted.String() {
		return nil, fmt.Errorf("protocol: %s lists %s/%s at %s, where its manifest for that pair is at %s: %w",
			c.Base, want.Provider, want.ID, listed, wanted, ErrIncompatible)
	}
	return report, nil
}

// listing is what a cache does serve, in the words a traveler can compare against
// what they asked for.
func listing(entries []CatalogEntry) string {
	if len(entries) == 0 {
		return "no forecast at all"
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Provider+"/"+entry.Region)
	}
	return strings.Join(names, ", ")
}
