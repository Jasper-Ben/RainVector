// SPDX-License-Identifier: MIT

package snapshot

import (
	"errors"
	"fmt"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"math"
	"time"
)

// Domain is the piece of the world a snapshot has to cover to be the forecast a
// client asked for: an extent, a cell size and a horizon. It is stated here because
// it is part of what version 1 of this format promises — a snapshot labelled
// `knmi/nl` is the whole country for the whole forecast, not a corner of it for an
// hour (DESIGN.md 4.1 and 4.2, issue #9) — and because the promise cannot be checked
// from a label: a payload can name a region it only partly describes, and its own
// manifest will agree with it.
//
// Whoever publishes a snapshot checks it against the Domain before pointing clients
// at it, and whoever installs one checks again, because a cache is a stranger.
type Domain struct {
	// Region is the product this domain belongs to, in the identity the payload
	// itself states. Extent and horizon say what a snapshot covers; this says whose
	// forecast it claims to be, and a manifest is filed under it — a payload with
	// this grid and somebody else's dataset version would be advertised as this
	// product and refused by every client that reads it.
	Region Region

	Rows    int
	Columns int

	// East and North are the upper-left corner of the grid, in the grid's own
	// kilometres; Cell is the width of one side.
	East, North, Cell float64

	// Horizon is how far ahead of the reference time the last step reaches, and
	// Interval how long one step is. Both are needed: a horizon can be filled by one
	// long step, and what a trip integrates is the sequence of intervals the product
	// measures, not the minute its last one ends at (DESIGN.md 4.1, DESIGN.md 6.3).
	Horizon  time.Duration
	Interval time.Duration

	// The provider states a corner and a cell size as 32-bit floats, and different
	// product revisions round them differently, so agreement is measured rather than
	// compared: ShiftTolerance for where the domain begins, SizeTolerance for how wide
	// a cell is, both in kilometres. Both are far looser than that rounding and far
	// tighter than any change of domain that would still be this domain.
	ShiftTolerance float64
	SizeTolerance  float64
}

// KNMIRadarDomain is the Netherlands radar forecast grid: 765 rows by 700 columns of
// kilometre cells, its upper-left corner at 0 km east and 3650 km north on the
// projection this format pins, two hours ahead of the reference time at five-minute
// intervals — measured from the provider's own published pairs rather than assumed,
// which is what TestThePinnedDomainIsTheOneTheProviderPublishes checks.
var KNMIRadarDomain = Domain{
	Region: RegionKNMI,
	Rows:   765, Columns: 700,
	East: 0, North: 3650, Cell: 1,
	Horizon:        2 * time.Hour,
	Interval:       5 * time.Minute,
	ShiftTolerance: 0.5,
	SizeTolerance:  0.01,
}

// Check refuses a snapshot that is not this domain, whatever it or its manifest says
// about the region it comes from.
func (d Domain) Check(opened *Snapshot) error {
	got := opened.Region()
	if got != d.Region {
		return fmt.Errorf("snapshot: the payload is %s/%s %s as %s, not this domain's %s/%s %s as %s",
			got.Provider, got.Dataset, got.DatasetVersion, got.ID,
			d.Region.Provider, d.Region.Dataset, d.Region.DatasetVersion, d.Region.ID)
	}
	grid := opened.Metadata().Grid
	if grid.Rows != d.Rows || grid.Columns != d.Columns {
		return fmt.Errorf("snapshot: the forecast is a grid of %d by %d cells, not the %d by %d of this domain",
			grid.Rows, grid.Columns, d.Rows, d.Columns)
	}
	if !sameKilometres(grid.XOffset.Float(), d.East, d.ShiftTolerance) ||
		!sameKilometres(grid.YOffset.Float(), d.North, d.ShiftTolerance) {
		return fmt.Errorf("snapshot: the forecast's grid begins at (%v, %v) km, not this domain's (%v, %v)",
			grid.XOffset.Float(), grid.YOffset.Float(), d.East, d.North)
	}
	if !sameKilometres(math.Abs(grid.XSize.Float()), d.Cell, d.SizeTolerance) ||
		!sameKilometres(math.Abs(grid.YSize.Float()), d.Cell, d.SizeTolerance) {
		return fmt.Errorf("snapshot: the forecast's cells are %v by %v km, not this domain's %v",
			grid.XSize.Float(), grid.YSize.Float(), d.Cell)
	}
	if err := d.checkTimes(opened.Metadata().Steps, opened.ReferenceTime()); err != nil {
		return err
	}
	return d.checkRecords(opened.Metadata().Provenance, opened.ReferenceTime())
}

// checkRecords is the provenance half of what it means to be this product. The roles
// say which file did what: one forecast, and the accumulation whose five minutes said
// where the radar was looking — a mask that cannot be traced to its own file cannot be
// audited (ADR 0005, ADR 0008). The dataset names say which product those files are
// from, and they have to agree with the region the payload is filed under, because a
// record whose dataset is blank, or is the other file's dataset, credits these samples
// to a source nobody can go and look at. A role alone is a label somebody typed; a
// dataset and a version are the address of the thing.
func (d Domain) checkRecords(provenance Provenance, reference time.Time) error {
	forecasts, masked := 0, 0
	var forecastFile, maskFile Source
	for _, one := range provenance.Sources {
		// A record's two timestamps come from one listing entry, and the entry says
		// whether the file has been touched since it appeared. A record that states
		// otherwise describes an overwriting, which is the event these digests exist
		// to notice — and a payload whose records were not copied from a listing
		// cannot be re-checked against one, which is all a reader has to go on
		// (ADR 0008).
		// A rewritten record is readable in exactly one way: the payload
		// attests that it fetched the bytes between two agreeing provider
		// listings, so the record and the bytes were compared by the only
		// party that can say so (issue #11). A rewritten file with no such
		// attestation is what this check was written for — a payload asking
		// to be believed about an overwrite — and stays refused.
		if !one.Created.Equal(one.LastModified) && !one.Bracketed {
			return fmt.Errorf("snapshot: the source %s states it was published at %s and last modified at %s, which is a file that was overwritten after it appeared, and the payload asks to be believed about that",
				one.File, one.Created.UTC().Format(time.RFC3339), one.LastModified.UTC().Format(time.RFC3339))
		}
		if one.Bracketed && one.LastModified.Before(one.Created) {
			return fmt.Errorf("snapshot: the source %s was fetched under a bracket yet dates its modification %s before its publication %s, which no listing ever stated",
				one.File, one.LastModified.UTC().Format(time.RFC3339), one.Created.UTC().Format(time.RFC3339))
		}
		switch one.Role {
		case RoleForecast:
			forecasts++
			forecastFile = one
			if one.Dataset != d.Region.Dataset || one.DatasetVersion != d.Region.DatasetVersion {
				return fmt.Errorf("snapshot: the payload's forecast record names dataset %s %s, which is not the %s %s its region %q is",
					empty(one.Dataset, "no dataset"), empty(one.DatasetVersion, "no version"),
					d.Region.Dataset, d.Region.DatasetVersion, d.Region.ID)
			}
		case RoleDomainMask:
			masked++
			maskFile = one
			if one.Dataset != knmi.DomainMaskDataset || one.DatasetVersion != knmi.DomainMaskVersion {
				return fmt.Errorf("snapshot: the payload's domain-mask record names dataset %s %s, and this product's mask comes from %s %s",
					empty(one.Dataset, "no dataset"), empty(one.DatasetVersion, "no version"),
					knmi.DomainMaskDataset, knmi.DomainMaskVersion)
			}
		}
	}
	if forecasts != 1 {
		return fmt.Errorf("snapshot: the payload names %d files as the forecast it came from, and a snapshot is measured from one file", forecasts)
	}
	if masked != 1 {
		return fmt.Errorf("snapshot: the payload names %d accumulations it took its domain mask from, and this product's mask is the five minutes ending at its reference time", masked)
	}
	// And the two records have to be dated the way the product's own files are: the
	// accumulation appears after the minutes it measured had ended, and before the
	// forecast written from it. The program that reads the provider's files refuses any
	// other arrangement, so a payload that states one — however it was made — describes
	// a pairing no provider produced, and a reader that installed it would be running
	// arithmetic over minutes that did not come in that order (ADR 0008).
	if maskFile.Created.Before(reference) {
		return fmt.Errorf("snapshot: the accumulation %s states it was published at %s, before the %s its own five minutes end, so it cannot be the accumulation this forecast was made from",
			maskFile.File, maskFile.Created.UTC().Format(time.RFC3339), reference.UTC().Format(time.RFC3339))
	}
	if !maskFile.Created.Before(forecastFile.Created) {
		return fmt.Errorf("snapshot: the accumulation %s states it was published at %s, no earlier than the forecast %s at %s, and a forecast is written after the accumulation it was compared to",
			maskFile.File, maskFile.Created.UTC().Format(time.RFC3339), forecastFile.File, forecastFile.Created.UTC().Format(time.RFC3339))
	}
	// And a corrected accumulation is believable only beside a forecast
	// re-issued afterwards: a mask that moved after the forecast's last
	// word — moved while it stood still, or moved over a correction older
	// than the move — is the one-sided pairing whose zeros no check can
	// corroborate, and a payload may not attest its way past that either
	// (issue #11, docs/feasibility/knmi-domain-mask.md).
	if maskFile.rewritten() && !maskFile.LastModified.Before(forecastFile.LastModified) {
		return fmt.Errorf("snapshot: the accumulation %s was rewritten at %s while the forecast %s was last re-issued at %s, and a one-sided mask correction states a pairing whose ambiguity the bracket does not resolve",
			maskFile.File, maskFile.LastModified.UTC().Format(time.RFC3339), forecastFile.File, forecastFile.LastModified.UTC().Format(time.RFC3339))
	}
	return nil
}

// rewritten says the record itself dates an overwrite.
func (s Source) rewritten() bool { return !s.Created.Equal(s.LastModified) }

// empty gives a missing statement a name, so a refusal says which field is absent
// rather than quoting two empty quotes at an operator.
func empty(value, asText string) string {
	if value == "" {
		return asText
	}
	return value
}

// checkTimes is the shape of the forecast's time, which a total horizon cannot
// express: one step of two hours and twenty-five steps of five minutes both end at the
// same minute, and only one of them says anything about the next quarter of an hour.
// The first step is the five minutes the forecast starts from — the measurement rather
// than a prediction — and every step after it is one interval of the product
// (DESIGN.md 4.1: a step label names the end of the interval it describes).
func (d Domain) checkTimes(steps []Step, reference time.Time) error {
	if len(steps) == 0 {
		return errors.New("snapshot: the forecast holds no intervals at all")
	}
	for index, step := range steps {
		if span := step.To.Sub(step.From); span != d.Interval {
			return fmt.Errorf("snapshot: the forecast's step %d covers %v, not the %v this domain is measured in",
				index+1, span, d.Interval)
		}
	}
	if first := steps[0]; !first.To.Equal(reference) {
		return fmt.Errorf("snapshot: the forecast's first interval ends at %s, not at the %s it was measured from, so it is not the measurement the forecast starts from",
			first.To.UTC().Format(time.RFC3339), reference.UTC().Format(time.RFC3339))
	}
	// Exactly as far as the product goes, in both directions: a shorter sequence is a
	// forecast with its last hour missing, and a longer one is a different product
	// whatever its label says, because the intervals beyond it were never measured by
	// anything this domain describes (DESIGN.md 4.1).
	if horizon := steps[len(steps)-1].To.Sub(reference); horizon != d.Horizon {
		return fmt.Errorf("snapshot: the forecast runs %v past its reference time in %d steps, not the %v in the %d this domain publishes",
			horizon, len(steps), d.Horizon, int(d.Horizon/d.Interval)+1)
	}
	return nil
}

func sameKilometres(got, want, tolerance float64) bool {
	return math.Abs(got-want) <= tolerance
}
