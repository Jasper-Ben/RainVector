// SPDX-License-Identifier: MIT

package snapshot

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"

	"strings"
	"testing"
	"time"

	core "github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
)

// The longer-range product's normalization is proven here against a fixture the
// repository wrote for itself: testdata/knmi/harmonie/synthetic-20260405T06.nc,
// whose sidecar states every number in it independently of any Go code
// (testdata/knmi/harmonie/PROVENANCE.md). It is synthetic, so nothing below may be
// read as a claim about KNMI's published values — the claim is that the same
// numbers that went into the file come out of a payload, including the hours and
// the cells the file left without a value. The real file's geometry and times are
// pinned separately, against the committed contract records.

// harmonieFixture is the synthetic run, opened as the product rather than as a
// bag of arrays.
func harmonieFixture(t *testing.T) (*knmi.Harmonie, *harmonieSidecar) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "knmi", "harmonie", "synthetic-20260405T06.nc"))
	if err != nil {
		t.Fatalf("read the synthetic fixture: %v", err)
	}
	file, err := knmi.OpenHarmonie("uwcw-ha-det-nl-2km_20260405T06_total-precipitation-accumulation-01h-gl.nc", raw)
	if err != nil {
		t.Fatalf("open the synthetic fixture: %v", err)
	}
	t.Cleanup(func() { file.Close() })
	return file, readHarmonieSidecar(t)
}

// harmonieSidecar is the part of the fixture's own record this test asks about.
type harmonieSidecar struct {
	ReferenceTime string `json:"referenceTime"`
	Steps         int    `json:"steps"`
	Interval      string `json:"interval"`
	CellRule      string `json:"cellRule"`
	Grid          struct {
		Rows     int `json:"rows"`
		Columns  int `json:"columns"`
		Latitude struct {
			Values []float64 `json:"values"`
			Step   float64   `json:"step"`
		} `json:"latitude"`
		Longitude struct {
			Values []float64 `json:"values"`
			Step   float64   `json:"step"`
		} `json:"longitude"`
		GridMapping struct {
			EarthRadiusMetres float64 `json:"earthRadiusMetres"`
			Proj4Params       string  `json:"proj4Params"`
		} `json:"gridMapping"`
	} `json:"grid"`
	// Values is the millimetres each cell accumulated in each hour, with null
	// wherever the file holds no value.
	Values [][][]*float64 `json:"values"`
	// Unfilled names the cells whose stored value is a null, and NonFinite the one
	// cell whose stored value is an infinity: two ways a cell says nothing, which a
	// payload must not turn into a zero.
	Unfilled  []harmonieCell `json:"unfilledCells"`
	NonFinite []harmonieCell `json:"nonFiniteCells"`
}

type harmonieCell struct {
	Step   int `json:"step"`
	Row    int `json:"row"`
	Column int `json:"column"`
}

func readHarmonieSidecar(t *testing.T) *harmonieSidecar {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "knmi", "harmonie", "synthetic-20260405T06.json"))
	if err != nil {
		t.Fatalf("read the fixture's record: %v", err)
	}
	sidecar := new(harmonieSidecar)
	if err := json.Unmarshal(raw, sidecar); err != nil {
		t.Fatalf("parse the fixture's record: %v", err)
	}
	return sidecar
}

// harmoniePublication is the listing record of the fixture's file, as retrieval
// would hand it over: published once and never touched since.
func harmoniePublication() knmi.FileRevision {
	at := time.Date(2026, 4, 5, 9, 32, 0, 0, time.UTC)
	return knmi.FileRevision{Size: 10849992, Created: at, LastModified: at}
}

// TestKNMIHarmonieRoundTripsEveryHourTheFileHolds is the normalization seam for the
// longer-range product: the depths in the file become interval-average rates on the
// file's own grid, with the hours and cells that hold no value left unknown.
func TestKNMIHarmonieRoundTripsEveryHourTheFileHolds(t *testing.T) {
	file, sidecar := harmonieFixture(t)
	forecast, err := KNMIHarmonie(file, harmoniePublication())
	if err != nil {
		t.Fatalf("describe the fixture as a snapshot: %v", err)
	}
	opened, err := Open(encodeModel(t, forecast))
	if err != nil {
		t.Fatalf("open the encoded fixture: %v", err)
	}
	reference := time.Date(2026, 4, 5, 6, 0, 0, 0, time.UTC)
	if got := opened.ReferenceTime(); !got.Equal(reference) {
		t.Errorf("reference time = %s, want %s", got.UTC(), reference.UTC())
	}
	if got := opened.Region(); got != RegionKNMILongerRange {
		t.Errorf("region = %+v, want %+v", got, RegionKNMILongerRange)
	}
	if steps := opened.Metadata().Steps; len(steps) != sidecar.Steps {
		t.Fatalf("the payload holds %d steps, the file holds %d", len(steps), sidecar.Steps)
	}
	if first := opened.Metadata().Steps[0]; !first.From.Equal(reference) || !first.To.Equal(reference.Add(time.Hour)) {
		t.Errorf("the first step covers %s..%s, want the first hour of the run", first.From.UTC(), first.To.UTC())
	}

	// The grid: the payload's cell centres are the file's axis values, which the
	// record states directly rather than as a corner and a step.
	placement := opened.Placement()
	rows, columns := placement.Extent()
	if rows != sidecar.Grid.Rows || columns != sidecar.Grid.Columns {
		t.Fatalf("the payload's grid is %d by %d, the file's is %d by %d",
			rows, columns, sidecar.Grid.Rows, sidecar.Grid.Columns)
	}
	for row, wantLat := range sidecar.Grid.Latitude.Values {
		for column, wantLon := range sidecar.Grid.Longitude.Values {
			lat, lon := placement.Centre(float64(row), float64(column))
			if math.Abs(lat-wantLat) > 1e-9 || math.Abs(lon-wantLon) > 1e-9 {
				t.Errorf("cell (%d, %d) centre is %g, %g, want %g, %g", row, column, lat, lon, wantLat, wantLon)
			}
		}
	}

	// The values. The fixture's cell is one hour deep, so its millimetres are the
	// millimetres per hour a payload states, and a cell that reads its own hour at
	// the hour's midpoint is the whole of what an answer will integrate.
	silent := map[harmonieCell]bool{}
	for _, cell := range append(append([]harmonieCell{}, sidecar.Unfilled...), sidecar.NonFinite...) {
		silent[cell] = true
	}
	for step, field := range sidecar.Values {
		at := reference.Add(time.Duration(step)*time.Hour + 30*time.Minute)
		for row := range field {
			for column := range field[row] {
				lat := sidecar.Grid.Latitude.Values[row]
				lon := sidecar.Grid.Longitude.Values[column]
				sample, err := opened.At(core.Coordinate{Latitude: lat, Longitude: lon}, at)
				if err != nil {
					t.Fatalf("sample step %d cell (%d, %d): %v", step, row, column, err)
				}
				if silent[harmonieCell{Step: step, Row: row, Column: column}] {
					if sample.Available {
						t.Errorf("step %d cell (%d, %d), which the file leaves without a value, read %v mm/h",
							step, row, column, sample.RateMMPerHour)
					}
					continue
				}
				want := sidecar.Values[step][row][column]
				if want == nil {
					t.Fatalf("the record states no value for step %d cell (%d, %d) and no reason", step, row, column)
				}
				if !sample.Available {
					t.Fatalf("step %d cell (%d, %d) read as unknown, want %v mm/h", step, row, column, *want)
				}
				if math.Abs(sample.RateMMPerHour-*want) > 1e-9 {
					t.Errorf("step %d cell (%d, %d) = %v mm/h, want %v", step, row, column, sample.RateMMPerHour, *want)
				}
			}
		}
	}

	// The mask: the rectangle is the mask, so a payload for this product carries no
	// companion file and every cell is speakable-for.
	if err := longerRangeDomainAt(sidecar).Check(opened); err != nil {
		t.Errorf("the fixture's payload against this product's own rules: %v", err)
	}
	// That every cell of the rectangle is speakable-for was shown by the loop above:
	// the fixture holds hours of exactly zero millimetres, and a cell behind a mask
	// bit reads unknown however deep its samples are. A cell that reads unknown
	// here therefore does so because the file held no value, which is the
	// distinction the payload keeps between a mask hole and a missing sample.
}

// TestKNMIHarmonieCarriesTheFilesOwnStatement proves the provenance half of the
// ticket: an answer has to be able to say which model produced these numbers, and
// the catalogue never states it. The cycle travels in the payload's own words.
func TestKNMIHarmonieCarriesTheFilesOwnStatement(t *testing.T) {
	file, _ := harmonieFixture(t)
	forecast, err := KNMIHarmonie(file, harmoniePublication())
	if err != nil {
		t.Fatalf("describe the fixture as a snapshot: %v", err)
	}
	if forecast.Provenance.Provider != knmi.Provider || forecast.Provenance.License != knmi.License {
		t.Errorf("the credit line is %+v, want KNMI's own provider and licence statements", forecast.Provenance)
	}
	found := false
	for _, statement := range forecast.Provenance.Transformations {
		if strings.Contains(statement, file.ModelVersion()) {
			found = true
		}
	}
	if !found {
		t.Errorf("the model cycle %q appears nowhere in what the payload says it did: %q",
			file.ModelVersion(), forecast.Provenance.Transformations)
	}
	if len(forecast.Provenance.Sources) != 1 {
		t.Fatalf("the payload names %d sources; this product has one file", len(forecast.Provenance.Sources))
	}
	source := forecast.Provenance.Sources[0]
	if source.Role != RoleForecast || source.Dataset != knmi.LongerRangeDataset || source.DatasetVersion != knmi.LongerRangeVersion {
		t.Errorf("the source record is %+v, want the one forecast file of %s %s",
			source, knmi.LongerRangeDataset, knmi.LongerRangeVersion)
	}
	if source.SHA256 != file.Source().SHA256 || source.File != file.Source().Name {
		t.Errorf("the source record names %s (%s), want %s (%s)",
			source.File, source.SHA256, file.Source().Name, file.Source().SHA256)
	}
	if !source.Created.Equal(source.LastModified) {
		t.Errorf("the record dates its modification %s beside its publication %s, which is an overwrite nobody attested",
			source.LastModified.UTC(), source.Created.UTC())
	}
}

// TestKNMIHarmonieRefusesWhatItCannotState is the normalization's own refusals: a
// file whose hours are not the hours the payload would state, and a listing record
// that contradicts itself.
func TestKNMIHarmonieRefusesWhatItCannotState(t *testing.T) {
	file, _ := harmonieFixture(t)
	if _, err := KNMIHarmonie(file, knmi.FileRevision{
		Created: time.Date(2026, 4, 5, 9, 0, 0, 0, time.UTC),
		// A record that says the file was rewritten after it appeared, with no
		// bracket to say who checked, is the one record a payload may not
		// reproduce (issue #11).
		LastModified: time.Date(2026, 4, 5, 11, 0, 0, 0, time.UTC),
	}); err == nil {
		t.Error("a rewritten, unattested listing record was passed into a payload")
	} else if !strings.Contains(err.Error(), "modified") {
		t.Errorf("the refusal says something else: %v", err)
	}
}

// longerRangeDomainAt is this product's own rules, with the extent of a fixture
// that is a shrunk stand-in for the published grid. Everything the domain checks
// besides the corner and the cell count — the region, the placement words, the
// sixty hourly steps, the absence of a mask companion — is the product's own.
func longerRangeDomainAt(sidecar *harmonieSidecar) Domain {
	domain := KNMILongerRangeDomain
	domain.Grid.Rows = sidecar.Grid.Rows
	domain.Grid.Columns = sidecar.Grid.Columns
	domain.Grid.XOffset = sidecar.Grid.Longitude.Values[0] - sidecar.Grid.Longitude.Step/2
	domain.Grid.YOffset = sidecar.Grid.Latitude.Values[0] - sidecar.Grid.Latitude.Step/2
	domain.Grid.XSize = sidecar.Grid.Longitude.Step
	domain.Grid.YSize = sidecar.Grid.Latitude.Step
	return domain
}
