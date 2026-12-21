// SPDX-License-Identifier: MIT

package snapshot

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/geo"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/weather"
)

// Snapshot is a payload that has been read and found whole. It is a
// forecast.Forecast: the calculation core cannot tell it from a decoded provider
// file, which is the point — an offline evaluation asks the same questions of
// both (ADR 0005).
//
// A snapshot decodes one step's samples the first time a sample needs them and
// keeps them, which is how weather.Grid already works, and lets go of the
// compressed planes once every step has been decoded. It is safe for one
// evaluation at a time, as a Grid is.
type Snapshot struct {
	metadata   Metadata
	grid       *weather.Grid
	projection *geo.PolarStereographic

	// planes holds the inflated mask and the two byte planes until the last
	// step has been assembled into samples of its own; codes holds what each
	// step became, in step order.
	planes []byte
	codes  [][]uint16
}

var _ forecast.Forecast = (*Snapshot)(nil)

// Open reads a payload and proves it before promising anything about it: the
// format it claims, the sizes it declares, the digest of its own samples, and a
// projection this reader can actually compute with.
func Open(payload []byte) (*Snapshot, error) {
	if len(payload) > MaxPayloadBytes {
		return nil, fmt.Errorf("snapshot: a %d byte payload is past the %d byte limit",
			len(payload), MaxPayloadBytes)
	}
	if len(payload) < len(magic)+4 || !bytes.HasPrefix(payload, []byte(magic)) {
		return nil, fmt.Errorf("snapshot: the payload starts with %q, not the %q magic", firstBytes(payload, 8), magic)
	}
	declared := binary.LittleEndian.Uint32(payload[len(magic):])
	if int64(declared) > MaxMetadataBytes || int(declared) > len(payload)-len(magic)-4 {
		return nil, fmt.Errorf("snapshot: %d bytes of metadata does not fit the %d byte payload",
			declared, len(payload))
	}
	header := payload[len(magic)+4 : len(magic)+4+int(declared)]
	body := payload[len(magic)+4+int(declared):]

	var metadata Metadata
	if err := json.Unmarshal(header, &metadata); err != nil {
		return nil, fmt.Errorf("snapshot: the metadata is unreadable: %w", err)
	}
	if metadata.Format != Format {
		return nil, fmt.Errorf("snapshot: the payload format %q is not the %q this reader knows",
			metadata.Format, Format)
	}

	cells, err := checkGridForRead(&metadata.Grid)
	if err != nil {
		return nil, err
	}
	if len(metadata.Steps) == 0 {
		return nil, fmt.Errorf("snapshot: the payload lists no steps")
	}
	if len(metadata.Steps) > MaxSteps {
		return nil, fmt.Errorf("snapshot: %d steps is past the %d a reader will lay out",
			len(metadata.Steps), MaxSteps)
	}
	if metadata.Variable.BytesPerSample != bytesPerSample {
		return nil, fmt.Errorf("snapshot: %d bytes per sample is not the %d this format writes",
			metadata.Variable.BytesPerSample, bytesPerSample)
	}
	if metadata.Variable.Name != VariableName || metadata.Variable.Unit != VariableUnit {
		return nil, fmt.Errorf("snapshot: the payload measures %q in %q, not %q in %q",
			metadata.Variable.Name, metadata.Variable.Unit, VariableName, VariableUnit)
	}
	if err := checkPlacement(&metadata.Grid); err != nil {
		return nil, err
	}
	if metadata.Body.Compression != Compression {
		return nil, fmt.Errorf("snapshot: the body is coded %q, and only %q is defined",
			metadata.Body.Compression, Compression)
	}
	if metadata.Body.MaskBits != cells {
		return nil, fmt.Errorf("snapshot: the mask covers %d cells, not the %d in one step of this grid",
			metadata.Body.MaskBits, cells)
	}
	if err := checkStepsForRead(metadata.Steps, metadata.ReferenceTime); err != nil {
		return nil, err
	}

	// The declared length is what the grid must need, so a header cannot ask a
	// reader to allocate against a promise the file is never going to keep.
	want := maskBytes(cells) + 2*len(metadata.Steps)*cells
	if metadata.Body.Bytes != want {
		return nil, fmt.Errorf("snapshot: the body declares %d bytes, but this grid needs %d",
			metadata.Body.Bytes, want)
	}
	if metadata.Body.Bytes > MaxBodyBytes {
		return nil, fmt.Errorf("snapshot: a body of %d bytes is past the %d byte limit",
			metadata.Body.Bytes, MaxBodyBytes)
	}
	digest, err := hex.DecodeString(metadata.Body.SHA256)
	if err != nil || len(digest) != sha256.Size {
		return nil, fmt.Errorf("snapshot: the payload names no SHA-256 digest of its samples")
	}

	inflated, err := inflate(body, metadata.Body.Bytes)
	if err != nil {
		return nil, err
	}
	if got := sha256.Sum256(inflated); !bytes.Equal(got[:], digest) {
		return nil, fmt.Errorf("snapshot: the samples do not match the digest the payload states: %x", got[:])
	}

	projection, err := geo.PolarStereographicFromProj4(metadata.Grid.CRS)
	if err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}

	snapshot := &Snapshot{
		metadata:   metadata,
		projection: projection,
		planes:     inflated,
		codes:      make([][]uint16, len(metadata.Steps)),
	}
	// Every step decodes itself the first time a sample needs it, which is how
	// weather.Grid already reads a provider pair: a trip over three intervals
	// pays for three rasters, not for the whole country.
	steps := make([]weather.Step, 0, len(metadata.Steps))
	for index, step := range metadata.Steps {
		index := index
		steps = append(steps, weather.Step{
			From:        step.From,
			To:          step.To,
			Units:       weather.IntervalRateMMPerHour,
			Calibration: calibrationOf(step),
			Values:      func() ([]uint16, error) { return snapshot.stepCodes(index) },
		})
	}

	geometry := geometryOf(metadata.Grid)
	snapshot.grid = &weather.Grid{
		Geometry:   geometry,
		Projection: projection,
		Steps:      steps,
		Reference:  metadata.ReferenceTime,
		Sources:    provenanceLines(&metadata),
	}
	return snapshot, nil
}

// At answers the core's question about one position and instant.
func (s *Snapshot) At(position forecast.Coordinate, at time.Time) (forecast.Sample, error) {
	return s.grid.At(position, at)
}

// ReferenceTime is when the provider measured the forecast, which is the only
// honest origin of a forecast age.
func (s *Snapshot) ReferenceTime() time.Time { return s.grid.ReferenceTime() }

// Provenance names the files and the licence behind the numbers.
func (s *Snapshot) Provenance() []string { return s.grid.Provenance() }

// Weather is the snapshot as the grid an evaluation samples — the very object
// At reads, so a trip answered from a published payload is sampled by the same
// code as one answered from the provider's files (DESIGN.md 9). Sharing it is
// the point: two consumers of one snapshot would otherwise decode the same
// rasters twice.
func (s *Snapshot) Weather() *weather.Grid { return s.grid }

// Projection is the transform between a route and the grid, for a reader that
// wants to name a cell rather than a place.
func (s *Snapshot) Projection() *geo.PolarStereographic { return s.projection }

// Validity is the span the snapshot makes predictions over: the reference time
// to the end of the last step.
func (s *Snapshot) Validity() (from, to time.Time) {
	return s.metadata.ReferenceTime, s.metadata.Steps[len(s.metadata.Steps)-1].To
}

// Measured is the span of the first step, which a nowcast fills with rain that
// has already fallen rather than rain to come. It is part of a coverage answer
// and it is not a prediction, so the two spans stay separate
// (GLOSSARY "Coverage").
func (s *Snapshot) Measured() (from, to time.Time) {
	return s.metadata.Steps[0].From, s.metadata.Steps[0].To
}

// Region names the fixed area this snapshot describes.
func (s *Snapshot) Region() Region { return s.metadata.Region }

// Metadata is the payload's own header, for a reader that wants to say what is
// installed rather than to sample it.
func (s *Snapshot) Metadata() Metadata { return s.metadata }

// stepCodes decodes one step's samples, folding the domain mask into them so a
// cell the composite never measured carries the step's no-data code no matter
// what the source left there (ADR 0008). Once every step has been decoded this
// way, the planes it was assembled from are worth nothing and go.
func (s *Snapshot) stepCodes(index int) ([]uint16, error) {
	if codes := s.codes[index]; codes != nil {
		return codes, nil
	}
	if s.planes == nil {
		return nil, fmt.Errorf("snapshot: step %d was released with its payload", index)
	}
	cells := s.metadata.Grid.Rows * s.metadata.Grid.Columns
	mask, high, low := s.parts()
	noData := s.metadata.Steps[index].NoData[0]

	codes := make([]uint16, cells)
	offset := index * cells
	for cell := range codes {
		code := uint16(high[offset+cell])<<8 | uint16(low[offset+cell])
		if !covered(mask, cell) {
			code = noData
		}
		codes[cell] = code
	}
	s.codes[index] = codes

	decoded := true
	for _, one := range s.codes {
		if one == nil {
			decoded = false
			break
		}
	}
	if decoded {
		s.planes = nil
	}
	return codes, nil
}

func (s *Snapshot) parts() (mask, high, low []byte) {
	cells := s.metadata.Grid.Rows * s.metadata.Grid.Columns
	bits := maskBytes(cells)
	mask = s.planes[:bits]
	stepBytes := cells
	high = s.planes[bits : bits+len(s.metadata.Steps)*stepBytes]
	low = s.planes[bits+len(s.metadata.Steps)*stepBytes:]
	return mask, high, low
}

func covered(mask []byte, cell int) bool {
	return mask[cell/8]&(1<<(cell%8)) != 0
}

func maskBytes(cells int) int { return (cells + 7) / 8 }

func geometryOf(grid Grid) knmi.Geometry {
	return knmi.Geometry{
		Rows:          grid.Rows,
		Columns:       grid.Columns,
		XOffset:       grid.XOffset.Float(),
		YOffset:       grid.YOffset.Float(),
		XSize:         grid.XSize.Float(),
		YSize:         grid.YSize.Float(),
		Registration:  grid.Registration,
		DisplayOrigin: grid.DisplayOrigin,
		ParAxes:       grid.ParAxes,
		DimUnits:      grid.DimensionUnits,
		Proj4:         grid.CRS,
	}
}

// calibrationOf states the step's arithmetic in the form the sampler already
// knows. Both reserved codes decode to "no value", because a snapshot keeps the
// mask separate: which of the two reasons applied stays answerable from the
// payload even though both make a sample unknown.
func calibrationOf(step Step) knmi.Calibration {
	missing, outOfImage := step.NoData[0], step.NoData[0]
	if len(step.NoData) > 1 {
		outOfImage = step.NoData[1]
	}
	return knmi.Calibration{
		Formula:      fmt.Sprintf("RATE=%.17e*PV+%.17e", step.Scale.Float(), step.Offset.Float()),
		Scale:        step.Scale.Float(),
		Offset:       step.Offset.Float(),
		MissingRaw:   missing,
		OutOfImage:   outOfImage,
		BytesPerCell: bytesPerSample,
	}
}

// provenanceLines is what an offline answer credits: the files, the licence, and
// what was done to the numbers on the way here. The provider's own files say
// none of it, so the payload does.
func provenanceLines(metadata *Metadata) []string {
	lines := make([]string, 0, len(metadata.Provenance.Sources)+4)
	for _, source := range metadata.Provenance.Sources {
		lines = append(lines, fmt.Sprintf("%s: dataset %s %s, file %s (SHA-256 %s, %d bytes)",
			source.Role, source.Dataset, source.DatasetVersion, source.File, source.SHA256, source.Bytes))
	}
	if metadata.Provenance.Organization != "" {
		lines = append(lines, fmt.Sprintf("data attribution: %s, %s, licence %s",
			metadata.Provenance.Provider, metadata.Provenance.Attribution, metadata.Provenance.License))
	} else {
		lines = append(lines, fmt.Sprintf("data attribution: %s, licence %s",
			metadata.Provenance.Provider, metadata.Provenance.License))
	}
	for _, transformation := range metadata.Provenance.Transformations {
		lines = append(lines, "modification: "+transformation)
	}
	lines = append(lines, fmt.Sprintf("normalization version: %s", metadata.Provenance.NormalizationVersion))
	return lines
}

func checkGridForRead(grid *Grid) (int, error) {
	if grid.Rows <= 0 {
		return 0, fmt.Errorf("snapshot: the payload declares %d rows", grid.Rows)
	}
	if grid.Columns <= 0 {
		return 0, fmt.Errorf("snapshot: the payload declares %d columns", grid.Columns)
	}
	cells := grid.Rows * grid.Columns
	if cells <= 0 || cells > MaxCellsPerStep {
		return 0, fmt.Errorf("snapshot: %d cells in one step is past the %d a reader will lay out",
			cells, MaxCellsPerStep)
	}
	for _, field := range []struct {
		name  string
		value float64
	}{
		{"xSize", grid.XSize.Float()}, {"ySize", grid.YSize.Float()},
		{"xOffset", grid.XOffset.Float()}, {"yOffset", grid.YOffset.Float()},
	} {
		if math.IsNaN(field.value) || math.IsInf(field.value, 0) {
			return 0, fmt.Errorf("snapshot: grid %s is not a number", field.name)
		}
	}
	if grid.XSize.Float() == 0 || grid.YSize.Float() == 0 {
		return 0, fmt.Errorf("snapshot: a grid with a zero-sized axis places no cells")
	}
	return cells, nil
}

func checkStepsForRead(steps []Step, reference time.Time) error {
	if reference.Nanosecond() != 0 {
		return fmt.Errorf("snapshot: the reference time %s is not a whole second", reference.Format(time.RFC3339Nano))
	}
	previous := time.Time{}
	for index, step := range steps {
		if step.From.Nanosecond() != 0 || step.To.Nanosecond() != 0 {
			return fmt.Errorf("snapshot: step %d names a fraction of a second", index)
		}
		if !step.To.After(step.From) {
			return fmt.Errorf("snapshot: step %d covers an interval that ends before it starts", index)
		}
		if !previous.IsZero() && !step.From.Equal(previous) {
			return fmt.Errorf("snapshot: step %d does not start where the step before it ends", index)
		}
		if !(step.Scale.Float() >= 0) || math.IsNaN(step.Scale.Float()) || math.IsInf(step.Scale.Float(), 0) {
			return fmt.Errorf("snapshot: step %d states a scale of %v", index, step.Scale.Float())
		}
		if math.IsNaN(step.Offset.Float()) || math.IsInf(step.Offset.Float(), 0) {
			return fmt.Errorf("snapshot: step %d states an offset of %v", index, step.Offset.Float())
		}
		if len(step.NoData) == 0 {
			return fmt.Errorf("snapshot: step %d states no code for no data", index)
		}
		previous = step.To
	}
	if len(steps) > 0 && (reference.Before(steps[0].From) || !reference.Before(steps[len(steps)-1].To)) {
		return fmt.Errorf("snapshot: the reference time %s falls outside the horizon the steps cover",
			reference.UTC().Format(time.RFC3339))
	}
	return nil
}

// inflate reads exactly the declared number of bytes and no more: a DEFLATE
// stream can promise a gigabyte from a kilobyte of input, and the declared
// length has already been checked against the grid, so this is the bound.
func inflate(body []byte, declared int) ([]byte, error) {
	reader := flate.NewReader(bytes.NewReader(body))
	defer reader.Close()
	read, err := io.ReadAll(io.LimitReader(reader, int64(declared)+1))
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("snapshot: the body cannot be inflated: %w", err)
	}
	if len(read) != declared {
		return nil, fmt.Errorf("snapshot: the body inflated to %d bytes, not the %d it declared",
			len(read), declared)
	}
	return read, nil
}

func firstBytes(payload []byte, n int) []byte {
	if len(payload) < n {
		return payload
	}
	return payload[:n]
}
