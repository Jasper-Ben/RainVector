// SPDX-License-Identifier: MIT

package knmi

import (
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The HARMONIE fixture and the statement of what it was written to say. Neither is
// KNMI data: `testdata/knmi/harmonie/synthetic-20260405T06.nc` is written by h5py
// (tools/knmi_harmonie/synthetic.py), which shares no code with this reader, so
// agreement between the two is evidence rather than a restatement. See
// testdata/knmi/harmonie/PROVENANCE.md.
const (
	harmonieFixtureFile = "../../../testdata/knmi/harmonie/synthetic-20260405T06.nc"
	harmonieSidecarFile = "../../../testdata/knmi/harmonie/synthetic-20260405T06.json"
)

type harmonieStated struct {
	Synthetic     bool   `json:"synthetic"`
	ReferenceTime string `json:"referenceTime"`
	ForecastRun   string `json:"forecastRun"`
	TimeFormat    string `json:"timeFormat"`
	ModelVersion  string `json:"modelVersion"`
	Institution   string `json:"institution"`
	Source        string `json:"source"`
	Title         string `json:"title"`
	Conventions   string `json:"conventions"`
	Interval      string `json:"interval"`
	Steps         int    `json:"steps"`
	CellRule      string `json:"cellRule"`
	UnfilledCells []struct {
		Step, Row, Column int
	} `json:"unfilledCells"`
	NonFiniteCells []struct {
		Step, Row, Column int
	} `json:"nonFiniteCells"`
	ValidTimes []string             `json:"validTimes"`
	Values     [][][]*float64       `json:"values"`
	File       harmonieStatedFile   `json:"file"`
	Variants   []harmonieStatedFile `json:"variants"`
	Variable   struct {
		Name              string   `json:"name"`
		ShortName         string   `json:"shortName"`
		StandardName      string   `json:"standardName"`
		LongName          string   `json:"longName"`
		Units             string   `json:"units"`
		TimeWindow        string   `json:"timeWindow"`
		Level             string   `json:"levelDimension"`
		LevelStandardName string   `json:"levelStandardName"`
		DimensionOrder    []string `json:"dimensionOrder"`
	} `json:"variable"`
	Axes struct {
		ValidTime struct {
			Name     string `json:"name"`
			Units    string `json:"units"`
			Calendar string `json:"calendar"`
		} `json:"validTime"`
		ReferenceTime struct {
			Name string `json:"name"`
		} `json:"referenceTime"`
		Bounds *string `json:"bounds"`
	} `json:"axes"`
	Grid struct {
		Rows, Columns int
		Latitude      harmonieStatedAxis `json:"latitude"`
		Longitude     harmonieStatedAxis `json:"longitude"`
		GridMapping   struct {
			Name            string  `json:"name"`
			GridMappingName string  `json:"gridMappingName"`
			Proj4Params     string  `json:"proj4Params"`
			EarthRadius     float64 `json:"earthRadiusMetres"`
		} `json:"gridMapping"`
	} `json:"grid"`
}

type harmonieStatedFile struct {
	File   string `json:"file"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
	Defect string `json:"defect"`
	// Refusal is the sentence the sidecar says this file must provoke, as a pattern.
	// A reader that refused for some other reason would be caught naming something
	// else, which is the difference between a refusal and a failure.
	Refusal string `json:"refusal"`
}

type harmonieStatedAxis struct {
	Name   string    `json:"name"`
	Units  string    `json:"units"`
	Values []float64 `json:"values"`
	Step   float64   `json:"step"`
}

func readHarmonieSidecar(t *testing.T) *harmonieStated {
	t.Helper()
	raw, err := os.ReadFile(harmonieSidecarFile)
	if err != nil {
		t.Fatalf("read the fixture's sidecar: %v", err)
	}
	stated := &harmonieStated{}
	if err := json.Unmarshal(raw, stated); err != nil {
		t.Fatalf("parse the fixture's sidecar: %v", err)
	}
	// A fixture that quietly became a real file would be the worst thing that could
	// happen to this directory, so the sidecar's own claim is asserted before any of
	// its numbers are trusted.
	if !stated.Synthetic {
		t.Fatal("the sidecar no longer says the fixture is synthetic")
	}
	return stated
}

func harmonieBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return raw
}

func openHarmonieFixture(t *testing.T) (*Harmonie, *harmonieStated) {
	t.Helper()
	stated := readHarmonieSidecar(t)
	file, err := OpenHarmonie(filepath.Base(harmonieFixtureFile), harmonieBytes(t, harmonieFixtureFile))
	if err != nil {
		t.Fatalf("open the fixture: %v", err)
	}
	t.Cleanup(func() {
		if err := file.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return file, stated
}

// TestFixtureIsTheFileTheSidecarDescribes: every other test on this reader reads
// its expectations from the sidecar, so the bytes on disk have to be the bytes the
// sidecar was written from. A fixture edited by hand, or replaced by one this
// reader wrote, would otherwise still satisfy every assertion beside this one.
func TestFixtureIsTheFileTheSidecarDescribes(t *testing.T) {
	stated := readHarmonieSidecar(t)
	raw := harmonieBytes(t, harmonieFixtureFile)
	if int64(len(raw)) != stated.File.Bytes {
		t.Errorf("the fixture is %d bytes, which the sidecar says is %d", len(raw), stated.File.Bytes)
	}
	if digest := hex.EncodeToString(sum(raw)); digest != stated.File.SHA256 {
		t.Errorf("the fixture digests to %s, which the sidecar says is %s", digest, stated.File.SHA256)
	}
	for _, variant := range stated.Variants {
		broken := harmonieBytes(t, filepath.Join(filepath.Dir(harmonieFixtureFile), variant.File))
		if int64(len(broken)) != variant.Bytes || hex.EncodeToString(sum(broken)) != variant.SHA256 {
			t.Errorf("%s is not the file the sidecar describes", variant.File)
		}
	}
}

// TestHarmonieStatesTheFixtureSaysItDoes covers the identity of the product: what
// parameter this is, which run it came from, how long a step is, and how the file
// described itself while saying so. Each of these is a fact a snapshot has to
// carry, and every one of them came from a file this reader did not write.
func TestHarmonieStatesTheFixtureSaysItDoes(t *testing.T) {
	file, stated := openHarmonieFixture(t)

	if got := file.Source(); got.Name != filepath.Base(harmonieFixtureFile) || got.Bytes != stated.File.Bytes ||
		got.SHA256 != stated.File.SHA256 {
		t.Errorf("Source() = %+v, want the name, %d bytes and digest %s of the bytes handed over",
			got, stated.File.Bytes, stated.File.SHA256)
	}
	if got, want := file.Variable(), stated.Variable.Name; got != want {
		t.Errorf("Variable() = %q, want %q", got, want)
	}
	if got, want := file.ModelVersion(), stated.ModelVersion; got != want {
		t.Errorf("ModelVersion() = %q, want %q, the one place the model cycle is written down", got, want)
	}
	if got, want := file.ForecastRun(), stated.ForecastRun; got != want {
		t.Errorf("ForecastRun() = %q, want %q", got, want)
	}
	statedInterval, err := time.ParseDuration(stated.Interval)
	if err != nil {
		t.Fatalf("the sidecar states the interval %q in a form this test cannot read: %v", stated.Interval, err)
	}
	if got := file.Interval(); got != statedInterval {
		t.Errorf("Interval() = %s, want %s, from the variable's own time_window %q", got, statedInterval, stated.Variable.TimeWindow)
	}
	if got, want := file.GridMapping(), stated.Grid.GridMapping.Name; got != want {
		t.Errorf("GridMapping() = %q, want %q", got, want)
	}
	if got, want := file.DimensionOrder(), stated.Variable.DimensionOrder; !equalStrings(got, want) {
		t.Errorf("DimensionOrder() = %v, want %v, read from each axis's _Netcdf4Dimid", got, want)
	}
	if !math.IsNaN(file.FillValue()) {
		t.Errorf("FillValue() = %v, want NaN, the only fill convention this product was measured to declare", file.FillValue())
	}

	want, err := time.Parse(time.RFC3339, stated.ReferenceTime)
	if err != nil {
		t.Fatalf("the sidecar states a reference time this test cannot read: %v", err)
	}
	if got := file.ReferenceTime().UTC(); !got.Equal(want) {
		t.Errorf("ReferenceTime() = %s, want %s", got.Format(time.RFC3339), want.Format(time.RFC3339))
	}

	statement := file.Statement()
	for _, one := range []struct {
		what, got, want string
	}{
		{"institution", statement.Institution, stated.Institution},
		{"source", statement.Source, stated.Source},
		{"title", statement.Title, stated.Title},
		{"conventions", statement.Conventions, stated.Conventions},
		{"time_fmt", statement.TimeFormat, stated.TimeFormat},
		{"short_name", statement.ShortName, stated.Variable.ShortName},
		{"standard_name", statement.StandardName, stated.Variable.StandardName},
		{"long_name", statement.LongName, stated.Variable.LongName},
		{"units", statement.Units, stated.Variable.Units},
		{"time_window", statement.TimeWindow, stated.Variable.TimeWindow},
		{"level_dimension_name", statement.Level, stated.Variable.Level},
		{"the level's standard_name", statement.LevelStandardName, stated.Variable.LevelStandardName},
		{"latitude units", statement.LatitudeUnits, stated.Grid.Latitude.Units},
		{"longitude units", statement.LongitudeUnits, stated.Grid.Longitude.Units},
		{"grid_mapping_name", statement.GridMappingName, stated.Grid.GridMapping.GridMappingName},
		{"proj4_params", statement.Proj4Params, stated.Grid.GridMapping.Proj4Params},
		{"the valid-time axis", statement.ValidTimeAxis, stated.Axes.ValidTime.Name},
		{"the reference-time axis", statement.ReferenceTimeAxis, stated.Axes.ReferenceTime.Name},
		{"calendar", statement.Calendar, stated.Axes.ValidTime.Calendar},
	} {
		if one.got != one.want {
			t.Errorf("the file %s as %q, which the fixture says is %q", one.what, one.got, one.want)
		}
	}
	// The file states the software that wrote it, which is the only provenance its
	// bytes carry; the fixture states h5py and states it is synthetic.
	if statement.Software == "" {
		t.Error("Statement().Software is empty, so the file's own provenance was dropped")
	}
	// Neither time quantity of this product has a bounds variable, so the reader
	// records none rather than inventing an interval from one.
	if statement.Bounds != "" || stated.Axes.Bounds != nil {
		t.Errorf("Statement().Bounds = %q with the fixture stating %v, and this product states no bounds variable",
			statement.Bounds, stated.Axes.Bounds)
	}
	if statement.TimeFormat != "%Y-%m-%dT%H" {
		t.Errorf("Statement().TimeFormat = %q, want the form a file name uses for the run", statement.TimeFormat)
	}
}

// TestHarmonieStepsCoverTheHoursTheyLabel pins the interval rule the feasibility
// record settled numerically against the run's own rate variable: a valid time is
// the *end* of the hour the water fell in, so sixty labels one hour apart tile
// [reference+1h, reference+60h) exactly, and the first step of a run is forecast.
func TestHarmonieStepsCoverTheHoursTheyLabel(t *testing.T) {
	file, stated := openHarmonieFixture(t)

	if len(stated.ValidTimes) != harmonieSteps || stated.Steps != harmonieSteps {
		t.Fatalf("the fixture states %d steps, and this product publishes exactly %d",
			stated.Steps, harmonieSteps)
	}
	reference, err := time.Parse(time.RFC3339, stated.ReferenceTime)
	if err != nil {
		t.Fatalf("parse the stated reference time: %v", err)
	}
	times, steps := file.ValidTimes(), file.Steps()
	if len(times) != harmonieSteps || len(steps) != harmonieSteps {
		t.Fatalf("the reader reports %d valid times and %d steps for a %d-step product",
			len(times), len(steps), harmonieSteps)
	}
	for position, at := range times {
		want := reference.Add(time.Duration(position+1) * time.Hour)
		if !at.UTC().Equal(want) {
			t.Fatalf("valid time %d is %s, want %s", position, at.UTC().Format(time.RFC3339), want.Format(time.RFC3339))
		}
		label, err := time.Parse(time.RFC3339, stated.ValidTimes[position])
		if err != nil {
			t.Fatalf("parse the stated valid time %d: %v", position, err)
		}
		if !label.Equal(at) {
			t.Errorf("valid time %d is %s, which the fixture says is %s",
				position, at.Format(time.RFC3339), label.Format(time.RFC3339))
		}
		step := steps[position]
		if step.Index != position {
			t.Errorf("step %d reports Index %d, and Samples takes the position", position, step.Index)
		}
		if !step.To.Equal(at) || !step.From.Equal(at.Add(-time.Hour)) {
			t.Errorf("step %d covers [%s, %s), want [%s, %s)", position,
				step.From.UTC().Format(time.RFC3339), step.To.UTC().Format(time.RFC3339),
				at.Add(-time.Hour).UTC().Format(time.RFC3339), at.UTC().Format(time.RFC3339))
		}
		if first := steps[0]; !first.From.Equal(reference) {
			t.Errorf("the first step covers from %s, want the reference time %s: the first step of a run is forecast, not analysis",
				first.From.UTC().Format(time.RFC3339), reference.UTC().Format(time.RFC3339))
		}
	}
}

// TestHarmonieGridIsTheLatticeTheAxesState checks the geometry as the axes, not a
// bounding rectangle, describe it: complete vectors, cell centres, row 0
// southernmost, longitude increasing, and a step the whole axis agrees on.
func TestHarmonieGridIsTheLatticeTheAxesState(t *testing.T) {
	file, stated := openHarmonieFixture(t)

	if got, want := file.Rows(), stated.Grid.Rows; got != want {
		t.Errorf("Rows() = %d, want %d", got, want)
	}
	if got, want := file.Columns(), stated.Grid.Columns; got != want {
		t.Errorf("Columns() = %d, want %d", got, want)
	}
	// Degrees become metres only on the sphere the file names, which is not the
	// catalogue's Earth, so the number a consumer measures on has to be the file's.
	if got, want := file.EarthRadiusMetres(), stated.Grid.GridMapping.EarthRadius; got != want {
		t.Errorf("EarthRadiusMetres() = %g, which the fixture says is %g", got, want)
	}
	for _, one := range []struct {
		what   string
		got    []float64
		stated harmonieStatedAxis
		step   float64
	}{
		{"latitude", file.Lats(), stated.Grid.Latitude, file.LatStep()},
		{"longitude", file.Lons(), stated.Grid.Longitude, file.LonStep()},
	} {
		if len(one.got) != len(one.stated.Values) {
			t.Fatalf("%s vector holds %d values, want %d", one.what, len(one.got), len(one.stated.Values))
		}
		for position, value := range one.got {
			if value != one.stated.Values[position] {
				t.Errorf("%s %d is %g, which the fixture says is %g", one.what, position, value, one.stated.Values[position])
			}
			if position > 0 && value <= one.got[position-1] {
				t.Fatalf("%s does not increase at %d: %g after %g", one.what, position, value, one.got[position-1])
			}
		}
		// The step is the quotient of the whole axis, which is the number a snapshot
		// states beside one corner, so it has to be the number the axis was checked
		// against rather than one increment of it.
		if one.step != one.stated.Step {
			t.Errorf("%s step is %g, which the fixture says is %g", one.what, one.step, one.stated.Step)
		}
		if want := (one.got[len(one.got)-1] - one.got[0]) / float64(len(one.got)-1); one.step != want {
			t.Errorf("%s step is %g, want the quotient of the axis, %g", one.what, one.step, want)
		}
	}
	if file.Lats()[0] >= file.Lats()[file.Rows()-1] {
		t.Error("row 0 is not the southernmost row")
	}

	// The vectors handed out are copies: a caller that trims or sorts one of them
	// must not move the grid out from under a step read afterwards.
	lats := file.Lats()
	lats[0] = -90
	if file.Lats()[0] == -90 {
		t.Error("Lats() handed out the vector the reader checks its grid against")
	}
}

// TestHarmonieSamplesHoldWhatTheFixtureStored is the field itself: every cell of
// every step, against the number h5py wrote into the file. The rule generating them
// has no symmetry between steps, rows and columns, so a reading that transposed or
// mis-stepped an axis could not summarize itself into agreement.
func TestHarmonieSamplesHoldWhatTheFixtureStored(t *testing.T) {
	file, stated := openHarmonieFixture(t)

	if len(stated.Values) != harmonieSteps {
		t.Fatalf("the sidecar states %d steps of values", len(stated.Values))
	}
	for step, want := range stated.Values {
		got, err := file.Samples(step)
		if err != nil {
			t.Fatalf("read step %d: %v", step, err)
		}
		if len(got) != file.Rows()*file.Columns() {
			t.Fatalf("step %d came back with %d cells, want %d", step, len(got), file.Rows()*file.Columns())
		}
		for row := range file.Rows() {
			for column := range file.Columns() {
				at := row*file.Columns() + column
				expected := want[row][column]
				if expected == nil {
					if !math.IsNaN(got[at]) {
						t.Errorf("step %d row %d column %d holds %v, want no value", step, row, column, got[at])
					}
					continue
				}
				if got[at] != *expected {
					t.Errorf("step %d row %d column %d holds %v mm, want %v mm", step, row, column, got[at], *expected)
				}
			}
		}
	}

	if _, err := file.Samples(harmonieSteps); err == nil {
		t.Error("reading past the last step was accepted")
	}
	if _, err := file.Samples(-1); err == nil {
		t.Error("reading before the first step was accepted")
	}
}

// TestHarmonieReportsACellWithNothingInItAsNothing covers the two ways a cell can
// hold nothing: the file left it as the declared fill value, or it stored a value
// that is not a number. Both have to arrive as no value, because a cell with no
// water in it and a cell with nothing in it are different answers, and +Inf is not
// a depth anybody can integrate over an hour.
func TestHarmonieReportsACellWithNothingInItAsNothing(t *testing.T) {
	file, stated := openHarmonieFixture(t)
	if len(stated.UnfilledCells) == 0 || len(stated.NonFiniteCells) == 0 {
		t.Fatal("the fixture no longer contains both an unfilled cell and a cell that is not a number")
	}
	// The corner of the first step is one of them, because a corner is where a
	// reader that had the axes the wrong way round would notice.
	if first := stated.UnfilledCells[0]; first.Step != 0 || first.Row != 0 || first.Column != 0 {
		t.Fatalf("the fixture leaves %v unfilled rather than the first cell of the first step", first)
	}
	for _, list := range [][]struct {
		Step, Row, Column int
	}{stated.UnfilledCells, stated.NonFiniteCells} {
		for _, cell := range list {
			values, err := file.Samples(cell.Step)
			if err != nil {
				t.Fatalf("read step %d: %v", cell.Step, err)
			}
			if got := values[cell.Row*file.Columns()+cell.Column]; !math.IsNaN(got) {
				t.Errorf("step %d row %d column %d holds %v, want no value", cell.Step, cell.Row, cell.Column, got)
			}
		}
	}
}

// TestSamplesReadOneStepAtATime enforces the memory rule by counting rather than by
// timing: opening decodes none of the field, and the largest single read is one
// step. The feasibility record measured 171 MiB for a whole-field read against
// 36 MiB step by step at the same speed, which is why a reader that could only
// decode the whole run at once would not be worth shipping.
func TestSamplesReadOneStepAtATime(t *testing.T) {
	file, stated := openHarmonieFixture(t)

	if file.reads != 0 || file.decoded != 0 {
		t.Fatalf("opening the file decoded %d values in %d reads, and describing a file must not decode it",
			file.decoded, file.reads)
	}
	cells := file.Rows() * file.Columns()
	for step := range file.Steps() {
		if _, err := file.Samples(step); err != nil {
			t.Fatalf("read step %d: %v", step, err)
		}
		if file.reads != step+1 {
			t.Fatalf("%d field reads after asking for %d steps", file.reads, step+1)
		}
		if file.widest != cells {
			t.Fatalf("the widest read so far was %d cells, which is %d steps of %d", file.widest, file.widest/cells, cells)
		}
	}
	if file.reads != harmonieSteps || file.decoded != harmonieSteps*cells {
		t.Fatalf("%d values in %d reads for a %d-step field of %d cells",
			file.decoded, file.reads, harmonieSteps, cells)
	}
	if int64(file.decoded)*8 > maxHarmonieReadBytes {
		t.Errorf("reading the whole run decodes %d bytes, past the bound of %d the handle works under",
			int64(file.decoded)*8, maxHarmonieReadBytes)
	}
	if stated.Grid.Rows*stated.Grid.Columns != cells {
		t.Fatalf("the fixture's grid is %d by %d, which the reader does not report", stated.Grid.Rows, stated.Grid.Columns)
	}
}

// TestHarmonieRefusesWhatItMustNotGuess is the half of the reader that the fixture's
// broken siblings exist for. Each file differs from the good one in exactly one
// stated way, and the sidecar states the sentence the reader owes in response: not
// merely that it stopped, but that it stopped for the reason that is true of the
// file in front of it.
func TestHarmonieRefusesWhatItMustNotGuess(t *testing.T) {
	stated := readHarmonieSidecar(t)
	if len(stated.Variants) == 0 {
		t.Fatal("the sidecar states no broken siblings")
	}
	for _, variant := range stated.Variants {
		pattern, err := regexp.Compile(variant.Refusal)
		if err != nil {
			t.Fatalf("the sidecar states the refusal %q for %s as a pattern this test cannot read: %v",
				variant.Refusal, variant.File, err)
		}
		raw := harmonieBytes(t, filepath.Join(filepath.Dir(harmonieFixtureFile), variant.File))
		file, err := OpenHarmonie(variant.File, raw)
		if err == nil {
			file.Close()
			t.Errorf("%s was accepted: %s", variant.File, variant.Defect)
			continue
		}
		if !pattern.MatchString(err.Error()) {
			t.Errorf("%s refused with %q, which does not say what the file did: %s (want /%s/)",
				variant.File, err, variant.Defect, variant.Refusal)
		}
		if file != nil {
			t.Errorf("%s was refused but returned a reader anyway", variant.File)
		}
	}
}

// A square grid does not expose swapped attachments through its shape.
func TestHarmonieChecksSquareGridDimensionReferences(t *testing.T) {
	for _, tc := range []struct {
		name, refusal string
	}{
		{"square", ""},
		{"square-length4", ""},
		{"square-swapped-links", "DIMENSION_LIST dimension 2 does not reference latitude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(filepath.Dir(harmonieFixtureFile), "synthetic-20260405T06-"+tc.name+".nc")
			file, err := OpenHarmonie(filepath.Base(path), harmonieBytes(t, path))
			if tc.refusal == "" {
				if err != nil {
					t.Fatalf("open square grid: %v", err)
				}
				file.Close()
				return
			}
			if err == nil {
				file.Close()
				t.Fatal("accepted a square grid with swapped dimension references")
			}
			if !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("refused for the wrong reason: %v", err)
			}
		})
	}
}

// TestOpenHarmonieBoundsWhatItIsGiven: a cache hands the reader bytes it fetched,
// and the bound on them has to be enforced by the reader rather than by whoever
// fetched them. A file of this product measured 10.9 MB, so one far past 32 MiB is
// a wrong URL rather than a forecast, and reading it is the thing being refused.
func TestOpenHarmonieBoundsWhatItIsGiven(t *testing.T) {
	// A real file of this product with padding past its own end: bytes that were
	// not a NetCDF-4 file at all would be refused by the format check rather than by
	// the bound, and the test would prove nothing about the bound.
	oversized := make([]byte, maxHarmonieBytes+1)
	copy(oversized, harmonieBytes(t, harmonieFixtureFile))
	if _, err := OpenHarmonie("too-big.nc", oversized); err == nil {
		t.Errorf("a file of %d bytes was decoded, past the bound of %d", maxHarmonieBytes+1, maxHarmonieBytes)
	} else if !strings.Contains(err.Error(), "bytes") {
		t.Errorf("a file past the bound was refused as %q, which does not name the bound", err)
	}
	// Bytes that are not a NetCDF-4 file at all fail as that, rather than as a file
	// missing one attribute.
	file, err := OpenHarmonie("not-netcdf.nc", []byte("not an HDF5 file, whatever its name says"))
	if err == nil {
		file.Close()
		t.Fatal("bytes that are not a NetCDF-4 file were accepted")
	}
	if !regexp.MustCompile(`not-netcdf\.nc.*NetCDF-4`).MatchString(err.Error()) {
		t.Errorf("refused with %q, which does not name the file or what it is", err)
	}
}

// TestHarmonieRefusesAFileNamedForAnotherRun: a cache that installed the wrong
// file for a run would notice nothing else — the file is a well-formed product with
// sixty hourly steps — and the answer it gave would be another hour's weather. The
// reference time is stated three times over, in the scalar the steps are counted
// from, in the `forecast_run` global, and in the run token a KNMI file name carries,
// and all three have to agree.
func TestHarmonieRefusesAFileNamedForAnotherRun(t *testing.T) {
	raw := harmonieBytes(t, harmonieFixtureFile)
	stated := readHarmonieSidecar(t)
	for _, name := range []string{
		"uwcw-ha-det-nl-2km_20260405T07_total-precipitation-accumulation-01h-gl.nc",
		"uwcw-ha-det-nl-2km_20260305T06_total-precipitation-accumulation-01h-gl.nc",
	} {
		file, err := OpenHarmonie(name, raw)
		if err == nil {
			file.Close()
			t.Errorf("%s was accepted, though its run is not the %s inside it", name, stated.ReferenceTime)
			continue
		}
		if !regexp.MustCompile(`wrong file for that run`).MatchString(err.Error()) {
			t.Errorf("%s refused with %q, which does not say the name and the contents disagree", name, err)
		}
	}
	// A name that carries no run says nothing, so it contradicts nothing: the cache
	// stores files under whatever name the listing gave them.
	file, err := OpenHarmonie("download-of-2026-04-05.nc", raw)
	if err != nil {
		t.Errorf("a name with no run token in it was refused: %v", err)
		return
	}
	file.Close()
}

func equalStrings(one, two []string) bool {
	if len(one) != len(two) {
		return false
	}
	for position := range one {
		if one[position] != two[position] {
			return false
		}
	}
	return true
}

// TestHarmonieReadsTheSphereTheFileNames: the degrees of this product's grid are
// placed on one sphere, named in the file's own grid mapping, and a reader that took
// any radius that looked planetary would measure every later metre with a sphere the
// product never used. The real files name 6371229 m
// (docs/feasibility/knmi-longer-range-forecast.md), so that is the number, not a
// range around it.
func TestHarmonieReadsTheSphereTheFileNames(t *testing.T) {
	for _, test := range []struct {
		proj4  string
		radius float64
		fails  string
	}{
		{proj4: "+proj=longlat +a=6371229.0 +e=0", radius: harmonieEarthRadius},
		{proj4: "+proj=longlat +a=6378137.0 +b=6356752.314", fails: "6378137"},
		{proj4: "+proj=longlat +a=6371000 +e=0", fails: "6371000"},
		{proj4: "+proj=longlat +a=6371229.0 +b=6356752.314 +e=0", fails: "an ellipsoid rather than a sphere"},
		{proj4: "+proj=longlat +e=0", fails: "+a"},
	} {
		radius, err := checkHarmonieProjection("test.nc", test.proj4)
		if test.fails != "" {
			switch {
			case err == nil:
				t.Errorf("%s was accepted as a radius of %g", test.proj4, radius)
			case !strings.Contains(err.Error(), test.fails):
				t.Errorf("%s refused with %q, want it to name %q", test.proj4, err, test.fails)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", test.proj4, err)
			continue
		}
		if radius != test.radius {
			t.Errorf("%s reads a radius of %g, want %g", test.proj4, radius, test.radius)
		}
	}
}

// TestHarmonieRefusesAGridPlacedSomewhereElse: this product's grid is placed by the
// coordinates of its own axes, so a false easting or northing in its grid mapping
// would move the Netherlands without moving any number the reader can see, and a
// longitude origin that is not the meridian would do the same east-west. The real
// file names no offset at all, which is why naming one is a different product rather
// than this one shifted.
func TestHarmonieRefusesAGridPlacedSomewhereElse(t *testing.T) {
	for _, proj4 := range []string{
		"+proj=merc +a=6371229.0",
		"+proj=longlat +a=6371229.0 +e=0 +x_0=500000",
		"+proj=longlat +a=6371229.0 +e=0 +y_0=1234",
		"+lon_0=3.5 +proj=longlat +a=6371229.0",
	} {
		if _, err := checkHarmonieProjection("test.nc", proj4); err == nil {
			t.Errorf("%s was accepted as placing the grid where the coordinates say", proj4)
		} else if !strings.Contains(err.Error(), "shifts its coordinates") &&
			!strings.Contains(err.Error(), "counts its longitudes") &&
			!strings.Contains(err.Error(), "not a latitude-longitude grid mapping") {
			t.Errorf("%s refused with %q, which does not say which offset moved the grid", proj4, err)
		}
	}
	// The one the product writes, and the same one with the meridian stated as zero,
	// both place the grid where its axes say.
	for _, proj4 := range []string{
		// The mapping the real files state, token for token
		// (testdata/knmi/harmonie/uwcw-ha-det-nl-2km_20261228T09_*.harmonie.json),
		// and the same sphere with the meridian named or both axes spelled.
		"+proj=longlat +a=6371229.0 +e=0 +no_defs",
		"+proj=longlat +a=6371229.0 +e=0",
		"+proj=longlat +a=6371229.0 +e=0 +lon_0=0",
		"+proj=longlat +a=6371229.0 +b=6371229.0 +e=0",
	} {
		if _, err := checkHarmonieProjection("test.nc", proj4); err != nil {
			t.Errorf("%s: %v", proj4, err)
		}
	}
}
