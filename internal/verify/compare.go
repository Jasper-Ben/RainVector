package verify

import (
	"fmt"
	"math"
	"time"
)

// Tolerances for comparing two readings of the same file. Anything exact by
// construction (strings, counts, raw samples, timestamps) is compared exactly;
// only values that pass through floating-point arithmetic get a tolerance.
const (
	coordinateToleranceKm = 5e-7 // 0.5 mm
	degreeTolerance       = 5e-9 // 0.5 mm on the ground
	depthToleranceMm      = 1e-9
	centroidToleranceDeg  = 1e-9

	// cornerToleranceKm allows for the file storing its corner list as float32
	// degrees, which quantises a corner by about half a metre: 10 m. A misread
	// origin, half-pixel offset or axis flip is orders of magnitude coarser.
	cornerToleranceKm = 0.01
	// domainToleranceDeg is how far the centre of the visible cells may sit
	// from the centre of the contributing radars: about 250 km.
	domainToleranceDeg = 2.5
)

// Difference is one disagreement between two contracts.
type Difference struct {
	Path string
	Got  any
	Want any
}

func (d Difference) String() string { return fmt.Sprintf("%s: %v, want %v", d.Path, d.Got, d.Want) }

// Compare reports every way in which the Go contract disagrees with the
// reference contract of the same file.
func Compare(got, want *Contract) ([]Difference, error) {
	if got.Source.SHA256 != want.Source.SHA256 || got.Source.Name != want.Source.Name {
		return nil, fmt.Errorf(
			"verify: contracts describe different files: %s (%s) against %s (%s)",
			got.Source.Name, short(got.Source.SHA256), want.Source.Name, short(want.Source.SHA256))
	}
	if got.ProducerName() == want.ProducerName() {
		return nil, fmt.Errorf("verify: both contracts came from %q, so the comparison proves nothing", got.ProducerName())
	}

	var diffs []Difference
	d := func(path string, gotValue, wantValue any) {
		if gotValue != wantValue {
			diffs = append(diffs, Difference{Path: path, Got: gotValue, Want: wantValue})
		}
	}
	close := func(path string, gotValue, wantValue, tolerance float64) {
		if !sameFloat(gotValue, wantValue, tolerance) {
			diffs = append(diffs, Difference{Path: path, Got: gotValue, Want: wantValue})
		}
	}

	d("producer names differ", got.ProducerName() == want.ProducerName(), false)
	d("source.bytes", got.Source.Bytes, want.Source.Bytes)
	d("crs.proj4", got.CRS.Proj4, want.CRS.Proj4)
	d("crs.projectionName", got.CRS.ProjectionName, want.CRS.ProjectionName)
	d("crs.units", got.CRS.Units, want.CRS.Units)
	d("crs.dimensionUnits", got.CRS.DimensionUnits, want.CRS.DimensionUnits)
	d("crs.parametricAxes", got.CRS.ParametricAxes, want.CRS.ParametricAxes)

	d("grid.rows", got.Grid.Rows, want.Grid.Rows)
	d("grid.columns", got.Grid.Columns, want.Grid.Columns)
	close("grid.originXKm", got.Grid.OriginXKm, want.Grid.OriginXKm, coordinateToleranceKm)
	close("grid.originYKm", got.Grid.OriginYKm, want.Grid.OriginYKm, coordinateToleranceKm)
	close("grid.pixelSizeXKm", got.Grid.PixelSizeXKm, want.Grid.PixelSizeXKm, coordinateToleranceKm)
	close("grid.pixelSizeYKm", got.Grid.PixelSizeYKm, want.Grid.PixelSizeYKm, coordinateToleranceKm)
	d("grid.registration", got.Grid.Registration, want.Grid.Registration)
	d("grid.displayOrigin", got.Grid.DisplayOrigin, want.Grid.DisplayOrigin)
	d("grid.rowsToward", got.Grid.RowsToward, want.Grid.RowsToward)

	d("calibration.formula", got.Calibration.Formula, want.Calibration.Formula)
	d("calibration.parameter", got.Calibration.Parameter, want.Calibration.Parameter)
	close("calibration.scale", got.Calibration.Scale, want.Calibration.Scale, depthToleranceMm)
	close("calibration.offset", got.Calibration.Offset, want.Calibration.Offset, depthToleranceMm)
	d("calibration.missingRaw", got.Calibration.MissingRaw, want.Calibration.MissingRaw)
	d("calibration.outOfImageRaw", got.Calibration.OutOfImageRaw, want.Calibration.OutOfImageRaw)
	close("calibration.rateMultiplier", got.Calibration.RateMultiplier, want.Calibration.RateMultiplier, depthToleranceMm)

	d("product.name", got.Product.Name, want.Product.Name)
	d("product.productName", got.Product.ProductName, want.Product.ProductName)
	d("product.missing", got.Product.Missing, want.Product.Missing)
	d("product.hdftagVersion", got.Product.HdftagVersion, want.Product.HdftagVersion)
	d("product.imageGroups", got.Product.ImageGroups, want.Product.ImageGroups)
	d("product.radarGroups", got.Product.RadarGroups, want.Product.RadarGroups)
	closeTimes(d, "product.datetimeStartUTC", got.Product.DatetimeStartUTC, want.Product.DatetimeStartUTC)
	closeTimes(d, "product.datetimeEndUTC", got.Product.DatetimeEndUTC, want.Product.DatetimeEndUTC)

	if len(got.Steps) != len(want.Steps) {
		diffs = append(diffs, Difference{Path: "steps", Got: len(got.Steps), Want: len(want.Steps)})
		return diffs, nil
	}
	for i := range got.Steps {
		at := func(field string) string { return fmt.Sprintf("steps[%d].%s", i+1, field) }
		gotStep, wantStep := got.Steps[i], want.Steps[i]
		d(at("index"), gotStep.Index, wantStep.Index)
		d(at("group"), gotStep.Group, wantStep.Group)
		closeOptionalTimes(d, at("labelUTC"), gotStep.LabelUTC, wantStep.LabelUTC)
		closeTimes(d, at("validStartUTC"), gotStep.ValidStartUTC, wantStep.ValidStartUTC)
		closeTimes(d, at("validEndUTC"), gotStep.ValidEndUTC, wantStep.ValidEndUTC)
		close(at("intervalMinutes"), gotStep.IntervalMinutes, wantStep.IntervalMinutes, depthToleranceMm)
		d(at("rawCrc32"), gotStep.RawCRC32, wantStep.RawCRC32)
		d(at("knownCells"), gotStep.KnownCells, wantStep.KnownCells)
		d(at("missingCells"), gotStep.MissingCells, wantStep.MissingCells)
		d(at("outOfImageCells"), gotStep.OutOfImageCells, wantStep.OutOfImageCells)
		d(at("knownRawSum"), gotStep.KnownRawSum, wantStep.KnownRawSum)
		close(at("accumulationSumMm"), gotStep.AccumulationSumMm, wantStep.AccumulationSumMm, sumTolerance(wantStep.AccumulationSumMm))
		close(at("statsMin"), gotStep.StatsMin, wantStep.StatsMin, float32Tolerance(wantStep.StatsMin))
		close(at("statsMax"), gotStep.StatsMax, wantStep.StatsMax, float32Tolerance(wantStep.StatsMax))
		switch {
		case gotStep.ObservedMaxMm == nil || wantStep.ObservedMaxMm == nil:
			if (gotStep.ObservedMaxMm == nil) != (wantStep.ObservedMaxMm == nil) {
				diffs = append(diffs, Difference{Path: at("observedMaxMm"), Got: gotStep.ObservedMaxMm, Want: wantStep.ObservedMaxMm})
			}
		default:
			close(at("observedMaxMm"), *gotStep.ObservedMaxMm, *wantStep.ObservedMaxMm, depthToleranceMm)
		}
	}

	if len(got.Probes) != len(want.Probes) {
		diffs = append(diffs, Difference{Path: "probes", Got: len(got.Probes), Want: len(want.Probes)})
		return diffs, nil
	}
	for i := range got.Probes {
		at := func(field string) string { return fmt.Sprintf("probes[%d].%s", i, field) }
		gotProbe, wantProbe := got.Probes[i], want.Probes[i]
		d(at("step"), gotProbe.Step, wantProbe.Step)
		d(at("row"), gotProbe.Row, wantProbe.Row)
		d(at("col"), gotProbe.Col, wantProbe.Col)
		d(at("raw"), gotProbe.Raw, wantProbe.Raw)
		d(at("state"), gotProbe.State, wantProbe.State)
		close(at("centerXKm"), gotProbe.CenterXKm, wantProbe.CenterXKm, coordinateToleranceKm)
		close(at("centerYKm"), gotProbe.CenterYKm, wantProbe.CenterYKm, coordinateToleranceKm)
		close(at("lonDeg"), gotProbe.LonDeg, wantProbe.LonDeg, degreeTolerance)
		close(at("latDeg"), gotProbe.LatDeg, wantProbe.LatDeg, degreeTolerance)
		closeOptionalPointer(d, at("accumulationMm"), gotProbe.AccumulationMm, wantProbe.AccumulationMm, depthToleranceMm)
		closeOptionalPointer(d, at("rateMmPerHour"), gotProbe.RateMmPerHour, wantProbe.RateMmPerHour, depthToleranceMm)
	}

	if len(got.Grid.CellCenters) != len(want.Grid.CellCenters) {
		diffs = append(diffs, Difference{Path: "grid.cellCenters", Got: len(got.Grid.CellCenters), Want: len(want.Grid.CellCenters)})
	} else {
		for i := range got.Grid.CellCenters {
			at := func(field string) string { return fmt.Sprintf("grid.cellCenters[%d].%s", i, field) }
			gotCell, wantCell := got.Grid.CellCenters[i], want.Grid.CellCenters[i]
			d(at("row"), gotCell.Row, wantCell.Row)
			d(at("col"), gotCell.Col, wantCell.Col)
			close(at("centerXKm"), gotCell.CenterXKm, wantCell.CenterXKm, coordinateToleranceKm)
			close(at("centerYKm"), gotCell.CenterYKm, wantCell.CenterYKm, coordinateToleranceKm)
			close(at("lonDeg"), gotCell.LonDeg, wantCell.LonDeg, degreeTolerance)
			close(at("latDeg"), gotCell.LatDeg, wantCell.LatDeg, degreeTolerance)
		}
	}

	if len(got.Geography.Radars) != len(want.Geography.Radars) {
		diffs = append(diffs, Difference{Path: "geography.radars", Got: len(got.Geography.Radars), Want: len(want.Geography.Radars)})
	} else {
		for i := range got.Geography.Radars {
			at := func(field string) string { return fmt.Sprintf("geography.radars[%d].%s", i, field) }
			gotRadar, wantRadar := got.Geography.Radars[i], want.Geography.Radars[i]
			d(at("name"), gotRadar.Name, wantRadar.Name)
			d(at("operational"), gotRadar.Operational, wantRadar.Operational)
			close(at("lonDeg"), gotRadar.LonDeg, wantRadar.LonDeg, degreeTolerance)
			close(at("latDeg"), gotRadar.LatDeg, wantRadar.LatDeg, degreeTolerance)
			close(at("eKm"), gotRadar.EKm, wantRadar.EKm, coordinateToleranceKm)
			close(at("nKm"), gotRadar.NKm, wantRadar.NKm, coordinateToleranceKm)
			close(at("row"), gotRadar.Row, wantRadar.Row, 5e-6)
			close(at("col"), gotRadar.Col, wantRadar.Col, 5e-6)
		}
	}

	close("geography.visibleCentroid.lonDeg", got.Geography.VisibleCentroid.LonDeg, want.Geography.VisibleCentroid.LonDeg, centroidToleranceDeg)
	close("geography.visibleCentroid.latDeg", got.Geography.VisibleCentroid.LatDeg, want.Geography.VisibleCentroid.LatDeg, centroidToleranceDeg)
	d("geography.visibleCentroid.sampleCells", got.Geography.VisibleCentroid.SampleCells, want.Geography.VisibleCentroid.SampleCells)

	if len(got.Geography.DeclaredCorners) == len(want.Geography.DeclaredCorners) {
		for i := range got.Geography.DeclaredCorners {
			close(fmt.Sprintf("geography.declaredCorners[%d].lon", i), got.Geography.DeclaredCorners[i][0], want.Geography.DeclaredCorners[i][0], float32Tolerance(want.Geography.DeclaredCorners[i][0]))
			close(fmt.Sprintf("geography.declaredCorners[%d].lat", i), got.Geography.DeclaredCorners[i][1], want.Geography.DeclaredCorners[i][1], float32Tolerance(want.Geography.DeclaredCorners[i][1]))
		}
	} else {
		diffs = append(diffs, Difference{Path: "geography.declaredCorners", Got: len(got.Geography.DeclaredCorners), Want: len(want.Geography.DeclaredCorners)})
	}
	if len(got.Geography.GridCorners) == len(want.Geography.GridCorners) {
		for i := range got.Geography.GridCorners {
			close(fmt.Sprintf("geography.gridCorners[%d].lon", i), got.Geography.GridCorners[i][0], want.Geography.GridCorners[i][0], degreeTolerance)
			close(fmt.Sprintf("geography.gridCorners[%d].lat", i), got.Geography.GridCorners[i][1], want.Geography.GridCorners[i][1], degreeTolerance)
		}
	} else {
		diffs = append(diffs, Difference{Path: "geography.gridCorners", Got: len(got.Geography.GridCorners), Want: len(want.Geography.GridCorners)})
	}

	return diffs, nil
}

// Check verifies the reading of a contract against facts that a field-by-field
// comparison cannot reach: what the grid's corners are, where the radars that
// made the composite sit, and whether the claimed intervals cover the span the
// product declares for itself.
func Check(contract *Contract) []string {
	var problems []string
	fail := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	if contract.Grid.Registration != "LU" {
		fail("grid registration %q is not the verified upper-left corner convention", contract.Grid.Registration)
	}
	if contract.Grid.DisplayOrigin != "UL" {
		fail("display origin %q is not the verified top row first order", contract.Grid.DisplayOrigin)
	}
	if want := "south"; contract.Grid.PixelSizeYKm < 0 && contract.Grid.RowsToward != want {
		fail("a negative pixel height means rows run %s, not %s", want, contract.Grid.RowsToward)
	}

	if worst := worstCornerDistance(contract); worst > cornerToleranceKm {
		fail("the grid corners land %.3f km from the corners the file declares, more than %.3f km", worst, cornerToleranceKm)
	}

	northernmost, southernmost := 0, 0
	for i, radar := range contract.Geography.Radars {
		if radar.Row < -0.5 || radar.Row > float64(contract.Grid.Rows)-0.5 ||
			radar.Col < -0.5 || radar.Col > float64(contract.Grid.Columns)-0.5 {
			fail("radar %s at (%.2f, %.2f) projects outside the grid to (row %.1f, column %.1f)",
				radar.Name, radar.LonDeg, radar.LatDeg, radar.Row, radar.Col)
		}
		if radar.LatDeg > contract.Geography.Radars[northernmost].LatDeg {
			northernmost = i
		}
		if radar.LatDeg < contract.Geography.Radars[southernmost].LatDeg {
			southernmost = i
		}
	}
	if len(contract.Geography.Radars) > 1 &&
		contract.Geography.Radars[northernmost].Row > contract.Geography.Radars[southernmost].Row {
		fail("the northernmost radar %s sits below the southernmost radar %s in the grid",
			contract.Geography.Radars[northernmost].Name, contract.Geography.Radars[southernmost].Name)
	}

	if len(contract.Geography.Radars) > 0 {
		var east, north float64
		for _, radar := range contract.Geography.Radars {
			east += radar.LonDeg
			north += radar.LatDeg
		}
		count := float64(len(contract.Geography.Radars))
		distance := math.Hypot(
			(east/count-contract.Geography.VisibleCentroid.LonDeg)*math.Cos(contract.Geography.VisibleCentroid.LatDeg*math.Pi/180),
			north/count-contract.Geography.VisibleCentroid.LatDeg,
		)
		if distance > domainToleranceDeg {
			fail("the visible cells are centred %.2f degrees from the contributing radars: the grid is placed wrong", distance)
		}
	}

	if len(contract.Grid.CellCenters) >= 4 {
		first := contract.Grid.CellCenters[0]
		lastRow := contract.Grid.CellCenters[2]
		if !(lastRow.LatDeg < first.LatDeg) {
			fail("the last row is not south of the first row (%.6f against %.6f)", lastRow.LatDeg, first.LatDeg)
		}
	}

	problems = append(problems, checkIntervals(contract)...)
	return problems
}

// checkIntervals proves the interval claim of every step against the span the
// product declares: the labelled steps after the first tile the declared span
// exactly, and the step stamped with the reference time covers the interval
// that ends at it, one period earlier.
func checkIntervals(contract *Contract) []string {
	var problems []string
	start, err := time.Parse(time.RFC3339, contract.Product.DatetimeStartUTC)
	if err != nil {
		return []string{fmt.Sprintf("product start %q: %v", contract.Product.DatetimeStartUTC, err)}
	}
	end, err := time.Parse(time.RFC3339, contract.Product.DatetimeEndUTC)
	if err != nil {
		return []string{fmt.Sprintf("product end %q: %v", contract.Product.DatetimeEndUTC, err)}
	}
	if len(contract.Steps) == 0 {
		return []string{"the product has no steps"}
	}
	interval := time.Duration(contract.Steps[0].IntervalMinutes * float64(time.Minute))
	if interval <= 0 {
		return []string{"the stated accumulation interval is not positive"}
	}
	if len(contract.Steps) == 1 {
		// A product with a single unlabelled raster can only be checked against
		// its own declared span, which is what its interval is derived from.
		from, to, err := stepTimes(contract.Steps[0])
		if err != nil {
			return []string{fmt.Sprintf("step 1: %v", err)}
		}
		if !from.Equal(start) || !to.Equal(end) {
			return []string{fmt.Sprintf("the only step is valid %s to %s, but the product declares %s to %s",
				contract.Steps[0].ValidStartUTC, contract.Steps[0].ValidEndUTC,
				start.Format(time.RFC3339), end.Format(time.RFC3339))}
		}
		return nil
	}
	labelled := contract.Steps[0].LabelUTC != nil

	forecast := contract.Steps
	// A label names the end of the interval it describes, so on a labelled
	// product the step stamped with the reference time covers the period that
	// *ended* at the reference time and is not part of the forecast horizon.
	if labelled {
		forecast = contract.Steps[1:]
		if from, to, err := stepTimes(contract.Steps[0]); err != nil {
			problems = append(problems, fmt.Sprintf("step 1: %v", err))
		} else if !to.Equal(from.Add(interval)) {
			problems = append(problems, fmt.Sprintf("step 1 spans %v to %v, which is not one interval of %v",
				from.Sub(to), interval, interval))
		} else if !to.Equal(start) {
			problems = append(problems, fmt.Sprintf(
				"step 1 is valid until %s, but the product's reference time is %s: a labelled step covers the interval ending at its label",
				contract.Steps[0].ValidEndUTC, start.Format(time.RFC3339)))
		}
	}

	want := start
	for _, step := range forecast {
		from, to, err := stepTimes(step)
		if err != nil {
			problems = append(problems, fmt.Sprintf("step %d: %v", step.Index, err))
			continue
		}
		if !from.Equal(want) {
			problems = append(problems, fmt.Sprintf("step %d starts at %s, want %s: the steps must cover the declared span without gaps",
				step.Index, step.ValidStartUTC, want.Format(time.RFC3339)))
		}
		if !to.Equal(from.Add(interval)) {
			problems = append(problems, fmt.Sprintf("step %d spans %s to %s, which is not one interval of %v",
				step.Index, step.ValidStartUTC, step.ValidEndUTC, interval))
		}
		want = to
	}
	if !want.Equal(end) {
		problems = append(problems, fmt.Sprintf("the steps end at %s, but the product declares %s",
			want.Format(time.RFC3339), end.Format(time.RFC3339)))
	}
	return problems
}

func stepTimes(step Step) (from, to time.Time, err error) {
	if from, err = time.Parse(time.RFC3339, step.ValidStartUTC); err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("start %q: %w", step.ValidStartUTC, err)
	}
	if to, err = time.Parse(time.RFC3339, step.ValidEndUTC); err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("end %q: %w", step.ValidEndUTC, err)
	}
	return from, to, nil
}

func worstCornerDistance(contract *Contract) float64 {
	worst := 0.0
	for _, declared := range contract.Geography.DeclaredCorners {
		best := math.Inf(1)
		for _, corner := range contract.Geography.GridCorners {
			distance := math.Hypot(
				(corner[0]-declared[0])*math.Cos(declared[1]*math.Pi/180),
				corner[1]-declared[1],
			) * 111.195
			if distance < best {
				best = distance
			}
		}
		if best > worst {
			worst = best
		}
	}
	return worst
}

func sameFloat(got, want, tolerance float64) bool {
	if math.IsNaN(got) || math.IsNaN(want) {
		return math.IsNaN(got) && math.IsNaN(want)
	}
	return math.Abs(got-want) <= tolerance
}

// float32Tolerance is the rounding width of a float32 value of this size, plus
// a little room: the files store several numbers as float32.
func float32Tolerance(value float64) float64 {
	return math.Max(math.Abs(value)*6e-8, 1e-9)
}

// sumTolerance is the drift of a long float64 addition, which depends on the
// order the terms are summed in.
func sumTolerance(total float64) float64 {
	return math.Max(math.Abs(total)*1e-12, 1e-6)
}

func closeTimes(d func(string, any, any), path, got, want string) {
	gotTime, gotErr := time.Parse(time.RFC3339, got)
	wantTime, wantErr := time.Parse(time.RFC3339, want)
	if gotErr != nil || wantErr != nil || !gotTime.Equal(wantTime) {
		d(path, got, want)
	}
}

func closeOptionalTimes(d func(string, any, any), path string, got, want *string) {
	if got == nil || want == nil {
		if (got == nil) != (want == nil) {
			d(path, text(got), text(want))
		}
		return
	}
	closeTimes(d, path, *got, *want)
}

func closeOptionalPointer(d func(string, any, any), path string, got, want *float64, tolerance float64) {
	switch {
	case got == nil || want == nil:
		if (got == nil) != (want == nil) {
			d(path, got, want)
		}
	case !sameFloat(*got, *want, tolerance):
		d(path, *got, *want)
	}
}

func text(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
