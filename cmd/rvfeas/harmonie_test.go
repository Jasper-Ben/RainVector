package main

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// The contract fixtures under testdata/knmi/harmonie are compared with the live
// provider by `go run ./cmd/rvfeas harmonie --reference`, which needs a file from
// KNMI and so cannot run in `go test`. What is checked here is the comparator
// itself: that it calls an unchanged contract identical, and that it notices the
// changes a stale or careless contract could otherwise sneak past.
func TestContractComparisonCatchesAChangedContract(t *testing.T) {
	path := filepath.Join("..", "..", "testdata", "knmi", "harmonie",
		"uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.harmonie.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the committed contract: %v", err)
	}
	untouched := func() *harmonieContract {
		contract := &harmonieContract{}
		if err := json.Unmarshal(raw, contract); err != nil {
			t.Fatalf("parse the committed contract: %v", err)
		}
		return contract
	}
	// The fixture was written by the Go reader, so the two sides of a clean
	// comparison are this contract as the reader's own output and the same content
	// attributed to the reference reader. Agreement between two contracts from one
	// program is not a result, and compareHarmonie says so.
	clean := func() (*harmonieContract, *harmonieContract) {
		got, want := untouched(), untouched()
		got.Producer = harmonieGoProducer
		want.Producer = "reference-reader"
		return got, want
	}
	if got, want := clean(); len(compareHarmonie(got, want)) != 0 {
		t.Fatalf("the same content from two readers reported differences: %q", compareHarmonie(got, want)[0])
	}

	for _, tamper := range []struct {
		name   string
		change func(*harmonieContract)
	}{
		{"a probe moved to another cell", func(c *harmonieContract) { c.Probes[0].Column++ }},
		{"a probe value changed by a hundredth of a millimetre", func(c *harmonieContract) {
			if c.Probes[0].Value != nil {
				*c.Probes[0].Value += 0.01
			}
		}},
		{"a step's value digest changed", func(c *harmonieContract) {
			c.Steps[3].Digest = c.Steps[3].Digest[:62] + "01"
		}},
		{"the file's byte count changed", func(c *harmonieContract) { c.File.Bytes++ }},
		{"the source dataset changed", func(c *harmonieContract) { c.File.Source.Dataset = "other" }},
		{"one coordinate value in the middle of an axis changed", func(c *harmonieContract) {
			c.Grid.Latitude.Axis[len(c.Grid.Latitude.Axis)/2] += 0.001
		}},
		{"the reference time shifted by an hour", func(c *harmonieContract) {
			c.ReferenceTime = c.ReferenceTime.Add(3600e9)
		}},
		{"a valid time was dropped", func(c *harmonieContract) {
			c.Axes.ValidTime.Values = c.Axes.ValidTime.Values[:len(c.Axes.ValidTime.Values)-1]
		}},
		{"the probes were removed", func(c *harmonieContract) { c.Probes = nil }},
		{"a step's sum drifted by a thousandth of a millimetre", func(c *harmonieContract) {
			c.Steps[1].Sum += 0.001
		}},
		{"the digest over every stored value changed", func(c *harmonieContract) {
			c.Totals.Digest = c.Totals.Digest[:len(c.Totals.Digest)-1] + "0"
		}},
		{"a cell width was measured at a different latitude", func(c *harmonieContract) {
			c.Grid.CellMetres.EastWest[1].Latitude += 0.001
		}},
		{"the dimension order the shape is indexed by changed", func(c *harmonieContract) {
			c.Variable.DimensionOrder[2], c.Variable.DimensionOrder[3] = c.Variable.DimensionOrder[3], c.Variable.DimensionOrder[2]
		}},
		{"the reference was written by this same reader", func(c *harmonieContract) {
			c.Producer = harmonieGoProducer
		}},
		{"the reference says nothing about who wrote it", func(c *harmonieContract) { c.Producer = "" }},
		{"the reference inferred its dimension order rather than reading the links", func(c *harmonieContract) {
			c.Variable.DimensionOrderProof = "netcdf4-dimension-ids"
		}},
	} {
		got, want := clean()
		tamper.change(want)
		differences := compareHarmonie(got, want)
		if len(differences) == 0 {
			t.Errorf("the comparison did not notice that %s", tamper.name)
			continue
		}
		t.Logf("%s: %s", tamper.name, differences[0])
	}
}

func TestRefusingToCompareAContractWithItself(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "contract.json")
	if err := os.WriteFile(path, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "again.json")
	if err := os.Symlink(path, alias); err != nil {
		t.Skipf("the filesystem here takes no symlinks: %v", err)
	}
	for _, name := range []string{path, dir + "/" + filepath.Base(path),
		filepath.Join(dir, ".", filepath.Base(path)), alias} {
		if !samePath(path, name) {
			t.Errorf("%q was taken for another file than %q", name, path)
		}
	}
	if samePath(path, filepath.Join(dir, "other.json")) {
		t.Error("two different files in one directory were taken for the same one")
	}
}

// TestThePinnedLongerRangeProductIsWhatTheFilesPublish is the ticket's other half
// of proof: the numbers the repository publishes its longer-range product with —
// the corner, the cell size, the extent, the hours, the dataset and its version —
// are the numbers the committed contract records measured out of real KNMI files,
// not numbers that were typed in once and never revisited. A KNMI regrid would
// break this test rather than a customer's forecast.
func TestThePinnedLongerRangeProductIsWhatTheFilesPublish(t *testing.T) {
	names := []string{
		"uwcw-ha-det-nl-2km_20261227T06_total-precipitation-accumulation-01h-gl.harmonie.json",
		"uwcw-ha-det-nl-2km_20261228T09_total-precipitation-accumulation-01h-gl.harmonie.json",
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "knmi", "harmonie", name))
			if err != nil {
				t.Fatalf("read the committed contract: %v", err)
			}
			contract := &harmonieContract{}
			if err := json.Unmarshal(raw, contract); err != nil {
				t.Fatalf("parse the committed contract: %v", err)
			}
			// The record's provider is the organization's name as the files and
			// the catalogue spell it; the region a payload is filed under carries
			// the lowercase key the store builds paths from
			// (state/latest/<provider>/<region>.json). Two spellings of one
			// provider, so each is compared with its own kind.
			if contract.File.Source.Provider != knmi.Provider {
				t.Errorf("the file's own record names its provider %q, and this reader states %q",
					contract.File.Source.Provider, knmi.Provider)
			}
			if contract.File.Source.Dataset != knmi.LongerRangeDataset ||
				contract.File.Source.DatasetVersion != knmi.LongerRangeVersion ||
				snapshot.RegionKNMILongerRange.Dataset != knmi.LongerRangeDataset ||
				snapshot.RegionKNMILongerRange.DatasetVersion != knmi.LongerRangeVersion {
				t.Errorf("the file's own record names %s %s, and the product is published as %s/%s %s",
					contract.File.Source.Dataset, contract.File.Source.DatasetVersion,
					knmi.LongerRangeDataset, knmi.LongerRangeVersion, snapshot.RegionKNMILongerRange.DatasetVersion)
			}

			domain := snapshot.KNMILongerRangeDomain
			if domain.Grid.Rows != contract.Grid.Rows || domain.Grid.Columns != contract.Grid.Columns {
				t.Errorf("the pinned grid is %d by %d cells, the file's is %d by %d",
					domain.Grid.Rows, domain.Grid.Columns, contract.Grid.Rows, contract.Grid.Columns)
			}
			// The record states cell centres; a payload states the corner of the
			// first cell, half a step back from it.
			if got, want := domain.Grid.XOffset, contract.Grid.Longitude.First-contract.Grid.Longitude.Step/2; math.Abs(got-want) > domain.SizeTolerance {
				t.Errorf("the pinned western corner is %g degrees, the file's first centre less half a step is %g", got, want)
			}
			if got, want := domain.Grid.YOffset, contract.Grid.Latitude.First-contract.Grid.Latitude.Step/2; math.Abs(got-want) > domain.SizeTolerance {
				t.Errorf("the pinned southern corner is %g degrees, the file's first centre less half a step is %g", got, want)
			}
			if math.Abs(domain.Grid.XSize-contract.Grid.Longitude.Step) > domain.SizeTolerance {
				t.Errorf("the pinned east-west step is %g degrees, the file's is %g",
					domain.Grid.XSize, contract.Grid.Longitude.Step)
			}
			if math.Abs(domain.Grid.YSize-contract.Grid.Latitude.Step) > domain.SizeTolerance {
				t.Errorf("the pinned north-south step is %g degrees, the file's is %g",
					domain.Grid.YSize, contract.Grid.Latitude.Step)
			}
			if domain.Grid.Units != "degrees_east,degrees_north" {
				t.Errorf("the pinned grid names its axes %q, while the file names them %q and %q",
					domain.Grid.Units, contract.Grid.Longitude.Units, contract.Grid.Latitude.Units)
			}

			from, err := time.Parse(time.RFC3339, contract.Steps[0].CoversFrom)
			if err != nil {
				t.Fatalf("the record's first step: %v", err)
			}
			if !from.Equal(contract.ReferenceTime) {
				t.Errorf("the first hour starts at %s, while the run is from %s", from.UTC(), contract.ReferenceTime.UTC())
			}
			to, err := time.Parse(time.RFC3339, contract.Steps[len(contract.Steps)-1].CoversTo)
			if err != nil {
				t.Fatalf("the record's last step: %v", err)
			}
			if horizon := to.Sub(contract.ReferenceTime); horizon != domain.Horizon {
				t.Errorf("the run reaches %v from its reference time, the pinned horizon is %v", horizon, domain.Horizon)
			}
			// The hours are contiguous and each one is the interval the product
			// states, so their count follows from the horizon: this product's
			// first hour is already forecast, unlike the nowcast's, which measures
			// the minutes before its reference time and so publishes one step more
			// than its horizon holds intervals.
			if steps := int64(len(contract.Steps)); steps*int64(domain.Interval) != int64(domain.Horizon) {
				t.Errorf("%d hours at %v apart is %v, while the pinned horizon is %v",
					steps, domain.Interval, time.Duration(steps)*domain.Interval, domain.Horizon)
			}
			for index, step := range contract.Steps {
				from, err := time.Parse(time.RFC3339, step.CoversFrom)
				if err != nil {
					t.Fatalf("step %d of the record: %v", index, err)
				}
				to, err := time.Parse(time.RFC3339, step.CoversTo)
				if err != nil {
					t.Fatalf("step %d of the record: %v", index, err)
				}
				if span := to.Sub(from); span != domain.Interval {
					t.Errorf("step %d of the record covers %v, the pinned interval is %v", index, span, domain.Interval)
				}
				if want := contract.ReferenceTime.Add(time.Duration(index) * domain.Interval); !from.Equal(want) {
					t.Errorf("step %d of the record begins at %s, %s after the run's %s",
						index, from.UTC(), from.Sub(contract.ReferenceTime), contract.ReferenceTime.UTC())
				}
			}
		})
	}
}
