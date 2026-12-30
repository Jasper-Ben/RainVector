// SPDX-License-Identifier: MIT

package knmi

import (
	"bytes"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/scigolib/hdf5"

	"github.com/Jasper-Ben/RainVector/internal/geo"
)

// LongerRangeVariable names the one parameter of the longer-range product this
// reader decodes: total precipitation accumulated over the past hour, at the
// ground, over the Dutch domain, in millimetres. The dataset and version it
// belongs to are `LongerRangeDataset` and `LongerRangeVersion`.
//
// The instantaneous `total-precipitation-rate-gl` of the same run is not offered
// here, and not as an option: the feasibility record read it only to settle which
// hour the accumulation covers, and says it must never be averaged into a depth
// (docs/feasibility/knmi-longer-range-forecast.md, "What this settles"). A reader
// that could be pointed at either variable would eventually be pointed at the
// wrong one by nobody in particular.
const LongerRangeVariable = "total-precipitation-accumulation-01h-gl"

// longerRangeDepthUnit is the `units` the parameter of this product states, read
// from the real files behind docs/feasibility/knmi-longer-range-forecast.md and
// checked on every file opened: a depth is turned into a rate by dividing by the
// step, which is a conversion in millimetres and in nothing else this reader has
// verified.
const longerRangeDepthUnit = "mm"

// The product's own wiring, read off the files rather than inferred
// (docs/feasibility/knmi-longer-range-forecast.md, "Axes named as the file names
// them"): the valid times are the CF time dimension scale, the run is a scalar of
// the same epoch, and the level axis is the variable the parameter names in
// `level_dimension_name`. The parameter carries no `time`, `valid_time`,
// `coordinates` or `bounds` attribute, so a reader that looked for those would
// either fail or read the wrong thing.
const (
	longerRangeValidTimeAxis     = "time"
	longerRangeReferenceTimeAxis = "forecast_reference_time"
	longerRangeLevelStandard     = "ground_level"
	longerRangeGridMappingName   = "latitude_longitude"
)

const (
	// harmonieSteps is what one run publishes: sixty hourly labels from the
	// reference time +1 h through +60 h. It is a rule rather than an expectation,
	// because the whole coverage claim of this product — `[reference,
	// reference+60h)` — is that number times that interval, and a file with a
	// different count is not this product whatever its names say.
	harmonieSteps = 60

	// maxHarmonieBytes bounds the bytes OpenHarmonie accepts. One precipitation
	// file of this product measured 10,849,992 bytes, and a refresh needs that one
	// file of a run's 381 MB, so anything far past 32 MiB is a wrong file rather
	// than a forecast. The bound is deliberately below the 56 MB the largest single
	// parameter of a run measured: this reader decodes the one parameter above, and
	// a file too large for it is not that parameter.
	maxHarmonieBytes = 32 << 20

	// maxHarmonieReadBytes bounds what the library may materialise from those bytes
	// over the life of the handle. A whole run of this product is 9.1 million
	// float32, which the library widens to 73 MB of float64 however it is read; the
	// library's own default ceiling is architecture-dependent, 4 GiB on a 64-bit
	// platform, and a reader whose output goes into a snapshot should not inherit
	// that. A file cannot decode past this ceiling while staying under the bound
	// above, so the limit only ever fires on a file that lied about its contents.
	maxHarmonieReadBytes = 256 << 20

	// maxHarmonieSpan and maxHarmonieCells refuse a declared grid before its
	// dimensions become an allocation. The product's grid is 390 by 390; the bounds
	// are a factor of ten clear of that, which is room for a resolution change and
	// no room at all for a shape field that was never a grid.
	maxHarmonieSpan  = 4096
	maxHarmonieCells = 4_200_000
)

// The one CF time form this reader accepts. A different epoch would shift every
// timestamp in the file while leaving the arithmetic inside it looking
// self-consistent, and a different calendar would do the same quietly across a
// year of a different length; both are the kind of wrong a reader refuses rather
// than produces (the product states `seconds since 1970-01-01T00:00:00+00:00` and
// `proleptic_gregorian`, and both readers verified those on every file measured).
const (
	cfUnitSeconds  = "seconds since "
	cfEpochExample = "1970-01-01T00:00:00Z"
	cfCalendar     = "proleptic_gregorian"

	// longerRangeTimeFormat is the `time_fmt` the product states, which is also how
	// a file name names its run. It is written here in the Go layout the record's
	// strftime form means; a file that states a different one is refused rather
	// than translated, because the run is cross-checked against the name.
	longerRangeTimeFormat = "%Y-%m-%dT%H"
	longerRangeRunLayout  = "2006-01-02T15"
)

var harmonieRunInName = regexp.MustCompile(`[0-9]{8}T[0-9]{2}`)

// axisIrregularity is how far an axis may depart from its own average step before
// it stops being this product's lattice. The bound is what separates a storage
// artefact from a different geometry: a float32 axis near 49 degrees carries a
// representation spacing of about 3.8e-6 degrees, so one increment of such an axis
// can be that far off the true step while the lattice is exactly regular — but
// 1e-4 degrees is about eleven metres, and a cell of this product is two kilometres
// wide. An axis that departs from its step by more than a hundredth of a cell is
// not a rounded version of the grid the feasibility record measured ("The cells
// are 2 km wide only north-south" — regular in degrees over the whole domain, with
// the east-west width varying by latitude and the spacing itself not).
const axisIrregularity = 1e-4

// Harmonie is an open HARMONIE Dutch-domain parameter file, read as the
// longer-range forecast product rather than as a bag of variables.
//
// The type exists because a cache has to ingest this file and a device has to be
// able to afford doing so: the record measured that reading all sixty hours in one
// call costs 171 MB of peak memory while reading them one step at a time costs 36
// and takes the same time ("The rule for the implementation: never hold the whole
// field"). OpenHarmonie therefore decodes metadata only, and `Samples` hands back
// one hour at a time, so the whole field never exists in one place here.
//
// What it will not do is guess. Every fact the product publishes is checked
// against what the files were shown to say, and a file that differs — a different
// parameter, an axis attached the wrong way round, a step that is not an hour — is
// refused with what was found, because a longer-range forecast that is quietly
// wrong still covers fifty-nine hours of somebody's trip.
type Harmonie struct {
	handle *hdf5.File
	name   string
	source Source

	field *hdf5.Dataset
	shape [4]int
	fill  float64

	statement  HarmonieStatement
	interval   time.Duration
	reference  time.Time
	order      []string
	validTimes []time.Time
	steps      []HarmonieStep
	lats       []float64
	lons       []float64
	latStep    float64
	lonStep    float64
	radius     float64

	// reads counts the calls that decoded the field, and widest the most cells any
	// one of them decoded. They exist so that the one-step-per-read rule above can
	// be tested by counting rather than by timing a goroutine and hoping.
	reads   int
	widest  int
	decoded int
}

// HarmonieStep is one hour of the run. A step covers the half-open interval
// [From, To): the valid time labels the *end* of the hour the water fell in,
// settled numerically against the run's own instantaneous rate variable, whose
// correlation with the accumulation peaks at the centre of the hour the label ends
// (docs/feasibility/knmi-longer-range-forecast.md, "What each hour covers"). The
// first step of a run is therefore forecast, not analysis, unlike the nowcast.
//
// Index is the step's position in the run, counted from zero, and is the argument
// `Samples` takes.
type HarmonieStep struct {
	Index int
	From  time.Time
	To    time.Time
}

// HarmonieStatement is what the file says about itself, kept in the file's own
// words. A snapshot redistributes these numbers and owes an attribution and a
// statement of what was modified (ADR 0005, ADR 0013), and the only place the
// model cycle is written down at all is `model_version` — the catalogue describes
// the model as "the most recent cycle", so a cycle upgrade would change what the
// numbers mean while leaving the dataset name untouched. Nothing here is derived:
// these are the strings the file carries, which is why a redistributor can repeat
// them without trusting this reader to have paraphrased correctly.
type HarmonieStatement struct {
	Institution  string // institution
	Source       string // source
	ModelVersion string // model_version, the model cycle, which the catalogue never states
	Title        string // title
	Conventions  string // conventions
	ForecastRun  string // forecast_run
	TimeFormat   string // time_fmt, the form a file name uses for the run
	Software     string // _NCProperties, the only provenance the bytes themselves carry
	ShortName    string // short_name
	StandardName string // standard_name
	LongName     string // long_name
	Units        string // units
	TimeWindow   string // time_window, the width of an interval in the file's own spelling
	Level        string // level_dimension_name
	// LevelStandardName is the claim the level axis makes about itself, which this
	// reader requires to be ground level.
	LevelStandardName string
	LatitudeUnits     string // units of the latitude axis
	LongitudeUnits    string // units of the longitude axis
	GridMapping       string // the grid mapping the parameter names, and the object it points at
	GridMappingName   string // grid_mapping_name of that object
	Proj4Params       string // proj4_params of that object, including the Earth it measures on
	Calendar          string // calendar of the valid-time axis, or the CF default it omits
	// ValidTimeUnits and ReferenceTimeUnits are the `units` of the two time
	// variables, verbatim. They are recorded rather than reconstructed from the epoch
	// this reader accepted, because a file may write the Unix epoch as `Z` or as
	// `+00:00`: both name one instant, and only one of them is what the file said.
	ValidTimeUnits     string
	ReferenceTimeUnits string
	// Bounds names the variable the parameter's `bounds` attribute points at, and is
	// empty because this product states none. It is recorded, not used: the width of
	// a step comes from time_window, since neither time quantity in this product has
	// a bounds variable.
	Bounds string
	// ValidTimeAxis and ReferenceTimeAxis are the names the two time quantities were
	// found under. They are stated because a reader that resolved them some other
	// way would be describing a different wiring.
	ValidTimeAxis     string
	ReferenceTimeAxis string
}

// OpenHarmonie reads the bytes of one parameter file of the longer-range product.
// The name is the provider's file name, used in errors and kept in the source
// record: the bytes arrive from wherever the caller keeps them, and a refusal has
// to say which file was refused.
//
// The bytes are the ones the reader decodes, so the digest in `Source` covers
// everything a later answer could be built from (ADR 0005 verifies the checksum of
// those bytes where the file is installed, which is not something a reader handed a
// buffer can do for itself).
func OpenHarmonie(name string, raw []byte) (*Harmonie, error) {
	if int64(len(raw)) > maxHarmonieBytes {
		return nil, fmt.Errorf("knmi: %s is %d bytes, far beyond one parameter file of %s; refusing to decode it",
			name, len(raw), LongerRangeDataset)
	}
	handle, err := hdf5.OpenReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("knmi: open %s as NetCDF-4: %w", name, err)
	}
	handle.SetReadLimit(maxHarmonieReadBytes)
	file := &Harmonie{handle: handle, name: name, source: identify(name, raw), fill: math.NaN()}
	if err := file.read(handle); err != nil {
		// A reader that refuses a file has to give the descriptor back: a cache that
		// retries on a wrong file would otherwise leak one handle per wrong file.
		handle.Close()
		return nil, err
	}
	return file, nil
}

// Close releases the file. The bytes the caller handed over stay the caller's.
func (h *Harmonie) Close() error {
	if h == nil || h.handle == nil {
		return nil
	}
	err := h.handle.Close()
	h.handle = nil
	return err
}

// Source identifies the file this reader was given.
func (h *Harmonie) Source() Source { return h.source }

// Variable is the parameter read, which is `LongerRangeVariable` — a file of any
// other parameter is refused at `OpenHarmonie`.
func (h *Harmonie) Variable() string { return LongerRangeVariable }

// ReferenceTime is the model run every step is measured from.
//
// It is stated twice more in the file's own words and once in its name — the
// scalar `forecast_reference_time`, the `forecast_run` global, and the run token a
// KNMI file name carries — and all three have to agree with the scalar the seconds
// are counted from. A file whose name and contents disagree is the wrong file for
// the run being ingested, which is exactly the confusion a cache cannot afford
// (ADR 0009: a listing record, not a file name, decides what arrived, and a late
// file must not move the reference time backwards).
func (h *Harmonie) ReferenceTime() time.Time { return h.reference }

// ModelVersion is the model cycle that produced the field, `ha43` in the runs
// measured. It is product identity: the catalogue says only "most recent cycle",
// so this attribute is the only place a cycle change becomes visible, and an
// operator who sees it change has a new product rather than a newer file.
func (h *Harmonie) ModelVersion() string { return h.statement.ModelVersion }

// ForecastRun is the run as the file writes it, for instance `2026-12-28T09`.
func (h *Harmonie) ForecastRun() string { return h.statement.ForecastRun }

// Interval is how long one step covers, from the variable's own `time_window`.
//
// It is one hour or the file was refused: the product states `01h`, and the sixty
// labels have to tile the horizon at exactly that width for a minute of a trip to
// belong to exactly one step. An instantaneous variable of the same run states
// `instant`, and carries no interval to accumulate over.
func (h *Harmonie) Interval() time.Duration { return h.interval }

// DimensionOrder states which axis each dimension of the field is, in the order
// the shape runs, read from the `_Netcdf4Dimid` each axis carries. It is
// `time, gl, latitude, longitude` or the file was refused.
//
// netCDF-4 stores a variable's dimensions as references rather than names, and the
// HDF5 reader this module uses cannot decode them: asking a dataset for its
// `DIMENSION_LIST` answers "variable-length non-string types not yet supported in
// attributes". So what the ids prove is the numbering of the dimensions, not which
// coordinate variable each one points at, and the honest statement of the gap is
// this:
//
//   - A file whose attachments and ids agree, and whose grid is not square, is
//     settled by the shape: the field would have to be 5 by 6 the other way round,
//     and `readGrid` compares the shape against the lengths of the two axes it read
//     by name.
//   - A file whose coordinate variables had been swapped in content is settled two
//     gates later, by `snapshot.Domain.checkGrid`: the degrees of a 390 by 390 grid
//     from 48.991 N place the product's rectangle, and swapped axes move it.
//   - A file whose `DIMENSION_LIST` was edited to disagree with its own ids, on a
//     square grid, with the coordinate variables left alone, is not settled by
//     anything this reader can read. The probe says which side of that line the real
//     files sit on, by dereferencing the links in a reference reader
//     (tools/knmi_harmonie/harmonie.py, `attached_dimensions`), and
//     cmd/rvfeas's cross-reader comparison fails if the two readings ever disagree.
//     Closing the gap inside the reader — following the links here rather than in a
//     probe — is issue #53, and this comment is where its absence is written down.

func (h *Harmonie) DimensionOrder() []string { return slices.Clone(h.order) }

// GridMapping is the grid mapping the parameter names, `latitude_longitude` in
// this product. The mapping's own words are in `Statement`.
func (h *Harmonie) GridMapping() string { return h.statement.GridMapping }

// FillValue is the value the file says means "no data".
//
// It is NaN or the file was refused: every variable of this product measured
// declares `_FillValue = NaN` and never writes it — zero cells of 36.5 million read
// — and mapping a *number* onto "missing" is a product decision no file of this
// product has ever asked for. `Samples` reports a cell holding this value as no
// value at all.
func (h *Harmonie) FillValue() float64 { return h.fill }

// Statement is what the file says about itself, verbatim.
func (h *Harmonie) Statement() HarmonieStatement { return h.statement }

// ValidTimes are the sixty labels of the run, one hour apart, the first one hour
// after the reference time and the last sixty.
func (h *Harmonie) ValidTimes() []time.Time { return slices.Clone(h.validTimes) }

// Steps are the same sixty hours as intervals: step i covers
// [ValidTimes()[i]-1h, ValidTimes()[i]), so the run covers
// [reference, reference+60h) with no gap and no overlap. Because the first step is
// forecast rather than the analysis minute, sixty hours of horizon is sixty steps —
// unlike the nowcast, whose step 0 is the minute the run was made at and whose
// horizon therefore needs a step more than it divides into.
func (h *Harmonie) Steps() []HarmonieStep { return slices.Clone(h.steps) }

// Lats are the cell-centre latitudes in degrees north, index by row, row 0
// southernmost. The product is a regular lat-lon point grid, so the axis value is
// the cell's latitude — there is no corner and no cell size to combine, and no
// negative northing to get the sign wrong on, which is the trap the radar grid
// sets. The whole vector is returned because first, last and step cannot show a
// gap or a duplicate in the middle of an axis.
func (h *Harmonie) Lats() []float64 { return slices.Clone(h.lats) }

// Lons are the cell-centre longitudes in degrees east, index by column,
// increasing.
func (h *Harmonie) Lons() []float64 { return slices.Clone(h.lons) }

// LatStep and LonStep state the lattice the axes were checked against: the
// difference of the ends divided by the number of gaps, which is the one step the
// whole axis agrees on.
//
// The whole-axis quotient rather than the first increment matters because an axis
// stored in a type coarser than the arithmetic — float32 near 49 degrees carries a
// representation spacing of 3.8e-6 degrees — makes any single increment a little
// wrong while the quotient across the domain cancels it. Whoever turns this file
// into a snapshot states one corner and one step for a grid of hundreds of cells,
// so the number stated has to be the one the axis as a whole was checked against
// rather than one re-derived elsewhere. Cell centres are `Lats()[i]`, and the
// western or southern corner of cell i is `Lats()[0] - LatStep()/2`.
func (h *Harmonie) LatStep() float64 { return h.latStep }

// LonStep states the east-west spacing of the lattice, in degrees. It is what the
// record means by a grid that is 2 km wide only north-south: the degrees are
// regular, and the metres a step spans vary with latitude.
func (h *Harmonie) LonStep() float64 { return h.lonStep }

// Rows and Columns are the size of the grid in cells.
func (h *Harmonie) Rows() int    { return len(h.lats) }
func (h *Harmonie) Columns() int { return len(h.lons) }

// EarthRadiusMetres is the sphere the file's own grid mapping measures its degrees
// on, in metres. It is stated in degrees nobody can convert to metres without it,
// and it is not the catalogue's Earth: this product's files measure on a sphere of
// 6371229 m, and a metre distance computed with the wrong radius is indistinguishable
// from one computed with the right one.
func (h *Harmonie) EarthRadiusMetres() float64 { return h.radius }

// Samples reads one step's cells in row-major order, row 0 first, in millimetres
// accumulated over the hour the step covers. A cell that holds no value comes back
// as NaN: either the file left it as the declared fill value or it stored something
// that is not a number, and neither is a depth.
//
// One call reads one step and nothing else, which is the point of the type: the
// record measured 171 MiB of peak memory for one call over the whole run against
// 36 MiB read one step at a time, at the same speed, and both shapes reach the same
// digest of every stored value.
func (h *Harmonie) Samples(step int) ([]float64, error) {
	if step < 0 || step >= len(h.steps) {
		return nil, fmt.Errorf("knmi: %s has %d steps, so step %d is not one of them", h.name, len(h.steps), step)
	}
	chosen, err := h.field.ReadSlice([]uint64{uint64(step), 0, 0, 0},
		[]uint64{1, 1, uint64(h.shape[2]), uint64(h.shape[3])})
	if err != nil {
		return nil, fmt.Errorf("knmi: read step %d of %s: %w", step, h.name, err)
	}
	values, err := harmonieValues(h.name, chosen)
	if err != nil {
		return nil, err
	}
	if len(values) != h.shape[2]*h.shape[3] {
		return nil, fmt.Errorf("knmi: step %d of %s came back with %d values, want %d",
			step, h.name, len(values), h.shape[2]*h.shape[3])
	}
	for index, value := range values {
		// The fill value is NaN whatever the file spelled it, so the two cases the
		// rule covers are one test. A signalling NaN a file could in principle carry
		// is replaced rather than passed on, because the bit pattern of a NaN is not a
		// measurement and two readers that disagreed about it would disagree about a
		// digest for a reason that says nothing about the weather.
		if math.IsNaN(value) || math.IsInf(value, 0) {
			values[index] = math.NaN()
		}
	}
	h.reads++
	if len(values) > h.widest {
		h.widest = len(values)
	}
	h.decoded += len(values)
	return values, nil
}

// harmonieValues widens what one read returned. The parameters of this product are
// float32, which the library hands back already widened, but `ReadSlice` answers
// with an untyped value, so the case the library does today is not the only case it
// could.
func harmonieValues(name string, chosen any) ([]float64, error) {
	switch typed := chosen.(type) {
	case []float64:
		return typed, nil
	case []float32:
		out := make([]float64, len(typed))
		for index, value := range typed {
			out[index] = float64(value)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("knmi: %s came back as %T, which is not a field of numbers", name, chosen)
	}
}

// read fills in everything this reader claims to know, and refuses the file if any
// of it is not what the product was shown to be. Nothing here reads the field:
// describing the file must not cost the memory that reading it in steps saves.
func (h *Harmonie) read(handle *hdf5.File) error {
	index := walkObjects(handle)
	field, err := harmonieField(index, h.name)
	if err != nil {
		return err
	}
	h.field = field
	if h.fill, err = harmonieFillValue(index, LongerRangeVariable); err != nil {
		return err
	}
	if err := h.readStatement(index); err != nil {
		return err
	}
	if err := h.readGrid(index); err != nil {
		return err
	}
	if err := h.readLevel(index); err != nil {
		return err
	}
	if err := h.readOrder(index); err != nil {
		return err
	}
	// The interval is read before the labels, because the labels are checked against
	// it: they either tile the horizon at that width or the file describes hours
	// nobody covers.
	if h.interval, err = harmonieInterval(h.statement.TimeWindow); err != nil {
		return err
	}
	if err := h.readTimes(index); err != nil {
		return err
	}
	for index, at := range h.validTimes {
		h.steps = append(h.steps, HarmonieStep{Index: index, From: at.Add(-h.interval), To: at})
	}
	return nil
}

// readStatement reads the file's own words. An attribute that has to be there and
// is not, or is there in a type that cannot be read, is a refusal: a contract that
// records an empty string for a fact the file did not state reads exactly like a
// fact.
func (h *Harmonie) readStatement(index *objectIndex) error {
	for _, ask := range []struct {
		into  *string
		where string
		name  string
	}{
		{&h.statement.Institution, "", "institution"},
		{&h.statement.Source, "", "source"},
		{&h.statement.ModelVersion, "", "model_version"},
		{&h.statement.Title, "", "title"},
		{&h.statement.Conventions, "", "conventions"},
		{&h.statement.ForecastRun, "", "forecast_run"},
		{&h.statement.TimeFormat, "", "time_fmt"},
		{&h.statement.Software, "", "_NCProperties"},
		{&h.statement.ShortName, LongerRangeVariable, "short_name"},
		{&h.statement.StandardName, LongerRangeVariable, "standard_name"},
		{&h.statement.LongName, LongerRangeVariable, "long_name"},
		{&h.statement.Units, LongerRangeVariable, "units"},
		{&h.statement.TimeWindow, LongerRangeVariable, "time_window"},
		{&h.statement.Level, LongerRangeVariable, "level_dimension_name"},
		{&h.statement.GridMapping, LongerRangeVariable, "grid_mapping"},
		{&h.statement.ValidTimeUnits, longerRangeValidTimeAxis, "units"},
		{&h.statement.ReferenceTimeUnits, longerRangeReferenceTimeAxis, "units"},
	} {
		value, err := readText(index, ask.where, ask.name)
		if err != nil {
			return err
		}
		*ask.into = value
	}
	// model_version is the one string that cannot be blank, because it is the only
	// place the model cycle is written down (ADR 0005: what a snapshot redistributes
	// has to be attributable, and "the most recent cycle" is not a version).
	if strings.TrimSpace(h.statement.ModelVersion) == "" {
		return fmt.Errorf("knmi: %s states a blank model_version, so nothing records which model cycle %s came from",
			h.name, LongerRangeVariable)
	}
	// The depth unit is checked rather than carried, because the one conversion
	// this product's numbers undergo — a depth divided by the hour it fell in to an
	// interval-average rate — is only that conversion for a depth stated in
	// millimetres. `kg m-2` would be numerically identical and still a different
	// claim, and `m` would be a thousandfold error that no cell would look wrong in;
	// so the reader accepts the one form its verification covered and refuses the
	// rest, the same rule the time axes are read under (DESIGN.md 4.2 step 5).
	if h.statement.Units != longerRangeDepthUnit {
		return fmt.Errorf("knmi: %s states units %q, not the millimetres this product's accumulation is verified in, so its values cannot be turned into a rate here",
			LongerRangeVariable, h.statement.Units)
	}
	// A `bounds` attribute is recorded rather than obeyed: the width of a step comes
	// from time_window, since neither time quantity in this product has a bounds
	// variable, and a reader that found one and used it would be reading an interval
	// the file never stated.
	if bounds, err := readText(index, LongerRangeVariable, "bounds"); err == nil {
		h.statement.Bounds = bounds
	}
	return nil
}

// readGrid reads the geometry the file states: two regular lat-lon axes and the
// spherical Earth its grid mapping names them on.
func (h *Harmonie) readGrid(index *objectIndex) error {
	shape, err := h.field.Shape()
	if err != nil {
		return fmt.Errorf("knmi: read the shape of %s: %w", LongerRangeVariable, err)
	}
	if err := harmonieShape(h.name, shape); err != nil {
		return err
	}
	h.shape = [4]int{int(shape[0]), int(shape[1]), int(shape[2]), int(shape[3])}

	for _, ask := range []struct {
		into      *string
		step      *float64
		axis      *[]float64
		name      string
		claim     string
		wantUnits string
	}{
		{&h.statement.LatitudeUnits, &h.latStep, &h.lats, "latitude", "latitude", "degrees_north"},
		{&h.statement.LongitudeUnits, &h.lonStep, &h.lons, "longitude", "longitude", "degrees_east"},
	} {
		if err := harmonieAxis(index, h.name, ask.name, ask.claim, ask.wantUnits, ask.into, ask.step, ask.axis); err != nil {
			return err
		}
	}
	// The shape and the axes have to describe one grid. On a square grid a field
	// whose rows were attached to longitude keeps every length intact and every
	// number wrong, which is why the wiring is checked separately in `readOrder`.
	if h.shape[2] != len(h.lats) || h.shape[3] != len(h.lons) {
		return fmt.Errorf("knmi: %s is %d by %d cells, but its coordinate axes hold %d and %d values",
			h.name, h.shape[2], h.shape[3], len(h.lats), len(h.lons))
	}

	mapping := h.statement.GridMapping
	if _, ok := index.objects[mapping]; !ok {
		return fmt.Errorf("knmi: %s names the grid mapping %s, which the file does not hold", h.name, mapping)
	}
	if h.statement.GridMappingName, err = readText(index, mapping, "grid_mapping_name"); err != nil {
		return err
	}
	if h.statement.GridMappingName != longerRangeGridMappingName {
		return fmt.Errorf("knmi: %s maps its grid as %q, and this reader reads a %s grid",
			h.name, h.statement.GridMappingName, longerRangeGridMappingName)
	}
	if h.statement.Proj4Params, err = readText(index, mapping, "proj4_params"); err != nil {
		return err
	}
	radius, err := checkHarmonieProjection(h.name, h.statement.Proj4Params)
	if err != nil {
		return err
	}
	h.radius = radius
	return nil
}

// harmonieAxis reads one coordinate axis of this product: a dimension scale
// carrying a coordinate variable of the CF standard name named, in degrees,
// strictly increasing and regularly spaced. The product writes no `coordinates`
// attribute on the variable, so the axis is found by name and then checked against
// the standard name it claims; a file wired differently fails here rather than
// getting its grid silently relocated.
func harmonieAxis(index *objectIndex, file, name, claim, wantUnits string, units *string, step *float64, axis *[]float64) error {
	dataset, ok := harmonieDataset(index, name)
	if !ok {
		return fmt.Errorf("knmi: %s has no coordinate variable %s, so its grid cannot be located", file, name)
	}
	standard, err := readText(index, name, "standard_name")
	if err != nil {
		return err
	}
	if standard != claim {
		return fmt.Errorf("knmi: %s names %s as its coordinate, which claims the standard name %s, not %s",
			file, name, standard, claim)
	}
	text, err := readText(index, name, "units")
	if err != nil {
		return err
	}
	if text != wantUnits {
		return fmt.Errorf("knmi: the coordinate %s states units %q, and this product's %s axis states %q",
			name, text, claim, wantUnits)
	}
	values, err := dataset.Read()
	if err != nil {
		return fmt.Errorf("knmi: read the coordinate %s: %w", name, err)
	}
	if len(values) < 2 {
		return fmt.Errorf("knmi: the coordinate %s holds %d values, too few to measure a spacing from", name, len(values))
	}
	// The step is the quotient of the whole axis, not its first increment, and the
	// check below is bounded by that quotient: see axisIrregularity.
	*step = (values[len(values)-1] - values[0]) / float64(len(values)-1)
	if *step <= 0 {
		return fmt.Errorf("knmi: the coordinate %s does not increase: it runs from %g to %g",
			name, values[0], values[len(values)-1])
	}
	for position := 1; position < len(values); position++ {
		increment := values[position] - values[position-1]
		if increment <= 0 {
			return fmt.Errorf("knmi: the coordinate %s is not strictly increasing: it steps from %g to %g",
				name, values[position-1], values[position])
		}
		// The bound is absolute in degrees, not relative to the step: see
		// axisIrregularity for what it separates.
		if math.Abs(increment-*step) > axisIrregularity {
			return fmt.Errorf("knmi: the coordinate %s is not the regular lattice this product is: its step is %g degrees but it steps by %g at value %d, apart by %g degrees",
				name, *step, increment, position, math.Abs(increment-*step))
		}
	}
	*units, *axis = text, values
	return nil
}

// readLevel checks the axis the parameter's values sit on. The product states one
// level, at the ground, and names it; a file that stored the same field at several
// levels, or at a level that is not the ground, would have its first slice read as
// the whole answer.
func (h *Harmonie) readLevel(index *objectIndex) error {
	name := h.statement.Level
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("knmi: %s states no level_dimension_name, so the axis its %d level values sit on is unknown",
			h.name, h.shape[1])
	}
	dataset, ok := harmonieDataset(index, name)
	if !ok {
		return fmt.Errorf("knmi: %s puts its levels in %s, which the file does not hold", h.name, name)
	}
	shape, err := dataset.Shape()
	if err != nil {
		return fmt.Errorf("knmi: read the shape of the level axis %s: %w", name, err)
	}
	if len(shape) != 1 || int(shape[0]) != h.shape[1] {
		return fmt.Errorf("knmi: %s has %d levels but its level axis %s holds %v", h.name, h.shape[1], name, shape)
	}
	h.statement.LevelStandardName, err = readText(index, name, "standard_name")
	if err != nil {
		return err
	}
	if h.statement.LevelStandardName != longerRangeLevelStandard {
		return fmt.Errorf("knmi: %s stores its values at %q, and this reader reads precipitation at %s",
			h.name, h.statement.LevelStandardName, longerRangeLevelStandard)
	}
	return nil
}

// readOrder states which axis each dimension of the shape is, from the
// `_Netcdf4Dimid` the file writes on each axis, and refuses a field wired any other
// way round than this reader indexes it. What it cannot see is spelled out on
// `DimensionOrder`: the ids say the order of the dimensions, and only the field's
// own references — undecodable with this HDF5 reader — say the variables.
func (h *Harmonie) readOrder(index *objectIndex) error {
	want := []string{longerRangeValidTimeAxis, h.statement.Level, "latitude", "longitude"}
	type axis struct {
		identifier int
		name       string
	}
	var axes []axis
	for _, name := range want {
		number, err := readInt(index, name, "_Netcdf4Dimid")
		if err != nil {
			return fmt.Errorf("knmi: %s: no dimension id could be read, so its place in the shape of %s cannot be read from the file: %w",
				name, h.name, err)
		}
		axes = append(axes, axis{identifier: number, name: name})
	}
	sort.Slice(axes, func(i, j int) bool { return axes[i].identifier < axes[j].identifier })
	for position, one := range axes {
		if one.identifier != position {
			return fmt.Errorf("knmi: %s numbers its dimensions from %d, which this reader cannot line up with a shape",
				h.name, axes[0].identifier)
		}
	}
	h.order = make([]string, 0, len(axes))
	for _, one := range axes {
		h.order = append(h.order, one.name)
	}
	for position, name := range want {
		if h.order[position] != name {
			return fmt.Errorf("knmi: %s attaches dimension %d to %s, while this reader reads its shape as %s at that place",
				h.name, position, h.order[position], name)
		}
	}
	return nil
}

// readTimes resolves the two time quantities and checks that the sixty labels tile
// the horizon from the run.
func (h *Harmonie) readTimes(index *objectIndex) error {
	h.statement.ValidTimeAxis = longerRangeValidTimeAxis
	h.statement.ReferenceTimeAxis = longerRangeReferenceTimeAxis

	epoch, err := harmonieEpoch(index, longerRangeReferenceTimeAxis)
	if err != nil {
		return fmt.Errorf("knmi: the reference time of %s: %w", h.name, err)
	}
	// The calendar is stated as the one the file is read under, which is the only one
	// `harmonieEpoch` accepts: a file that names no calendar is read as proleptic
	// Gregorian, and the Python reference this repository's probe compares against
	// records that default rather than a blank, so leaving it blank here would be
	// reported as a disagreement about a fact that was never in question.
	if calendar, err := readText(index, longerRangeValidTimeAxis, "calendar"); err == nil {
		h.statement.Calendar = calendar
	} else {
		h.statement.Calendar = cfCalendar
	}
	if _, err := harmonieEpoch(index, longerRangeValidTimeAxis); err != nil {
		return fmt.Errorf("knmi: the valid time of %s: %w", h.name, err)
	}
	for _, claim := range []struct{ variable, standard string }{
		{longerRangeValidTimeAxis, longerRangeValidTimeAxis},
		{longerRangeReferenceTimeAxis, longerRangeReferenceTimeAxis},
	} {
		got, err := readText(index, claim.variable, "standard_name")
		if err != nil {
			return err
		}
		if got != claim.standard {
			return fmt.Errorf("knmi: %s names %s for its %s, which claims the standard name %s",
				h.name, claim.variable, claim.standard, got)
		}
	}

	reference, err := harmonieNumbers(index, longerRangeReferenceTimeAxis)
	if err != nil {
		return err
	}
	if len(reference) != 1 {
		return fmt.Errorf("knmi: %s names %s as its reference time, which holds %d values, not one",
			h.name, longerRangeReferenceTimeAxis, len(reference))
	}
	h.reference = epoch.Add(time.Duration(reference[0] * float64(time.Second)))

	labels, err := harmonieNumbers(index, longerRangeValidTimeAxis)
	if err != nil {
		return err
	}
	if len(labels) != h.shape[0] {
		return fmt.Errorf("knmi: %s has %d steps but its valid-time axis holds %d values",
			h.name, h.shape[0], len(labels))
	}
	if len(labels) != harmonieSteps {
		return fmt.Errorf("knmi: %s labels %d steps, and %s publishes exactly %d",
			h.name, len(labels), LongerRangeDataset, harmonieSteps)
	}
	previous := time.Duration(-1)
	for position, value := range labels {
		at := epoch.Add(time.Duration(value * float64(time.Second)))
		lead := at.Sub(h.reference)
		if previous >= 0 && lead <= previous {
			return fmt.Errorf("knmi: step %d of %s is valid %s after the reference time, no later than the step before it",
				position, h.name, lead)
		}
		// The labels have to tile the horizon, not merely increase: an accumulation
		// whose labels step by half an hour would describe every hour twice, and one
		// that steps by two hours would leave hours nobody covers.
		if lead != time.Duration(position+1)*h.interval {
			return fmt.Errorf("knmi: step %d of %s is valid %s after the reference time, which does not tile %d steps of %s from it",
				position, h.name, lead, harmonieSteps, h.interval)
		}
		previous = lead
		h.validTimes = append(h.validTimes, at)
	}
	return h.checkRun()
}

// checkRun cross-checks the reference time against the run the file states as text
// and the run its name carries. The scalar is the measurement; the other two are
// claims about which file this is, and a claim that contradicts it is a wrong file
// rather than a curiosity.
func (h *Harmonie) checkRun() error {
	if h.statement.TimeFormat != longerRangeTimeFormat {
		return fmt.Errorf("knmi: %s states the time format %q, which this reader cannot use to check the run against %s",
			h.name, h.statement.TimeFormat, longerRangeReferenceTimeAxis)
	}
	stated, err := time.Parse(longerRangeRunLayout, h.statement.ForecastRun)
	if err != nil {
		return fmt.Errorf("knmi: %s states the forecast run %q, which is not a run in the format %s it declares: %w",
			h.name, h.statement.ForecastRun, longerRangeTimeFormat, err)
	}
	if !stated.UTC().Equal(h.reference.Truncate(time.Hour)) {
		return fmt.Errorf("knmi: %s was made at %s but states the forecast run %s, so the file and its own reference time disagree",
			h.name, h.reference.UTC().Format(time.RFC3339), h.statement.ForecastRun)
	}
	token := harmonieRunInName.FindString(h.name)
	if token == "" {
		// A name that says nothing about the run contradicts nothing. The cache stores
		// files under the name the listing gave them, so this is the ordinary case for
		// a renamed or repacked file, and guessing a run from a name that does not
		// carry one is not what a cross-check is for.
		return nil
	}
	named, err := time.Parse("20060102T15", token)
	if err != nil {
		return fmt.Errorf("knmi: %s names the run %s, which is not a run this reader can read", h.name, token)
	}
	if !named.UTC().Equal(h.reference.Truncate(time.Hour)) {
		return fmt.Errorf("knmi: %s is named for the run %s but its %s says %s, so this is the wrong file for that run",
			h.name, token, longerRangeReferenceTimeAxis, h.reference.UTC().Format(time.RFC3339))
	}
	return nil
}

// harmonieDataset finds one object of the file by name, which is how this reader
// addresses everything: a NetCDF-4 file is a flat set of variables and one group of
// globals, and nothing here is reached by a path it had to guess.
func harmonieDataset(index *objectIndex, name string) (*hdf5.Dataset, bool) {
	object, ok := index.objects[name]
	if !ok {
		return nil, false
	}
	dataset, is := object.(*hdf5.Dataset)
	return dataset, is
}

// harmonieField picks the parameter to read. A file of this product holds exactly
// one four-dimensional float32 field — the parameter named — so a file that holds
// none or several is a different product or a broken file, and choosing between
// several by map order would make the answer depend on a coin toss.
func harmonieField(index *objectIndex, name string) (*hdf5.Dataset, error) {
	dataset, ok := harmonieDataset(index, LongerRangeVariable)
	if ok {
		info, err := dataset.Datatype()
		if err != nil {
			return nil, fmt.Errorf("knmi: read the type of %s: %w", LongerRangeVariable, err)
		}
		if info.Class != hdf5.ClassFloat || info.Size != 4 {
			return nil, fmt.Errorf("knmi: %s holds %s as a %s of %d bytes, and this product stores it as a 4-byte float",
				name, LongerRangeVariable, info.Class, info.Size)
		}
		return dataset, nil
	}
	var others []string
	for path := range index.objects {
		dataset, ok := harmonieDataset(index, path)
		if !ok {
			continue
		}
		info, err := dataset.Datatype()
		if err != nil {
			continue
		}
		shape, err := dataset.Shape()
		if err != nil || len(shape) != 4 || info.Class != hdf5.ClassFloat || info.Size != 4 {
			continue
		}
		others = append(others, path)
	}
	slices.Sort(others)
	return nil, fmt.Errorf("knmi: %s holds no four-dimensional float32 variable %s; it holds %s",
		name, LongerRangeVariable, strings.Join(others, ", "))
}

// harmonieShape refuses dimensions that cannot mean this product: one level, sixty
// steps, and a grid whose dimensions could be an allocation.
func harmonieShape(name string, shape []uint64) error {
	if len(shape) != 4 {
		return fmt.Errorf("knmi: %s has %d dimensions, and this product's parameter has four", name, len(shape))
	}
	for _, side := range shape {
		if side == 0 || side > maxHarmonieSpan {
			return fmt.Errorf("knmi: %s declares dimensions %v, which this reader cannot map", name, shape)
		}
	}
	if shape[1] != 1 {
		return fmt.Errorf("knmi: %s holds %d levels, and this reader reads the parameter at the ground only", name, shape[1])
	}
	if shape[2] < 2 || shape[3] < 2 {
		return fmt.Errorf("knmi: %s is %d by %d cells, too small a grid to measure a spacing from", name, shape[2], shape[3])
	}
	if int64(shape[2])*int64(shape[3]) > maxHarmonieCells {
		return fmt.Errorf("knmi: %s is %d by %d cells, far beyond the %s grid; refusing to decode it",
			name, shape[2], shape[3], LongerRangeDataset)
	}
	if shape[0] != harmonieSteps {
		return fmt.Errorf("knmi: %s holds %d steps, and %s publishes exactly %d",
			name, shape[0], LongerRangeDataset, harmonieSteps)
	}
	return nil
}

// harmonieFillValue reads the value the file says means "no data", and refuses a
// number: mapping a value that could also be a measurement onto "missing" is a
// product decision no file of this product has ever needed.
func harmonieFillValue(index *objectIndex, variable string) (float64, error) {
	dataset, ok := harmonieDataset(index, variable)
	if !ok {
		return 0, fmt.Errorf("knmi: %s is not a dataset, so it declares no fill value", variable)
	}
	names, err := dataset.ListAttributes()
	if err != nil {
		return 0, fmt.Errorf("knmi: list the attributes of %s: %w", variable, err)
	}
	// A file that declares no fill value declares nothing against the rule `Samples`
	// applies: the measured files state NaN and never write it.
	if !slices.Contains(names, "_FillValue") {
		return math.NaN(), nil
	}
	held, err := dataset.ReadAttribute("_FillValue")
	if err != nil {
		return 0, fmt.Errorf("knmi: read the fill value of %s: %w", variable, err)
	}
	number, ok := attributeFloat(held)
	if !ok {
		return 0, fmt.Errorf("knmi: %s declares a fill value this reader cannot read: %T", variable, held)
	}
	if !math.IsNaN(number) {
		return 0, fmt.Errorf("knmi: %s declares the numeric fill value %v, and only the NaN convention has been verified for this product",
			variable, number)
	}
	return math.NaN(), nil
}

// harmonieInterval states how long one step is, from the variable's own
// time_window. The product's sixty hourly labels are what make the run's coverage,
// so the window has to be the hour they are one hour apart by: `01h` parses to it,
// `02h` would reach twice the horizon while leaving the labels where they are, and
// anything without a unit says nothing about which unit was meant.
func harmonieInterval(text string) (time.Duration, error) {
	if strings.TrimSpace(text) == "" {
		return 0, fmt.Errorf("knmi: %s states no time_window, so the length of a step is unknown", LongerRangeVariable)
	}
	trimmed := strings.ToLower(strings.TrimSpace(text))
	if !strings.HasSuffix(trimmed, "h") {
		return 0, fmt.Errorf("knmi: %s states the time_window %q with no unit, so whether it counts hours, "+
			"minutes or something else cannot be read from the file", LongerRangeVariable, text)
	}
	hours, err := strconv.Atoi(strings.TrimSuffix(trimmed, "h"))
	if err != nil {
		return 0, fmt.Errorf("knmi: %s states the time_window %q, which is not the %q form this product uses for an interval",
			LongerRangeVariable, text, "01h")
	}
	if hours != 1 {
		return 0, fmt.Errorf("knmi: %s states the time_window %q, which is not the one hour its sixty steps tile into a horizon",
			LongerRangeVariable, text)
	}
	return time.Hour, nil
}

// harmonieEpoch parses the one CF time-unit form this reader accepts and refuses a
// calendar it has not verified.
func harmonieEpoch(index *objectIndex, variable string) (time.Time, error) {
	units, err := readText(index, variable, "units")
	if err != nil {
		return time.Time{}, err
	}
	if !strings.HasPrefix(units, cfUnitSeconds) {
		return time.Time{}, fmt.Errorf("%s states units %q, which are not %q, the only time form verified for this product",
			variable, units, cfUnitSeconds+cfEpochExample)
	}
	epoch, err := time.Parse(time.RFC3339, strings.TrimPrefix(units, cfUnitSeconds))
	if err != nil {
		return time.Time{}, fmt.Errorf("%s states units %q, which name an epoch this reader cannot parse: %w",
			variable, units, err)
	}
	unix, err := time.Parse(time.RFC3339, cfEpochExample)
	if err != nil {
		return time.Time{}, err
	}
	if !epoch.Equal(unix) {
		return time.Time{}, fmt.Errorf("%s states units %q, an epoch other than the Unix epoch, so every timestamp in the file would shift",
			variable, units)
	}
	if calendar, err := readText(index, variable, "calendar"); err == nil && calendar != cfCalendar {
		return time.Time{}, fmt.Errorf("%s states the calendar %q, which this reader has not verified", variable, calendar)
	}
	return epoch, nil
}

// harmonieNumbers reads a time variable as seconds since the epoch.
func harmonieNumbers(index *objectIndex, name string) ([]float64, error) {
	dataset, ok := harmonieDataset(index, name)
	if !ok {
		return nil, fmt.Errorf("knmi: the file does not hold %s, which %s is read by", name, LongerRangeVariable)
	}
	values, err := dataset.Read()
	if err != nil {
		return nil, fmt.Errorf("knmi: read %s: %w", name, err)
	}
	return values, nil
}

// checkHarmonieProjection reads the one grid mapping this product can be read
// against: a sphere of the radius its files name, plain latitude-longitude, placed by
// the coordinates of its own axes. The reading is `internal/geo`'s, the same parser a
// payload's grid is read with, so the file's own declaration and the payload derived
// from it cannot be judged by two different rules — and an ellipsoid that happens to
// state the right equatorial radius is refused here rather than rewritten into the
// sphere this reader claims to have verified.
//
// An offset in that text would move the country without moving any number the reader
// can see, so the degrees would still look right and every place they resolved to
// would not be. The product names no offset at all, which is why naming one is a
// different product rather than this one shifted; docs/protocol.md states the same
// rule to whoever reads a payload, so the reader and the wire agree.
func checkHarmonieProjection(name, proj4 string) (float64, error) {
	radius, err := geo.SphereRadiusInMetres(proj4)
	if err != nil {
		return 0, fmt.Errorf("knmi: %s states the grid mapping %q: %w", name, proj4, err)
	}
	if radius != harmonieEarthRadius {
		return 0, fmt.Errorf("knmi: %s measures its degrees on a sphere of %.0f metres, and this product's files name the sphere of %.0f metres",
			name, radius, harmonieEarthRadius)
	}
	origin, err := geo.LongitudeOriginInDegrees(proj4)
	if err != nil {
		return 0, fmt.Errorf("knmi: %s states the grid mapping %q: %w", name, proj4, err)
	}
	if origin != 0 {
		return 0, fmt.Errorf("knmi: %s counts its longitudes from %v degrees rather than Greenwich, while a grid in degrees places its cells by the longitudes themselves",
			name, origin)
	}
	easting, northing, err := geo.FalseOffsetsInDegrees(proj4)
	if err != nil {
		return 0, fmt.Errorf("knmi: %s states the grid mapping %q: %w", name, proj4, err)
	}
	if easting != 0 || northing != 0 {
		return 0, fmt.Errorf("knmi: %s shifts its coordinates by %v degrees east and %v north, which moves every cell that far from where its axes place them",
			name, easting, northing)
	}
	return radius, nil
}

// harmonieEarthRadius is the sphere the product's own grid mapping names, read from
// the real files behind docs/feasibility/knmi-longer-range-forecast.md. It is pinned
// rather than bounded: the radius is what turns these degrees into metres, and a
// sphere inside a sane range that is not the one the file names would leave every
// later measurement quietly wrong.
const harmonieEarthRadius = 6371229.0

// attributeFloat reads a scalar attribute that holds a number, which is how a file
// writes a fill value or a radius rather than a measurement.
func attributeFloat(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case []float64:
		if len(typed) == 1 {
			return typed[0], true
		}
	case []float32:
		if len(typed) == 1 {
			return float64(typed[0]), true
		}
	case int64:
		return float64(typed), true
	case []int64:
		if len(typed) == 1 {
			return float64(typed[0]), true
		}
	}
	return 0, false
}
