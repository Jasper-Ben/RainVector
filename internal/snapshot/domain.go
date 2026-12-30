// SPDX-License-Identifier: MIT

package snapshot

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
)

// Domain is the piece of the world a snapshot has to cover to be the forecast a
// client asked for: a grid, a horizon, the shape of its time, and the file its
// mask came from. It is stated here because it is part of what version 1 of this
// format promises — a snapshot labelled `knmi/nl` is the whole country for the
// whole forecast, not a corner of it for an hour (DESIGN.md 4.1 and 4.2, issue
// #9) — and because the promise cannot be checked from a label: a payload can
// name a region it only partly describes, and its own manifest will agree with
// it.
//
// Whoever publishes a snapshot checks it against the Domain before pointing
// clients at it, and whoever installs one checks again, because a cache is a
// stranger.
//
// A domain is per product, and the two products disagree about everything except
// the country: the nowcast is a projected kilometre grid measured in five-minute
// steps whose first step looks backwards, and the longer-range forecast is a
// degree grid in hourly steps that begins at its reference time
// (docs/feasibility/knmi-longer-range-forecast.md). Neither one's rules may be
// read into the other, which is what these fields are for.
type Domain struct {
	// Region is the product this domain belongs to, in the identity the payload
	// itself states. Grid and horizon say what a snapshot covers; this says whose
	// forecast it claims to be, and a manifest is filed under it — a payload with
	// this grid and somebody else's dataset version would be advertised as this
	// product and refused by every client that reads it.
	Region Region

	// Grid is the extent this product publishes.
	Grid Extent

	// Horizon is how far ahead of the reference time the last step reaches, and
	// Interval how long one step is. Both are needed: a horizon can be filled by
	// one long step, and what a trip integrates is the sequence of intervals the
	// product measures, not the minute its last one ends at (DESIGN.md 4.1,
	// DESIGN.md 6.3).
	Horizon  time.Duration
	Interval time.Duration

	// FirstStep is what the step a forecast begins with claims about the minutes
	// before the reference time.
	FirstStep StepKind

	// Mask names the dataset the domain mask is derived from, and is empty for a
	// product whose own rectangle is its mask. Both statements are claims about
	// the provider's files, not about the payload: the nowcast's mask comes from
	// the accumulation ending at its reference time (ADR 0008), while a numerical
	// model marks nothing missing inside the rectangle it samples, so a mask
	// companion is not merely absent for it, it never existed
	// (docs/feasibility/knmi-longer-range-forecast.md, "Nothing is marked
	// missing, and here that is mostly fine").
	Mask MaskSource

	// The provider states a corner and a cell size in 32-bit floats, and
	// different product revisions round them differently, so agreement is measured
	// rather than compared: ShiftTolerance for where the domain begins,
	// SizeTolerance for how wide a cell is, both in the units the grid names. Both
	// are far looser than that rounding and far tighter than any change of domain
	// that would still be this domain.
	ShiftTolerance float64
	SizeTolerance  float64
}

// StepKind is what a product's first step is.
type StepKind string

const (
	// AnalysisStep is the measurement of the interval that ends at the reference
	// time, which is what a nowcast's first step holds: real rain that already
	// fell, and coverage even though it precedes the predicted span (GLOSSARY
	// "Coverage").
	AnalysisStep StepKind = "analysis"

	// ForecastStep is the first interval of the forecast, beginning at the
	// reference time. A product stated this way contributes no measured span to an
	// answer, so nothing may credit it with one by doing arithmetic on a reference
	// time (issue #48 criterion 2).
	ForecastStep StepKind = "forecast"
)

// Extent is a grid as a product publishes it, without the surface it is drawn on
// — the surface is what the format pins (see grid.go), while the extent is the
// product's own claim about which cells it speaks for.
type Extent struct {
	Rows, Columns int

	// XOffset and YOffset name the corner of cell (0, 0) in the units Units
	// names, in the spelling that profile uses: the magnitude of a negative
	// northing for a projected grid, and the latitude itself for a grid in
	// degrees. XSize and YSize are the edges of a cell, signed so that they say
	// which way the rows run.
	XOffset, YOffset, XSize, YSize float64

	// Units and Origin are the placement fields this grid's cells are stated
	// with, carried here so that a domain says what it measures in and which way
	// it grows rather than leaving a reader to infer both from the numbers.
	Units  string
	Origin string
}

// MaskSource names the dataset a domain mask is derived from.
type MaskSource struct {
	Dataset        string
	DatasetVersion string
}

// KNMIRadarDomain is the Netherlands radar forecast grid: 765 rows by 700
// columns of kilometre cells, its upper-left corner at 0 km east and 3650 km
// north on the projection this format pins, two hours ahead of the reference
// time at five-minute intervals, starting from the measurement of the five
// minutes before it. Measured from the provider's own published pairs rather than
// assumed, which is what TestThePinnedDomainIsTheOneTheProviderPublishes checks.
var KNMIRadarDomain = Domain{
	Region: RegionKNMI,
	Grid: Extent{
		Rows: 765, Columns: 700,
		XOffset: 0, YOffset: 3650, XSize: 1, YSize: -1,
		Units: unitsKilometres, Origin: originUpperLeft,
	},
	Horizon:        2 * time.Hour,
	Interval:       5 * time.Minute,
	FirstStep:      AnalysisStep,
	Mask:           MaskSource{Dataset: knmi.DomainMaskDataset, DatasetVersion: knmi.DomainMaskVersion},
	ShiftTolerance: 0.5,
	SizeTolerance:  0.01,
}

// KNMILongerRangeDomain is the same country as the numerical model publishes it:
// 390 rows by 390 cells of a regular latitude-longitude grid, 0.029 degrees wide
// and 0.018 high, from a south-west corner at 48.991 degrees north and -0.0145
// degrees east — the corner of cell (0, 0), which sits half a cell south and half
// a cell west of the first axis value, because a grid states corners while a CF
// axis states centres. Sixty hourly steps from the reference time, none of them
// a measurement, and no mask companion: the rectangle is what the model speaks
// for, and everything outside it is uncovered rather than dry
// (docs/feasibility/knmi-longer-range-forecast.md).
//
// The tolerances are degrees, and are loose enough to cover the representation
// error of a 32-bit axis: a single difference between two latitude values near
// 49 degrees north can be off by 3.8e-6 degrees on its own, which is why the step
// a reader states comes from the whole axis rather than from its first gap.
var KNMILongerRangeDomain = Domain{
	Region: RegionKNMILongerRange,
	Grid: Extent{
		Rows: 390, Columns: 390,
		XOffset: -0.0145, YOffset: 48.991, XSize: 0.029, YSize: 0.018,
		Units: unitsDegrees, Origin: originLowerLeft,
	},
	Horizon:        60 * time.Hour,
	Interval:       time.Hour,
	FirstStep:      ForecastStep,
	ShiftTolerance: 1e-5,
	SizeTolerance:  1e-6,
}

// Check refuses a snapshot that is not this domain, whatever it or its manifest
// says about the region it comes from.
func (d Domain) Check(opened *Snapshot) error {
	got := opened.Region()
	if got != d.Region {
		return fmt.Errorf("snapshot: the payload is %s/%s %s as %s, not this domain's %s/%s %s as %s",
			got.Provider, got.Dataset, got.DatasetVersion, got.ID,
			d.Region.Provider, d.Region.Dataset, d.Region.DatasetVersion, d.Region.ID)
	}
	if err := d.checkGrid(opened.Metadata().Grid); err != nil {
		return err
	}
	if err := d.checkMask(opened); err != nil {
		return err
	}
	if err := d.checkTimes(opened.Metadata().Steps, opened.ReferenceTime()); err != nil {
		return err
	}
	return d.checkRecords(opened.Metadata().Provenance, opened.ReferenceTime())
}

// checkMask reads the coverage claim of a product whose domain rectangle is its
// mask. Such a product excludes no cell: there is no companion file that could have
// told it which cells to distrust, and its own missing values are stated per step as
// an unknown sample rather than as a cell it will never answer for. So a cleared bit
// in this product's mask came from somewhere else — a payload built with the
// nowcast's mask rules, or bytes edited after publication — and the coverage it
// would report is a lie nothing downstream could see (issue #49 criterion 2).
func (d Domain) checkMask(opened *Snapshot) error {
	if d.Mask.Dataset != "" {
		return nil
	}
	grid := opened.Metadata().Grid
	for cell := range grid.Rows * grid.Columns {
		if !opened.cellCovered(cell) {
			return fmt.Errorf("snapshot: the payload excludes cell %d of %d, and the %s product's domain is its whole rectangle: it has no mask file to have learned that from",
				cell, grid.Rows*grid.Columns, d.Region.ID)
		}
	}
	return nil
}

// checkGrid compares a payload's grid against the extent this product publishes,
// field by field. The placement words are checked as well as the numbers: a
// payload could state the right corner in the right units with the rows running
// the other way, and the samples beside it would still be self-consistent
// (docs/protocol.md, "The grid also has to describe this domain").
func (d Domain) checkGrid(grid Grid) error {
	want := d.Grid
	if grid.Rows != want.Rows || grid.Columns != want.Columns {
		return fmt.Errorf("snapshot: the forecast is a grid of %d by %d cells, not the %d by %d of this domain",
			grid.Rows, grid.Columns, want.Rows, want.Columns)
	}
	if grid.DimensionUnits != want.Units {
		return fmt.Errorf("snapshot: the forecast's cells are stated in %q, while this domain's are %s",
			empty(grid.DimensionUnits, "nothing"), want.Units)
	}
	if grid.DisplayOrigin != want.Origin {
		return fmt.Errorf("snapshot: the forecast's first row is at the %s, while this domain's is at the %s",
			empty(grid.DisplayOrigin, "unstated edge"), want.Origin)
	}
	if !sameMeasurement(grid.XOffset.Float(), want.XOffset, d.ShiftTolerance) ||
		!sameMeasurement(grid.YOffset.Float(), want.YOffset, d.ShiftTolerance) {
		return fmt.Errorf("snapshot: the forecast's grid begins at (%v, %v) %s, not this domain's (%v, %v)",
			grid.XOffset.Float(), grid.YOffset.Float(), want.Units, want.XOffset, want.YOffset)
	}
	if !sameMeasurement(math.Abs(grid.XSize.Float()), math.Abs(want.XSize), d.SizeTolerance) ||
		!sameMeasurement(math.Abs(grid.YSize.Float()), math.Abs(want.YSize), d.SizeTolerance) {
		return fmt.Errorf("snapshot: the forecast's cells are %v by %v, not this domain's %v by %v %s",
			grid.XSize.Float(), grid.YSize.Float(), want.XSize, want.YSize, want.Units)
	}
	if (grid.YSize.Float() > 0) != (want.YSize > 0) {
		return fmt.Errorf("snapshot: the forecast's rows grow the other way from this domain's, which grow %s", rowsWord(want))
	}
	return nil
}

func rowsWord(want Extent) string {
	if want.YSize > 0 {
		return "north"
	}
	return "south"
}

// checkRecords is the provenance half of what it means to be this product. The
// roles say which file did what: one forecast, and — for the product that has one
// — the accumulation whose five minutes said where the radar was looking, since a
// mask that cannot be traced to its own file cannot be audited (ADR 0005, ADR
// 0008). The dataset names say which product those files are from, and they have
// to agree with the region the payload is filed under, because a record whose
// dataset is blank, or is the other file's dataset, credits these samples to a
// source nobody can go and look at. A role alone is a label somebody typed; a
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
				one.File, one.LastModified.UTC().Format(time.RFC3339), one.LastModified.UTC().Format(time.RFC3339))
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
			if d.Mask.Dataset == "" {
				return fmt.Errorf("snapshot: the payload names %s as the accumulation its mask came from, and this product's mask is the rectangle it samples, which comes from no file",
					one.File)
			}
			if one.Dataset != d.Mask.Dataset || one.DatasetVersion != d.Mask.DatasetVersion {
				return fmt.Errorf("snapshot: the payload's domain-mask record names dataset %s %s, and this product's mask comes from %s %s",
					empty(one.Dataset, "no dataset"), empty(one.DatasetVersion, "no version"),
					d.Mask.Dataset, d.Mask.DatasetVersion)
			}
		}
	}
	if forecasts != 1 {
		return fmt.Errorf("snapshot: the payload names %d files as the forecast it came from, and a snapshot is measured from one file", forecasts)
	}
	if d.Mask.Dataset == "" {
		// A mask companion for a product that has none was refused where it was
		// named, above; with none named, the grid's own rectangle is the mask and
		// there is no file left to trace. What still has to exist is the forecast
		// record, and that was required just above.
		return nil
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
// express: one step of two hours and twenty-five steps of five minutes both end at
// the same minute, and only one of them says anything about the next quarter of an
// hour (DESIGN.md 4.1: a step label names the end of the interval it describes).
//
// The two products differ in where that shape starts. A nowcast's first step is the
// measurement it starts from, and ends at the reference time; a model's first step
// is a forecast, and begins there. Reading one product's shape as the other's is
// the cheapest way to make an answer claim measurements a forecast never made, or
// to hand the minutes before a reference time to a product that has nothing to say
// about them (issue #48 criterion 2).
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
	if first := steps[0]; d.FirstStep == AnalysisStep {
		if !first.To.Equal(reference) {
			return fmt.Errorf("snapshot: the forecast's first interval ends at %s, not at the %s it was measured from, so it is not the measurement the forecast starts from",
				first.To.UTC().Format(time.RFC3339), reference.UTC().Format(time.RFC3339))
		}
	} else if !first.From.Equal(reference) {
		return fmt.Errorf("snapshot: the forecast's first interval starts at %s, not at the %s this product's forecast begins, so its first hour is not the forecast it publishes",
			first.From.UTC().Format(time.RFC3339), reference.UTC().Format(time.RFC3339))
	}
	// Exactly as far as the product goes, in both directions: a shorter sequence is
	// a forecast with its last hour missing, and a longer one is a different
	// product whatever its label says, because the intervals beyond it were never
	// measured by anything this domain describes (DESIGN.md 4.1).
	horizon := steps[len(steps)-1].To.Sub(reference)
	if d.FirstStep == AnalysisStep {
		if horizon != d.Horizon {
			return fmt.Errorf("snapshot: the forecast runs %v past its reference time in %d steps, not the %v in the %d this domain publishes",
				horizon, len(steps), d.Horizon, int(d.Horizon/d.Interval)+1)
		}
		return nil
	}
	if horizon != d.Horizon {
		return fmt.Errorf("snapshot: the forecast runs %v past its reference time in %d steps, not the %v in the %d this domain publishes",
			horizon, len(steps), d.Horizon, int(d.Horizon/d.Interval))
	}
	return nil
}

// sameMeasurement compares two numbers stated in whatever unit the grid names —
// kilometres for one product's axes, degrees for the other's — which is why it is
// not a comparison of metres anywhere.
func sameMeasurement(got, want, tolerance float64) bool {
	return math.Abs(got-want) <= tolerance
}
