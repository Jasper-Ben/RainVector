package verify

import (
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
)

const (
	fixtureFile           = "../../testdata/knmi/RAD_NL25_RAC_FM_202612200040.h5"
	fixtureReference      = "../../testdata/knmi/RAD_NL25_RAC_FM_202612200040.reference.json"
	accumulationFile      = "../../testdata/knmi/RAD_NL25_RAC_RT_202612130600.h5"
	accumulationReference = "../../testdata/knmi/RAD_NL25_RAC_RT_202612130600.reference.json"
)

// TestDecodedContractMatchesReference is the seam the whole spike rests on: the
// pure-Go decoder plus internal/geo must describe a real KNMI file exactly as
// h5py plus PROJ describe it, with neither side told the answer.
func TestDecodedContractMatchesReference(t *testing.T) {
	product, err := knmi.Open(fixtureFile)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer product.Close()

	got, err := Build(product)
	if err != nil {
		t.Fatalf("build contract from the Go decoder: %v", err)
	}
	want, err := LoadContract(fixtureReference)
	if err != nil {
		t.Fatalf("load reference contract: %v", err)
	}

	differences, err := Compare(got, want)
	if err != nil {
		t.Fatalf("compare: %v", err)
	}
	for _, difference := range differences {
		t.Error(difference)
	}
	t.Logf("%d steps and %d probed cells agree with the %s contract", len(got.Steps), len(got.Probes), want.ProducerName())

	for _, problem := range Check(got) {
		t.Errorf("semantic check: %s", problem)
	}
}

// TestCheckCatchesMisreadGeometry proves the checks notice the mistakes that
// plausible-but-wrong readings of the grid metadata cause.
func TestCheckCatchesMisreadGeometry(t *testing.T) {
	contract := readFixtureContract(t)

	t.Run("rows run the wrong way", func(t *testing.T) {
		mutated := *contract
		mutated.Geography.Radars = append([]Radar(nil), contract.Geography.Radars...)
		for i := range mutated.Geography.Radars {
			mutated.Geography.Radars[i].Row = float64(contract.Grid.Rows) - 1 - mutated.Geography.Radars[i].Row
		}
		mustReport(t, Check(&mutated), "below")
	})

	t.Run("grid centred elsewhere", func(t *testing.T) {
		mutated := *contract
		mutated.Geography.VisibleCentroid.LatDeg += 8
		mustReport(t, Check(&mutated), "centred")
	})

	t.Run("grid corners off the declared rectangle", func(t *testing.T) {
		mutated := *contract
		mutated.Geography.GridCorners = append([][2]float64(nil), contract.Geography.GridCorners...)
		mutated.Geography.GridCorners[0][1] += 0.5
		mustReport(t, Check(&mutated), "corners")
	})

	t.Run("step labels read as interval starts", func(t *testing.T) {
		mutated := *contract
		mutated.Steps = append([]Step(nil), contract.Steps...)
		for i := range mutated.Steps {
			from := mustParse(t, contract.Steps[i].ValidEndUTC)
			mutated.Steps[i].ValidStartUTC = from.UTC().Format(time.RFC3339)
			mutated.Steps[i].ValidEndUTC = from.Add(time.Duration(contract.Steps[i].IntervalMinutes * float64(time.Minute))).UTC().Format(time.RFC3339)
		}
		mustReport(t, Check(&mutated), "reference time")
	})

	t.Run("interval invented instead of read", func(t *testing.T) {
		mutated := *contract
		mutated.Steps = append([]Step(nil), contract.Steps...)
		for i := range mutated.Steps {
			mutated.Steps[i].IntervalMinutes = 6
		}
		mustReport(t, Check(&mutated), "interval")
	})
}

// TestDecodedAccumulationMatchesReference covers the part of the comparison the
// forecast fixture cannot: the accumulation product marks 65,263 cells as
// outside its composite domain, so h5py, not this repository's own classifier,
// says how many cells are known, missing and out of image. It also proves the
// reading of a product whose rasters carry no timestamp at all.
func TestDecodedAccumulationMatchesReference(t *testing.T) {
	product, err := knmi.Open(accumulationFile)
	if err != nil {
		t.Fatalf("open accumulation product: %v", err)
	}
	defer product.Close()

	got, err := Build(product)
	if err != nil {
		t.Fatalf("build contract from the Go decoder: %v", err)
	}
	want, err := LoadContract(accumulationReference)
	if err != nil {
		t.Fatalf("load reference contract: %v", err)
	}

	differences, err := Compare(got, want)
	if err != nil {
		t.Fatalf("compare: %v", err)
	}
	for _, difference := range differences {
		t.Error(difference)
	}
	if got.Steps[0].OutOfImageCells == 0 {
		t.Error("no out-of-image cells were counted, so the sentinels went untested")
	}
	t.Logf("%d known, %d missing and %d out-of-image cells agree with the reference reader",
		got.Steps[0].KnownCells, got.Steps[0].MissingCells, got.Steps[0].OutOfImageCells)

	for _, problem := range Check(got) {
		t.Errorf("semantic check: %s", problem)
	}
}

func readFixtureContract(t *testing.T) *Contract {
	t.Helper()
	contract, err := LoadContract(fixtureReference)
	if err != nil {
		t.Fatalf("load reference contract: %v", err)
	}
	return contract
}

func mustParse(t *testing.T, text string) time.Time {
	t.Helper()
	instant, err := time.Parse(time.RFC3339, text)
	if err != nil {
		t.Fatalf("parse %q: %v", text, err)
	}
	return instant
}

func mustReport(t *testing.T, problems []string, want string) {
	t.Helper()
	for _, problem := range problems {
		if strings.Contains(problem, want) {
			return
		}
	}
	t.Errorf("expected a problem mentioning %q, got %v", want, problems)
}

// TestCompareRejectsMeaninglessComparisons keeps the comparison honest: two
// contracts only mean something if they describe the same file, read by two
// different tools.
func TestCompareRejectsMeaninglessComparisons(t *testing.T) {
	contract := readFixtureContract(t)

	other := *contract
	other.Source.SHA256 = strings.Repeat("0", 64)
	if _, err := Compare(contract, &other); err == nil {
		t.Error("comparing contracts of different files reported no error")
	}

	same := *contract
	same.Producer = map[string]any{"name": contract.ProducerName()}
	if _, err := Compare(&same, contract); err == nil {
		t.Error("comparing a contract with itself reported no error")
	}
}
