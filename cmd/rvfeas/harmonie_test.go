package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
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
