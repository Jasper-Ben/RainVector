// SPDX-License-Identifier: MIT

// Package snapshot encodes one normalized forecast snapshot: the file a cache
// publishes and a client installs, so that evaluation needs no provider file,
// no provider credentials and no network. docs/protocol.md is the contract this
// package implements, and docs/feasibility/knmi-snapshot-encoding.md holds the
// real-file measurements behind it.
//
// The calculation core reaches a snapshot through forecast.Forecast, the same
// seam it reaches a decoded provider pair through, so an offline evaluation
// does not care where its numbers came from.
package snapshot

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"
)

// Format names the payload encoding this package writes and reads. A reader
// that does not know it says so rather than guessing at what the numbers meant.
const Format = "rainvector-snapshot-v1"

// magic starts every payload, so a reader can tell a snapshot apart from
// whatever else arrives under the same filename.
const magic = "RVSNAP1\x00"

// Limits a reader enforces before it allocates anything, because a snapshot may
// arrive from a machine lying about its size (DESIGN.md 8).
const (
	// MaxPayloadBytes bounds the file as stored. The largest real forecast
	// encoded to 0.83 MB, so this leaves two orders of magnitude for a denser
	// product without letting one response fill a client's disk.
	MaxPayloadBytes = 16 << 20

	// MaxBodyBytes bounds the samples after one DEFLATE round. The verified
	// product's 25 steps of 765x700 cells need 25.6 MiB of it.
	MaxBodyBytes = 64 << 20

	// MaxCellsPerStep bounds one step's grid.
	MaxCellsPerStep = 2048 * 2048

	// MaxSteps bounds the horizon a reader will lay out.
	MaxSteps = 256

	// MaxMetadataBytes bounds the JSON header.
	MaxMetadataBytes = 1 << 20
)

// bytesPerSample is the width of one sample in the body. The payload states it
// so that a future width is a new format rather than a surprise.
const bytesPerSample = 2

// Metadata is the header of a payload: everything needed to place, decode and
// credit the samples, with no help from the manifest that pointed here.
//
// The fields are declared in the order their JSON keys sort into and marshals
// preserve that order, so the bytes a publisher content-addresses are stable.
type Metadata struct {
	Body          Body       `json:"body"`
	Format        string     `json:"format"`
	Grid          Grid       `json:"grid"`
	Provenance    Provenance `json:"provenance"`
	ReferenceTime time.Time  `json:"referenceTime"`
	Region        Region     `json:"region"`
	Steps         []Step     `json:"steps"`
	Variable      Variable   `json:"variable"`
}

// Body describes the compressed samples: what they inflate to, and how to tell
// that all of them arrived.
type Body struct {
	Bytes       int    `json:"bytes"`
	Compression string `json:"compression"`
	MaskBits    int    `json:"maskBits"`
	SHA256      string `json:"sha256"`
}

// Grid is the transform the samples sit on. A snapshot keeps the provider's own
// projected grid instead of resampling, because resampling is a loss nobody
// asked for (DESIGN.md 5.1).
//
// xOffset and yOffset name the corner of cell (0, 0) and xSize and ySize the
// edge of a cell, in the units dimensionUnits names. Cell (r, c) has centre
// (xOffset + (c+0.5)·xSize, -yOffset + (r+0.5)·ySize): a row index grows while
// the northing falls, because this CRS reports northings as negatives.
type Grid struct {
	Columns        int     `json:"columns"`
	CRS            string  `json:"crs"`
	DimensionUnits string  `json:"dimensionUnits"`
	DisplayOrigin  string  `json:"displayOrigin"`
	ParAxes        string  `json:"parPixel"`
	Registration   string  `json:"pixelRegistration"`
	Rows           int     `json:"rows"`
	XOffset        Decimal `json:"xOffset"`
	XSize          Decimal `json:"xSize"`
	YOffset        Decimal `json:"yOffset"`
	YSize          Decimal `json:"ySize"`
}

// The two roles a payload's provenance may give a file: the forecast whose rasters
// became these samples, and the accumulation whose out-of-image cells became the
// mask. Exactly one file may claim the first role (see checkSources), because it is
// the file a later reader is asked to check the snapshot against.
const (
	RoleForecast   = "forecast"
	RoleDomainMask = "domain-mask"
)

// Step is one forecast interval of the payload and the arithmetic that turns
// its codes into a rate in mm/h: value = code·scale + offset.
//
// Values belongs to whoever writes a snapshot and never to the file: Go skips
// a func field when it marshals, so this one type serves both sides without a
// second struct to keep in step.
type Step struct {
	From   time.Time `json:"from"`
	NoData []uint16  `json:"noData"`
	Offset Decimal   `json:"offset"`
	Scale  Decimal   `json:"scale"`
	To     time.Time `json:"to"`

	// Values reads the step's samples in row-major order, exactly as the
	// provider stored them: cells the domain mask excludes keep whatever the
	// source left in them, because the mask is stored separately and says so.
	// The tag keeps it out of the file, which holds samples, not a way to go
	// and fetch them.
	Values func() ([]uint16, error) `json:"-"`
}

// Variable names what a sample means, so a snapshot can never be mistaken for
// the accumulation depth it was derived from.
type Variable struct {
	BytesPerSample int    `json:"bytesPerSample"`
	Name           string `json:"name"`
	Unit           string `json:"unit"`
}

// Region says which fixed area this is — the whole reason a refresh cannot
// reveal a trip: a request names a region, never a route.
type Region struct {
	Dataset        string `json:"dataset"`
	DatasetVersion string `json:"datasetVersion"`
	ID             string `json:"id"`
	Provider       string `json:"provider"`
}

// Provenance carries what the weather data itself does not: the provider's
// files hold no attribution, licence or provider string at all, so a snapshot
// has to (testdata/knmi/PROVENANCE.md).
type Provenance struct {
	Attribution          string   `json:"attribution"`
	License              string   `json:"license"`
	LicenseURL           string   `json:"licenseUrl"`
	NormalizationVersion string   `json:"normalizationVersion"`
	Organization         string   `json:"organization"`
	Platform             string   `json:"platform"`
	PlatformURL          string   `json:"platformUrl"`
	Provider             string   `json:"provider"`
	Sources              []Source `json:"sources"`
	Transformations      []string `json:"transformations"`
}

// Source is one provider file the snapshot was made from, named by the digest of
// its bytes and by the provider's own publication record. The digest identifies
// the file but cannot recover it; the record says whether it was overwritten
// after publication, which is what pairing a domain mask needs.
type Source struct {
	// Bracketed attests that the writer of this payload fetched these bytes
	// between two agreeing provider listings, which is what lets a rewritten
	// file's record state lastModified after created without the payload
	// asking to be believed (#11). Absent means the record is an original
	// publication, which is what every payload stated until corrections
	// arrived.
	Bracketed      bool      `json:"bracketed,omitempty"`
	Bytes          int64     `json:"bytes"`
	Created        time.Time `json:"created"`
	Dataset        string    `json:"dataset"`
	DatasetVersion string    `json:"datasetVersion"`
	File           string    `json:"file"`
	LastModified   time.Time `json:"lastModified"`
	Role           string    `json:"role"`
	SHA256         string    `json:"sha256"`
}

// Decimal is a binary64 value written the way the protocol specifies: a decimal
// string in C's %.17e form, long enough to round-trip and fixed enough that no
// reader has to guess what was meant. JSON's own number formatting differs
// between languages, and one bit of drift moves the grid every sample sits on.
type Decimal float64

// Float is the value the metadata states.
func (d Decimal) Float() float64 { return float64(d) }

// MarshalJSON writes the canonical form, and refuses what no payload may
// contain: a NaN written as a string would decode as nothing at all.
func (d Decimal) MarshalJSON() ([]byte, error) {
	value := float64(d)
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return nil, fmt.Errorf("snapshot: %v cannot be written as a metadata number", value)
	}
	return []byte(strconv.Quote(fmt.Sprintf("%.17e", value))), nil
}

// UnmarshalJSON reads the canonical form and nothing else. A writer that
// emitted a JSON number instead is not wrong by a hair: it is wrong about the
// format.
func (d *Decimal) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 || raw[0] != '"' {
		return fmt.Errorf("snapshot: %s is not a metadata number, which is a decimal string", raw)
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return err
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil {
		return fmt.Errorf("snapshot: %q is not a metadata number: %w", text, err)
	}
	*d = Decimal(value)
	return nil
}

// utcSeconds is how the protocol writes an instant: UTC, whole seconds, which
// is all a forecast interval boundary ever is. Anything else came from a writer
// that meant something this format does not have a word for.
func utcSeconds(value time.Time) (time.Time, error) {
	if value.Nanosecond() != 0 {
		return time.Time{}, fmt.Errorf("snapshot: %s is not a whole second", value.Format(time.RFC3339Nano))
	}
	return value.UTC(), nil
}
