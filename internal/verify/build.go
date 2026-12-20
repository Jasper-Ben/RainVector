package verify

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"math"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/geo"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
)

// fixedProbeCells are the cells probed in every step before the data-derived
// ones. They are corners, edge midpoints and the centre: the places where a
// wrong origin, a flipped axis or a half-pixel offset shows up first. The same
// rule is written out in tools/knmi_reference/reference.py.
func fixedProbeCells(rows, columns int) [][2]int {
	return [][2]int{
		{0, 0},
		{0, columns - 1},
		{rows - 1, 0},
		{rows - 1, columns - 1},
		{0, columns / 2},
		{rows - 1, columns / 2},
		{rows / 2, 0},
		{rows / 2, columns - 1},
		{rows / 2, columns / 2},
	}
}

// wetProbeCellsPerStep is how many additional cells each step contributes: the
// first known, non-zero cells in row-major order.
const wetProbeCellsPerStep = 6

// Producer describes the Go side of the comparison.
var Producer = map[string]any{
	"name":    "go-decoder",
	"library": "github.com/scigolib/hdf5",
}

// Build reads a KNMI product with the Go decoder and describes it as a
// contract, using internal/geo for every coordinate.
func Build(product *knmi.File) (*Contract, error) {
	projection, err := product.Projection()
	if err != nil {
		return nil, err
	}
	geometry := product.Geometry
	contract := &Contract{
		Schema:   Schema,
		Producer: Producer,
		Source: Source{
			Name:   product.Source.Name,
			SHA256: product.Source.SHA256,
			Bytes:  product.Source.Bytes,
		},
		CRS: CRS{
			Proj4:          geometry.Proj4,
			ProjectionName: "STEREOGRAPHIC",
			Units:          projection.Units(),
			DimensionUnits: geometry.DimUnits,
			ParametricAxes: geometry.ParAxes,
		},
		Grid: Grid{
			Rows:          geometry.Rows,
			Columns:       geometry.Columns,
			OriginXKm:     geometry.XOffset,
			OriginYKm:     geometry.YOffset,
			PixelSizeXKm:  geometry.XSize,
			PixelSizeYKm:  geometry.YSize,
			Registration:  geometry.Registration,
			DisplayOrigin: geometry.DisplayOrigin,
			RowsToward:    rowsToward(geometry.YSize),
		},
		Product: Product{
			Name:             product.Product,
			ProductName:      product.RasterProduct,
			DatetimeStartUTC: utc(product.ReferenceTime),
			DatetimeEndUTC:   utc(product.ProductEnd),
			Missing:          product.MissingLabel,
			HdftagVersion:    product.HDFTagVersion,
			ImageGroups:      len(product.Steps) + len(product.OtherParameters),
			RadarGroups:      len(product.Radars),
		},
	}

	centres := [][2]int{
		{0, 0},
		{0, geometry.Columns - 1},
		{geometry.Rows - 1, 0},
		{geometry.Rows - 1, geometry.Columns - 1},
		{geometry.Rows / 2, geometry.Columns / 2},
	}
	for _, cell := range centres {
		center, err := cellCenter(projection, geometry, cell[0], cell[1])
		if err != nil {
			return nil, err
		}
		contract.Grid.CellCenters = append(contract.Grid.CellCenters, center)
	}

	for _, corner := range [][2]float64{
		{0, 0},
		{0, float64(geometry.Columns)},
		{float64(geometry.Rows), 0},
		{float64(geometry.Rows), float64(geometry.Columns)},
	} {
		east, north := geometry.Corner(corner[0], corner[1])
		lat, lon := projection.Inverse(east, north)
		contract.Geography.GridCorners = append(contract.Geography.GridCorners, [2]float64{lon, lat})
	}
	contract.Geography.DeclaredCorners = geometry.Corners

	for _, radar := range product.Radars {
		east, north := projection.Forward(radar.LatDeg, radar.LonDeg)
		row, column := geometry.Position(east, north)
		operational := 0
		if radar.Operational {
			operational = 1
		}
		contract.Geography.Radars = append(contract.Geography.Radars, Radar{
			Name:        radar.Name,
			Operational: operational,
			LonDeg:      radar.LonDeg,
			LatDeg:      radar.LatDeg,
			EKm:         east,
			NKm:         north,
			Col:         column,
			Row:         row,
		})
	}

	lastStep := 0
	for i := range product.Steps {
		step := &product.Steps[i]
		values, err := step.Values()
		if err != nil {
			return nil, err
		}
		if len(values) != geometry.Rows*geometry.Columns {
			return nil, fmt.Errorf("verify: %s holds %d cells, want %d", step.Group, len(values), geometry.Rows*geometry.Columns)
		}
		calibration := step.Calibration
		scaling := Calibration{
			Formula:        calibration.Formula,
			Scale:          calibration.Scale,
			Offset:         calibration.Offset,
			Parameter:      step.Parameter,
			MissingRaw:     int(calibration.MissingRaw),
			OutOfImageRaw:  int(calibration.OutOfImage),
			RateMultiplier: 60 / step.Interval.Minutes(),
		}
		if contract.Calibration.Formula == "" {
			contract.Calibration = scaling
		} else if contract.Calibration != scaling {
			return nil, fmt.Errorf("verify: %s does not share the calibration of the earlier rasters", step.Group)
		}

		contracted := Step{
			Index:           step.Index,
			Group:           step.Group,
			ValidStartUTC:   utc(step.ValidFrom),
			ValidEndUTC:     utc(step.ValidTo),
			IntervalMinutes: step.Interval.Minutes(),
			StatsMin:        step.StatsMin,
			StatsMax:        step.StatsMax,
		}
		if step.HasLabel {
			label := utc(step.Label)
			contracted.LabelUTC = &label
		}

		// Statistics over the whole raster, counted the same way the reference
		// reader counts them: known cells only, in row-major order.
		rawBytes := make([]byte, 2*len(values))
		var sumMm float64
		var rawSum int64
		var maxMm float64
		anyKnown := false
		for i, sample := range values {
			binary.LittleEndian.PutUint16(rawBytes[i*2:], sample)
			depth, state := calibration.DecodeRaw(sample)
			if state != knmi.Known {
				if state == knmi.Missing {
					contracted.MissingCells++
				} else {
					contracted.OutOfImageCells++
				}
				continue
			}
			contracted.KnownCells++
			sumMm += depth
			rawSum += int64(sample)
			if !anyKnown || depth > maxMm {
				maxMm, anyKnown = depth, true
			}
		}
		contracted.RawCRC32 = int64(crc32.ChecksumIEEE(rawBytes))
		contracted.KnownRawSum = rawSum
		contracted.AccumulationSumMm = sumMm
		if anyKnown {
			contracted.ObservedMaxMm = &maxMm
		}
		contract.Steps = append(contract.Steps, contracted)

		probes := fixedProbeCells(geometry.Rows, geometry.Columns)
		var wet [][2]int
		for row := 0; row < geometry.Rows && len(wet) < wetProbeCellsPerStep; row++ {
			for column := range geometry.Columns {
				sample := values[row*geometry.Columns+column]
				_, state := calibration.DecodeRaw(sample)
				if state == knmi.Known && sample != 0 {
					wet = append(wet, [2]int{row, column})
					if len(wet) == wetProbeCellsPerStep {
						break
					}
				}
			}
		}
		probes = append(probes, wet...)
		for _, cell := range probes {
			sample := values[cell[0]*geometry.Columns+cell[1]]
			depth, state := calibration.DecodeRaw(sample)
			center, err := cellCenter(projection, geometry, cell[0], cell[1])
			if err != nil {
				return nil, err
			}
			probe := Probe{
				Step:      step.Index,
				Row:       cell[0],
				Col:       cell[1],
				Raw:       int(sample),
				State:     stateName(state),
				CenterXKm: center.CenterXKm,
				CenterYKm: center.CenterYKm,
				LonDeg:    center.LonDeg,
				LatDeg:    center.LatDeg,
			}
			if state == knmi.Known {
				probe.AccumulationMm = &depth
				rate := depth * contract.Calibration.RateMultiplier
				probe.RateMmPerHour = &rate
			}
			contract.Probes = append(contract.Probes, probe)
		}

		if lastStep == 0 {
			centroid, err := visibleCentroid(projection, geometry, values, calibration)
			if err != nil {
				return nil, err
			}
			contract.Geography.VisibleCentroid = centroid
		}
		lastStep = step.Index
	}
	return contract, nil
}

func cellCenter(projection *geo.PolarStereographic, geometry knmi.Geometry, row, column int) (CellCenter, error) {
	if row < 0 || row >= geometry.Rows || column < 0 || column >= geometry.Columns {
		return CellCenter{}, fmt.Errorf("verify: cell (%d, %d) is outside the %dx%d grid", row, column, geometry.Rows, geometry.Columns)
	}
	east, north := geometry.CellCenter(row, column)
	lat, lon := projection.Inverse(east, north)
	return CellCenter{Row: row, Col: column, CenterXKm: east, CenterYKm: north, LonDeg: lon, LatDeg: lat}, nil
}

// visibleCentroid averages the positions of the cells the composite can see,
// sampled the same way the reference reader samples them.
func visibleCentroid(projection *geo.PolarStereographic, geometry knmi.Geometry, values []uint16, calibration knmi.Calibration) (Centroid, error) {
	var known [][2]int
	for row := range geometry.Rows {
		for column := range geometry.Columns {
			if _, state := calibration.DecodeRaw(values[row*geometry.Columns+column]); state == knmi.Known {
				known = append(known, [2]int{row, column})
			}
		}
	}
	if len(known) == 0 {
		return Centroid{}, fmt.Errorf("verify: no visible cells to locate")
	}
	stride := len(known) / 2000
	if stride < 1 {
		stride = 1
	}
	var eastSum, northSum float64
	samples := 0
	for i := 0; i < len(known); i += stride {
		cell := known[i]
		east, north := geometry.CellCenter(cell[0], cell[1])
		lat, lon := projection.Inverse(east, north)
		eastSum += lon
		northSum += lat
		samples++
	}
	if samples == 0 || math.IsNaN(eastSum) || math.IsNaN(northSum) {
		return Centroid{}, fmt.Errorf("verify: visible-cell sampling produced no position")
	}
	return Centroid{LonDeg: eastSum / float64(samples), LatDeg: northSum / float64(samples), SampleCells: samples}, nil
}

func rowsToward(pixelSizeY float64) string {
	if pixelSizeY < 0 {
		return "south"
	}
	return "north"
}

func stateName(state knmi.ValueState) string {
	switch state {
	case knmi.Known:
		return "known"
	case knmi.Missing:
		return "missing"
	default:
		return "outOfImage"
	}
}

func utc(value time.Time) string {
	return value.UTC().Format(time.RFC3339)
}
