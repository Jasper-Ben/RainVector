package main

import (
	"fmt"
	"math"
	"time"
)

// The tolerances this comparison allows, each with the reason it is not exact.
// Everything else must match to the last bit, and says so when it does not.
const (
	// The axes are stored as float32 and written to the contract in decimal, so the
	// only difference possible is the decimal round-trip: 1e-7 degrees is about a
	// tenth of a millimetre on the ground.
	harmonieAxisTolerance = 1e-7
	// Cell and domain distances are measured one way by each reader — this side by
	// the haversine formula on the radius the file states, the reference side by
	// PROJ's geodesic routines — so the difference is the two Earth models and the
	// two algorithms agreeing to better than a part in a million. A cell is stated
	// in metres and a domain in kilometres, so their tolerances are not the same
	// number even though both mean one millimetre.
	harmonieCellTolerance   = 0.001  // metres, so a millimetre
	harmonieDomainTolerance = 0.0001 // kilometres, so a millimetre
	// A step's sum adds 152,100 values in double precision, and the two sides add
	// them in a different order: a loop against a pairwise reduction. The measured
	// difference across 60 steps of two runs was below 1e-4 mm, so this is about a
	// thousandth of a millimetre per step — eight orders below any threshold a trip
	// decision uses, and seven orders tighter than the float32 accumulation this
	// comparison must catch: summing an hour in float32 drifts by 1.8e-3 mm, which
	// this rejects.
	harmonieStepSumTolerance    = 2e-4 // millimetres of one hour
	harmonieTotalSumTolerance   = 1e-2 // millimetres of a 60-hour total
	harmonieProbeValueTolerance = 0    // the stored float32, widened, is exact
)

// compareHarmonie reports every way the two contracts disagree, including the ones
// that would otherwise show up only as a different aggregate: the byte count, the
// product identity, the whole coordinate arrays, every probe's placement, and the
// collection lengths. Two readers that disagree about where a cell is must not be
// able to agree by accident.
func compareHarmonie(got, want *harmonieContract) []string {
	var differences []string
	exact := func(what string, one, two any) {
		if fmt.Sprint(one) != fmt.Sprint(two) {
			differences = append(differences, fmt.Sprintf("%s: %v against %v", what, one, two))
		}
	}
	// near compares two measurements. A number that is not a number is never within
	// a tolerance of anything, and two NaNs are never equal: a reader that failed to
	// measure would otherwise agree with another that failed to measure the same way.
	near := func(what string, one, two, tolerance float64) {
		if math.IsNaN(one) || math.IsInf(one, 0) || math.IsNaN(two) || math.IsInf(two, 0) {
			differences = append(differences, fmt.Sprintf("%s: %v against %v, and a measurement must be a number",
				what, one, two))
			return
		}
		if math.Abs(one-two) > tolerance {
			differences = append(differences, fmt.Sprintf("%s: %v against %v, apart by %v, tolerance %v",
				what, one, two, math.Abs(one-two), tolerance))
		}
	}

	exact("schema", got.Schema, want.Schema)
	// The producers must differ, not match. This comparison exists to show that two
	// programs read the same bytes the same way, so two contracts from one program
	// agree by construction and say nothing.
	if got.Producer == want.Producer {
		differences = append(differences, fmt.Sprintf("both contracts were written by %q, so their agreement proves only that one program repeats itself",
			got.Producer))
	} else if got.Producer == "" || want.Producer == "" {
		// A contract that names nobody cannot be shown to come from a second program,
		// which is the only thing that makes the rest of this list worth reading.
		differences = append(differences, fmt.Sprintf("one of the two contracts names no producer (%q against %q), so this cannot be called a comparison between readers",
			got.Producer, want.Producer))
	}
	exact("source file", got.File.Name, want.File.Name)
	exact("file bytes", got.File.Bytes, want.File.Bytes)
	exact("file digest", got.File.SHA256, want.File.SHA256)
	exact("source provider", got.File.Source.Provider, want.File.Source.Provider)
	exact("source dataset", got.File.Source.Dataset, want.File.Source.Dataset)
	exact("source dataset version", got.File.Source.DatasetVersion, want.File.Source.DatasetVersion)
	exact("reference time", got.ReferenceTime.UTC().Format(time.RFC3339), want.ReferenceTime.UTC().Format(time.RFC3339))

	for _, one := range []struct {
		what string
		got  string
		want string
	}{
		{"states its institution as", got.Globals.Institution, want.Globals.Institution},
		{"states its source as", got.Globals.Source, want.Globals.Source},
		{"states its model version as", got.Globals.ModelVersion, want.Globals.ModelVersion},
		{"states its title as", got.Globals.Title, want.Globals.Title},
		{"states its conventions as", got.Globals.Conventions, want.Globals.Conventions},
		{"states its forecast run as", got.Globals.ForecastRun, want.Globals.ForecastRun},
		{"states its time format as", got.Globals.TimeFormat, want.Globals.TimeFormat},
		{"reports being written by", got.Globals.Software, want.Globals.Software},
		{"reads the variable as", got.Variable.Name, want.Variable.Name},
		{"reads short_name as", got.Variable.ShortName, want.Variable.ShortName},
		{"reads standard_name as", got.Variable.StandardName, want.Variable.StandardName},
		{"reads long_name as", got.Variable.LongName, want.Variable.LongName},
		{"reads units as", got.Variable.Units, want.Variable.Units},
		{"reads time_window as", got.Variable.TimeWindow, want.Variable.TimeWindow},
		{"reads level_dimension_name as", got.Variable.LevelDimension, want.Variable.LevelDimension},
		{"reads _FillValue as", got.Variable.FillValue, want.Variable.FillValue},
		{"reads the latitude coordinate as", got.Grid.Latitude.Name, want.Grid.Latitude.Name},
		{"reads the longitude coordinate as", got.Grid.Longitude.Name, want.Grid.Longitude.Name},
		{"reads the valid-time variable as", got.Axes.ValidTime.Name, want.Axes.ValidTime.Name},
		{"reads the reference-time variable as", got.Axes.ReferenceTime.Name, want.Axes.ReferenceTime.Name},
		{"reads the bounds variable as", got.Axes.Bounds.Name, want.Axes.Bounds.Name},
		{"reads the grid mapping name as", got.Grid.GridMapping.Name, want.Grid.GridMapping.Name},
		{"reads grid_mapping_name as", got.Grid.GridMapping.GridMappingName, want.Grid.GridMapping.GridMappingName},
		{"reads proj4_params as", got.Grid.GridMapping.Proj4Params, want.Grid.GridMapping.Proj4Params},
	} {
		exact("the file "+one.what, one.got, one.want)
	}

	exact("shape", fmt.Sprint(got.Variable.Shape), fmt.Sprint(want.Variable.Shape))
	exact("rows", got.Grid.Rows, want.Grid.Rows)
	exact("columns", got.Grid.Columns, want.Grid.Columns)
	exact("latitude units", got.Grid.Latitude.Units, want.Grid.Latitude.Units)
	exact("longitude units", got.Grid.Longitude.Units, want.Grid.Longitude.Units)
	exact("latitude evenly spaced", got.Grid.Latitude.Even, want.Grid.Latitude.Even)
	exact("longitude evenly spaced", got.Grid.Longitude.Even, want.Grid.Longitude.Even)
	near("latitude first", got.Grid.Latitude.First, want.Grid.Latitude.First, harmonieAxisTolerance)
	near("latitude last", got.Grid.Latitude.Last, want.Grid.Latitude.Last, harmonieAxisTolerance)
	near("latitude step", got.Grid.Latitude.Step, want.Grid.Latitude.Step, harmonieAxisTolerance)
	near("longitude first", got.Grid.Longitude.First, want.Grid.Longitude.First, harmonieAxisTolerance)
	near("longitude last", got.Grid.Longitude.Last, want.Grid.Longitude.Last, harmonieAxisTolerance)
	near("longitude step", got.Grid.Longitude.Step, want.Grid.Longitude.Step, harmonieAxisTolerance)
	near("Earth radius", got.Grid.GridMapping.EarthRadiusMetres, want.Grid.GridMapping.EarthRadiusMetres, 0)
	// The calendar both readers refused anything else than, recorded rather than
	// assumed: it is the difference between sixty hourly timestamps and sixty
	// instants in a year of a different length.
	exact("valid-time calendar", got.Axes.ValidTime.Calendar, want.Axes.ValidTime.Calendar)
	exact("dimension order", fmt.Sprint(got.Variable.DimensionOrder), fmt.Sprint(want.Variable.DimensionOrder))
	// The reference must be the side that read the field's own dimension links. The
	// Go reader proves its ids line up with the shape and no more, so an agreement
	// between two claims of the same weak kind would leave the placement of rows
	// against axes unproven while looking like a result.
	// The two sides are not expected to have the same proof: this reader reads
	// netCDF-4's dimension ids and cannot follow the field's own links, so the claim
	// that the rows sit on the axes they are read against rests on the reference
	// having followed those links. A reference that did not leaves the placement
	// unproven, which is a difference from a comparison that settled it.
	if want.Variable.DimensionOrderProof != dimensionProofLinks {
		differences = append(differences, fmt.Sprintf("the reference states its dimension order as %q rather than by the field's own dimension links, so neither side has proven that the rows sit on the axes they are read against",
			want.Variable.DimensionOrderProof))
	}

	// The axes themselves, element by element: a summary cannot show one bad value
	// in the middle of an axis.
	if len(got.Grid.Latitude.Axis) != len(want.Grid.Latitude.Axis) {
		differences = append(differences, fmt.Sprintf("latitude axis holds %d values against %d",
			len(got.Grid.Latitude.Axis), len(want.Grid.Latitude.Axis)))
	} else {
		for index := range got.Grid.Latitude.Axis {
			near(fmt.Sprintf("latitude %d", index), got.Grid.Latitude.Axis[index],
				want.Grid.Latitude.Axis[index], harmonieAxisTolerance)
		}
	}
	if len(got.Grid.Longitude.Axis) != len(want.Grid.Longitude.Axis) {
		differences = append(differences, fmt.Sprintf("longitude axis holds %d values against %d",
			len(got.Grid.Longitude.Axis), len(want.Grid.Longitude.Axis)))
	} else {
		for index := range got.Grid.Longitude.Axis {
			near(fmt.Sprintf("longitude %d", index), got.Grid.Longitude.Axis[index],
				want.Grid.Longitude.Axis[index], harmonieAxisTolerance)
		}
	}

	// Each collection is checked on its own: a contract whose values and leads
	// disagree in length is a malformed contract, not a pair of equal arrays.
	if len(got.Axes.ValidTime.Leads) != len(want.Axes.ValidTime.Leads) {
		differences = append(differences, fmt.Sprintf("lead times hold %d values against %d",
			len(got.Axes.ValidTime.Leads), len(want.Axes.ValidTime.Leads)))
	} else {
		for index := range got.Axes.ValidTime.Leads {
			near(fmt.Sprintf("lead time %d in minutes", index), got.Axes.ValidTime.Leads[index],
				want.Axes.ValidTime.Leads[index], 0)
		}
	}
	if len(got.Axes.ValidTime.Values) != len(want.Axes.ValidTime.Values) {
		differences = append(differences, fmt.Sprintf("valid time holds %d values against %d",
			len(got.Axes.ValidTime.Values), len(want.Axes.ValidTime.Values)))
	} else {
		for index := range got.Axes.ValidTime.Values {
			exact(fmt.Sprintf("valid time %d", index),
				got.Axes.ValidTime.Values[index].UTC().Format(time.RFC3339),
				want.Axes.ValidTime.Values[index].UTC().Format(time.RFC3339))
		}
	}
	// The level is a named scalar in this product, with no coordinate values of its
	// own, so what can disagree is its name, its standard name and how many levels
	// the file stores — not a list of values.
	exact("level axis name", got.Axes.Level.Name, want.Axes.Level.Name)
	exact("level axis standard name", got.Axes.Level.StandardName, want.Axes.Level.StandardName)
	exact("levels", got.Axes.Level.Size, want.Axes.Level.Size)
	exact("earliest valid time", got.Axes.ValidTime.Min.UTC().Format(time.RFC3339), want.Axes.ValidTime.Min.UTC().Format(time.RFC3339))
	exact("latest valid time", got.Axes.ValidTime.Max.UTC().Format(time.RFC3339), want.Axes.ValidTime.Max.UTC().Format(time.RFC3339))
	exact("bounds present", got.Axes.Bounds.Present, want.Axes.Bounds.Present)
	exact("bounds shape", fmt.Sprint(got.Axes.Bounds.Shape), fmt.Sprint(want.Axes.Bounds.Shape))

	near("cell north-south", got.Grid.CellMetres.NorthSouth, want.Grid.CellMetres.NorthSouth, harmonieCellTolerance)
	if len(got.Grid.CellMetres.EastWest) != len(want.Grid.CellMetres.EastWest) {
		differences = append(differences, fmt.Sprintf("east-west cell width reported at %d latitudes against %d",
			len(got.Grid.CellMetres.EastWest), len(want.Grid.CellMetres.EastWest)))
	} else {
		for index := range got.Grid.CellMetres.EastWest {
			one, two := got.Grid.CellMetres.EastWest[index], want.Grid.CellMetres.EastWest[index]
			// The latitude is compared before the distance: two readers can agree on
			// a width while measuring it on different parallels, and then they have
			// not measured the same thing at all.
			near(fmt.Sprintf("latitude of the east-west width measured %d of %d", index+1,
				len(got.Grid.CellMetres.EastWest)), one.Latitude, two.Latitude, 0)
			near(fmt.Sprintf("east-west cell width at latitude %g", one.Latitude), one.Metres, two.Metres, harmonieCellTolerance)
		}
	}
	near("domain north-south", got.Grid.DomainKilometres.NorthSouth, want.Grid.DomainKilometres.NorthSouth, harmonieDomainTolerance)
	near("domain east-west at the centre", got.Grid.DomainKilometres.EastWestAtCentre,
		want.Grid.DomainKilometres.EastWestAtCentre, harmonieDomainTolerance)

	if len(got.Steps) != len(want.Steps) {
		differences = append(differences, fmt.Sprintf("%d steps against %d", len(got.Steps), len(want.Steps)))
		return differences
	}
	for index := range got.Steps {
		one, two := got.Steps[index], want.Steps[index]
		exact(fmt.Sprintf("step %d valid time", index), one.ValidTime, two.ValidTime)
		exact(fmt.Sprintf("step %d covers from", index), one.CoversFrom, two.CoversFrom)
		exact(fmt.Sprintf("step %d covers to", index), one.CoversTo, two.CoversTo)
		exact(fmt.Sprintf("step %d cells", index), one.Cells, two.Cells)
		exact(fmt.Sprintf("step %d known cells", index), one.Known, two.Known)
		exact(fmt.Sprintf("step %d missing cells", index), one.Missing, two.Missing)
		exact(fmt.Sprintf("step %d zero cells", index), one.Zero, two.Zero)
		exact(fmt.Sprintf("step %d positive cells", index), one.Positive, two.Positive)
		// The digests cover every stored value of the step, so agreement here says
		// the two readers saw the same samples — the strongest claim this comparison
		// can make, and the only one that cannot be satisfied by two different
		// readings that happen to summarize alike.
		exact(fmt.Sprintf("step %d value digest", index), one.Digest, two.Digest)
		exact(fmt.Sprintf("step %d value crc32", index), one.CRC32, two.CRC32)
		// Each end of the range is missing or present on its own: a contract that
		// knows the minimum but not the maximum is a contract that did not finish.
		// Each end of the range is present or absent on its own, so a contract that
		// knows one end and not the other is reported rather than dereferenced. In a
		// fixed order, so a failing comparison says the same thing every time.
		for _, end := range []struct {
			name      string
			got, want *float64
		}{{"minimum", one.Min, two.Min}, {"maximum", one.Max, two.Max}} {
			switch {
			case end.got == nil && end.want == nil:
			case end.got == nil || end.want == nil:
				differences = append(differences, fmt.Sprintf("step %d %s: %s against %s",
					index, end.name, formatProbe(end.got), formatProbe(end.want)))
			default:
				near(fmt.Sprintf("step %d %s", index, end.name), *end.got, *end.want, harmonieProbeValueTolerance)
			}
		}
		near(fmt.Sprintf("step %d sum", index), one.Sum, two.Sum, harmonieStepSumTolerance)
	}

	exact("total cells", got.Totals.Cells, want.Totals.Cells)
	exact("total known cells", got.Totals.Known, want.Totals.Known)
	exact("total missing cells", got.Totals.Missing, want.Totals.Missing)
	exact("total zero cells", got.Totals.Zero, want.Totals.Zero)
	exact("total positive cells", got.Totals.Positive, want.Totals.Positive)
	near("total sum", got.Totals.Sum, want.Totals.Sum, harmonieTotalSumTolerance)
	// The run digest is the one claim over every stored value of every step at once,
	// so it belongs beside the sums rather than only in the step loop.
	exact("digest of every stored value", got.Totals.Digest, want.Totals.Digest)

	// Probes are the placement check: two readers that map a row or column
	// differently would summarize the same and disagree here. A reference with no
	// probes proves nothing about placement, so it is itself a difference.
	if len(got.Probes) == 0 || len(want.Probes) == 0 {
		differences = append(differences, fmt.Sprintf("probed %d cells against %d, and a comparison needs cells on both sides",
			len(got.Probes), len(want.Probes)))
	} else if len(got.Probes) != len(want.Probes) {
		differences = append(differences, fmt.Sprintf("probed %d cells against %d", len(got.Probes), len(want.Probes)))
	} else {
		for index := range got.Probes {
			one, two := got.Probes[index], want.Probes[index]
			at := fmt.Sprintf("probe %d at step %d row %d column %d", index, one.Step, one.Row, one.Column)
			exact(at+" place", [3]int{one.Step, one.Row, one.Column}, [3]int{two.Step, two.Row, two.Column})
			near(at+" latitude", one.Latitude, two.Latitude, harmonieAxisTolerance)
			near(at+" longitude", one.Longitude, two.Longitude, harmonieAxisTolerance)
			switch {
			case one.Value == nil || two.Value == nil:
				if one.Value == nil && two.Value == nil {
					continue
				}
				differences = append(differences, fmt.Sprintf("%s holds %v against %v", at, formatProbe(one.Value), formatProbe(two.Value)))
			default:
				near(at+" value", *one.Value, *two.Value, harmonieProbeValueTolerance)
			}
		}
	}
	return differences
}

func formatProbe(value *float64) string {
	if value == nil {
		return "nothing"
	}
	return fmt.Sprintf("%g mm", *value)
}

func printHarmonieComparison(got, want *harmonieContract, differences []string, path string) {
	// Named by producer, not by assumption: a contract written by this program is
	// not an independent reader no matter which flag it arrived on.
	fmt.Printf("comparing %s (%s) with %s (%s)\n",
		filepathBase(path), harmonieGoProducer, want.File.Name, want.Producer)
	if len(differences) == 0 {
		fmt.Printf("identical: %d steps, %d cells, %d probed cells; grid %dx%d at %.3f x %.3f degrees, reference time %s, %s steps\n",
			len(got.Steps), got.Totals.Cells, len(got.Probes), got.Grid.Rows, got.Grid.Columns,
			got.Grid.Latitude.Step, got.Grid.Longitude.Step, got.ReferenceTime.Format(time.RFC3339),
			got.Variable.TimeWindow)
		return
	}
	for _, line := range differences[:min(len(differences), 80)] {
		fmt.Println(" ", line)
	}
	if len(differences) > 80 {
		fmt.Printf("  and %d further differences\n", len(differences)-80)
	}
	fmt.Printf("%d differences\n", len(differences))
}

// dimensionProofLinks names the one proof of axis placement that counts: the reader
// dereferenced the field's own DIMENSION_LIST. Anything weaker — an order inferred
// from netCDF dimension ids, for instance — says how the file numbered its
// dimensions, not which dataset each dimension points at.
const dimensionProofLinks = "hdf5-dimension-list"

func reportHarmonie(built *harmonieContract) {
	fmt.Printf("%s: %s %s (%s), %d steps of %s from %s, grid %dx%d at %.3f x %.3f degrees\n",
		built.File.Name, built.Variable.ShortName, built.Variable.Units, built.Variable.LongName,
		len(built.Steps), built.Variable.TimeWindow, built.ReferenceTime.Format(time.RFC3339),
		built.Grid.Rows, built.Grid.Columns, built.Grid.Latitude.Step, built.Grid.Longitude.Step)
	fmt.Printf("  missing cells %d of %d; zero %d; positive %d; sum %.1f mm\n",
		built.Totals.Missing, built.Totals.Cells, built.Totals.Zero, built.Totals.Positive, built.Totals.Sum)
	fmt.Printf("  cell %.0f m N-S, %.0f..%.0f m E-W across the domain; domain %.1f x %.1f km\n",
		built.Grid.CellMetres.NorthSouth, built.Grid.CellMetres.EastWest[0].Metres,
		built.Grid.CellMetres.EastWest[2].Metres, built.Grid.DomainKilometres.NorthSouth,
		built.Grid.DomainKilometres.EastWestAtCentre)
	fmt.Printf("  digest of every stored value in file order: %s\n", built.Totals.Digest)
}

func printHarmonieTimings(built *harmonieContract) {
	if built.Timings == nil {
		return
	}
	fmt.Printf("open %s, describe %s, field step by step %s, arithmetic %s, one further step %s\n",
		built.Timings.Open, built.Timings.Describe, built.Timings.Field,
		built.Timings.Aggregate, built.Timings.OneStep)
	fmt.Printf("peak RSS %.1f MiB, heap allocated %.0f MiB\n",
		float64(built.Timings.PeakRSSKiB)/1024, float64(built.Timings.TotalAlloc)/(1<<20))
}

func filepathBase(path string) string {
	if index := lastSlash(path); index >= 0 {
		return path[index+1:]
	}
	return path
}

func lastSlash(path string) int {
	for index := len(path) - 1; index >= 0; index-- {
		if path[index] == '/' {
			return index
		}
	}
	return -1
}
