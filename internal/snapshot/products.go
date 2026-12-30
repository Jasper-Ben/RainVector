// SPDX-License-Identifier: MIT

package snapshot

import (
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
)

// Product is one weather product this format distributes, stated once: what a
// client asks a cache for, what a payload has to prove it is before it is
// installed, and how long that product's own weather counts as current.
//
// It is a table rather than a pair of call sites because three rules have to
// agree on every product and cannot be repeated at each of them — which region a
// refresh asks for, which domain a payload is checked against, and which
// freshness limit judges its age. A nowcast is current for fifteen minutes and a
// model run for five hours, and comparing one product's reference time against the
// other's limit would always make the model look stale, because a run is about two
// and a half hours old when it appears at all
// (docs/feasibility/knmi-longer-range-forecast.md, "Recommended freshness
// semantics"; issue #48 criterion 1).
type Product struct {
	// Name is the word an answer credits a minute of a trip to — the name a
	// combined forecast reports per product, not a provider or dataset name, which
	// is what the payload's provenance states.
	Name string

	// Key is the word a machine files this product's installed snapshot under. It
	// has to outlive a release: a cache directory holds one installed payload per
	// product per cache address, and renaming a key would orphan the weather a
	// traveler already downloaded (issue #49 criterion 4).
	Key string

	// Region is what a refresh asks a cache for, and Domain is what the answer has
	// to prove itself against before it is installed.
	Region Region
	Domain Domain

	// StaleAfter is the age since this product's own reference time past which an
	// answer says stale. Both figures in this table are provisional in the way the
	// CLI's --stale-after is: a bound on the provider's publication cadence and
	// delay rather than a measured skill curve.
	StaleAfter time.Duration

	// Optional says a cache may publish this product without its absence being a
	// fault. Serving the nowcast is what makes an address a RainVector cache
	// (DESIGN.md 4.1), so its absence is a broken cache; the longer-range forecast
	// is the newer of the two, and a self-hosted instance one release behind, or one
	// configured for the radar alone, has nothing at that address and is running
	// exactly as configured. A refresh that made the second case an error would
	// report failure to a traveler whose weather is fine (issue #49 criterion 3).
	Optional bool
}

// The two products of the combined forecast, in the order an answer prefers them
// (ADR 0014): the nowcast first, because five minutes of radar beat an hour of
// model wherever the radar can speak, and the longer-range forecast behind it,
// because it is the product that carries a trip past the nowcast's two hours.
var (
	// NowcastProduct is the Netherlands radar nowcast: the whole country for two
	// hours at five-minute intervals.
	NowcastProduct = Product{
		Name:   "nowcast",
		Key:    "nowcast",
		Region: RegionKNMI,
		Domain: KNMIRadarDomain,
		// Three five-minute forecast steps, which is what the CLI has called
		// stale since #8 and what the provider's own cadence suggests; no
		// measured skill curve stands behind it yet (DESIGN.md 13).
		StaleAfter: 15 * time.Minute,
	}

	// LongerRangeProduct is the HARMONIE Dutch-domain model run: the same country
	// for sixty hours at hourly intervals, on a coarser grid that reaches further
	// north and east than the radar's does.
	LongerRangeProduct = Product{
		Name:   "longer-range",
		Key:    "longer-range",
		Region: RegionKNMILongerRange,
		Domain: KNMILongerRangeDomain,
		// Five hours, from the measured age of the newest published run
		// (median 3.32 h, p99 3.80 h), which is the bound that warns in about
		// 0.2% of moments rather than the 0.6% a four-hour bound would
		// (docs/feasibility/knmi-longer-range-forecast.md).
		StaleAfter: 5 * time.Hour,
		Optional:   true,
	}
)

// Products lists every product a refresh attempts and an answer may be built
// from, in the order an answer prefers them.
var Products = []Product{NowcastProduct, LongerRangeProduct}

// RegionKNMI is the Netherlands radar composite and its full horizon, fetched the
// same way for a route through Maastricht as through Den Helder, so that a
// download cannot reveal a trip.
var RegionKNMI = Region{
	Provider:       "knmi",
	Dataset:        knmi.RadarForecastDataset,
	DatasetVersion: knmi.RadarForecastVersion,
	ID:             "nl",
}

// RegionKNMILongerRange is the same country as a numerical model publishes it.
//
// It is a separate region rather than a second product under `nl` because a cache
// files one manifest per provider and region (docs/protocol.md), and the two
// products are published, versioned, corrected and aged independently of each
// other: an answer has to be able to hold one and not the other, which is what
// sharing a pointer would make impossible (issue #49 criterion 3). The identifier
// says which of the two it names, since the geography alone would not; the dataset
// and version inside the payload remain the address of the thing.
var RegionKNMILongerRange = Region{
	Provider:       "knmi",
	Dataset:        knmi.LongerRangeDataset,
	DatasetVersion: knmi.LongerRangeVersion,
	ID:             "nl-model",
}

// ProductForRegion is the product a region names, and whether this build knows it
// at all — a cache may publish a product newer than the client, which is a
// statement about the cache rather than an invitation to guess at it.
func ProductForRegion(region Region) (Product, bool) {
	for _, one := range Products {
		if one.Region == region {
			return one, true
		}
	}
	return Product{}, false
}

// ProductForKey is the product a machine filed records under, or none.
func ProductForKey(key string) (Product, bool) {
	for _, one := range Products {
		if one.Key == key {
			return one, true
		}
	}
	return Product{}, false
}
