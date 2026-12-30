// Package knmi reads the KNMI radar products RainVector would consume: the
// deterministic `radar_forecast` nowcast and the radar/gauge 5-minute
// accumulation product that shows what a forecast step actually means.
//
// Both are HDFAG-style HDF5 files: one `geographic` group with the grid
// metadata, an `overview` group with product metadata and radar locations, and
// `image<N>` groups, each holding one raster with its own calibration. Nothing
// the file does not state is guessed here: unexpected shapes, calibrations or
// projections are errors, so a future KNMI change fails loudly instead of
// quietly moving the numbers.
package knmi

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/scigolib/hdf5"

	"github.com/Jasper-Ben/RainVector/internal/geo"
)

// RadarForecastDataset and RadarForecastVersion identify the deterministic
// nowcast product, named here because provenance, discovery and the domain
// mask all speak of the same file.
const (
	RadarForecastDataset = "radar_forecast"
	RadarForecastVersion = "2.0"
)

// PrecipParameter names the current precipitation accumulation raster.
const PrecipParameter = "PRECIP_[MM]"

const legacyPrecipParameter = "ACCUMULATION_[MM]"

// ValueState says what a stored sample means.
type ValueState int

const (
	// Known is a real value.
	Known ValueState = iota
	// Missing is the provider's "no value" code; it is not a rate.
	Missing
	// OutOfImage is the provider's "outside the composite domain" code; it is
	// not a rate either, and must never be read as dry.
	OutOfImage
)

// Calibration decodes one raster: GEO = Scale*PV + Offset, plus two sentinel
// codes that are not numbers.
type Calibration struct {
	Formula      string
	Scale        float64
	Offset       float64
	MissingRaw   uint16
	OutOfImage   uint16
	BytesPerCell int
}

// DecodeRaw turns a stored sample into a precipitation depth in millimetres.
// The second result is false when the sample carries no information.
func (c Calibration) DecodeRaw(raw uint16) (mm float64, state ValueState) {
	switch raw {
	case c.MissingRaw:
		return 0, Missing
	case c.OutOfImage:
		return 0, OutOfImage
	}
	return float64(raw)*c.Scale + c.Offset, Known
}

// Geometry is the grid the rasters live on.
type Geometry struct {
	Rows          int
	Columns       int
	XOffset       float64 // geo_column_offset, CRS units
	YOffset       float64 // geo_row_offset, CRS units
	XSize         float64 // geo_pixel_size_x, CRS units
	YSize         float64 // geo_pixel_size_y, CRS units
	Registration  string  // geo_pixel_def
	DisplayOrigin string  // DISPLAY_ORIGIN of a raster
	ParAxes       string  // geo_par_pixel
	DimUnits      string  // geo_dim_pixel
	Corners       [][2]float64
	Proj4         string
}

// CellCenter returns the CRS coordinates of a cell centre.
//
// The offsets name the corner of cell (0, 0) in the file's own grid axes, and
// this CRS reports a *negative* northing (polar aspect with y_0=0), so the
// corner at geo_row_offset sits at northing -geo_row_offset and rows run south
// while geo_pixel_size_y stays negative. CheckGeometry proves that reading
// against the file's own corner list and radar positions; the bounding
// rectangle is never used to infer it.
func (g Geometry) CellCenter(row, column int) (east, north float64) {
	return g.corner(float64(row)+0.5, float64(column)+0.5)
}

// Corner returns the CRS coordinates of a grid edge position: (0, 0) is the
// corner of cell (0, 0); (rows, columns) is the far corner of the grid.
func (g Geometry) Corner(row, column float64) (east, north float64) {
	return g.corner(row, column)
}

func (g Geometry) corner(row, column float64) (east, north float64) {
	return g.XOffset + column*g.XSize, -g.YOffset + row*g.YSize
}

// Position is the inverse of Corner: the fractional (row, column) of a CRS
// position.
func (g Geometry) Position(east, north float64) (row, column float64) {
	return (north+g.YOffset)/g.YSize - 0.5, (east-g.XOffset)/g.XSize - 0.5
}

// Radar is one radar of the composite.
type Radar struct {
	Name        string
	Operational bool
	LonDeg      float64
	LatDeg      float64
}

// Step is one precipitation raster of a product.
type Step struct {
	Index     int
	Group     string
	Label     time.Time // image_datetime_valid, when the product carries one
	HasLabel  bool
	ValidFrom time.Time
	ValidTo   time.Time
	Interval  time.Duration

	Parameter   string
	Calibration Calibration

	// StatsMin and StatsMax are the provider's own raster statistics, kept for
	// comparison: they are not a trustworthy oracle for the decoded values.
	StatsMin float64
	StatsMax float64

	displayOrigin string
	rasterProduct string
	dataset       *hdf5.Dataset
}

// RasterProduct is the product name the raster itself carries.
func (s *Step) RasterProduct() string { return s.rasterProduct }

// DisplayOrigin reports how the stored array is placed on the grid, as the
// raster itself declares it.
func (s *Step) DisplayOrigin() string { return s.displayOrigin }

// Values reads the step's samples in row-major order, top row first.
func (s *Step) Values() ([]uint16, error) {
	values, err := s.dataset.Read()
	if err != nil {
		return nil, fmt.Errorf("knmi: read %s/image_data: %w", s.Group, err)
	}
	raw := make([]uint16, len(values))
	for i, v := range values {
		if v < 0 || v > 65535 || v != math.Trunc(v) {
			return nil, fmt.Errorf("knmi: %s/image_data value %v at %d is not a uint16", s.Group, v, i)
		}
		raw[i] = uint16(v)
	}
	return raw, nil
}

// File is a decoded KNMI product.
type File struct {
	Path string

	Product       string // product_group_name
	HDFTagVersion string
	MissingLabel  string // product_missing

	ReferenceTime time.Time // product_datetime_start
	ProductEnd    time.Time // product_datetime_end
	Interval      time.Duration

	Geometry Geometry
	Radars   []Radar
	Steps    []Step

	// OtherParameters lists the raster parameters in the file that are not
	// `PRECIP_[MM]`, such as the QUALITY raster of the accumulation product.
	OtherParameters []string

	// RasterProduct is the product name the rasters themselves carry.
	RasterProduct string

	Source Source
}

// Source identifies the file a product was decoded from.
type Source struct {
	Name   string
	SHA256 string
	Bytes  int64
}

// Projection returns the verified projection for the product's CRS.
func (f *File) Projection() (*geo.PolarStereographic, error) {
	return f.Geometry.projection()
}

func (g Geometry) projection() (*geo.PolarStereographic, error) {
	return geo.PolarStereographicFromProj4(g.ProjectionString())
}

// ProjectionString is the grid's CRS as an ordinary PROJ library would read it.
// One published revision of the product states its ellipsoid axes in kilometres
// and never says so, which PROJ reads as a six-kilometre planet; the fix is to
// say what the descriptor already means, in the units PROJ assumes. This is the
// same statement, not a different projection — and a payload that left it in the
// archived spelling would be readable only by readers that know the quirk, while
// the format tells independent readers to hand the string to PROJ
// (docs/protocol.md: grid metadata).
func (g Geometry) ProjectionString() string {
	if g.Proj4 == legacyProjection && g.DimUnits == "KM,KM" {
		return canonicalProjection
	}
	return g.Proj4
}

const (
	legacyProjection    = "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378.14 +b=6356.75 +x_0=0 y_0=0"
	canonicalProjection = "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378140 +b=6356750 +x_0=0 +y_0=0 +units=km"
)

// StepInterval says which half-open interval a labelled step covers.
//
// An `image_datetime_valid` label names the *end* of the accumulation period,
// not an instant inside it: the first step of reference time T holds the
// observed 5-minute accumulation for [T-5m, T), and each later step holds the
// forecast for the 5 minutes ending at its label. TestStepLabelIsIntervalEnd
// proves this against the separate radar/gauge accumulation product.
func StepInterval(label time.Time, interval time.Duration) (from, to time.Time) {
	return label.Add(-interval), label
}

// maxProductBytes bounds what Open reads into memory. A real KNMI radar file
// is a few megabytes, so anything past the limit is a wrong file rather than a
// forecast, and it is refused before its bytes are kept.
const maxProductBytes = 64 << 20

// maxDecodedBytes bounds what the HDF5 library may materialise from those
// bytes: a sparse file can describe (and barely fill) a raster far larger
// than itself. The verified products decode to roughly 26 MiB of samples, so
// the ceiling is a tenth of the file-size bound and still two orders of
// magnitude past any legitimate raster.
const maxDecodedBytes = 256 << 20

// A KNMI radar grid is 765 by 700 cells; the bounds below refuse a grid no
// real product declares before its dimensions become an allocation.
const (
	maxGridSpan  = 8192
	maxGridCells = 4_200_000
)

// Open decodes a KNMI product file. The file is read once, here, and the
// decoder and the provenance digest work from those bytes: an evaluation's
// snapshot is then one fixed set of bytes, so a rasters' decode can never see
// a file that someone rewrote underneath it, and the digest an answer prints
// covers every byte the evaluation could read. What Open cannot know is
// whether those bytes are what the provider published — that is the checksum
// in the catalog record, checked where the file is installed (ADR 0005), not
// here where one is handed a path.
func Open(path string) (*File, error) {
	raw, err := readProduct(path)
	if err != nil {
		return nil, err
	}
	handle, err := hdf5.OpenReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("knmi: open %s: %w", path, err)
	}
	handle.SetReadLimit(maxDecodedBytes)
	// Nothing to release afterwards: a handle opened on a reader holds no
	// descriptor, and the bytes it decodes from are kept by those reads.
	return decode(handle, path, identify(path, raw))
}

// readProduct takes a KNMI file into memory within the bound above. The bound
// is enforced by reading one byte past it from the same handle that supplies
// the bytes: a size checked first and read afterwards describes a file that
// may no longer be the one that arrives.
func readProduct(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("knmi: open %s: %w", path, err)
	}
	defer file.Close()

	// The size is worth asking for even though it cannot be trusted: it lets a
	// wrong file be refused without allocating for it. The read below is what
	// enforces the bound, so a file that grows after this line is still refused.
	if info, err := file.Stat(); err == nil && info.Size() > maxProductBytes {
		return nil, fmt.Errorf("knmi: %s is %d bytes, far beyond any KNMI radar file; refusing to decode it", path, info.Size())
	}

	raw, err := io.ReadAll(io.LimitReader(file, maxProductBytes+1))
	if err != nil {
		return nil, fmt.Errorf("knmi: read %s: %w", path, err)
	}
	if int64(len(raw)) > maxProductBytes {
		return nil, fmt.Errorf("knmi: %s is over %d bytes, far beyond any KNMI radar file; refusing to decode it", path, maxProductBytes)
	}
	return raw, nil
}

func decode(handle *hdf5.File, path string, source Source) (*File, error) {
	index, err := index(handle)
	if err != nil {
		return nil, err
	}

	geometry := Geometry{}
	if geometry.Registration, err = readText(index, "geographic", "geo_pixel_def"); err != nil {
		return nil, err
	}
	if geometry.ParAxes, err = readText(index, "geographic", "geo_par_pixel"); err != nil {
		return nil, err
	}
	if geometry.DimUnits, err = readText(index, "geographic", "geo_dim_pixel"); err != nil {
		return nil, err
	}
	if geometry.Rows, err = readInt(index, "geographic", "geo_number_rows"); err != nil {
		return nil, err
	}
	if geometry.Columns, err = readInt(index, "geographic", "geo_number_columns"); err != nil {
		return nil, err
	}
	if geometry.XOffset, err = readFloat(index, "geographic", "geo_column_offset"); err != nil {
		return nil, err
	}
	if geometry.YOffset, err = readFloat(index, "geographic", "geo_row_offset"); err != nil {
		return nil, err
	}
	if geometry.XSize, err = readFloat(index, "geographic", "geo_pixel_size_x"); err != nil {
		return nil, err
	}
	if geometry.YSize, err = readFloat(index, "geographic", "geo_pixel_size_y"); err != nil {
		return nil, err
	}
	if geometry.Corners, err = readCornerPairs(index, "geographic", "geo_product_corners"); err != nil {
		return nil, err
	}
	if geometry.Proj4, err = readText(index, "geographic/map_projection", "projection_proj4_params"); err != nil {
		return nil, err
	}

	geometry.DisplayOrigin, err = readText(index, "image1/image_data", "DISPLAY_ORIGIN")
	if err != nil {
		return nil, err
	}
	if err := checkGeometry(geometry); err != nil {
		return nil, err
	}

	// The steps keep the datasets they read from, so the product itself holds no
	// handle to the decoded file: after decode returns, the only copy of the
	// weather is the bytes Open read and the rasters those datasets read.
	product := &File{
		Path:     path,
		Geometry: geometry,
		Source:   source,
	}
	if product.HDFTagVersion, err = readText(index, "overview", "hdftag_version_number"); err != nil {
		return nil, err
	}
	if product.MissingLabel, err = readText(index, "overview", "product_missing"); err != nil {
		return nil, err
	}
	if product.Product, err = readText(index, "overview", "product_group_name"); err != nil {
		return nil, err
	}
	if product.ReferenceTime, err = readTime(index, "overview", "product_datetime_start"); err != nil {
		return nil, err
	}
	if product.ProductEnd, err = readTime(index, "overview", "product_datetime_end"); err != nil {
		return nil, err
	}

	declaredSteps, err := readInt(index, "overview", "number_image_groups")
	if err != nil {
		return nil, err
	}
	declaredRadars, err := readInt(index, "overview", "number_radar_groups")
	if err != nil {
		return nil, err
	}
	if product.Radars, err = readRadars(index, declaredRadars); err != nil {
		return nil, err
	}
	steps, others, err := readRasters(index, declaredSteps, geometry)
	if err != nil {
		return nil, err
	}
	product.OtherParameters = others
	product.Steps = steps
	product.RasterProduct = steps[0].RasterProduct()

	if product.Interval, err = declareInterval(product); err != nil {
		return nil, err
	}
	for i := range product.Steps {
		step := &product.Steps[i]
		if step.HasLabel {
			step.ValidFrom, step.ValidTo = StepInterval(step.Label, product.Interval)
		} else {
			step.ValidFrom = product.ReferenceTime.Add(time.Duration(i) * product.Interval)
			step.ValidTo = step.ValidFrom.Add(product.Interval)
		}
		step.Interval = product.Interval
	}
	return product, nil
}

// declareInterval states the accumulation period a product describes for
// itself, and checks that its own timestamps agree with it.
func declareInterval(f *File) (time.Duration, error) {
	steps := f.Steps
	if len(steps) == 0 {
		return 0, fmt.Errorf("knmi: %s has no %s raster", f.Product, PrecipParameter)
	}
	for _, step := range steps {
		if step.HasLabel != steps[0].HasLabel {
			return 0, fmt.Errorf("knmi: %s mixes labelled and unlabelled rasters", f.Product)
		}
	}
	if !steps[0].HasLabel {
		span := f.ProductEnd.Sub(f.ReferenceTime)
		if span <= 0 || span%time.Duration(len(steps)) != 0 {
			return 0, fmt.Errorf("knmi: %s spans %v over %d rasters, which is not a whole number of intervals", f.Product, span, len(steps))
		}
		return span / time.Duration(len(steps)), nil
	}
	if len(steps) < 2 {
		return 0, fmt.Errorf("knmi: %s has a single labelled raster; the accumulation period cannot be verified", f.Product)
	}
	interval := steps[1].Label.Sub(steps[0].Label)
	for i := 1; i < len(steps); i++ {
		if gap := steps[i].Label.Sub(steps[i-1].Label); gap != interval {
			return 0, fmt.Errorf("knmi: %s raster %d is %v after the previous label, want %v", f.Product, i+1, gap, interval)
		}
	}
	// The declared span is the forecast horizon: the raster stamped with the
	// reference time looks backwards at the interval that produced the
	// analysis, so it is not part of the span.
	if span := f.ProductEnd.Sub(f.ReferenceTime); span != interval*time.Duration(len(steps)-1) {
		return 0, fmt.Errorf("knmi: %s declares a %v horizon, which is not %d intervals of %v", f.Product, span, len(steps)-1, interval)
	}
	return interval, nil
}

func readRadars(index *objectIndex, declared int) ([]Radar, error) {
	names, err := numberedNames(index, "radar", declared)
	if err != nil {
		return nil, err
	}
	radars := make([]Radar, 0, len(names))
	for _, name := range names {
		location, err := readFloats(index, name, "radar_location")
		if err != nil {
			return nil, err
		}
		if len(location) != 2 {
			return nil, fmt.Errorf("knmi: %s/radar_location has %d values, want longitude and latitude", name, len(location))
		}
		operational, err := readInt(index, name, "radar_operational")
		if err != nil {
			return nil, err
		}
		radarName, err := readText(index, name, "radar_name")
		if err != nil {
			return nil, err
		}
		radars = append(radars, Radar{
			Name:        radarName,
			Operational: operational != 0,
			LonDeg:      location[0],
			LatDeg:      location[1],
		})
	}
	return radars, nil
}

func readRasters(index *objectIndex, declared int, geometry Geometry) ([]Step, []string, error) {
	names, err := numberedNames(index, "image", declared)
	if err != nil {
		return nil, nil, err
	}
	var steps []Step
	var others []string
	for _, group := range names {
		parameter, err := readText(index, group, "image_geo_parameter")
		if err != nil {
			return nil, nil, err
		}
		calibration, err := readCalibration(index, group)
		if err != nil {
			return nil, nil, err
		}
		if calibration.BytesPerCell, err = readInt(index, group, "image_bytes_per_pixel"); err != nil {
			return nil, nil, err
		}
		if calibration.BytesPerCell != 2 {
			return nil, nil, fmt.Errorf("knmi: %s stores %d bytes per cell; only the verified uint16 raster is supported", group, calibration.BytesPerCell)
		}
		dataset, err := index.dataset(group + "/image_data")
		if err != nil {
			return nil, nil, err
		}
		shape, err := dataset.Shape()
		if err != nil {
			return nil, nil, err
		}
		if len(shape) != 2 {
			return nil, nil, fmt.Errorf("knmi: %s/image_data has %d dimensions, want 2", group, len(shape))
		}
		if int(shape[0]) != geometry.Rows || int(shape[1]) != geometry.Columns {
			return nil, nil, fmt.Errorf("knmi: %s/image_data is %dx%d, but the grid is %dx%d",
				group, shape[0], shape[1], geometry.Rows, geometry.Columns)
		}
		origin, err := readText(index, group+"/image_data", "DISPLAY_ORIGIN")
		if err != nil {
			return nil, nil, err
		}
		if origin != geometry.DisplayOrigin {
			return nil, nil, fmt.Errorf("knmi: %s stores its rows %s, but %s stores them %s; a mixed raster order cannot be read as one grid",
				group, origin, names[0], geometry.DisplayOrigin)
		}
		if parameter != PrecipParameter && parameter != legacyPrecipParameter {
			others = append(others, parameter)
			continue
		}
		step := Step{
			Group:         group,
			Parameter:     parameter,
			Calibration:   calibration,
			displayOrigin: origin,
			dataset:       dataset,
		}
		if step.StatsMin, err = readFloat(index, group+"/statistics", "stat_min_value"); err != nil {
			return nil, nil, err
		}
		if step.StatsMax, err = readFloat(index, group+"/statistics", "stat_max_value"); err != nil {
			return nil, nil, err
		}
		if step.rasterProduct, err = readText(index, group, "image_product_name"); err != nil {
			return nil, nil, err
		}
		if label, err := readTime(index, group, "image_datetime_valid"); err == nil {
			step.Label, step.HasLabel = label, true
		}
		steps = append(steps, step)
	}
	for i := range steps {
		steps[i].Index = i + 1
	}
	if len(steps) == 0 {
		return nil, nil, fmt.Errorf("knmi: no %s raster among %d image groups", PrecipParameter, len(names))
	}
	return steps, others, nil
}

func readCalibration(index *objectIndex, group string) (Calibration, error) {
	formula, err := readText(index, group+"/calibration", "calibration_formulas")
	if err != nil {
		return Calibration{}, err
	}
	scale, offset, err := parseFormula(formula)
	if err != nil {
		return Calibration{}, err
	}
	missing, err := readInt(index, group+"/calibration", "calibration_missing_data")
	if err != nil {
		return Calibration{}, err
	}
	outOfImage, err := readInt(index, group+"/calibration", "calibration_out_of_image")
	if err != nil {
		return Calibration{}, err
	}
	if missing < 0 || missing > math.MaxUint16 || outOfImage < 0 || outOfImage > math.MaxUint16 || missing == outOfImage {
		return Calibration{}, fmt.Errorf("knmi: %s has invalid uint16 sentinels (missing %d, out of image %d)", group, missing, outOfImage)
	}
	return Calibration{
		Formula:    formula,
		Scale:      scale,
		Offset:     offset,
		MissingRaw: uint16(missing),
		OutOfImage: uint16(outOfImage),
	}, nil
}

// parseFormula reads the HDFAG calibration form GEO=scale*PV+/-number, where
// the offset carries its own sign after the operator: "+-20.24" means "add
// minus 20.24", so the offset is negative. Reading that pair of signs as one
// would silently shift every value of the raster by twice the offset.
func parseFormula(formula string) (scale, offset float64, err error) {
	rejected := fmt.Errorf("knmi: calibration formula %q is not the verified GEO=scale*PV+offset form", formula)
	text := strings.ReplaceAll(formula, " ", "")
	left, offsetText, found := strings.Cut(text, "*PV")
	if !found {
		return 0, 0, rejected
	}
	scaleText, ok := strings.CutPrefix(left, "GEO=")
	if !ok || scaleText == "" {
		return 0, 0, rejected
	}
	if scale, err = strconv.ParseFloat(scaleText, 64); err != nil {
		return 0, 0, fmt.Errorf("knmi: calibration scale in %q: %w", formula, err)
	}
	if scale == 0 {
		return 0, 0, fmt.Errorf("knmi: calibration formula %q scales every sample to the same value", formula)
	}
	if offsetText != "" {
		negative := false
		switch offsetText[0] {
		case '+':
			offsetText = offsetText[1:]
		case '-':
			negative, offsetText = true, offsetText[1:]
		}
		value, err := strconv.ParseFloat(offsetText, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("knmi: calibration offset in %q: %w", formula, err)
		}
		offset = value
		if negative {
			offset = -value
		}
	}
	return scale, offset, nil
}

// checkGeometry rejects a grid this decoder cannot place on the ground, rather
// than returning numbers whose position is a guess.
func checkGeometry(geometry Geometry) error {
	projection, err := geometry.projection()
	if err != nil {
		return err
	}
	if geometry.Rows <= 0 || geometry.Columns <= 0 {
		return fmt.Errorf("knmi: grid of %d rows by %d columns", geometry.Rows, geometry.Columns)
	}
	if geometry.Rows > maxGridSpan || geometry.Columns > maxGridSpan ||
		int64(geometry.Rows)*int64(geometry.Columns) > maxGridCells {
		return fmt.Errorf("knmi: grid of %d rows by %d columns is far beyond any KNMI radar product",
			geometry.Rows, geometry.Columns)
	}
	if geometry.XSize == 0 || geometry.YSize == 0 {
		return fmt.Errorf("knmi: cell size %v by %v is degenerate", geometry.XSize, geometry.YSize)
	}
	if geometry.Registration != "LU" {
		return fmt.Errorf("knmi: grid registration %q is not the verified corner registration", geometry.Registration)
	}
	if geometry.DisplayOrigin != "UL" {
		return fmt.Errorf("knmi: raster order %q is not the verified first-row-at-the-top order", geometry.DisplayOrigin)
	}
	if geometry.DimUnits != "KM,KM" {
		return fmt.Errorf("knmi: grid dimensions in %q are not the verified kilometres", geometry.DimUnits)
	}
	if units := projection.Units(); units != "km" {
		return fmt.Errorf("knmi: the projection counts %s while the grid declares kilometres", units)
	}
	if geometry.ParAxes != "X,Y" {
		return fmt.Errorf("knmi: parametric axes %q are not the verified easting, northing", geometry.ParAxes)
	}
	return nil
}

// numberedNames returns the group names starting with prefix, in numeric
// order, and insists they run from 1 to declared.
func numberedNames(index *objectIndex, prefix string, declared int) ([]string, error) {
	var found []string
	for name := range index.objects {
		if strings.HasPrefix(name, prefix) {
			if _, err := strconv.Atoi(strings.TrimPrefix(name, prefix)); err == nil {
				found = append(found, name)
			}
		}
	}
	if len(found) != declared {
		return nil, fmt.Errorf("knmi: %d %s groups declared, found %d", declared, prefix, len(found))
	}
	sort.Slice(found, func(i, j int) bool {
		left, _ := strconv.Atoi(strings.TrimPrefix(found[i], prefix))
		right, _ := strconv.Atoi(strings.TrimPrefix(found[j], prefix))
		return left < right
	})
	for i, name := range found {
		number, err := strconv.Atoi(strings.TrimPrefix(name, prefix))
		if err != nil || number != i+1 {
			return nil, fmt.Errorf("knmi: %s groups are not numbered from 1: %v", prefix, found)
		}
	}
	return found, nil
}

type objectIndex struct {
	objects map[string]hdf5.Object
	attrs   map[string]map[string]any
}

// index walks the file once and remembers every object and attribute value.
func index(handle *hdf5.File) (*objectIndex, error) {
	found := walkObjects(handle)
	if _, ok := found.objects["geographic"]; !ok {
		return nil, errors.New("knmi: no geographic group: not a KNMI radar product")
	}
	if _, ok := found.objects["overview"]; !ok {
		return nil, errors.New("knmi: no overview group: not a KNMI radar product")
	}
	return found, nil
}

// walkObjects visits every object of a file and remembers it, along with the
// attributes of every group it could read. A dataset's own attributes are read on
// the spot by `read` rather than collected here, which is what lets one walk serve
// both products this package reads however differently they are laid out.
func walkObjects(handle *hdf5.File) *objectIndex {
	found := &objectIndex{objects: map[string]hdf5.Object{}, attrs: map[string]map[string]any{}}
	handle.Walk(func(path string, object hdf5.Object) {
		name := strings.Trim(path, "/")
		found.objects[name] = object
		if group, ok := object.(*hdf5.Group); ok {
			attributes, err := group.Attributes()
			if err != nil {
				return
			}
			values := map[string]any{}
			for _, attribute := range attributes {
				value, err := attribute.ReadValue()
				if err != nil {
					return
				}
				values[attribute.Name] = value
			}
			found.attrs[name] = values
		}
	})
	return found
}

func (ix *objectIndex) dataset(path string) (*hdf5.Dataset, error) {
	object, ok := ix.objects[path]
	if !ok {
		return nil, fmt.Errorf("knmi: %s is missing from the file", path)
	}
	dataset, ok := object.(*hdf5.Dataset)
	if !ok {
		return nil, fmt.Errorf("knmi: %s is not a dataset", path)
	}
	return dataset, nil
}
