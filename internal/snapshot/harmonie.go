// SPDX-License-Identifier: MIT

package snapshot

import (
	"fmt"
	"math"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
)

// modelProjectionCRS is the surface the longer-range product's grid is drawn on:
// the sphere its own grid mapping names, in the one spelling this format writes.
//
// A latitude-longitude grid needs no transformation to place a cell — the
// coordinates are the answer — so what a payload has to state about the surface is
// only which Earth the degrees are measured on. That is not nothing: the catalogue
// points at EPSG:4326 while the files carry a sphere of 6371229 m, and a
// measurement of a cell's width taken with the wrong radius looks exactly like one
// taken with the right one (docs/feasibility/knmi-longer-range-forecast.md, "Two
// Earth definitions are in play").
const modelProjectionCRS = "+proj=longlat +a=6371229 +b=6371229 +lon_0=0"

// The arithmetic a longer-range payload states its rates with. One code is a
// hundredth of a millimetre per hour, and the code at the dry point is the midpoint
// of the range, so that the distance from dry to the heaviest rate the format can
// carry is the same in both directions and no rate has to be stated twice to be
// reachable.
//
// The width is what the product needs and no more: the deepest verified hour in
// nine months of records was 46 mm, and the code range reaches 327.68 mm/h. A
// coarser step would have rounded the light rain that decides whether a trip needs
// a jacket.
const (
	ratePerCode = 0.01
	rateOffset  = -327.68
	rateDryCode = 32768
	rateMaxCode = 65534
	rateNoValue = 65535
)

// KNMIHarmonie describes one HARMONIE Dutch-domain parameter file as a snapshot of
// the longer-range product. It is the normalization step for that product, the
// same step `KNMI` is for the nowcast: cache ingestion and a laptop refresh encode
// the same bytes from the same file, and an offline evaluation cannot tell the two
// apart (DESIGN.md 4.2).
//
// The depths in the file become rates, because a snapshot states what a sample
// means rather than what the provider happened to store: each hour's accumulated
// millimetres are divided by the hour they fell in. Nothing is resampled and
// nothing is filled — the file's own lattice, its own corner and its own spacing
// are the payload's, and a cell the file left without a value stays unknown rather
// than becoming the dry zero a float would give it
// (docs/feasibility/knmi-longer-range-forecast.md, "Nothing is marked missing, and
// here that is mostly fine").
//
// The steps are read one at a time, when the encoder asks for each one, which is
// what keeps a cache's memory at one hour of cells rather than sixty: the record
// measured 36 MB against 171 for reading the run whole
// (docs/feasibility/knmi-longer-range-forecast.md, "The rule for the
// implementation").
//
// `published` is the provider's own listing record for the file, which a payload
// has to reproduce because it is the only way a later reader can tell whether the
// bytes behind a name were the provider's current answer
// (ADR 0005, ADR 0008, issue #11).
func KNMIHarmonie(file *knmi.Harmonie, published knmi.FileRevision) (*Forecast, error) {
	name := file.Source().Name
	steps := file.Steps()
	if len(steps) == 0 {
		return nil, fmt.Errorf("snapshot: %s carries no forecast hours", name)
	}
	rows, columns := file.Rows(), file.Columns()
	if rows <= 0 || columns <= 0 {
		return nil, fmt.Errorf("snapshot: %s declares a grid of %dx%d cells", name, rows, columns)
	}
	interval := file.Interval()
	if interval <= 0 {
		return nil, fmt.Errorf("snapshot: %s states a step that is not a length of time (%v)", name, interval)
	}
	// The corner, not the first centre: a CF axis states cell centres while a
	// snapshot states the corner of cell (0, 0), and half a cell of 0.018 degrees
	// is 1 km of ground that an answer would otherwise spend somewhere else.
	lats, lons := file.Lats(), file.Lons()
	grid := Grid{
		Rows: rows, Columns: columns,
		XOffset:        Decimal(lons[0] - file.LonStep()/2),
		YOffset:        Decimal(lats[0] - file.LatStep()/2),
		XSize:          Decimal(file.LonStep()),
		YSize:          Decimal(file.LatStep()),
		CRS:            modelProjectionCRS,
		DimensionUnits: unitsDegrees,
		DisplayOrigin:  originLowerLeft,
		Registration:   registrationCorner,
		ParAxes:        axesEastNorth,
	}
	// The hour a step covers is what its millimetres are divided by, and it is
	// taken from the step rather than from the product's nominal interval: a file
	// whose steps disagreed with its own time_window would produce rates that were
	// wrong in one direction or the other, and it is refused for that by the reader
	// long before this line.
	perHour := 3600.0 / interval.Seconds()
	if math.IsInf(perHour, 0) || !(perHour > 0) {
		return nil, fmt.Errorf("snapshot: %s step length %v cannot divide a depth", name, interval)
	}
	forecast := &Forecast{
		ReferenceTime: file.ReferenceTime(),
		Region:        RegionKNMILongerRange,
		Grid:          grid,
		Steps:         make([]Step, 0, len(steps)),
		// The rectangle is the mask. Every cell the model samples is
		// speakable-for, which is a statement about the product — there is
		// no accumulation file to derive a mask from, and inventing one
		// would be inventing a claim about where the model does not look.
		Covers: func(row, column int) bool {
			return row >= 0 && row < rows && column >= 0 && column < columns
		},
		Provenance: Provenance{
			Provider:     knmi.Provider,
			Organization: knmi.Organization,
			Platform:     knmi.Platform,
			PlatformURL:  knmi.PlatformURL,
			// The credit line names the dataset record itself, as the
			// nowcast's does: a payload may add text to an attribution,
			// never a field beside it, and redistributed bytes owe their
			// readers the address of the record (#51).
			Attribution: knmi.Attribution + ", " +
				knmi.DatasetRecordURL(knmi.LongerRangeDataset, knmi.LongerRangeVersion),
			License:              knmi.License,
			LicenseURL:           knmi.LicenseURL,
			NormalizationVersion: NormalizationVersion,
			Transformations: []string{
				fmt.Sprintf("accumulation depths divided by the %v they fell in to interval-average rates", interval),
				fmt.Sprintf("rates quantized to %v mm/h about the dry point; a cell the file left without a value is unknown, never zero", ratePerCode),
				fmt.Sprintf("the model cycle %q, carried here because the catalogue describes the model as the most recent cycle and names none", file.ModelVersion()),
				"the file's own regular latitude-longitude lattice, stated as the corner of cell (0, 0) and one step per axis, with row 0 the southernmost",
				"the model's rectangle is the mask, which excludes no cells",
			},
			Sources: []Source{{
				Bracketed:      attested(published),
				Role:           RoleForecast,
				Dataset:        knmi.LongerRangeDataset,
				DatasetVersion: knmi.LongerRangeVersion,
				File:           name,
				SHA256:         file.Source().SHA256,
				Bytes:          file.Source().Bytes,
				Created:        published.Created,
				LastModified:   published.LastModified,
			}},
		},
	}
	if !published.Created.Equal(published.LastModified) && !published.Bracketed {
		// The rule `KNMI` relies on its mask pairing for and this product can
		// state directly: a record that dates an overwrite says the file behind
		// this name is not the file that appeared under it, and only a bracketed
		// retrieval may say which bytes the provider meant.
		return nil, fmt.Errorf("snapshot: the source %s states it was published at %s and last modified at %s, which is a file that was overwritten after it appeared, and the payload asks to be believed about that",
			name, published.Created.UTC().Format(time.RFC3339), published.LastModified.UTC().Format(time.RFC3339))
	}
	for _, step := range steps {
		index := step.Index
		forecast.Steps = append(forecast.Steps, Step{
			From:   step.From,
			To:     step.To,
			Scale:  Decimal(ratePerCode),
			Offset: Decimal(rateOffset),
			NoData: []uint16{rateNoValue},
			Values: func() ([]uint16, error) {
				depths, err := file.Samples(index)
				if err != nil {
					return nil, err
				}
				return quantizeRates(depths, perHour), nil
			},
		})
	}
	return forecast, nil
}

// quantizeRates turns one step's millimetres into the codes a payload states.
//
// A depth that is not a number — the file's fill value, or a value that is not
// finite — becomes the step's one no-data code, because "the model wrote nothing
// here" and "the model expects no rain here" are different claims and only one of
// them is a zero. A depth past what the code range reaches is stated at the
// largest rate it can hold rather than refused: an hour of 400 mm would be the
// worst weather ever measured in the Netherlands, and a payload that failed to
// exist at that moment would leave a traveler with no forecast at all instead of
// one that understates an impossible hour.
func quantizeRates(depths []float64, perHour float64) []uint16 {
	codes := make([]uint16, len(depths))
	for index, depth := range depths {
		if math.IsNaN(depth) || math.IsInf(depth, 0) {
			codes[index] = rateNoValue
			continue
		}
		rate := depth * perHour
		code := math.Round(rate/ratePerCode) + rateDryCode
		switch {
		case code < 0:
			code = 0
		case code > rateMaxCode:
			code = rateMaxCode
		}
		codes[index] = uint16(code)
	}
	return codes
}
