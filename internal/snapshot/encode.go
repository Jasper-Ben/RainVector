// SPDX-License-Identifier: MIT

package snapshot

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
)

// Forecast is one normalized forecast waiting to be published: a region, a
// grid, the whole horizon of samples, the mask that says which of them mean
// anything, and who to credit for them.
//
// The mask is a single bitmap over the whole grid, not one per step, because
// that is what a KNMI accumulation describes: where the composite supplied an
// estimate at the reference time (docs/feasibility/knmi-domain-mask.md).
type Forecast struct {
	ReferenceTime time.Time
	Region        Region
	Grid          Grid
	Steps         []Step
	Covers        func(row, column int) bool
	Provenance    Provenance
}

// RegionKNMI is the one region v1 distributes: the whole Netherlands radar
// composite and its full horizon, fetched the same way for a route through
// Maastricht as through Den Helder, so that a download cannot reveal a trip.
var RegionKNMI = Region{
	Provider:       "knmi",
	Dataset:        knmi.RadarForecastDataset,
	DatasetVersion: knmi.RadarForecastVersion,
	ID:             "nl",
}

// KNMI describes a verified nowcast and the accumulation that supplies its
// domain mask as a snapshot. It is the publisher's and the direct client's
// single normalization step: cache ingestion and a laptop refresh encode the
// same bytes from the same pair (DESIGN.md 4.2).
func KNMI(product *knmi.File, masked *knmi.MaskedForecast) (*Forecast, error) {
	if len(product.Steps) == 0 {
		return nil, fmt.Errorf("snapshot: %s carries no forecast steps", product.Source.Name)
	}
	geometry := product.Geometry
	forecastRevision, maskRevision := masked.Revisions()
	if geometry.Rows <= 0 || geometry.Columns <= 0 {
		return nil, fmt.Errorf("snapshot: %s declares a grid of %dx%d", product.Source.Name,
			geometry.Rows, geometry.Columns)
	}
	forecast := &Forecast{
		ReferenceTime: product.ReferenceTime,
		Region:        RegionKNMI,
		Grid: Grid{
			Rows:           geometry.Rows,
			Columns:        geometry.Columns,
			XOffset:        Decimal(geometry.XOffset),
			YOffset:        Decimal(geometry.YOffset),
			XSize:          Decimal(geometry.XSize),
			YSize:          Decimal(geometry.YSize),
			DimensionUnits: geometry.DimUnits,
			ParAxes:        geometry.ParAxes,
			Registration:   geometry.Registration,
			DisplayOrigin:  geometry.DisplayOrigin,
			CRS:            geometry.ProjectionString(),
		},
		Steps: make([]Step, 0, len(product.Steps)),
		Covers: func(row, column int) bool {
			return masked.Covers(row, column)
		},
		Provenance: Provenance{
			Provider:     knmi.Provider,
			Organization: knmi.Organization,
			Platform:     knmi.Platform,
			PlatformURL:  knmi.PlatformURL,
			// The credit line names the two dataset records
			// themselves: what a v1 payload may add to an
			// attribution is more text in it, never a field beside
			// it — strict v1 decoders refuse the unknown — and
			// redistributed bytes owe their readers the address of
			// the records, not only the names to derive it from
			// (#51).
			Attribution: knmi.Attribution + ", " +
				knmi.DatasetRecordURL(knmi.RadarForecastDataset, knmi.RadarForecastVersion) + ", " +
				knmi.DatasetRecordURL(knmi.DomainMaskDataset, knmi.DomainMaskVersion),
			License:              knmi.License,
			LicenseURL:           knmi.LicenseURL,
			NormalizationVersion: NormalizationVersion,
			Transformations: []string{
				"accumulation depths divided by the forecast interval to interval-average rates",
				"cells the domain mask excludes marked unknown",
				"the domain mask taken from the accumulation ending at the reference time",
			},
			Sources: []Source{
				{
					Bracketed:      attested(forecastRevision),
					Role:           RoleForecast,
					Dataset:        knmi.RadarForecastDataset,
					DatasetVersion: knmi.RadarForecastVersion,
					File:           product.Source.Name,
					SHA256:         product.Source.SHA256,
					Bytes:          product.Source.Bytes,
					Created:        forecastRevision.Created,
					LastModified:   forecastRevision.LastModified,
				},
				{
					Bracketed:      attested(maskRevision),
					Role:           RoleDomainMask,
					Dataset:        knmi.DomainMaskDataset,
					DatasetVersion: knmi.DomainMaskVersion,
					File:           masked.MaskSource().Name,
					SHA256:         masked.MaskSource().SHA256,
					Bytes:          masked.MaskSource().Bytes,
					Created:        maskRevision.Created,
					LastModified:   maskRevision.LastModified,
				},
			},
		},
	}
	for _, step := range product.Steps {
		perHour := 3600 / step.ValidTo.Sub(step.ValidFrom).Seconds()
		if !(perHour > 0) || math.IsInf(perHour, 0) {
			return nil, fmt.Errorf("snapshot: %s step %d covers an interval that is not a length of time",
				product.Source.Name, step.Index)
		}
		forecast.Steps = append(forecast.Steps, Step{
			From:   step.ValidFrom,
			To:     step.ValidTo,
			Scale:  Decimal(step.Calibration.Scale * perHour),
			Offset: Decimal(step.Calibration.Offset * perHour),
			NoData: []uint16{step.Calibration.MissingRaw, step.Calibration.OutOfImage},
			Values: step.Values,
		})
	}
	return forecast, nil
}

// NormalizationVersion says which revision of the normalization rules produced
// a snapshot. Fixing them is a new version and a re-ingest, never an edit that
// leaves an installed snapshot describing itself as something it is not
// (ADR 0005).
const NormalizationVersion = "1"

// Encode writes the payload. It refuses rather than publishes a forecast it
// cannot state: a snapshot is immutable once a manifest points at it, so an
// encoding that had to round a value, invent a code or guess a grid would be a
// wrong forecast that everyone keeps agreeing on.
func Encode(forecast *Forecast) ([]byte, error) {
	metadata, body, err := describe(forecast)
	if err != nil {
		return nil, err
	}

	compressed := bytes.NewBuffer(nil)
	compiler, err := flate.NewWriter(compressed, flate.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := compiler.Write(body); err != nil {
		return nil, err
	}
	if err := compiler.Close(); err != nil {
		return nil, err
	}

	header, err := json.Marshal(metadata)
	if err != nil {
		return nil, err
	}
	if len(header) > MaxMetadataBytes {
		return nil, fmt.Errorf("snapshot: metadata of %d bytes is past the %d byte limit",
			len(header), MaxMetadataBytes)
	}
	payload := make([]byte, 0, 12+len(header)+compressed.Len())
	payload = append(payload, magic...)
	payload = binary.LittleEndian.AppendUint32(payload, uint32(len(header)))
	payload = append(payload, header...)
	payload = append(payload, compressed.Bytes()...)
	if len(payload) > MaxPayloadBytes {
		return nil, fmt.Errorf("snapshot: a %d byte payload is past the %d byte limit",
			len(payload), MaxPayloadBytes)
	}
	return payload, nil
}

// describe validates the forecast and lays out its uncompressed body: the mask
// bitmap, then the high byte of every sample, then the low byte.
func describe(forecast *Forecast) (*Metadata, []byte, error) {
	if forecast == nil {
		return nil, nil, fmt.Errorf("snapshot: there is no forecast to encode")
	}
	if err := checkRegion(forecast.Region); err != nil {
		return nil, nil, err
	}
	if err := checkGrid(&forecast.Grid); err != nil {
		return nil, nil, err
	}
	if err := checkProvenance(&forecast.Provenance); err != nil {
		return nil, nil, err
	}
	reference, err := utcSeconds(forecast.ReferenceTime)
	if err != nil {
		return nil, nil, err
	}

	cells := forecast.Grid.Rows * forecast.Grid.Columns
	if len(forecast.Steps) == 0 {
		return nil, nil, fmt.Errorf("snapshot: a forecast with no steps is no forecast")
	}
	if len(forecast.Steps) > MaxSteps {
		return nil, nil, fmt.Errorf("snapshot: %d steps is past the %d step limit",
			len(forecast.Steps), MaxSteps)
	}
	if forecast.Covers == nil {
		return nil, nil, fmt.Errorf("snapshot: no domain mask: an unmeasured cell would read as dry (ADR 0008)")
	}

	maskBytes := (cells + 7) / 8
	body := make([]byte, maskBytes+2*len(forecast.Steps)*cells)
	mask := body[:maskBytes]
	for cell := range cells {
		if forecast.Covers(cell/forecast.Grid.Columns, cell%forecast.Grid.Columns) {
			mask[cell/8] |= 1 << (cell % 8)
		}
	}

	planes := body[maskBytes:]
	high, low := planes[:len(forecast.Steps)*cells], planes[len(forecast.Steps)*cells:]
	steps := make([]Step, 0, len(forecast.Steps))
	previous := time.Time{}
	for index, step := range forecast.Steps {
		from, err := utcSeconds(step.From)
		if err != nil {
			return nil, nil, fmt.Errorf("snapshot: step %d from: %w", index, err)
		}
		to, err := utcSeconds(step.To)
		if err != nil {
			return nil, nil, fmt.Errorf("snapshot: step %d to: %w", index, err)
		}
		if !to.After(from) {
			return nil, nil, fmt.Errorf("snapshot: step %d covers an interval that ends before it starts", index)
		}
		if !previous.IsZero() && !from.Equal(previous) {
			return nil, nil, fmt.Errorf("snapshot: step %d starts at %s, leaving an interval after the step before it ends at %s",
				index, from.UTC().Format(time.RFC3339), previous.UTC().Format(time.RFC3339))
		}
		if !(step.Scale.Float() >= 0) || math.IsNaN(step.Scale.Float()) || math.IsInf(step.Scale.Float(), 0) {
			return nil, nil, fmt.Errorf("snapshot: step %d states a scale of %v, which is not a rate per code",
				index, step.Scale.Float())
		}
		if math.IsNaN(step.Offset.Float()) || math.IsInf(step.Offset.Float(), 0) {
			return nil, nil, fmt.Errorf("snapshot: step %d states an offset of %v", index, step.Offset.Float())
		}
		// The same bound the reader enforces: two codes have two meanings here, and a
		// payload that stated a third would be written happily by this program and
		// refused by the next one to open it.
		if len(step.NoData) == 0 || len(step.NoData) > maxNoDataCodes {
			return nil, nil, fmt.Errorf("snapshot: step %d states %d codes for no data; a step names the missing value and out of image, two at most",
				index, len(step.NoData))
		}
		for at, code := range step.NoData {
			if contains(step.NoData[:at], code) {
				return nil, nil, fmt.Errorf("snapshot: step %d states code %d as no data twice", index, code)
			}
		}
		if step.Values == nil {
			return nil, nil, fmt.Errorf("snapshot: step %d has no samples to write", index)
		}

		values, err := step.Values()
		if err != nil {
			return nil, nil, fmt.Errorf("snapshot: step %d: %w", index, err)
		}
		if len(values) != cells {
			return nil, nil, fmt.Errorf("snapshot: step %d holds %d cells, want %d for a grid of %dx%d",
				index, len(values), cells, forecast.Grid.Rows, forecast.Grid.Columns)
		}
		// The codes go out as they came in. A code the step reserves for no
		// data means unknown here exactly as it means unknown in the source:
		// rewriting it would be a claim about weather nobody made.
		offset := index * cells
		for cell, code := range values {
			low[offset+cell] = byte(code)
			high[offset+cell] = byte(code >> 8)
		}
		steps = append(steps, Step{From: from, To: to, Scale: step.Scale, Offset: step.Offset, NoData: step.NoData})
		previous = to
	}
	if reference.Before(forecast.Steps[0].From) || !reference.Before(forecast.Steps[len(forecast.Steps)-1].To) {
		return nil, nil, fmt.Errorf("snapshot: the reference time %s falls outside the horizon %s..%s",
			reference.UTC().Format(time.RFC3339),
			forecast.Steps[0].From.UTC().Format(time.RFC3339),
			forecast.Steps[len(forecast.Steps)-1].To.UTC().Format(time.RFC3339))
	}

	digest := sha256.Sum256(body)
	metadata := &Metadata{
		Body: Body{
			Bytes:       len(body),
			Compression: Compression,
			MaskBits:    cells,
			SHA256:      hex.EncodeToString(digest[:]),
		},
		Format:        Format,
		Grid:          forecast.Grid,
		Provenance:    forecast.Provenance,
		ReferenceTime: reference,
		Region:        forecast.Region,
		Steps:         steps,
		Variable: Variable{
			BytesPerSample: bytesPerSample,
			Name:           VariableName,
			Unit:           VariableUnit,
		},
	}
	return metadata, body, nil
}

// Compression names the only codec v1 defines: a raw DEFLATE stream, which
// both a Go client and any other reader can inflate with what they already
// have. Zstandard measured about 25% smaller and was not worth a dependency
// nobody else would want (docs/feasibility/knmi-snapshot-encoding.md).
const Compression = "deflate"

// VariableName and VariableUnit say what a sample is. It is a rate, not the
// accumulation it came from, and a consumer that divides by the interval again
// would put the rain an hour away from where it fell.
const (
	VariableName = "precipitation_rate"
	VariableUnit = "mm/h"
)

func checkRegion(region Region) error {
	for _, field := range []struct {
		name, value string
	}{
		{"provider", region.Provider}, {"dataset", region.Dataset},
		{"dataset version", region.DatasetVersion}, {"region", region.ID},
	} {
		if field.value == "" {
			return fmt.Errorf("snapshot: the %s of the region is missing", field.name)
		}
	}
	return nil
}

func checkGrid(grid *Grid) error {
	if _, err := cellCount(grid); err != nil {
		return err
	}
	for _, field := range []struct {
		name  string
		value float64
	}{
		{"xSize", grid.XSize.Float()}, {"ySize", grid.YSize.Float()},
	} {
		if math.IsNaN(field.value) || math.IsInf(field.value, 0) || field.value == 0 {
			return fmt.Errorf("snapshot: grid %s is %v, which places no grid at all", field.name, field.value)
		}
	}
	if grid.CRS == "" {
		return fmt.Errorf("snapshot: grid crs is missing")
	}
	return checkPlacement(grid)
}

// The placement fields say where a cell stands, and only one combination of
// them has ever been checked against PROJ. A snapshot naming another would
// describe a grid no reader here can place, so both the writer and the reader
// refuse it instead of sampling an invented map (DESIGN.md 4.1).
const (
	registrationCorner = "LU"
	originUpperLeft    = "UL"
	axesEastNorth      = "X,Y"
	unitsKilometres    = "KM,KM"
)

// cellCount is how many samples one step holds, and the bound on what any
// program will lay out for it. The division comes before the multiplication:
// two dimensions that each fit an int can still multiply to a number that does
// not, and a wrapped cell count would size an allocation, a body length and a
// row stride from arithmetic that went negative on the way (docs/protocol.md:
// limits). Both the writer and the reader ask here, so the two can never disagree
// about what a grid of a given size means.
func cellCount(grid *Grid) (int, error) {
	if grid.Rows <= 0 {
		return 0, fmt.Errorf("snapshot: a grid needs rows, not %d", grid.Rows)
	}
	if grid.Columns <= 0 {
		return 0, fmt.Errorf("snapshot: a grid needs columns, not %d", grid.Columns)
	}
	if grid.Rows > MaxCellsPerStep/grid.Columns {
		return 0, fmt.Errorf("snapshot: a grid of %d by %d columns is past the %d cells a reader will lay out",
			grid.Rows, grid.Columns, MaxCellsPerStep)
	}
	cells := grid.Rows * grid.Columns
	if cells <= 0 || cells > MaxCellsPerStep {
		return 0, fmt.Errorf("snapshot: %d cells in one step is past the %d a reader will lay out",
			cells, MaxCellsPerStep)
	}
	return cells, nil
}

func checkPlacement(grid *Grid) error {
	for _, field := range []struct {
		name, value, verified string
	}{
		{"pixelRegistration", grid.Registration, registrationCorner},
		{"displayOrigin", grid.DisplayOrigin, originUpperLeft},
		{"parPixel", grid.ParAxes, axesEastNorth},
		{"dimensionUnits", grid.DimensionUnits, unitsKilometres},
	} {
		if field.value != field.verified {
			return fmt.Errorf("snapshot: grid %s is %q, and only %q is the placement verified against PROJ",
				field.name, field.value, field.verified)
		}
	}
	return nil
}

func checkProvenance(provenance *Provenance) error {
	for _, field := range []struct {
		name, value string
	}{
		{"provider", provenance.Provider}, {"attribution", provenance.Attribution},
		{"licence", provenance.License}, {"normalization version", provenance.NormalizationVersion},
	} {
		if field.value == "" {
			return fmt.Errorf("snapshot: provenance names no %s", field.name)
		}
	}
	for _, source := range provenance.Sources {
		// A source with no publication time is a source whose originality was
		// never checked, and a snapshot that said "retrieved at the year one"
		// would be lying about where its numbers came from (ADR 0008).
		if source.Created.IsZero() || source.LastModified.IsZero() {
			return fmt.Errorf("snapshot: source %s states no publication time", source.File)
		}
	}
	if len(provenance.Sources) == 0 {
		return fmt.Errorf("snapshot: provenance names no source files")
	}
	if err := checkSources(*provenance); err != nil {
		return err
	}
	for _, source := range provenance.Sources {
		if source.File == "" || source.Role == "" {
			return fmt.Errorf("snapshot: provenance names a source without a role or a file name")
		}
		if len(source.SHA256) != hex.EncodedLen(sha256.Size) || !isHex(source.SHA256) {
			return fmt.Errorf("snapshot: the source %s has no SHA-256 digest of its bytes", source.File)
		}
	}
	return nil
}

func contains(codes []uint16, code uint16) bool {
	for _, one := range codes {
		if one == code {
			return true
		}
	}
	return false
}

// attested decides which sources earn the payload's bracket statement: one
// whose record is an ordinary original publication says nothing that needs
// attesting, and stamping it anyway would teach every reader to ignore the
// field. Only a record that dates a rewrite leans on the bracket (#11).
func attested(r knmi.FileRevision) bool {
	return r.Bracketed && !r.Created.Equal(r.LastModified)
}

func isHex(text string) bool {
	_, err := hex.DecodeString(text)
	return err == nil
}

// PayloadDigest is how a manifest and a cache address one payload: the digest
// of exactly these bytes, in the name of the object that holds them.
func PayloadDigest(payload []byte) string {
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}

// PayloadFileName names a payload file after what it is rather than when it
// arrived: the digest of its own bytes, held under the extension the protocol
// gives payloads (docs/protocol.md). Two refreshes of one forecast agree on
// the file without consulting each other, and a stale copy is recognisable
// without reading it.
func PayloadFileName(digest string) string {
	return "snapshot-" + digest + ".bin.zz"
}

// payloadName matches both spellings a digest-addressed payload file wears:
// the publisher's objects under the bare hex name of docs/protocol.md, and
// the installs an adapter files under PayloadFileName's prefix. The prefix
// tells the formats apart, not who owns a file.
var payloadName = regexp.MustCompile(`^(?:snapshot-)?([0-9a-f]{64})\.bin\.zz$`)

// PayloadNameDigest reads the digest a payload's file name states, and says
// whether the name states one at all: a file so named can be weighed against
// its own name without opening it, which is the whole check a directory can
// make before trusting a record that points at it (issue #9).
func PayloadNameDigest(name string) (digest string, named bool) {
	match := payloadName.FindStringSubmatch(name)
	if match == nil {
		return "", false
	}
	return match[1], true
}
