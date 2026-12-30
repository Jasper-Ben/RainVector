// SPDX-License-Identifier: MIT

package snapshot

import (
	"math"
	"strings"
	"testing"
	"time"

	core "github.com/Jasper-Ben/RainVector/internal/forecast"
)

// modelCentre is where the centre of one cell of the published grid sits, worked
// out from the grid definition in docs/feasibility/knmi-longer-range-forecast.md —
// latitude 49.0 + row·0.018 and longitude column·0.029 — rather than from the
// placement under test, so that a placement which agreed with itself could not
// pass.
func modelCentre(row, column int) (latitude, longitude float64) {
	return 49.0 + float64(row)*0.018, float64(column) * 0.029
}

// The longer-range product arrives on a grid of degrees rather than kilometres,
// with its rows growing north instead of south, and its first step a forecast
// rather than a measurement. What is proven here is that the payload format can
// state all three, and refuses every way of stating them that is not the one way
// — because a model payload placed by a nowcast's rules would be plausible weather
// about the wrong cells, and nothing downstream could tell (issue #49 criterion 2,
// docs/feasibility/knmi-longer-range-forecast.md).

// radarGrid is the nowcast's grid, restated from docs/protocol.md rather than from
// KNMIRadarDomain, so that agreeing with the domain means agreeing with the
// document.
func radarGrid() Grid {
	return Grid{
		Rows: 765, Columns: 700,
		XOffset: 0, YOffset: 3650, XSize: 1, YSize: -1,
		CRS:            "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +x_0=0 +y_0=0 +units=km",
		DimensionUnits: unitsKilometres,
		DisplayOrigin:  originUpperLeft,
		Registration:   registrationCorner,
		ParAxes:        axesEastNorth,
	}
}

// modelGrid is a three-hour forecast on a four-by-three degree grid: cell centres
// at 49.01, 49.028, 49.046 north and 0.0145, 0.0435, 0.0725, 0.1015 east, which is
// the shape of the published grid — 0.018 degrees of latitude and 0.029 of
// longitude, a corner half a cell south-west of the first centre — shrunk to a
// size a test can state by hand.
func modelGrid() Grid {
	return Grid{
		Rows: 390, Columns: 390,
		XOffset: -0.0145, YOffset: 48.991, XSize: 0.029, YSize: 0.018,
		CRS:            modelProjectionCRS,
		DimensionUnits: unitsDegrees,
		DisplayOrigin:  originLowerLeft,
		Registration:   registrationCorner,
		ParAxes:        axesEastNorth,
	}
}

// modelForecast is that grid filled with a stated millimetre depth per hour, with
// one cell left unfilled to prove a missing sample survives the round trip.
func modelForecast(rows, columns int, depth func(row, column, step int) float64) *Forecast {
	grid := modelGrid()
	grid.Rows, grid.Columns = rows, columns
	reference := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	steps := make([]Step, 0, 3)
	for step := range 3 {
		index := step
		codes := make([]uint16, rows*columns)
		for row := range rows {
			for column := range columns {
				codes[row*columns+column] = modelCode(depth(row, column, index))
			}
		}
		steps = append(steps, Step{
			From:   reference.Add(time.Duration(step) * time.Hour),
			To:     reference.Add(time.Duration(step+1) * time.Hour),
			Scale:  Decimal(ratePerCode),
			Offset: Decimal(rateOffset),
			NoData: []uint16{rateNoValue},
			Values: func() ([]uint16, error) { return codes, nil },
		})
	}
	return &Forecast{
		ReferenceTime: reference,
		Region:        RegionKNMILongerRange,
		Grid:          grid,
		Steps:         steps,
		// The rectangle is the mask: every cell of a numerical model grid is
		// speakable-for, which is a claim about the product rather than about
		// these particular bytes.
		Covers:     func(row, column int) bool { return true },
		Provenance: modelProvenance(),
	}
}

// modelCode states one rate with the arithmetic the product's payloads use, worked
// out here rather than by calling the code that does it for real, so that reading a
// payload back has to agree with something that was not that code.
func modelCode(rateMMPerHour float64) uint16 {
	if math.IsNaN(rateMMPerHour) {
		return rateNoValue
	}
	return uint16(math.Round(rateMMPerHour/ratePerCode) - rateOffset/ratePerCode)
}

func modelProvenance() Provenance {
	published := time.Date(2026, 12, 28, 11, 32, 0, 0, time.UTC)
	return Provenance{
		Provider: "KNMI", Organization: "KNMI UWC", Platform: "KNMI Open Data",
		PlatformURL: "https://dataplatform.knmi.nl",
		Attribution: "KNMI, https://dataplatform.knmi.nl, CC BY 4.0",
		License:     "CC BY 4.0", LicenseURL: "https://creativecommons.org/licenses/by/4.0/",
		NormalizationVersion: NormalizationVersion,
		Transformations:      []string{"accumulation depths divided by the forecast interval to interval-average rates"},
		Sources: []Source{{
			Role: RoleForecast, Dataset: "uwcw-ha-det-nl-s1", DatasetVersion: "1.0",
			File:   "uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc",
			SHA256: strings.Repeat("a", 64), Bytes: 10849992,
			Created: published, LastModified: published,
		}},
	}
}

func encodeModel(t *testing.T, forecast *Forecast) []byte {
	t.Helper()
	payload, err := Encode(forecast)
	if err != nil {
		t.Fatalf("encode the model snapshot: %v", err)
	}
	return payload
}

// TestEncodeAndOpenPlaceADegreesGridWhereTheProductSaysItIs is the placement half
// of the format's second profile: the corners and sizes a payload states, the cell
// centres they put the samples at, and a rate that survives the byte planes.
func TestEncodeAndOpenPlaceADegreesGridWhereTheProductSaysItIs(t *testing.T) {
	const rows, columns = 3, 4
	forecast := modelForecast(rows, columns, func(row, column, step int) float64 {
		if row == 1 && column == 2 {
			return math.NaN()
		}
		return float64(step) + 0.1*float64(row) + 0.01*float64(column)
	})
	opened, err := Open(encodeModel(t, forecast))
	if err != nil {
		t.Fatalf("open the model payload: %v", err)
	}
	if got := opened.Region(); got != RegionKNMILongerRange {
		t.Errorf("region = %+v, want %+v", got, RegionKNMILongerRange)
	}

	// The cell centres are the axis values the product publishes: latitude 49.0 +
	// row x 0.018 and longitude 0.0 + column x 0.029. They are stated here from
	// the grid definition in docs/feasibility/knmi-longer-range-forecast.md rather
	// than computed by the placement under test.
	placement := opened.Placement()
	rowsGot, columnsGot := placement.Extent()
	if rowsGot != rows || columnsGot != columns {
		t.Fatalf("extent = %d by %d, want %d by %d", rowsGot, columnsGot, rows, columns)
	}
	for row := range rows {
		for column := range columns {
			lat, lon := placement.Centre(float64(row), float64(column))
			wantLat, wantLon := modelCentre(row, column)
			if math.Abs(lat-wantLat) > 1e-9 || math.Abs(lon-wantLon) > 1e-9 {
				t.Errorf("centre of cell (%d, %d) = %g, %g, want %g, %g", row, column, lat, lon, wantLat, wantLon)
			}
		}
	}

	// And the rates: a cell reads its own hour's depth at any instant inside that
	// hour, and the one cell the file left unfilled reads as unknown rather than
	// as the dry zero a float32 would have stored.
	for row := range rows {
		for column := range columns {
			// The position comes from modelCentre, not from the placement under
			// test, so a cell that moved with a wrong placement reads as a
			// neighbour's value rather than as its own.
			lat, lon := modelCentre(row, column)
			for step := range 3 {
				at := opened.ReferenceTime().Add(time.Duration(step)*time.Hour + 30*time.Minute)
				sample, err := opened.At(core.Coordinate{Latitude: lat, Longitude: lon}, at)
				if row == 1 && column == 2 {
					if err != nil {
						t.Fatalf("sample the unfilled cell: %v", err)
					}
					if sample.Available {
						t.Errorf("cell (1, 2), which the file left unfilled, read %v mm/h", sample.RateMMPerHour)
					}
					continue
				}
				if err != nil {
					t.Fatalf("sample cell (%d, %d) step %d: %v", row, column, step, err)
				}
				want := float64(step) + 0.1*float64(row) + 0.01*float64(column)
				if !sample.Available {
					t.Fatalf("cell (%d, %d) step %d read as unknown, want %v mm/h", row, column, step, want)
				}
				if math.Abs(sample.RateMMPerHour-want) > 0.005 {
					t.Errorf("cell (%d, %d) step %d = %v mm/h, want %v", row, column, step, sample.RateMMPerHour, want)
				}
				if from, to := sample.IntervalFrom, sample.IntervalTo; !from.Equal(at.Add(-30*time.Minute)) || !to.Equal(from.Add(time.Hour)) {
					t.Errorf("cell (%d, %d) step %d interval = %s..%s, want one hour", row, column, step, from.UTC(), to.UTC())
				}
			}
		}
	}
}

// TestOpenRefusesADegreesGridStatedLikeAnythingElse is the refusal half: every way
// of placing a degree grid that is not the one way, and the ellipsoid that is not
// the sphere the model's grid mapping names.
func TestOpenRefusesADegreesGridStatedLikeAnythingElse(t *testing.T) {
	const rows, columns = 3, 4
	steady := func(row, column, step int) float64 { return 0 }
	for _, test := range []struct {
		name  string
		grid  func(*Grid)
		wants string
	}{
		{
			name:  "a degree grid whose rows are said to run south",
			grid:  func(g *Grid) { g.YSize = -0.018 },
			wants: "north",
		},
		{
			name:  "a degree grid whose first row is said to be the top one",
			grid:  func(g *Grid) { g.DisplayOrigin = originUpperLeft },
			wants: "displayOrigin",
		},
		{
			name:  "a degree grid whose cells are said to be kilometres",
			grid:  func(g *Grid) { g.DimensionUnits = unitsKilometres },
			wants: "dimensionUnits",
		},
		{
			name:  "a degree grid on a flattened earth",
			grid:  func(g *Grid) { g.CRS = "+proj=longlat +a=6378137 +b=6356752 +lon_0=0" },
			wants: "ellipsoid",
		},
		{
			name:  "a degree grid on an earth that is not the one the model names",
			grid:  func(g *Grid) { g.CRS = "+proj=longlat +a=6371000 +b=6371000 +lon_0=0" },
			wants: "6371229",
		},
		{
			name:  "columns that do not run east",
			grid:  func(g *Grid) { g.XSize = -0.029 },
			wants: "east",
		},
		{
			name:  "a degree grid whose longitudes are counted from another meridian",
			grid:  func(g *Grid) { g.CRS = "+proj=longlat +a=6371229 +b=6371229 +lon_0=3" },
			wants: "Greenwich",
		},
		{
			name:  "a degree grid whose coordinates are shifted off the corner it states",
			grid:  func(g *Grid) { g.CRS = "+proj=longlat +a=6371229 +b=6371229 +lon_0=0 +x_0=0.5" },
			wants: "degrees east",
		},
	} {
		forecast := modelForecast(rows, columns, steady)
		test.grid(&forecast.Grid)
		payload, err := Encode(forecast)
		if err == nil {
			// A writer that let it through still has to meet a reader.
			_, err = Open(payload)
		}
		if err == nil {
			t.Errorf("%s: nothing was refused", test.name)
			continue
		}
		if !strings.Contains(err.Error(), test.wants) {
			t.Errorf("%s: the refusal says something else: %v", test.name, err)
		}
	}
}

// TestLongerRangeDomainRefusesAProductShapedLikeTheNowcast is the per-product half
// of the domain: a forecast whose first step looks backwards is not this product,
// however well its grid reads, and neither is one whose mask came from a file this
// product does not have.
func TestLongerRangeDomainRefusesAProductShapedLikeTheNowcast(t *testing.T) {
	reference := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

	// Twenty-five five-minute steps starting with the measurement of the five
	// minutes before the reference time: the nowcast's shape, which this product
	// has no word for, since none of its steps is a measurement.
	nowcastShaped := make([]Step, 0, 25)
	for step := range 25 {
		nowcastShaped = append(nowcastShaped, Step{
			From: reference.Add(time.Duration(step-1) * 5 * time.Minute),
			To:   reference.Add(time.Duration(step) * 5 * time.Minute),
		})
	}
	if err := KNMILongerRangeDomain.checkTimes(nowcastShaped, reference); err == nil {
		t.Error("a five-minute, measurement-first forecast passed as the longer-range product")
	} else if !strings.Contains(err.Error(), "covers") {
		// The steps are the wrong length, which is what the check notices first: the
		// first step pointing backwards is refused below, where the steps themselves
		// are the length this product publishes in.
		t.Errorf("the refusal says something else: %v", err)
	}

	// A day of hourly steps is not a shorter product but a truncated one: the hours
	// beyond it were never published, so a payload that ends early has samples
	// missing rather than a horizon it chose.
	truncated := make([]Step, 0, 24)
	for step := range 24 {
		truncated = append(truncated, Step{
			From: reference.Add(time.Duration(step) * time.Hour),
			To:   reference.Add(time.Duration(step+1) * time.Hour),
		})
	}
	if err := KNMILongerRangeDomain.checkTimes(truncated, reference); err == nil {
		t.Error("a day of hourly steps passed as sixty hours of forecast")
	} else if !strings.Contains(err.Error(), "runs") {
		t.Errorf("the refusal says something else: %v", err)
	}

	// Sixty hourly steps is right, and the same sixty stated as if the first hour
	// were the one before the run is not.
	hourly := make([]Step, 0, 60)
	for step := range 60 {
		hourly = append(hourly, Step{
			From: reference.Add(time.Duration(step) * time.Hour),
			To:   reference.Add(time.Duration(step+1) * time.Hour),
		})
	}
	if err := KNMILongerRangeDomain.checkTimes(hourly, reference); err != nil {
		t.Errorf("sixty hourly steps from the reference time: %v", err)
	}
	shifted := append([]Step{hourly[0]}, hourly[:len(hourly)-1]...)
	for index := range shifted {
		shifted[index].From = shifted[index].From.Add(-time.Hour)
		shifted[index].To = shifted[index].To.Add(-time.Hour)
	}
	if err := KNMILongerRangeDomain.checkTimes(shifted, reference); err == nil {
		t.Error("an hourly forecast starting an hour before its reference time passed")
	} else if !strings.Contains(err.Error(), "starts") {
		t.Errorf("the refusal says something else: %v", err)
	}

	// And a mask companion: this product has none, so a payload that names one is
	// crediting its cells to a file that was never part of the product.
	forecastRecord := Source{
		Role: RoleForecast, Dataset: "uwcw-ha-det-nl-s1", DatasetVersion: "1.0",
		File:   "uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.nc",
		SHA256: strings.Repeat("b", 64), Created: reference, LastModified: reference,
	}
	masked := []Source{forecastRecord, {
		Role: RoleDomainMask, Dataset: "nl_rdr_data_rtcor_5m", DatasetVersion: "1.0",
		File: "RAD_NL25_RAC_RT_202612280900.h5", SHA256: strings.Repeat("c", 64),
		Created: reference, LastModified: reference,
	}}
	if err := KNMILongerRangeDomain.checkRecords(Provenance{Sources: masked}, reference); err == nil {
		t.Error("a longer-range snapshot crediting its mask to the radar accumulation was accepted")
	} else if !strings.Contains(err.Error(), "rectangle") {
		t.Errorf("the refusal says something else: %v", err)
	}
	if err := KNMILongerRangeDomain.checkRecords(Provenance{Sources: []Source{forecastRecord}}, reference); err != nil {
		t.Errorf("one forecast record and no mask companion: %v", err)
	}
	// The nowcast keeps the opposite rule: without the accumulation its mask came
	// from, a radar payload is unauditable (ADR 0008).
	if err := KNMIRadarDomain.checkRecords(Provenance{Sources: []Source{{
		Role: RoleForecast, Dataset: "radar_forecast", DatasetVersion: "2.0",
		File: "RAD_NL25_RAC_FM_202612280900.h5", SHA256: strings.Repeat("d", 64),
		Created: reference, LastModified: reference,
	}}}, reference); err == nil {
		t.Error("a nowcast payload with no mask record was accepted")
	}
}

// TestTheLongerRangeDomainIsTheGridTheModelPublishes pins the numbers this ticket
// states against the verified record rather than against the code.
func TestTheLongerRangeDomainIsTheGridTheModelPublishes(t *testing.T) {
	want := KNMILongerRangeDomain.Grid
	// docs/feasibility/knmi-longer-range-forecast.md: 390 x 390 cells, 0.018 and
	// 0.029 degrees, the domain running 49.0 to 56.002 north and 0.0 to 11.281
	// east. Those are cell centres, so the stated corner is half a cell back.
	if want.Rows != 390 || want.Columns != 390 {
		t.Errorf("the domain publishes %d by %d cells", want.Rows, want.Columns)
	}
	if firstLat, firstLon := want.YOffset+want.YSize/2, want.XOffset+want.XSize/2; firstLat != 49.0 || firstLon != 0.0 {
		t.Errorf("the domain's first cell centre is %g, %g, want 49, 0", firstLat, firstLon)
	}
	lastRow, lastColumn := want.Rows-1, want.Columns-1
	if lastLat, lastLon := want.YOffset+want.YSize*(float64(lastRow)+0.5), want.XOffset+want.XSize*(float64(lastColumn)+0.5); math.Abs(lastLat-56.002) > 1e-9 || math.Abs(lastLon-11.281) > 1e-9 {
		t.Errorf("the domain's last cell centre is %g, %g, want 56.002, 11.281", lastLat, lastLon)
	}
	if horizon := KNMILongerRangeDomain.Horizon; horizon != 60*time.Hour {
		t.Errorf("the domain runs %v past its reference time, want 60h", horizon)
	}
	if step := KNMILongerRangeDomain.Interval; step != time.Hour {
		t.Errorf("the domain's steps are %v, want 1h", step)
	}
	if got := KNMILongerRangeDomain.FirstStep; got != ForecastStep {
		t.Errorf("the domain's first step is %q, want %q", got, ForecastStep)
	}
	if got := KNMILongerRangeDomain.Mask; got != (MaskSource{}) {
		t.Errorf("the domain's mask comes from %+v, and this product has no mask file", got)
	}
}

// TestNeitherDomainAcceptsTheOthersGrid is the two products kept apart where it
// matters most: the cells themselves. Both grids parse, both are plausible weather
// maps of the Netherlands, and a payload placed on the wrong one would answer a
// trip with rain that fell a few kilometres away — which is why the extent, the
// units and the row direction are compared rather than trusted
// (issue #49 criterion 2).
func TestNeitherDomainAcceptsTheOthersGrid(t *testing.T) {
	if err := KNMILongerRangeDomain.checkGrid(radarGrid()); err == nil {
		t.Errorf("the radar grid passed as the longer-range product: %v", err)
	} else if !strings.Contains(err.Error(), "390 by 390") {
		t.Errorf("the radar grid against the model domain: %v", err)
	}
	if err := KNMIRadarDomain.checkGrid(modelGrid()); err == nil {
		t.Error("the model grid passed as the nowcast")
	} else if !strings.Contains(err.Error(), "765 by 700") {
		t.Errorf("the model grid against the radar domain: %v", err)
	}
	// Grids of the right shape agree, so the refusals above are about the products
	// and not about a check that never passes.
	if err := KNMILongerRangeDomain.checkGrid(modelGrid()); err != nil {
		t.Errorf("the model's own grid: %v", err)
	}
	if err := KNMIRadarDomain.checkGrid(radarGrid()); err != nil {
		t.Errorf("the radar's own grid: %v", err)
	}
}

// TestLongerRangeDomainRefusesAMaskedModelPayload: the nowcast's mask says which
// cells its radar cannot see. The model has no such file, so for this product the
// mask is the rectangle and a cleared bit is not a claim about the weather but a
// payload that stopped being this product's — assembled with the nowcast's rules, or
// edited after it was published (issue #49 criterion 2, ADR 0008).
func TestLongerRangeDomainRefusesAMaskedModelPayload(t *testing.T) {
	full := modelForecast(4, 3, func(row, column, step int) float64 { return 0.4 })
	raw, err := Encode(full)
	if err != nil {
		t.Fatalf("encode the model payload: %v", err)
	}
	opened, err := Open(raw)
	if err != nil {
		t.Fatalf("open the model payload: %v", err)
	}
	if err := KNMILongerRangeDomain.checkMask(opened); err != nil {
		t.Errorf("a model payload covering its whole rectangle was refused: %v", err)
	}

	// The same payload with one cell masked out: the samples are unchanged, and the
	// grid still names the same rectangle, so only the mask gives the game away.
	hollow := modelForecast(4, 3, func(row, column, step int) float64 { return 0.4 })
	hollow.Covers = func(row, column int) bool { return !(row == 1 && column == 2) }
	hollowRaw, err := Encode(hollow)
	if err != nil {
		t.Fatalf("encode the masked model payload: %v", err)
	}
	hollowOpened, err := Open(hollowRaw)
	if err != nil {
		t.Fatalf("a model payload with a masked cell should still decode: %v", err)
	}
	if err := KNMILongerRangeDomain.checkMask(hollowOpened); err == nil {
		t.Error("a model payload that excludes a cell of its own rectangle was accepted")
	} else if !strings.Contains(err.Error(), "rectangle") {
		t.Errorf("the refusal says something else: %v", err)
	}

	// The nowcast's own domain keeps its mask free, because holes there are what the
	// radar reports at the sea and in the sky.
	if err := KNMIRadarDomain.checkMask(opened); err != nil {
		t.Errorf("the nowcast's domain refused a mask it does not pin: %v", err)
	}
}
