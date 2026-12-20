package knmi

import (
	"testing"
	"time"
)

// Fixtures retrieved from KNMI Open Data; see testdata/knmi/PROVENANCE.md.
const (
	wetForecastFile = "../../../testdata/knmi/RAD_NL25_RAC_FM_202612130600.h5"
	wetRadarFile    = "../../../testdata/knmi/RAD_NL25_RAC_RT_202612130600.h5"
)

// TestStepLabelIsIntervalEnd decides what an `image_datetime_valid` label means
// by comparing a forecast step against the independent radar/gauge product that
// states its own accumulation span. The forecast product says nothing about
// whether its label starts or ends the period; the accumulation products do,
// and their rasters are the same numbers.
func TestStepLabelIsIntervalEnd(t *testing.T) {
	forecast := open(t, wetForecastFile)
	defer forecast.Close()

	step := forecast.Steps[0]
	if !step.HasLabel {
		t.Fatal("the fixture forecast carries no step labels")
	}
	if got, want := step.Label.UTC().Format(time.RFC3339), "2026-12-13T06:00:00Z"; got != want {
		t.Fatalf("first step label = %s, want %s", got, want)
	}

	hypotheses := []struct {
		name  string
		span  func(label time.Time, interval time.Duration) (time.Time, time.Time)
		exact bool
	}{
		{"the label ends the accumulation", func(label time.Time, interval time.Duration) (time.Time, time.Time) {
			return label.Add(-interval), label
		}, true},
		{"the label starts the accumulation", func(label time.Time, interval time.Duration) (time.Time, time.Time) {
			return label, label.Add(interval)
		}, false},
	}

	for _, hypothesis := range hypotheses {
		t.Run(hypothesis.name, func(t *testing.T) {
			from, to := hypothesis.span(step.Label, forecast.Interval)
			observation := openObservationCovering(t, from, to)
			defer observation.Close()

			compared, agreed, forecastOnly := compareRasters(t, &step, &observation.Steps[0])
			t.Logf("%s..%s: %d of %d cells identical, %d cells visible to the forecast only",
				from.Format(time.RFC3339), to.Format(time.RFC3339), agreed, compared, forecastOnly)

			switch {
			case hypothesis.exact && agreed != compared:
				t.Errorf("the step is not the accumulation of %s to %s: %d of %d cells differ",
					from.Format(time.RFC3339), to.Format(time.RFC3339), compared-agreed, compared)
			case !hypothesis.exact && agreed >= compared:
				t.Errorf("both readings of the label describe the same period, so the fixtures cannot tell them apart")
			case !hypothesis.exact && agreed*100 < compared*99:
				t.Logf("the alternative reading matches only %d of %d cells, so it is wrong", agreed, compared)
			}
		})
	}
}

// TestForecastNeverMarksOutOfImageCells records a gap in the forecast product
// that RainVector cannot read around: the accumulation product marks the cells
// outside its composite domain, the forecast does not.
func TestForecastNeverMarksOutOfImageCells(t *testing.T) {
	observation := open(t, wetRadarFile)
	defer observation.Close()
	forecast := open(t, wetForecastFile)
	defer forecast.Close()

	outOfImage := countState(t, &observation.Steps[0], OutOfImage)
	if outOfImage == 0 {
		t.Fatal("the accumulation product marks no out-of-image cells; the fixture no longer shows the domain edge")
	}
	if got := countState(t, &forecast.Steps[0], OutOfImage); got != 0 {
		t.Errorf("the forecast marks %d out-of-image cells, want the difference against the accumulation product to be visible", got)
	}
	if got := countState(t, &forecast.Steps[0], Missing); got != 0 {
		t.Errorf("the forecast marks %d missing cells, want none", got)
	}
	t.Logf("%d cells are out of image in the accumulation product and dry in the forecast", outOfImage)
}

// TestAccumulationProductCalibrationPerRaster states that calibration belongs
// to a raster, not to a file: one accumulation product holds three parameters,
// each with its own scale and sentinel codes.
func TestAccumulationProductCalibrationPerRaster(t *testing.T) {
	observation := open(t, wetRadarFile)
	defer observation.Close()

	if len(observation.Steps) != 1 {
		t.Fatalf("decoded %d precipitation rasters, want 1 (the product holds %d image groups)",
			len(observation.Steps), len(observation.Steps)+len(observation.OtherParameters))
	}
	if len(observation.OtherParameters) != 2 {
		t.Fatalf("other parameters = %v, want the quality and gauge-adjustment rasters", observation.OtherParameters)
	}
	if got, want := observation.Steps[0].Interval, 5*time.Minute; got != want {
		t.Errorf("accumulation interval = %v, want %v", got, want)
	}
	if got, want := observation.Steps[0].ValidFrom.UTC().Format(time.RFC3339), "2026-12-13T05:55:00Z"; got != want {
		t.Errorf("accumulation starts at %s, want %s", got, want)
	}
}

func open(t *testing.T, path string) *File {
	t.Helper()
	product, err := Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	return product
}

// openObservationCovering returns the accumulation product whose own declared
// span is exactly the requested interval, so the comparison cannot silently
// pick a period that was not hypothesised.
func openObservationCovering(t *testing.T, from, to time.Time) *File {
	t.Helper()
	candidates := []string{
		"../../../testdata/knmi/RAD_NL25_RAC_RT_202612130600.h5",
		"../../../testdata/knmi/RAD_NL25_RAC_RT_202612130605.h5",
	}
	var matches []*File
	for _, path := range candidates {
		product := open(t, path)
		if product.ReferenceTime.Equal(from) && product.ProductEnd.Equal(to) {
			matches = append(matches, product)
			continue
		}
		product.Close()
	}
	if len(matches) != 1 {
		t.Fatalf("%d accumulation products cover %s to %s, want exactly 1", len(matches), from.Format(time.RFC3339), to.Format(time.RFC3339))
	}
	return matches[0]
}

// compareRasters counts the cells both rasters describe, how many hold the same
// depth, and how many the forecast describes while the accumulation product
// marks them as outside its domain.
func compareRasters(t *testing.T, forecast, observation *Step) (compared, agreed, forecastOnly int) {
	t.Helper()
	forecastValues, err := forecast.Values()
	if err != nil {
		t.Fatalf("read %s: %v", forecast.Group, err)
	}
	observationValues, err := observation.Values()
	if err != nil {
		t.Fatalf("read %s: %v", observation.Group, err)
	}
	if len(forecastValues) != len(observationValues) {
		t.Fatalf("%s holds %d cells, %s holds %d", forecast.Group, len(forecastValues), observation.Group, len(observationValues))
	}
	for i, sample := range forecastValues {
		depth, state := forecast.Calibration.DecodeRaw(sample)
		if state != Known {
			continue
		}
		other, otherState := observation.Calibration.DecodeRaw(observationValues[i])
		if otherState == OutOfImage {
			forecastOnly++
			continue
		}
		if otherState != Known {
			continue
		}
		compared++
		if depth == other {
			agreed++
		}
	}
	return compared, agreed, forecastOnly
}

func countState(t *testing.T, step *Step, state ValueState) int {
	t.Helper()
	values, err := step.Values()
	if err != nil {
		t.Fatalf("read %s: %v", step.Group, err)
	}
	count := 0
	for _, sample := range values {
		if _, sampleState := step.Calibration.DecodeRaw(sample); sampleState == state {
			count++
		}
	}
	return count
}
