package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/fsutil"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
)

// harmonieCmd reads one HARMONIE Dutch-domain parameter file and answers the
// questions issue Jasper-Ben/RainVector#47 asks of it: what variable this is, which
// hour each step covers, what the grid is in degrees and in metres, and what the
// whole run weighs.
//
// It is a probe, not a product: nothing here normalizes, quantizes or persists a
// forecast, and nothing here is reached by the evaluation path. What it exists to
// settle is whether the pure-Go reader reads this container correctly, and that
// answer is only worth anything because `--reference` compares the result against
// the contract tools/knmi_harmonie/harmonie.py writes from h5py and PROJ. Both
// sides write the shape defined by harmonieContract below, and the comparison
// covers every field that shape claims.
//
// Reading the file is internal/provider/knmi's job — `Harmonie`, the same reader the
// cache ingests with, so this command cannot report one file and ingestion another.
// What belongs here is the contract, the digests, and the metres measured from the
// degrees the reader states.
type harmonieCmd struct {
	File     string `arg:"" help:"The NetCDF-4 parameter file to read." type:"path"`
	Variable string `help:"Which variable to read. Only the accumulation this reader reads can be read at all."`

	Reference string `help:"Compare against the contract written here by tools/knmi_harmonie/harmonie.py." type:"path"`
	Out       string `help:"Write this reader's contract here." type:"path"`
	Measure   bool   `help:"Report open, describe, decode and step timings with peak memory."`
	Stepped   bool   `help:"Decode step by step and nothing else, so the reported peak memory belongs to that shape of work."`

	Provider       string `help:"Which product the file came from, recorded so a later reader can name it." default:"KNMI"`
	Dataset        string `help:"KNMI Open Data dataset the file came from." default:"uwcw-ha-det-nl-s1"`
	DatasetVersion string `help:"Version of that dataset." default:"1.0"`
}

// The contract both sides write. Agreement is exact wherever a value is stored or
// enumerated, and only where arithmetic can genuinely drift is a tolerance stated,
// with its reason, in compareHarmonie.
type harmonieContract struct {
	Schema string `json:"schema"`

	// Producer is which reader wrote this contract. It is part of the file because
	// the whole point of the comparison is that two different programs read the same
	// bytes, and a contract written by this program cannot prove that, whichever
	// flag it happens to arrive on.
	Producer string `json:"producer"`

	File struct {
		Name   string `json:"name"`
		Bytes  int64  `json:"bytes"`
		SHA256 string `json:"sha256"`
		Source struct {
			Provider       string `json:"provider"`
			Dataset        string `json:"dataset"`
			DatasetVersion string `json:"datasetVersion"`
		} `json:"source"`
	} `json:"file"`

	// ReferenceTime is the model run every step is measured from.
	ReferenceTime time.Time `json:"referenceTime"`

	// Globals are the file's own statements about its provenance. model_version in
	// particular is the only place the HARMONIE cycle is written down; the catalogue
	// says only "most recent cycle".
	Globals struct {
		Institution  string `json:"institution"`
		Source       string `json:"source"`
		ModelVersion string `json:"modelVersion"`
		Title        string `json:"title"`
		Conventions  string `json:"conventions"`
		ForecastRun  string `json:"forecastRun"`
		// TimeFormat is how the product writes a reference time, which is also how a
		// file name names its run; Software is the netCDF and HDF5 versions the file
		// reports having been written by.
		TimeFormat string `json:"timeFormat"`
		Software   string `json:"software"`
	} `json:"globals"`

	Variable struct {
		Name                string   `json:"name"`
		ShortName           string   `json:"shortName"`
		StandardName        string   `json:"standardName"`
		LongName            string   `json:"longName"`
		Units               string   `json:"units"`
		TimeWindow          string   `json:"timeWindow"`
		LevelDimension      string   `json:"levelDimension"`
		FillValue           string   `json:"fillValue"`
		Shape               []int    `json:"shape"`
		DimensionOrder      []string `json:"dimensionOrder"`
		DimensionOrderProof string   `json:"dimensionOrderProof"`
	} `json:"variable"`

	// Grid separates what the file states from what that statement is worth on the
	// ground. cellMetres and domainKilometres are measured with the radius the
	// file's own grid mapping gives, which is a different Earth than the
	// catalogue's EPSG:4326; the reference reader measures the same distances with
	// PROJ, so agreement is evidence rather than tautology. The axes are kept whole,
	// because first, last and step cannot show a gap, a duplicate or an uneven
	// interior.
	Grid struct {
		Rows     int `json:"rows"`
		Columns  int `json:"columns"`
		Latitude struct {
			Name  string    `json:"name"`
			Units string    `json:"units"`
			First float64   `json:"first"`
			Last  float64   `json:"last"`
			Step  float64   `json:"step"`
			Size  int       `json:"size"`
			Even  bool      `json:"even"`
			Axis  []float64 `json:"axis"`
		} `json:"latitude"`
		Longitude struct {
			Name  string    `json:"name"`
			Units string    `json:"units"`
			First float64   `json:"first"`
			Last  float64   `json:"last"`
			Step  float64   `json:"step"`
			Size  int       `json:"size"`
			Even  bool      `json:"even"`
			Axis  []float64 `json:"axis"`
		} `json:"longitude"`
		GridMapping struct {
			Name              string  `json:"name"`
			GridMappingName   string  `json:"gridMappingName"`
			Proj4Params       string  `json:"proj4Params"`
			EarthRadiusMetres float64 `json:"earthRadiusMetres"`
		} `json:"gridMapping"`
		CellMetres struct {
			NorthSouth float64 `json:"northSouth"`
			EastWest   []struct {
				Latitude float64 `json:"latitude"`
				Metres   float64 `json:"metres"`
			} `json:"eastWest"`
		} `json:"cellMetres"`
		DomainKilometres struct {
			NorthSouth       float64 `json:"northSouth"`
			EastWestAtCentre float64 `json:"eastWestAtCentre"`
		} `json:"domainKilometres"`
	} `json:"grid"`

	// Axes names the variables the probe resolved and used, so a reader can check
	// the same ones. NetCDF-4 stores dimension identities as references rather than
	// names, so nothing here claims a dimension table the file does not carry.
	Axes struct {
		ValidTime struct {
			Name     string      `json:"name"`
			Units    string      `json:"units"`
			Calendar string      `json:"calendar"`
			Size     int         `json:"size"`
			Min      time.Time   `json:"min"`
			Max      time.Time   `json:"max"`
			Leads    []float64   `json:"leads"`
			Values   []time.Time `json:"values"`
		} `json:"validTime"`
		ReferenceTime struct {
			Name  string `json:"name"`
			Units string `json:"units"`
			Size  int    `json:"size"`
		} `json:"referenceTime"`
		Level struct {
			Name         string `json:"name"`
			StandardName string `json:"standardName"`
			Size         int    `json:"size"`
		} `json:"level"`
		Bounds struct {
			Name    string `json:"name"`
			Present bool   `json:"present"`
			Shape   []int  `json:"shape"`
		} `json:"bounds"`
	} `json:"axes"`

	Steps  []harmonieStep `json:"steps"`
	Totals harmonieTotals `json:"totals"`

	// Probes are whole cells, so that agreement is claimed for a particular place
	// and hour rather than only for summaries that two wrong readings could share.
	Probes []harmonieProbe `json:"probes"`

	// Timings never reaches a contract file, so a contract written with --measure
	// compares equal to one written without it.
	Timings *harmonieTimings `json:"-"`
}

type harmonieTotals struct {
	Cells    int     `json:"cells"`
	Known    int     `json:"known"`
	Missing  int     `json:"missing"`
	Zero     int     `json:"zero"`
	Positive int     `json:"positive"`
	Sum      float64 `json:"sum"`
	// Digest hashes every stored value of every step in file order, so it covers the
	// missing cells too, as the bytes the file holds. It is defined over the values
	// rather than over any one way of reading them, which is what lets this reader's
	// step-by-step digest be compared with the whole-field digest the Python reader
	// writes: agreement between two readers of one file is the result, and a digest
	// that depended on the shape of the reading could not state it.
	Digest string `json:"digest"`
}

type harmonieStep struct {
	Index      int    `json:"index"`
	ValidTime  string `json:"validTime"`
	CoversFrom string `json:"coversFrom"`
	CoversTo   string `json:"coversTo"`
	Cells      int    `json:"cells"`
	Known      int    `json:"known"`
	Missing    int    `json:"missing"`
	Zero       int    `json:"zero"`
	Positive   int    `json:"positive"`
	// Min and Max are null when the step holds no value at all, because no number
	// means "no range" and survives JSON.
	Min    *float64 `json:"min"`
	Max    *float64 `json:"max"`
	Sum    float64  `json:"sum"`
	Digest string   `json:"digest"`
	CRC32  uint32   `json:"crc32"`
}

// harmonieProbe is one cell. A cell holding no value is null: a bare NaN is not a
// JSON value, and a contract that cannot be parsed cannot be compared.
type harmonieProbe struct {
	Step      int      `json:"step"`
	Row       int      `json:"row"`
	Column    int      `json:"column"`
	Latitude  float64  `json:"latitude"`
	Longitude float64  `json:"longitude"`
	Value     *float64 `json:"value"`
}

type harmonieTimings struct {
	Open string `json:"open"`
	// Describe is opening the file and settling what it is, which is where every
	// refusal in this product's file is decided.
	Describe string `json:"describe"`
	// Field is the whole run, read one step at a time: the reader this command uses
	// has no whole-field read, and the number a device budget is compared against
	// belongs to the shape of work that was actually done.
	Field      string `json:"field"`
	Aggregate  string `json:"aggregate"`
	OneStep    string `json:"oneStep"`
	PeakRSSKiB int64  `json:"peakRssKiB"`
	TotalAlloc uint64 `json:"totalAllocBytes"`
}

const (
	harmonieContractSchema = "rainvector-harmonie-contract/v2"
	// harmonieGoProducer names this reader in a contract it writes, so that a
	// contract cannot quietly become its own reference.
	harmonieGoProducer = "pure-go-hdf5-reader"

	// maxHarmonieContractBytes bounds a contract, which is summaries plus coordinate
	// vectors and so a few hundred kilobytes.
	maxHarmonieContractBytes = 8 << 20

	// maxHarmonieBytes bounds the NetCDF input before anything is decoded, at the
	// same ceiling the reader itself enforces: asking for the bytes of a file the
	// reader would refuse is the thing being refused, so the probe stops at the door.
	// One precipitation file of this product measured 10,849,992 bytes, and the
	// alternative product ships 962 MB tarballs, so anything far past 32 MiB is a
	// wrong URL rather than a forecast.
	maxHarmonieBytes = 32 << 20

	// The probe set both readers place identically: nine fixed places on the grid at
	// every twelfth step, and the first cells of the first step that hold water. A
	// corner is where an inverted axis shows itself; the wet cells show that a
	// nonzero value is the same value in the same place.
	harmonieProbeStride   = 12
	harmonieProbeWetCells = 6
)

func (cmd *harmonieCmd) Run() error {
	for _, pair := range [][2]string{{cmd.Out, cmd.Reference}, {cmd.Out, cmd.File}} {
		if pair[0] != "" && samePath(pair[0], pair[1]) {
			return fmt.Errorf("--out would overwrite %s, which would destroy the file the comparison is about", filepathBase(pair[1]))
		}
	}
	if cmd.Stepped && cmd.Out != "" {
		// Stepped mode writes no contract: it measures how long decoding takes when
		// nothing is held, so an --out would silently produce nothing.
		return fmt.Errorf("--out cannot be combined with --stepped, which records no contract")
	}
	if cmd.Stepped && cmd.Reference != "" {
		// Stepped mode exists to measure one shape of work; making it also compare
		// would mean holding two readings at once, and making it silently skip the
		// comparison would mean answering a question it was not asked.
		return fmt.Errorf("--reference cannot be combined with --stepped, which measures decoding rather than agreement")
	}
	// The reference is read before anything is written, so a failed comparison
	// cannot have destroyed the contract it was meant to check.
	var want *harmonieContract
	if cmd.Reference != "" {
		read, err := readHarmonieContract(cmd.Reference)
		if err != nil {
			return err
		}
		if read.Producer == harmonieGoProducer {
			return fmt.Errorf("%s was written by this reader, so comparing with it would prove that this program agrees with itself", cmd.Reference)
		}
		if read.Producer == "" {
			return fmt.Errorf("%s does not say which reader wrote it, so this comparison cannot claim to be between two readers", cmd.Reference)
		}
		want = read
	}
	if cmd.Stepped {
		return decodeHarmonieStepped(cmd)
	}
	built, err := buildHarmonie(cmd.File, cmd.Variable, cmd.Provider, cmd.Dataset, cmd.DatasetVersion, cmd.Measure)
	if err != nil {
		return err
	}
	if cmd.Out != "" {
		if err := writeHarmonieContract(cmd.Out, built); err != nil {
			return err
		}
	}
	if want != nil {
		differences := compareHarmonie(built, want)
		printHarmonieComparison(built, want, differences, cmd.File)
		if len(differences) > 0 {
			// Nonzero exit for a nonzero disagreement: the caller asked whether the
			// two readers say the same thing, and "no" is a failure, not a note.
			return fmt.Errorf("%d differences between the pure-Go reader and the reference reader on %s",
				len(differences), filepath.Base(cmd.File))
		}
	} else {
		reportHarmonie(built)
	}
	if cmd.Measure {
		printHarmonieTimings(built)
	}
	return nil
}

// harmonieDataset is the one product whose files this command can read as a
// longer-range forecast rather than as a radar product. Its identity is also the
// default the probe records in a contract, because a file of this product does not
// name the dataset it came from: the catalogue does.
const (
	harmonieDataset  = knmi.LongerRangeDataset
	harmonieProvider = knmi.Provider
)

// samePath answers whether two names would write the same file. The obvious answer,
// comparing cleaned absolute paths, misses a symlink or a bind mount, and writing a
// contract over the file it was read from is exactly the mistake worth refusing.
// So names that differ after cleaning are asked of the filesystem instead.
func samePath(one, two string) bool {
	first, errOne := filepath.Abs(one)
	second, errTwo := filepath.Abs(two)
	if errOne != nil || errTwo != nil {
		return false
	}
	if filepath.Clean(first) == filepath.Clean(second) {
		return true
	}
	// A file that does not exist yet has no identity to look up, which is the usual
	// case for --out: an absent name is only the same file as another by spelling.
	left, leftErr := os.Stat(one)
	right, rightErr := os.Stat(two)
	if leftErr != nil || rightErr != nil {
		return false
	}
	return os.SameFile(left, right)
}

func readHarmonieContract(path string) (*harmonieContract, error) {
	// A contract is small — a few hundred kilobytes of summaries and coordinate
	// vectors. Reading an unbounded file into memory because someone pointed the
	// flag at something else is not what this command is for.
	raw, err := fsutil.ReadLimited(path, maxHarmonieContractBytes)
	if err != nil {
		return nil, err
	}
	contract := &harmonieContract{}
	if err := json.Unmarshal(raw, contract); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if contract.Schema != harmonieContractSchema {
		return nil, fmt.Errorf("%s is a %q contract, and this command compares %q contracts",
			path, contract.Schema, harmonieContractSchema)
	}
	return contract, nil
}

func writeHarmonieContract(path string, contract *harmonieContract) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	// Timings carries json:"-", so marshalling writes the comparable contract and
	// nothing else.
	raw, err := json.MarshalIndent(contract, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}

// openHarmonieFile takes a parameter file into memory within the bound above, and
// says how long that took. The reading happens once, before the reader is handed
// anything, so the bytes a digest is taken over are the bytes decoded.
func openHarmonieFile(path string) (time.Duration, []byte, error) {
	started := time.Now()
	raw, err := fsutil.ReadLimited(path, maxHarmonieBytes)
	if err != nil {
		return 0, nil, fmt.Errorf("read %s: %w", path, err)
	}
	return time.Since(started), raw, nil
}

// decodeHarmonieStepped reads every step of the parameter in its own slice and
// nothing else, in a process that never holds the whole field. This is the shape of
// work a snapshot encoder or an evaluation loop makes, so the peak memory it
// reports is the number a device budget is compared against.
func decodeHarmonieStepped(cmd *harmonieCmd) error {
	opened, raw, err := openHarmonieFile(cmd.File)
	if err != nil {
		return err
	}
	file, err := knmi.OpenHarmonie(filepath.Base(cmd.File), raw)
	if err != nil {
		return err
	}
	defer file.Close()
	steps := file.Steps()

	var sum float64
	var known, missing, cells int64
	digest := sha256.New()
	crc := crc32.NewIEEE()
	encoded := make([]byte, 4)
	var decoding, aggregating time.Duration
	for _, step := range steps {
		at := time.Now()
		values, err := file.Samples(step.Index)
		decoding += time.Since(at)
		if err != nil {
			return err
		}
		at = time.Now()
		for _, value := range values {
			binary.LittleEndian.PutUint32(encoded, encodeValue(value))
			digest.Write(encoded)
			crc.Write(encoded)
			// A cell holds nothing exactly when it is not a number, which is the one
			// missing-value rule both readers implement; the reader has already turned
			// the file's fill value and any non-finite value into that.
			if math.IsNaN(value) {
				missing++
				continue
			}
			known++
			sum += value
		}
		aggregating += time.Since(at)
		cells += int64(len(values))
	}
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	rss, err := peakRSSKiB()
	if err != nil {
		return err
	}
	fmt.Printf("%s: %d steps, %d cells, in %s (%s decoding, %s arithmetic): %.1f mm over %d known cells, %d missing\n",
		filepath.Base(cmd.File), len(steps), cells, (decoding + aggregating).Round(time.Millisecond),
		decoding.Round(time.Millisecond), aggregating.Round(time.Microsecond), sum, known, missing)
	fmt.Printf("  digest of every stored value in file order: %x\n", digest.Sum(nil))
	fmt.Printf("  open %s; peak RSS %.1f MiB; heap allocated %.0f MiB\n",
		opened.Round(time.Millisecond), float64(rss)/1024, float64(stats.TotalAlloc)/(1<<20))
	return nil
}

// buildHarmonie reads one parameter file and states everything the contract claims
// about it.
//
// The reading belongs to internal/provider/knmi, which is also what the cache
// ingests: the module has one HARMONIE reader, so this command cannot disagree with
// ingestion about what a file says. What belongs here is the contract — its shape,
// its digests, and the metres measured from the degrees the file states — because
// those are what `--reference` puts against the statement h5py and PROJ wrote, and a
// comparison is only worth anything when the two sides each did the measuring.
func buildHarmonie(path, variable, provider, dataset, datasetVersion string, measure bool) (*harmonieContract, error) {
	if variable != "" && variable != knmi.LongerRangeVariable {
		// This command once read whichever four-dimensional field a file happened to
		// hold. The reader behind it now decodes the one parameter whose hours a trip
		// needs, and a flag that had quietly stopped meaning anything would be worse
		// than one that says when it cannot be honoured.
		return nil, fmt.Errorf("%q cannot be read: this reader reads %s, the one parameter of %s that accumulates an hour of precipitation",
			variable, knmi.LongerRangeVariable, knmi.LongerRangeDataset)
	}
	opened, raw, err := openHarmonieFile(path)
	if err != nil {
		return nil, err
	}
	described := time.Now()
	file, err := knmi.OpenHarmonie(filepath.Base(path), raw)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	describe := time.Since(described)

	contract := &harmonieContract{Schema: harmonieContractSchema, Producer: harmonieGoProducer}
	contract.File.Name = file.Source().Name
	contract.File.Bytes = file.Source().Bytes
	contract.File.SHA256 = file.Source().SHA256
	contract.File.Source.Provider = provider
	contract.File.Source.Dataset = dataset
	contract.File.Source.DatasetVersion = datasetVersion

	stated := file.Statement()
	contract.ReferenceTime = file.ReferenceTime()
	contract.Globals.Institution = stated.Institution
	contract.Globals.Source = stated.Source
	contract.Globals.ModelVersion = stated.ModelVersion
	contract.Globals.Title = stated.Title
	contract.Globals.Conventions = stated.Conventions
	contract.Globals.ForecastRun = stated.ForecastRun
	contract.Globals.TimeFormat = stated.TimeFormat
	contract.Globals.Software = stated.Software

	steps, rows, columns := file.Steps(), file.Rows(), file.Columns()
	contract.Variable.Name = file.Variable()
	contract.Variable.ShortName = stated.ShortName
	contract.Variable.StandardName = stated.StandardName
	contract.Variable.LongName = stated.LongName
	contract.Variable.Units = stated.Units
	contract.Variable.TimeWindow = stated.TimeWindow
	contract.Variable.LevelDimension = stated.Level
	// The reader refuses a fill value that is a number, so the file either declared
	// NaN or declared nothing, and either way the rule `Samples` applies is NaN.
	contract.Variable.FillValue = "NaN"
	// One level, at the ground: the reader refuses a field stored at any other count.
	contract.Variable.Shape = []int{len(steps), 1, rows, columns}
	contract.Variable.DimensionOrder = file.DimensionOrder()
	// What that order is worth: the reader reads netCDF-4's `_Netcdf4Dimid` from each
	// axis and requires the ids to line up with the shape, but it cannot follow the
	// field's own `DIMENSION_LIST` references, so it does not claim to have seen which
	// dataset each dimension points at. The reference reader does, and its contract
	// says so; the comparison insists on that, so the placement of rows against axes
	// is proven by the side that can prove it rather than by an agreement.
	contract.Variable.DimensionOrderProof = "netcdf4-dimension-ids"

	latitudes, longitudes := file.Lats(), file.Lons()
	contract.Grid.Rows, contract.Grid.Columns = rows, columns
	contract.Grid.Latitude.Name, contract.Grid.Longitude.Name = "latitude", "longitude"
	contract.Grid.Latitude.Units, contract.Grid.Longitude.Units = stated.LatitudeUnits, stated.LongitudeUnits
	contract.Grid.Latitude.Axis, contract.Grid.Longitude.Axis = latitudes, longitudes
	contract.Grid.Latitude.Size, contract.Grid.Longitude.Size = rows, columns
	contract.Grid.Latitude.First, contract.Grid.Latitude.Last, contract.Grid.Latitude.Step =
		latitudes[0], latitudes[rows-1], file.LatStep()
	contract.Grid.Longitude.First, contract.Grid.Longitude.Last, contract.Grid.Longitude.Step =
		longitudes[0], longitudes[columns-1], file.LonStep()
	// Both axes are recorded as evenly spaced because an axis that was not was
	// refused on the way here: the reader measures the step across the whole axis and
	// refuses any increment that departs from it by more than a hundredth of a cell.
	contract.Grid.Latitude.Even, contract.Grid.Longitude.Even = true, true
	contract.Grid.GridMapping.Name = file.GridMapping()
	contract.Grid.GridMapping.GridMappingName = stated.GridMappingName
	contract.Grid.GridMapping.Proj4Params = stated.Proj4Params
	radius := file.EarthRadiusMetres()
	contract.Grid.GridMapping.EarthRadiusMetres = radius

	// Everything the steps are measured against has now been read, and refused if it
	// was wrong: a wrong shape, axis or grid fails here rather than becoming a wrong
	// number below.
	at := time.Now()
	values := make([]float64, 0, len(steps)*rows*columns)
	for _, step := range steps {
		one, err := file.Samples(step.Index)
		if err != nil {
			return nil, err
		}
		values = append(values, one...)
	}
	field := time.Since(at)

	aggregated := time.Now()
	perStep := rows * columns
	encoded := make([]byte, 4)
	runDigest := sha256.New()
	for index := range steps {
		step := values[index*perStep : (index+1)*perStep]
		one := harmonieStep{Index: index, Cells: len(step),
			ValidTime:  steps[index].To.Format(time.RFC3339),
			CoversFrom: steps[index].From.Format(time.RFC3339),
			CoversTo:   steps[index].To.Format(time.RFC3339)}
		minimum, maximum := math.Inf(1), math.Inf(-1)
		digest := sha256.New()
		crc := crc32.NewIEEE()
		for _, value := range step {
			binary.LittleEndian.PutUint32(encoded, encodeValue(value))
			digest.Write(encoded)
			runDigest.Write(encoded)
			crc.Write(encoded)
			if math.IsNaN(value) {
				one.Missing++
				continue
			}
			one.Known++
			one.Sum += value
			switch {
			case value == 0:
				one.Zero++
			case value > 0:
				one.Positive++
			}
			if value < minimum {
				minimum = value
			}
			if value > maximum {
				maximum = value
			}
		}
		if one.Known > 0 {
			one.Min, one.Max = &minimum, &maximum
		}
		one.Digest = hex.EncodeToString(digest.Sum(nil))
		one.CRC32 = crc.Sum32()
		contract.Steps = append(contract.Steps, one)
		contract.Totals.Cells += one.Cells
		contract.Totals.Known += one.Known
		contract.Totals.Missing += one.Missing
		contract.Totals.Zero += one.Zero
		contract.Totals.Positive += one.Positive
		contract.Totals.Sum += one.Sum
	}
	contract.Totals.Digest = hex.EncodeToString(runDigest.Sum(nil))
	aggregate := time.Since(aggregated)

	middle := (latitudes[0] + latitudes[rows-1]) / 2
	contract.Grid.CellMetres.NorthSouth = greatCircleMetres(radius, latitudes[0], 0, latitudes[1], 0)
	for _, where := range []float64{latitudes[0], middle, latitudes[rows-1]} {
		contract.Grid.CellMetres.EastWest = append(contract.Grid.CellMetres.EastWest, struct {
			Latitude float64 `json:"latitude"`
			Metres   float64 `json:"metres"`
		}{Latitude: where, Metres: greatCircleMetres(radius, where, longitudes[0], where, longitudes[1])})
	}
	contract.Grid.DomainKilometres.NorthSouth = greatCircleMetres(radius, latitudes[0], 0,
		latitudes[rows-1], 0) / 1000
	contract.Grid.DomainKilometres.EastWestAtCentre = greatCircleMetres(radius, middle, longitudes[0],
		middle, longitudes[columns-1]) / 1000

	// The probes sit on the coordinate vectors the reader already verified, not on
	// axes chosen again by length: on a square grid a file whose rows were attached to
	// longitudes would otherwise have both probe axes be longitude.
	probes, err := harmonieProbes(values, len(steps), rows, columns, latitudes, longitudes)
	if err != nil {
		return nil, err
	}
	contract.Probes = probes

	contract.Axes.ValidTime.Name = stated.ValidTimeAxis
	contract.Axes.ValidTime.Units = stated.ValidTimeUnits
	contract.Axes.ValidTime.Calendar = stated.Calendar
	contract.Axes.ValidTime.Size = len(steps)
	contract.Axes.ReferenceTime.Name = stated.ReferenceTimeAxis
	contract.Axes.ReferenceTime.Units = stated.ReferenceTimeUnits
	// The reference time is one scalar of the same epoch as the labels, which is the
	// only shape this reader accepts; a file that stored several would have been
	// refused rather than averaged.
	contract.Axes.ReferenceTime.Size = 1
	contract.Axes.Level.Name = stated.Level
	contract.Axes.Level.StandardName = stated.LevelStandardName
	contract.Axes.Level.Size = 1
	contract.Axes.Bounds.Name = stated.Bounds
	contract.Axes.Bounds.Present = stated.Bounds != ""
	// A bounds variable's shape is not recorded, because nothing here reads bounds:
	// the width of a step comes from the variable's own time_window, and neither time
	// quantity of this product has a bounds variable to read it from.
	for _, step := range steps {
		contract.Axes.ValidTime.Values = append(contract.Axes.ValidTime.Values, step.To)
		contract.Axes.ValidTime.Leads = append(contract.Axes.ValidTime.Leads,
			step.To.Sub(contract.ReferenceTime).Minutes())
	}
	contract.Axes.ValidTime.Min = steps[0].To
	contract.Axes.ValidTime.Max = steps[len(steps)-1].To

	if measure {
		at = time.Now()
		if _, err := file.Samples(len(steps) - 1); err != nil {
			return nil, err
		}
		oneStep := time.Since(at)
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		rss, err := peakRSSKiB()
		if err != nil {
			return nil, err
		}
		contract.Timings = &harmonieTimings{
			Open: opened.Round(time.Millisecond).String(), Describe: describe.Round(time.Microsecond).String(),
			Field: field.Round(time.Millisecond).String(), Aggregate: aggregate.Round(time.Millisecond).String(),
			OneStep: oneStep.Round(time.Millisecond).String(), PeakRSSKiB: rss, TotalAlloc: stats.TotalAlloc,
		}
	}
	return contract, nil
}

// harmonieProbes reads whole cells at the corners, the edge midpoints, the centre,
// the first wet cells of the first step, and the centre of every twelfth step.
// Corners are where an inverted axis would show itself; the wet cells prove that a
// nonzero value is the same value on both sides.
func harmonieProbes(values []float64, steps, rows, columns int, latitudes, longitudes []float64) ([]harmonieProbe, error) {
	if len(latitudes) != rows || len(longitudes) != columns {
		return nil, fmt.Errorf("probing %d latitudes and %d longitudes for a %dx%d grid would place every cell somewhere else",
			len(latitudes), len(longitudes), rows, columns)
	}
	if len(values) != steps*rows*columns {
		return nil, fmt.Errorf("probing %d values for %d steps of %dx%d cells, which is %d values",
			len(values), steps, rows, columns, steps*rows*columns)
	}
	perStep := rows * columns
	var probes []harmonieProbe
	add := func(step, row, column int) {
		if step >= steps || row >= rows || column >= columns || row < 0 || column < 0 {
			return
		}
		value := values[step*perStep+row*columns+column]
		probe := harmonieProbe{Step: step, Row: row, Column: column,
			Latitude: latitudes[row], Longitude: longitudes[column]}
		if !math.IsNaN(value) {
			probe.Value = &value
		}
		probes = append(probes, probe)
	}
	for step := 0; step < steps; step += harmonieProbeStride {
		for _, place := range [][2]int{{0, 0}, {0, columns - 1}, {rows - 1, 0}, {rows - 1, columns - 1},
			{rows / 2, 0}, {rows / 2, columns - 1}, {0, columns / 2}, {rows - 1, columns / 2}, {rows / 2, columns / 2}} {
			add(step, place[0], place[1])
		}
	}
	// The first cells of the first step that hold water at all, in raster order:
	// summaries can agree while a single wet cell is read from the wrong place.
	found := 0
	for index, value := range values[:perStep] {
		if math.IsNaN(value) || value == 0 {
			continue
		}
		add(0, index/columns, index%columns)
		if found++; found == harmonieProbeWetCells {
			break
		}
	}
	return probes, nil
}

// encodeValue writes a value as the four bytes of a float32, which is what the file
// stores. A missing value is written as the canonical quiet NaN whatever bit pattern
// the file happened to carry, because the pattern of a NaN is not a measurement, and
// two readers that disagreed about it would disagree about a digest for a reason that
// says nothing about the weather.
func encodeValue(value float64) uint32 {
	if math.IsNaN(value) {
		return 0x7FC00000
	}
	return math.Float32bits(float32(value))
}

func greatCircleMetres(radius, lat1, lon1, lat2, lon2 float64) float64 {
	phi1, phi2 := lat1*math.Pi/180, lat2*math.Pi/180
	deltaPhi, deltaLambda := (lat2-lat1)*math.Pi/180, (lon2-lon1)*math.Pi/180
	h := math.Sin(deltaPhi/2)*math.Sin(deltaPhi/2) +
		math.Cos(phi1)*math.Cos(phi2)*math.Sin(deltaLambda/2)*math.Sin(deltaLambda/2)
	return 2 * radius * math.Asin(math.Min(1, math.Sqrt(h)))
}
