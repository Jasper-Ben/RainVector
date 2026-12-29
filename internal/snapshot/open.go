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

var (
	_ forecast.Forecast  = (*Snapshot)(nil)
	_ forecast.Described = (*Snapshot)(nil)
)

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
	// Unknown keys are refused rather than ignored: a payload naming a field this
	// reader has never heard of is describing a format it has not read, and
	// sampling its numbers anyway would be a guess presented as weather. Format
	// alone cannot catch this, because a key can be added inside one version.
	decoder := json.NewDecoder(bytes.NewReader(header))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&metadata); err != nil {
		return nil, fmt.Errorf("snapshot: the metadata is unreadable: %w", err)
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		// The framed region holds one JSON object and nothing else. Asking for the
		// end of it, rather than for the absence of a second object, is what also
		// catches a stray closing delimiter: either way there are bytes here whose
		// meaning nothing states, where the body was supposed to begin.
		return nil, fmt.Errorf("snapshot: the metadata is followed by bytes this format does not read: %v", err)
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
	// A payload is read on the strength of its provenance, so the provenance is
	// checked on the way in rather than only on the way out: a file that names
	// provider records without their digests and publication times cannot be checked
	// against the provider's listing afterwards, and a reader that accepted it could
	// be pointed at such a payload by a publisher who never looked inside it
	// (ADR 0002, ADR 0005, ADR 0008).
	if err := checkProvenance(&metadata.Provenance); err != nil {
		return nil, err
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
	if err := checkProjection(&metadata.Grid, projection); err != nil {
		return nil, err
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

// ForecastSource is the file this payload credits its samples to, which Open has
// already settled is exactly one: a snapshot that named two forecast files would
// leave every reader to pick which claim to believe, and the reader that publishes
// and the reader that installs would not necessarily pick the same one
// (ADR 0005's provenance records).
func (s *Snapshot) ForecastSource() Source {
	for _, one := range s.metadata.Provenance.Sources {
		if one.Role == RoleForecast {
			return one
		}
	}
	return Source{}
}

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

// Details is what the snapshot's grid states about itself — the interval,
// resolution, validity and measured span the payload was decoded into — which is
// the same account the provider pair gives, because they are the same forecast
// (DESIGN.md 9).
func (s *Snapshot) Details() forecast.ProductDetails { return s.grid.Details() }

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
		record := ""
		if source.Dataset != "" && source.DatasetVersion != "" {
			// The catalogue record is the page that states the licence and
			// the credit owed for these particular bytes; fair use asks for
			// it where the data is offered, not only in a terms page
			// somewhere else (#51). It is spelled from the dataset name and
			// version the payload already carries, so every payload names
			// its record — and no reader needs a newer format to show it:
			// the v1 decoder refuses unknown fields, so the link lives in
			// what v1 already states, not beside it.
			record = " (" + knmi.DatasetRecordURL(source.Dataset, source.DatasetVersion) + ")"
		}
		lines = append(lines, fmt.Sprintf("%s: dataset %s %s%s, file %s (SHA-256 %s, %d bytes)",
			source.Role, source.Dataset, source.DatasetVersion, record, source.File, source.SHA256, source.Bytes))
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

// The domain this format carries: the Netherlands on the pole-centred polar
// stereographic projection of the WGS84 ellipsoid, true scale at 60 degrees north
// from Greenwich, a kilometre of ground per cell, rows running south from an
// upper-left corner (DESIGN.md 4.1). What is pinned here is the shape of the world
// these numbers are measured on, not the corner or the extent, which belong to the
// reader's arithmetic and to whoever asks for a region.
const (
	domainStandardParallel = 60.0
	domainCentralMeridian  = 0.0
	domainEccentricity     = 0.08181919084462523 // WGS84
	domainSemiMajor        = 6378.137            // km, WGS84, in either spelling
	radiusTolerance        = 0.05                // km, which is how the kilometre spelling rounds
	degreesTolerance       = 1e-9
	originTolerance        = 1e-9
	eccentricityTolerance  = 1e-4
)

// radiusInKilometres is the semimajor axis the projection's coordinates are scaled by,
// brought back to kilometres from whatever unit its own string declared — which is why
// the two spellings this repository accepts land on the same number.
func radiusInKilometres(projection *geo.PolarStereographic) float64 {
	if projection.OutputUnit() == "m" {
		return projection.SemiMajor() / 1000
	}
	return projection.SemiMajor()
}

// checkProjection refuses a payload that projects the world some other way. The
// projection parses happily for a meridian turned away from Greenwich, another
// standard parallel, a shifted origin, or a spherical earth, and every offset and
// cell size beside it stays self-consistent while the country described is not the
// one being asked about. Nothing downstream would notice: plausible rain, placed
// somewhere else, or placed in the right country at the wrong scale.
func checkProjection(grid *Grid, projection *geo.PolarStereographic) error {
	if parallel := projection.StandardParallel(); math.Abs(parallel-domainStandardParallel) > degreesTolerance {
		return fmt.Errorf("snapshot: the payload is projected with a true scale at %g degrees north, not this domain's %g",
			parallel, domainStandardParallel)
	}
	if meridian := projection.CentralMeridian(); math.Abs(meridian-domainCentralMeridian) > degreesTolerance {
		return fmt.Errorf("snapshot: the payload is projected from the meridian %g degrees, not this domain's %g",
			meridian, domainCentralMeridian)
	}
	if eccentric := projection.Eccentricity(); math.Abs(eccentric-domainEccentricity) > eccentricityTolerance {
		return fmt.Errorf("snapshot: the payload is projected on an ellipsoid of eccentricity %.9f, not WGS84's %.9f",
			eccentric, domainEccentricity)
	}
	// Which way the cells run is not covered by the placement fields beside it: a
	// grid can state an upper-left corner in kilometres and still place its rows
	// northward, which puts every sample on the wrong side of its own origin.
	if easting := projection.FalseEasting(); math.Abs(easting) > originTolerance {
		return fmt.Errorf("snapshot: the payload's grid is shifted %v km east of the projection's origin, which is not this domain", easting)
	}
	if northing := projection.FalseNorthing(); math.Abs(northing) > originTolerance {
		return fmt.Errorf("snapshot: the payload's grid is shifted %v km north of the projection's origin, which is not this domain", northing)
	}
	// The grid's own numbers are kilometres, so a projection that emits metres would
	// place every cell a thousand times too far from the origin while the sampler
	// multiplied the two together (DESIGN.md 4.1).
	if unit := projection.OutputUnit(); unit != "km" {
		return fmt.Errorf("snapshot: the projection emits %s while the grid is stated in kilometres", unit)
	}
	// And the scale of it, which no angle carries: halve both axes and the shape, the
	// angles and the units all still read correctly, while every cell lands at half
	// the distance from the origin. Both spellings the provider has published state
	// one Earth, and this is the check that says so rather than a tolerance on the
	// string.
	if radius := radiusInKilometres(projection); math.Abs(radius-domainSemiMajor) > radiusTolerance {
		return fmt.Errorf("snapshot: the payload's projection is scaled by a %v km earth, not the %v km one this domain is measured on",
			radius, domainSemiMajor)
	}
	if grid.XSize.Float() <= 0 || grid.YSize.Float() >= 0 {
		return fmt.Errorf("snapshot: cells of %v by %v km do not run east and south as this domain's do",
			grid.XSize.Float(), grid.YSize.Float())
	}
	return nil
}

func checkGridForRead(grid *Grid) (int, error) {
	cells, err := cellCount(grid)
	if err != nil {
		return 0, err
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

// checkSources is the promise provenance has to keep before anything can be asked
// of it: the payload names one forecast file, and one only. Two records claiming that
// role are two claims about where the numbers came from, and a reader that has to
// choose between them picks whichever its iteration lands on — a cache publishing
// this payload would point its manifest at one file while the client installing it
// checks it against the other (ADR 0005).
func checkSources(provenance Provenance) error {
	if len(provenance.Sources) == 0 {
		return errors.New("snapshot: provenance names no source files")
	}
	found := 0
	for _, one := range provenance.Sources {
		if one.Role == RoleForecast {
			found++
		}
	}
	if found != 1 {
		return fmt.Errorf("snapshot: provenance names %d files as the forecast it came from, and a snapshot is measured from one file", found)
	}
	return nil
}

// maxNoDataCodes is how many codes a step may reserve for "no measurement here": the
// missing value and out of image.
const maxNoDataCodes = 2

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
		// Two codes mean two things: this cell has no measurement, and the radar was
		// not looking there. A third would be a third meaning that nothing here can
		// read, and a reader that sampled only the first two would report the third
		// as rainfall, which is the worse of the two ways to be wrong (issue #9:
		// preserve missing values).
		if len(step.NoData) == 0 || len(step.NoData) > maxNoDataCodes {
			return fmt.Errorf("snapshot: step %d states %d codes for no data; a step names the missing value and out of image, two at most",
				index, len(step.NoData))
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
	source := bytes.NewReader(body)
	reader := flate.NewReader(source)
	defer reader.Close()
	// One byte past the declared length, so a stream that yields more than the
	// header promised fails the length check below instead of being quietly
	// trimmed to fit it.
	read, err := io.ReadAll(io.LimitReader(reader, int64(declared)+1))
	if err != nil {
		// An unexpected end of stream is refused rather than forgiven: DEFLATE's
		// final block marker and checksum are the part that says the stream was
		// complete, and a body that stopped early is a truncated forecast even
		// when the bytes that arrived happen to fill the declared length
		// (docs/protocol.md: integrity checks).
		return nil, fmt.Errorf("snapshot: the body cannot be inflated: %w", err)
	}
	if len(read) != declared {
		return nil, fmt.Errorf("snapshot: the body inflated to %d bytes, not the %d it declared",
			len(read), declared)
	}
	// And the stream has to reach the end of the body, because that is what the
	// framing says: flate reads through an io.ByteReader, which bytes.Reader is, so
	// it takes no byte the stream itself does not ask for, and whatever is left was
	// appended after a finished forecast. A digest matching the samples is no verdict
	// on the framing — such a file's name would simply be a different one.
	if left := source.Len(); left > 0 {
		return nil, fmt.Errorf("snapshot: %d bytes follow the body's DEFLATE stream, which this format does not read", left)
	}
	return read, nil
}

func firstBytes(payload []byte, n int) []byte {
	if len(payload) < n {
		return payload
	}
	return payload[:n]
}
