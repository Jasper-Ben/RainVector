package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/fsutil"
	"github.com/scigolib/hdf5"
)

// harmonieCmd reads one HARMONIE Dutch-domain parameter file with the pure-Go
// HDF5 reader and answers the questions issue Jasper-Ben/RainVector#47 asks of it:
// what variable this is, which hour each step covers, what the grid is in degrees
// and in metres, and what the whole run weighs.
//
// It is a probe, not a product: nothing here normalizes, quantizes or persists a
// forecast, and nothing here is reached by the evaluation path. What it exists to
// settle is whether the pure-Go reader reads this container correctly, and that
// answer is only worth anything because `--reference` compares the result against
// the contract tools/knmi_harmonie/harmonie.py writes from h5py and PROJ. Both
// sides write the shape defined by harmonieContract below, and the comparison
// covers every field that shape claims.
type harmonieCmd struct {
	File     string `arg:"" help:"The NetCDF-4 parameter file to read." type:"path"`
	Variable string `help:"Which variable to read. Required when a file holds more than one four-dimensional field."`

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
	// missing cells too, as the bytes the file holds. Reading the whole field and
	// reading it step by step have to reach the same digest, because a device is
	// allowed to do either.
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
	Open       string `json:"open"`
	Describe   string `json:"describe"`
	WholeField string `json:"wholeField"`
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

	// maxHarmonieBytes bounds the NetCDF input before anything is decoded. One
	// parameter file of this product is about 11 MB and the largest single-parameter
	// file of a run measured 56 MB; the alternative product ships 962 MB tarballs. The
	// bound is what stops a wrong URL from filling a phone, and it is also the bound
	// the HDF5 reader works under, because OpenReader takes the file length as the
	// boundary of what it may read.
	maxHarmonieBytes = 256 << 20

	// maxHarmonieCells bounds the decoded field. 64 million float64 is 512 MB, far
	// above the 9.1 million cells this product holds and far above what a phone
	// should be asked for.
	maxHarmonieCells = 64 << 20

	// maxHarmonieReadBytes bounds what one read may allocate for data the file's
	// metadata does not bound. The library's own default is architecture-dependent —
	// 4 GiB on a 64-bit platform, 512 MiB on a 32-bit one — and a probe whose point
	// is a number a phone can be checked against should not inherit that. A
	// legitimate whole-field read of this product allocates about 73 MB of float64.
	maxHarmonieReadBytes = 512 << 20

	// maxHarmonieLead refuses a step claiming a time no model run reaches: anything
	// past ten days from the reference time is a misread axis, not a forecast.
	maxHarmonieLead = 240 * time.Hour

	// The probe set both readers place identically: nine fixed places on the grid at
	// every twelfth step, and the first cells of the first step that hold water. A
	// corner is where an inverted axis shows itself; the wet cells show that a
	// nonzero value is the same value in the same place.
	harmonieProbeStride   = 12
	harmonieProbeWetCells = 6
)

// cfUnitSeconds and cfEpoch are the only CF time form this reader accepts. A
// different epoch would shift every timestamp in the file while leaving the
// arithmetic looking self-consistent, which is the kind of wrong a reader must
// refuse rather than produce quietly.
const (
	cfUnitSeconds  = "seconds since "
	cfEpochExample = "1970-01-01T00:00:00Z"
	cfCalendar     = "proleptic_gregorian"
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
	harmonieDataset  = "uwcw-ha-det-nl-s1"
	harmonieProvider = "KNMI"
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

// decodeHarmonieStepped reads every step of the parameter in its own slice and
// nothing else, in a process that never holds the whole field. This is the shape of
// work a snapshot encoder or an evaluation loop makes, so the peak memory it
// reports is the number a device budget is compared against.
func decodeHarmonieStepped(cmd *harmonieCmd) error {
	opened, raw, err := openHarmonieFile(cmd.File)
	if err != nil {
		return err
	}
	file, err := openHarmonie(cmd.File, raw, cmd.Variable)
	if err != nil {
		return err
	}
	defer file.handle.Close()
	steps := file.shape[0]

	var sum float64
	var known, missing, cells int64
	digest := sha256.New()
	crc := crc32.NewIEEE()
	encoded := make([]byte, 4)
	var decoding, aggregating time.Duration
	for index := range steps {
		at := time.Now()
		values, err := readHarmonieStep(file, index)
		decoding += time.Since(at)
		if err != nil {
			return err
		}
		at = time.Now()
		for _, value := range values {
			binary.LittleEndian.PutUint32(encoded, encodeValue(value))
			digest.Write(encoded)
			crc.Write(encoded)
			if harmonieMissing(value, file.fill) {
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
		filepath.Base(cmd.File), steps, cells, (decoding + aggregating).Round(time.Millisecond),
		decoding.Round(time.Millisecond), aggregating.Round(time.Microsecond), sum, known, missing)
	fmt.Printf("  digest of every stored value in file order: %x\n", digest.Sum(nil))
	fmt.Printf("  open %s; peak RSS %.1f MiB; heap allocated %.0f MiB\n",
		opened.Round(time.Millisecond), float64(rss)/1024, float64(stats.TotalAlloc)/(1<<20))
	return nil
}

// buildHarmonie reads one parameter file with the pure-Go reader.
func buildHarmonie(path, variable, provider, dataset, datasetVersion string, measure bool) (*harmonieContract, error) {
	opened, raw, err := openHarmonieFile(path)
	if err != nil {
		return nil, err
	}
	contract := &harmonieContract{Schema: harmonieContractSchema, Producer: harmonieGoProducer}
	contract.File.Name = filepath.Base(path)
	contract.File.Bytes = int64(len(raw))
	contract.File.SHA256 = fmt.Sprintf("%x", sha256.Sum256(raw))
	contract.File.Source.Provider = provider
	contract.File.Source.Dataset = dataset
	contract.File.Source.DatasetVersion = datasetVersion

	file, err := openHarmonie(path, raw, variable)
	if err != nil {
		return nil, err
	}
	defer file.handle.Close()
	steps, rows, columns := file.shape[0], file.shape[2], file.shape[3]

	described := time.Now()
	if err := readHarmonieGlobals(contract, file); err != nil {
		return nil, err
	}
	if err := readHarmonieVariable(contract, file); err != nil {
		return nil, err
	}
	if err := readHarmonieGrid(contract, file); err != nil {
		return nil, err
	}
	if err := readHarmonieAxes(contract, file); err != nil {
		return nil, err
	}
	interval, err := harmonieInterval(contract)
	if err != nil {
		return nil, err
	}
	describe := time.Since(described)

	// Everything the steps are measured against has now been read, and refused if
	// it was wrong: a wrong shape, axis or grid fails here rather than becoming a
	// wrong number below.
	at := time.Now()
	chosen, err := file.field.ReadSlice([]uint64{0, 0, 0, 0},
		[]uint64{uint64(steps), uint64(file.shape[1]), uint64(rows), uint64(columns)})
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", file.name, err)
	}
	values, err := asFloat64(file.name, chosen)
	if err != nil {
		return nil, err
	}
	wholeField := time.Since(at)
	if len(values) != steps*file.shape[1]*rows*columns {
		return nil, fmt.Errorf("%s came back with %d values, want %d",
			file.name, len(values), steps*file.shape[1]*rows*columns)
	}

	aggregated := time.Now()
	perStep := rows * columns
	encoded := make([]byte, 4)
	runDigest := sha256.New()
	for index := range steps {
		step := values[index*perStep : (index+1)*perStep]
		one := harmonieStep{Index: index, Cells: len(step),
			ValidTime:  contract.Axes.ValidTime.Values[index].Format(time.RFC3339),
			CoversFrom: contract.Axes.ValidTime.Values[index].Add(-interval).Format(time.RFC3339),
			CoversTo:   contract.Axes.ValidTime.Values[index].Format(time.RFC3339)}
		minimum, maximum := math.Inf(1), math.Inf(-1)
		digest := sha256.New()
		crc := crc32.NewIEEE()
		for _, value := range step {
			binary.LittleEndian.PutUint32(encoded, encodeValue(value))
			digest.Write(encoded)
			runDigest.Write(encoded)
			crc.Write(encoded)
			if harmonieMissing(value, file.fill) {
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

	// The probes sit on the coordinate vectors the grid resolution already verified,
	// not on axes chosen again by length: on this square grid a file whose
	// `coordinates` attribute listed longitude before latitude would otherwise have
	// both probe axes be longitude.
	probes, err := harmonieProbes(values, file, contract.Grid.Latitude.Axis, contract.Grid.Longitude.Axis)
	if err != nil {
		return nil, err
	}
	contract.Probes = probes

	if measure {
		at = time.Now()
		if _, err := readHarmonieStep(file, steps-1); err != nil {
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
			WholeField: wholeField.Round(time.Millisecond).String(), Aggregate: aggregate.Round(time.Millisecond).String(),
			OneStep: oneStep.Round(time.Millisecond).String(), PeakRSSKiB: rss, TotalAlloc: stats.TotalAlloc,
		}
	}
	return contract, nil
}

// harmonieFile is an open parameter file and the one field the probe reads.
type harmonieFile struct {
	handle *hdf5.File
	path   string
	name   string
	field  *hdf5.Dataset
	shape  [4]int
	fill   float64
	// objects and attributes hold everything the walk found, keyed by name; a
	// NetCDF file's global attributes live under the empty path, and a variable's own
	// attributes under the variable's name.
	objects    map[string]hdf5.Object
	attributes map[string]map[string]any
}

func openHarmonieFile(path string) (time.Duration, []byte, error) {
	started := time.Now()
	raw, err := fsutil.ReadLimited(path, maxHarmonieBytes)
	if err != nil {
		return 0, nil, fmt.Errorf("read %s: %w", path, err)
	}
	return time.Since(started), raw, nil
}

// openHarmonie opens the bytes, finds the four-dimensional float field the caller
// asked for, and checks its shape before a single value is decoded.
func openHarmonie(path string, raw []byte, wanted string) (*harmonieFile, error) {
	handle, err := hdf5.OpenReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("open %s as NetCDF-4: %w", path, err)
	}
	handle.SetReadLimit(maxHarmonieReadBytes)
	file := &harmonieFile{handle: handle, path: path,
		objects: map[string]hdf5.Object{}, attributes: map[string]map[string]any{}}
	file.walk()
	field, shape, err := harmonieField(file, wanted)
	if err != nil {
		handle.Close()
		return nil, err
	}
	fill, err := harmonieFillValue(file, file.name)
	if err != nil {
		handle.Close()
		return nil, err
	}
	file.field, file.shape, file.fill = field, shape, fill
	return file, nil
}

// walk remembers every object and every attribute value in the file. An attribute
// the library cannot decode (an object reference, as DIMENSION_LIST holds) is
// remembered as what failed rather than taken as evidence that the object holds no
// attributes.
func (file *harmonieFile) walk() {
	file.handle.Walk(func(path string, object hdf5.Object) {
		name := strings.Trim(path, "/")
		file.objects[name] = object
		// The two branches differ only in which object they ask, and cannot be one
		// function: the type of the list they return comes from a package the library
		// keeps internal, which is also why the radar decoder reads attributes through
		// a walk instead of a helper.
		var list []struct {
			Name  string
			Value any
		}
		switch typed := object.(type) {
		case *hdf5.Group:
			attributes, cause := typed.Attributes()
			if cause != nil {
				return
			}
			for _, attribute := range attributes {
				value, err := attribute.ReadValue()
				list = append(list, struct {
					Name  string
					Value any
				}{Name: attribute.Name, Value: value})
				_ = err
			}
		case *hdf5.Dataset:
			attributes, cause := typed.Attributes()
			if cause != nil {
				return
			}
			for _, attribute := range attributes {
				value, err := attribute.ReadValue()
				list = append(list, struct {
					Name  string
					Value any
				}{Name: attribute.Name, Value: value})
				_ = err
			}
		}
		values := map[string]any{}
		for _, entry := range list {
			values[entry.Name] = entry.Value
		}
		file.attributes[name] = values
	})
}

func (file *harmonieFile) dataset(name string) (*hdf5.Dataset, bool) {
	object, ok := file.objects[name]
	if !ok {
		return nil, false
	}
	dataset, is := object.(*hdf5.Dataset)
	return dataset, is
}

func (file *harmonieFile) attribute(where, name string) (any, bool) {
	value, ok := file.attributes[where][name]
	return value, ok
}

// harmonieField picks the parameter to read. A file of this product holds exactly
// one four-dimensional float32 field, so a file holding more than one is a
// different product or a broken file: choosing between them by map order would make
// the answer depend on a coin toss, so the caller must name the variable.
func harmonieField(file *harmonieFile, wanted string) (*hdf5.Dataset, [4]int, error) {
	names := make([]string, 0, len(file.objects))
	for name := range file.objects {
		names = append(names, name)
	}
	slices.Sort(names)
	var candidates []string
	for _, name := range names {
		dataset, ok := file.dataset(name)
		if !ok {
			continue
		}
		info, err := dataset.Datatype()
		if err != nil || info.Class != hdf5.ClassFloat || info.Size != 4 {
			continue
		}
		shape, err := dataset.Shape()
		if err != nil || len(shape) != 4 {
			continue
		}
		if wanted != "" && wanted != name {
			continue
		}
		candidates = append(candidates, name)
		if wanted == "" {
			continue
		}
		if err := checkHarmonieShape(name, shape); err != nil {
			return nil, [4]int{}, err
		}
		file.name = name
		return dataset, [4]int{int(shape[0]), int(shape[1]), int(shape[2]), int(shape[3])}, nil
	}
	if wanted != "" {
		return nil, [4]int{}, fmt.Errorf("%s holds no four-dimensional float32 variable %s; it holds %s",
			filepath.Base(file.path), wanted, orNone(candidates))
	}
	switch len(candidates) {
	case 0:
		return nil, [4]int{}, fmt.Errorf("%s holds no four-dimensional float32 field, which is what a HARMONIE parameter is", filepath.Base(file.path))
	case 1:
		// The ordinary case: one parameter per file.
		name := candidates[0]
		dataset, _ := file.dataset(name)
		shape, err := dataset.Shape()
		if err != nil {
			return nil, [4]int{}, fmt.Errorf("read the shape of %s: %w", name, err)
		}
		if err := checkHarmonieShape(name, shape); err != nil {
			return nil, [4]int{}, err
		}
		file.name = name
		return dataset, [4]int{int(shape[0]), int(shape[1]), int(shape[2]), int(shape[3])}, nil
	}
	return nil, [4]int{}, fmt.Errorf("%s holds %d four-dimensional float32 fields (%s); name the one to read with --variable",
		filepath.Base(file.path), len(candidates), orNone(candidates))
}

func orNone(names []string) string {
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// checkHarmonieShape refuses a field whose dimensions cannot mean what this probe is
// about to do with them: one level, at least one step, at least two rows and two
// columns so the grid is measured rather than assumed, and a cell count the process
// can hold.
func checkHarmonieShape(name string, shape []uint64) error {
	for _, side := range shape {
		if side == 0 || side > 1<<24 {
			return fmt.Errorf("%s declares dimensions %v, which this reader cannot map", name, shape)
		}
	}
	if shape[1] != 1 {
		return fmt.Errorf("%s holds %d levels, and this probe reads a parameter at the ground only", name, shape[1])
	}
	if shape[2] < 2 || shape[3] < 2 {
		return fmt.Errorf("%s is %d by %d cells, too small a grid to measure spacing and extent from", name, shape[2], shape[3])
	}
	cells := int64(shape[0]) * int64(shape[1]) * int64(shape[2]) * int64(shape[3])
	if cells > maxHarmonieCells {
		return fmt.Errorf("%s holds %d cells, far beyond this product; refusing to decode it", name, cells)
	}
	return nil
}

// harmonieFillValue reads the value the file says means "no data". A file declaring
// a *number* as its fill value is refused: mapping that number to a missing cell is
// a product decision this probe has not verified, whereas the NaN convention was
// verified across every file measured.
func harmonieFillValue(file *harmonieFile, name string) (float64, error) {
	held, ok := file.attribute(name, "_FillValue")
	if !ok {
		return math.NaN(), nil
	}
	if failed, is := held.(unreadAttribute); is {
		return 0, fmt.Errorf("read the fill value of %s: %w", name, failed.cause)
	}
	number, ok := asFloat(held)
	if !ok {
		return 0, fmt.Errorf("%s declares a fill value this probe cannot read: %T", name, held)
	}
	if !math.IsNaN(number) {
		return 0, fmt.Errorf("%s declares the numeric fill value %v, and only the NaN convention has been verified for this product", name, number)
	}
	return math.NaN(), nil
}

// harmonieMissing is the one missing-value rule both readers implement: a cell holds
// nothing when it is not a number. The files measured declare NaN as their fill
// value and never write it, so this is the whole rule.
func harmonieMissing(value, fill float64) bool {
	return math.IsNaN(value) || (!math.IsNaN(fill) && value == fill)
}

func readHarmonieStep(file *harmonieFile, index int) ([]float64, error) {
	chosen, err := file.field.ReadSlice([]uint64{uint64(index), 0, 0, 0},
		[]uint64{1, 1, uint64(file.shape[2]), uint64(file.shape[3])})
	if err != nil {
		return nil, fmt.Errorf("read step %d of %s: %w", index, file.name, err)
	}
	values, err := asFloat64(file.name, chosen)
	if err != nil {
		return nil, err
	}
	if len(values) != file.shape[2]*file.shape[3] {
		return nil, fmt.Errorf("step %d of %s came back with %d values, want %d",
			index, file.name, len(values), file.shape[2]*file.shape[3])
	}
	return values, nil
}

// asFloat64 widens what a read returns. The time variables of this product are
// int64 seconds and the parameters are float32, so an integer case is not a
// nicety: without it a time axis would be reported as the wrong type.
func asFloat64(name string, chosen any) ([]float64, error) {
	switch typed := chosen.(type) {
	case []float64:
		return typed, nil
	case []float32:
		out := make([]float64, len(typed))
		for index, value := range typed {
			out[index] = float64(value)
		}
		return out, nil
	case []int64:
		out := make([]float64, len(typed))
		for index, value := range typed {
			out[index] = float64(value)
		}
		return out, nil
	case []uint64:
		out := make([]float64, len(typed))
		for index, value := range typed {
			out[index] = float64(value)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s came back as %T, want numbers", name, chosen)
	}
}

func readHarmonieGlobals(contract *harmonieContract, file *harmonieFile) error {
	for _, ask := range []struct {
		into *string
		name string
	}{
		{&contract.Globals.Institution, "institution"},
		{&contract.Globals.Source, "source"},
		{&contract.Globals.ModelVersion, "model_version"},
		{&contract.Globals.Title, "title"},
		{&contract.Globals.Conventions, "conventions"},
		{&contract.Globals.ForecastRun, "forecast_run"},
		{&contract.Globals.TimeFormat, "time_fmt"},
	} {
		value, err := requiredText(file, "", ask.name)
		if err != nil {
			return err
		}
		*ask.into = value
	}
	// _NCProperties is the one attribute that says who wrote the file, which is
	// provenance a snapshot should be able to repeat.
	software, err := requiredText(file, "", "_NCProperties")
	if err != nil {
		return err
	}
	contract.Globals.Software = software
	return nil
}

func readHarmonieVariable(contract *harmonieContract, file *harmonieFile) error {
	contract.Variable.Name = file.name
	contract.Variable.Shape = []int{file.shape[0], file.shape[1], file.shape[2], file.shape[3]}
	for _, ask := range []struct {
		into *string
		name string
	}{
		{&contract.Variable.ShortName, "short_name"},
		{&contract.Variable.StandardName, "standard_name"},
		{&contract.Variable.LongName, "long_name"},
		{&contract.Variable.Units, "units"},
		{&contract.Variable.TimeWindow, "time_window"},
		{&contract.Variable.LevelDimension, "level_dimension_name"},
	} {
		value, err := requiredText(file, file.name, ask.name)
		if err != nil {
			return err
		}
		*ask.into = value
	}
	contract.Variable.FillValue = "none"
	if held, ok := file.attribute(file.name, "_FillValue"); ok {
		if number, is := asFloat(held); is && math.IsNaN(number) {
			contract.Variable.FillValue = "NaN"
		}
	}
	return nil
}

// readHarmonieGrid records the grid the file states, then measures what that
// statement is worth in metres with the radius the file's own grid mapping names.
func readHarmonieGrid(contract *harmonieContract, file *harmonieFile) error {
	contract.Grid.Latitude.Name, contract.Grid.Longitude.Name = "latitude", "longitude"
	if err := readHarmonieAxis(file, "latitude", "latitude", &contract.Grid.Latitude.Units,
		&contract.Grid.Latitude.First, &contract.Grid.Latitude.Last, &contract.Grid.Latitude.Step,
		&contract.Grid.Latitude.Size, &contract.Grid.Latitude.Even, &contract.Grid.Latitude.Axis); err != nil {
		return err
	}
	if err := readHarmonieAxis(file, "longitude", "longitude", &contract.Grid.Longitude.Units,
		&contract.Grid.Longitude.First, &contract.Grid.Longitude.Last, &contract.Grid.Longitude.Step,
		&contract.Grid.Longitude.Size, &contract.Grid.Longitude.Even, &contract.Grid.Longitude.Axis); err != nil {
		return err
	}
	contract.Grid.Rows = contract.Grid.Latitude.Size
	contract.Grid.Columns = contract.Grid.Longitude.Size
	if contract.Grid.Rows != file.shape[2] || contract.Grid.Columns != file.shape[3] {
		return fmt.Errorf("%s is %d by %d cells, but its coordinate axes hold %d and %d values",
			file.name, file.shape[2], file.shape[3], contract.Grid.Rows, contract.Grid.Columns)
	}

	mappingName, err := requiredText(file, file.name, "grid_mapping")
	if err != nil {
		return err
	}
	if _, ok := file.attributes[mappingName]; !ok {
		return fmt.Errorf("%s names the grid mapping %s, which the file does not hold", file.name, mappingName)
	}
	contract.Grid.GridMapping.Name = mappingName
	if contract.Grid.GridMapping.GridMappingName, err = requiredText(file, mappingName, "grid_mapping_name"); err != nil {
		return err
	}
	if contract.Grid.GridMapping.Proj4Params, err = requiredText(file, mappingName, "proj4_params"); err != nil {
		return err
	}
	radius, err := earthRadius(contract.Grid.GridMapping.Proj4Params)
	if err != nil {
		return err
	}
	contract.Grid.GridMapping.EarthRadiusMetres = radius

	latitudes := contract.Grid.Latitude.Axis
	longitudes := contract.Grid.Longitude.Axis
	middle := (latitudes[0] + latitudes[len(latitudes)-1]) / 2
	contract.Grid.CellMetres.NorthSouth = greatCircleMetres(radius, latitudes[0], 0, latitudes[1], 0)
	for _, at := range []float64{latitudes[0], middle, latitudes[len(latitudes)-1]} {
		entry := struct {
			Latitude float64 `json:"latitude"`
			Metres   float64 `json:"metres"`
		}{Latitude: at, Metres: greatCircleMetres(radius, at, longitudes[0], at, longitudes[1])}
		contract.Grid.CellMetres.EastWest = append(contract.Grid.CellMetres.EastWest, entry)
	}
	contract.Grid.DomainKilometres.NorthSouth = greatCircleMetres(radius, latitudes[0], 0,
		latitudes[len(latitudes)-1], 0) / 1000
	contract.Grid.DomainKilometres.EastWestAtCentre = greatCircleMetres(radius, middle, longitudes[0],
		middle, longitudes[len(longitudes)-1]) / 1000
	return nil
}

// readHarmonieAxis reads one coordinate axis of this product: a dimension scale
// carrying a coordinate variable of the CF standard name named. The product writes
// no `coordinates` attribute on the variable, so the axis is found by name and then
// checked against the standard name it claims; a file wired differently fails here
// rather than getting its grid silently relocated.
func readHarmonieAxis(file *harmonieFile, name, standard string, units *string,
	first, last, step *float64, size *int, even *bool, axis *[]float64) error {
	dataset, ok := file.dataset(name)
	if !ok {
		return fmt.Errorf("%s has no coordinate variable %s, so its grid cannot be located", file.name, name)
	}
	claim, err := requiredText(file, name, "standard_name")
	if err != nil {
		return err
	}
	if claim != standard {
		return fmt.Errorf("%s names %s as its coordinate, which claims the standard name %s, not %s",
			file.name, name, claim, standard)
	}
	values, err := readFloat64(dataset)
	if err != nil {
		return err
	}
	if len(values) < 2 {
		return fmt.Errorf("the coordinate %s holds %d values, too few to measure a spacing from", name, len(values))
	}
	unitText, err := requiredText(file, name, "units")
	if err != nil {
		return err
	}
	if !strings.HasPrefix(unitText, "degrees") {
		return fmt.Errorf("the coordinate %s states units %q, which is neither a latitude nor a longitude", name, unitText)
	}
	*units, *size, *axis = unitText, len(values), values
	*first, *last = values[0], values[len(values)-1]
	*step, *even = harmonieSpacing(values)
	if !*even {
		return fmt.Errorf("%s is not evenly spaced, so one cell size cannot describe it: it steps from %g to %g",
			name, *first, *last)
	}
	if *step <= 0 {
		return fmt.Errorf("%s does not increase: it steps by %g", name, *step)
	}
	return nil
}

// harmonieSpacing returns the step of an axis and whether every increment is that
// step, within a relative tolerance far tighter than any rounding in the file and
// far looser than the exactness of a generated axis.
func harmonieSpacing(values []float64) (float64, bool) {
	step := values[1] - values[0]
	if step <= 0 {
		return step, false
	}
	for index := 1; index < len(values); index++ {
		if math.Abs((values[index]-values[index-1])-step) > math.Abs(step)*1e-6 {
			return step, false
		}
	}
	return step, true
}

// readHarmonieAxes reads the time axes and refuses an axis whose units, epoch,
// calendar or lead times this reader cannot interpret. Every lead is checked, not
// only the first: a duplicate or a decrease further along would otherwise turn the
// steps into overlapping intervals and still print a tidy table.
//
// The wiring is the product's own and was read off the files, not inferred: the
// valid times are the CF time dimension scale `time`, the run is the scalar
// `forecast_reference_time`, and the level axis is the variable the parameter names
// in level_dimension_name. The parameter carries no `time`, `valid_time` or `bounds`
// attribute, so an implementation that looked for those would either fail or read
// the wrong thing.
func readHarmonieAxes(contract *harmonieContract, file *harmonieFile) error {
	steps := file.shape[0]
	validName, referenceName := "time", "forecast_reference_time"
	contract.Axes.ValidTime.Name = validName
	contract.Axes.ReferenceTime.Name = referenceName

	validUnits, err := requiredText(file, validName, "units")
	if err != nil {
		return err
	}
	contract.Axes.ValidTime.Units = validUnits
	// The calendar the epoch check already insisted on, written down so that a later
	// reader can see which calendar these timestamps were decoded with instead of
	// having to trust that the reader knew.
	if held, ok := file.attribute(validName, "calendar"); ok {
		contract.Axes.ValidTime.Calendar, _ = asText(held)
	} else {
		contract.Axes.ValidTime.Calendar = cfCalendar
	}
	epoch, err := cfEpochOf(file, validName, validUnits)
	if err != nil {
		return fmt.Errorf("the valid time of %s: %w", file.name, err)
	}
	referenceUnits, err := requiredText(file, referenceName, "units")
	if err != nil {
		return err
	}
	contract.Axes.ReferenceTime.Units = referenceUnits
	if _, err := cfEpochOf(file, referenceName, referenceUnits); err != nil {
		return fmt.Errorf("the reference time of %s: %w", file.name, err)
	}
	for _, claim := range []struct{ variable, standard string }{
		{validName, "time"}, {referenceName, "forecast_reference_time"},
	} {
		got, err := requiredText(file, claim.variable, "standard_name")
		if err != nil {
			return err
		}
		if got != claim.standard {
			return fmt.Errorf("%s names %s for its %s, which claims the standard name %s",
				file.name, claim.variable, claim.standard, got)
		}
	}

	// The step length is read before the valid times, so the times can be checked
	// against it: they either tile the horizon at that length or the file describes a
	// product this reader cannot place a minute of a trip into.
	stepInterval, err := harmonieInterval(contract)
	if err != nil {
		return err
	}
	reference, err := readFloat64Named(file, referenceName)
	if err != nil {
		return err
	}
	contract.Axes.ReferenceTime.Size = len(reference)
	contract.Axes.Level.Size = file.shape[1]
	if len(reference) != 1 {
		return fmt.Errorf("%s names %s as its reference time, which holds %d values, not one",
			file.name, referenceName, len(reference))
	}
	contract.ReferenceTime = epoch.Add(time.Duration(reference[0] * float64(time.Second)))

	valid, err := readFloat64Named(file, validName)
	if err != nil {
		return err
	}
	if len(valid) != steps {
		return fmt.Errorf("%s has %d steps but its valid-time axis holds %d values", file.name, steps, len(valid))
	}
	contract.Axes.ValidTime.Size = len(valid)
	previous := time.Duration(-1)
	for index, value := range valid {
		at := epoch.Add(time.Duration(value * float64(time.Second)))
		lead := at.Sub(contract.ReferenceTime)
		if lead <= 0 {
			return fmt.Errorf("step %d of %s is valid at %s, which is not after the reference time %s",
				index, file.name, at.Format(time.RFC3339), contract.ReferenceTime.Format(time.RFC3339))
		}
		if lead > maxHarmonieLead {
			return fmt.Errorf("step %d of %s is valid %s after the reference time, further than any forecast this product reaches",
				index, file.name, lead)
		}
		if previous >= 0 && lead <= previous {
			return fmt.Errorf("step %d of %s is valid %s after the reference time, no later than the step before it",
				index, file.name, lead)
		}
		// The steps have to tile the horizon, not merely increase: an accumulation
		// whose labels step by half an hour would describe every hour twice, and one
		// that steps by two hours would leave hours nobody covers.
		if stepInterval > 0 && lead != time.Duration(index+1)*stepInterval {
			return fmt.Errorf("step %d of %s is valid %s after the reference time, which does not tile %s steps from it",
				index, file.name, lead, stepInterval)
		}
		previous = lead
		contract.Axes.ValidTime.Values = append(contract.Axes.ValidTime.Values, at)
		contract.Axes.ValidTime.Leads = append(contract.Axes.ValidTime.Leads, lead.Minutes())
	}
	contract.Axes.ValidTime.Min = contract.Axes.ValidTime.Values[0]
	contract.Axes.ValidTime.Max = contract.Axes.ValidTime.Values[len(contract.Axes.ValidTime.Values)-1]

	// The level axis has to be the single ground level this probe assumes. A file
	// that stored the parameter at several levels would otherwise have its first
	// level read as the whole answer.
	levelName := contract.Variable.LevelDimension
	if levelName == "" {
		return fmt.Errorf("%s states no level_dimension_name, so the axis its %d level values sit on is unknown",
			file.name, file.shape[1])
	}
	contract.Axes.Level.Name = levelName
	dataset, ok := file.dataset(levelName)
	if !ok {
		return fmt.Errorf("%s puts its levels in %s, which the file does not hold", file.name, levelName)
	}
	shape, err := dataset.Shape()
	if err != nil {
		return fmt.Errorf("read the shape of the level axis %s: %w", levelName, err)
	}
	if len(shape) != 1 || int(shape[0]) != file.shape[1] {
		return fmt.Errorf("%s has %d levels but its level axis %s holds %v", file.name, file.shape[1], levelName, shape)
	}
	if got, err := requiredText(file, levelName, "standard_name"); err == nil {
		contract.Axes.Level.StandardName = got
	}

	// The order the shape runs in, read from the file rather than assumed from the
	// names: netCDF-4 writes `_Netcdf4Dimid` on each dimension scale, so a file that
	// attached the same four axes in another order would be seen to have done so,
	// instead of having its rows quietly matched to the wrong axis.
	order, err := file.dimensionOrder(validName, levelName, "latitude", "longitude")
	if err != nil {
		return err
	}
	if err := requireDimensionOrder(file.name, order, validName, levelName, "latitude", "longitude"); err != nil {
		return err
	}
	contract.Variable.DimensionOrder = order
	// What this order is worth: the pure-Go reader reads netCDF-4's `_Netcdf4Dimid`
	// from each axis and requires the ids to line up with the shape, but it cannot
	// follow the field's own `DIMENSION_LIST` references, so it does not claim to have
	// seen which dataset each dimension points at. The reference reader does, and its
	// contract says so; the comparison insists on that, so the placement of rows
	// against axes is proven by the side that can prove it rather than by an agreement.
	contract.Variable.DimensionOrderProof = "netcdf4-dimension-ids"

	if held, ok := file.attribute(file.name, "bounds"); ok {
		if text, is := asText(held); is {
			contract.Axes.Bounds.Name = text
			contract.Axes.Bounds.Present = true
			if dataset, ok := file.dataset(text); ok {
				shape, err := dataset.Shape()
				if err == nil {
					for _, side := range shape {
						contract.Axes.Bounds.Shape = append(contract.Axes.Bounds.Shape, int(side))
					}
				}
			}
		}
	}
	return nil
}

// cfEpochOf parses the one CF time-unit form this reader accepts, and refuses a
// calendar it has not verified: a different calendar would shift the timestamps of
// a file while leaving every interval inside it looking right.
func cfEpochOf(file *harmonieFile, variable, units string) (time.Time, error) {
	if !strings.HasPrefix(units, cfUnitSeconds) {
		return time.Time{}, fmt.Errorf("units %q are not %q, the only time form verified for this product",
			units, cfUnitSeconds+cfEpochExample)
	}
	epoch, err := time.Parse(time.RFC3339, strings.TrimPrefix(units, cfUnitSeconds))
	if err != nil {
		return time.Time{}, fmt.Errorf("units %q name an epoch this reader cannot parse: %w", units, err)
	}
	unix, err := time.Parse(time.RFC3339, cfEpochExample)
	if err != nil {
		return time.Time{}, err
	}
	if !epoch.Equal(unix) {
		return time.Time{}, fmt.Errorf("units %q name an epoch other than the Unix epoch, so every timestamp in the file would shift", units)
	}
	if held, ok := file.attribute(variable, "calendar"); ok {
		calendar, _ := asText(held)
		if calendar != cfCalendar {
			return time.Time{}, fmt.Errorf("%s states the calendar %q, which this reader has not verified", variable, calendar)
		}
	}
	return epoch, nil
}

func readFloat64Named(file *harmonieFile, name string) ([]float64, error) {
	dataset, ok := file.dataset(name)
	if !ok {
		return nil, fmt.Errorf("the file does not hold %s, which the parameter names", name)
	}
	return readFloat64(dataset)
}

// harmonieInterval states how long one step is, from the variable's own
// time_window. An instantaneous variable is reported as what it is: the probe can
// read it, but it carries no interval to accumulate over.
func harmonieInterval(contract *harmonieContract) (time.Duration, error) {
	switch text := contract.Variable.TimeWindow; text {
	case "instant":
		return 0, nil
	case "":
		return 0, fmt.Errorf("%s states no time_window, so the length of a step is unknown", contract.Variable.Name)
	default:
		// The convention this product and its catalogue use is two digits and an h.
		// Anything else — a bare number, a negative one, a fraction — is refused
		// rather than multiplied into a window, because the window is what an answer
		// says the water fell in.
		trimmed := strings.ToLower(text)
		if !strings.HasSuffix(trimmed, "h") {
			return 0, fmt.Errorf("%s states the time_window %q with no unit, so whether it counts hours, "+
				"minutes or something else cannot be read from the file", contract.Variable.Name, text)
		}
		hours, err := strconv.Atoi(strings.TrimSuffix(trimmed, "h"))
		// Bounded, because the interval is multiplied by sixty below: an interval of
		// a few million hours would overflow the duration, slip past the check that
		// the steps tile the horizon, and print a coverage window whose end precedes
		// its start.
		if err != nil || hours <= 0 || hours > 24 {
			return 0, fmt.Errorf("%s states the time_window %q, which is not the %q form this product uses for an interval",
				contract.Variable.Name, text, "01h")
		}
		return time.Duration(hours) * time.Hour, nil
	}
}

// harmonieProbes reads whole cells at the corners, the edge midpoints, the centre,
// the first wet cells of the first step, and the centre of every twelfth step.
// Corners are where an inverted axis would show itself; the wet cells prove that a
// nonzero value is the same value on both sides.
func harmonieProbes(values []float64, file *harmonieFile, latitudes, longitudes []float64) ([]harmonieProbe, error) {
	steps, rows, columns := file.shape[0], file.shape[2], file.shape[3]
	if len(latitudes) != rows || len(longitudes) != columns {
		return nil, fmt.Errorf("%s probes would be placed on %d latitudes and %d longitudes for a %dx%d grid",
			file.name, len(latitudes), len(longitudes), rows, columns)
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
		if !harmonieMissing(value, file.fill) {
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
		if harmonieMissing(value, file.fill) || value == 0 {
			continue
		}
		add(0, index/columns, index%columns)
		if found++; found == harmonieProbeWetCells {
			break
		}
	}
	return probes, nil
}

// coordinateAxis returns the axis of the given kind, accepting only a candidate
// whose length is the number of cells that dimension has. A file that names its
// coordinate attributes in an order that would put the time axis in the latitude
// slot is refused here rather than probed at.
// dimensionOrder states which axis each dimension of the variable is, in the order
// the variable's shape runs, from the `_Netcdf4Dimid` the file writes on each axis.
func (file *harmonieFile) dimensionOrder(names ...string) ([]string, error) {
	type axis struct {
		identifier int
		name       string
	}
	var axes []axis
	for _, name := range names {
		held, ok := file.attribute(name, "_Netcdf4Dimid")
		if !ok {
			return nil, fmt.Errorf("%s carries no _Netcdf4Dimid, so its place in the shape of %s cannot be read from the file", name, file.name)
		}
		id, is := asInt(held)
		if !is {
			return nil, fmt.Errorf("%s carries a dimension id that is not a number", name)
		}
		axes = append(axes, axis{identifier: id, name: name})
	}
	if len(axes) != len(names) {
		return nil, fmt.Errorf("%s has %d axes where %d were expected", file.name, len(axes), len(names))
	}
	sort.Slice(axes, func(i, j int) bool { return axes[i].identifier < axes[j].identifier })
	for position, one := range axes {
		if one.identifier != position {
			return nil, fmt.Errorf("%s numbers its dimensions from %d, which this reader cannot line up with a shape",
				file.name, axes[0].identifier)
		}
	}
	order := make([]string, 0, len(axes))
	for _, one := range axes {
		order = append(order, one.name)
	}
	return order, nil
}

// requireDimensionOrder refuses a field whose axes are attached in an order this
// reader does not index it by. The shape is read as time, level, latitude, longitude;
// a file that attached longitude to the third dimension would then be read with its
// rows against longitudes, and on a square grid no summary would notice.
func requireDimensionOrder(variable string, order []string, want ...string) error {
	if len(order) != len(want) {
		return fmt.Errorf("%s is attached to %d dimensions, which this reader cannot index", variable, len(order))
	}
	for position, name := range want {
		if order[position] != name {
			return fmt.Errorf("%s attaches dimension %d to %s, while this reader reads its shape as %s at that place",
				variable, position, order[position], name)
		}
	}
	return nil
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

func readFloat64(dataset *hdf5.Dataset) ([]float64, error) {
	if dataset == nil {
		return nil, errors.New("harmonie: no such variable")
	}
	chosen, err := dataset.Read()
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", dataset.Name(), err)
	}
	return asFloat64(dataset.Name(), chosen)
}

func greatCircleMetres(radius, lat1, lon1, lat2, lon2 float64) float64 {
	phi1, phi2 := lat1*math.Pi/180, lat2*math.Pi/180
	deltaPhi, deltaLambda := (lat2-lat1)*math.Pi/180, (lon2-lon1)*math.Pi/180
	h := math.Sin(deltaPhi/2)*math.Sin(deltaPhi/2) +
		math.Cos(phi1)*math.Cos(phi2)*math.Sin(deltaLambda/2)*math.Sin(deltaLambda/2)
	return 2 * radius * math.Asin(math.Min(1, math.Sqrt(h)))
}

var radiusPattern = regexp.MustCompile(`\+a=([0-9.]+)`)

// earthRadius reads the sphere the file measures its own grid on. Refusing a missing
// or absurd radius is the point: a metre measurement taken with a guessed radius
// looks exactly like one taken with the right one.
func earthRadius(proj string) (float64, error) {
	match := radiusPattern.FindStringSubmatch(proj)
	if match == nil {
		return 0, fmt.Errorf("the grid mapping states no +a= radius, so its metres cannot be checked: %q", proj)
	}
	radius, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return 0, fmt.Errorf("the grid mapping states an unusable radius: %w", err)
	}
	if radius < 6e6 || radius > 7e6 {
		return 0, fmt.Errorf("the grid mapping states an Earth radius of %g metres, which is not a planet", radius)
	}
	return radius, nil
}

// requiredText reads an attribute that has to be there. An attribute the library
// could not decode is reported with the reason rather than as absent, and an
// attribute of an unusable type is reported as that: either would otherwise reach a
// contract as an empty string, which reads like a fact.
func requiredText(file *harmonieFile, where, name string) (string, error) {
	held, ok := file.attribute(where, name)
	if !ok {
		return "", fmt.Errorf("%s states no %s", naming(where), name)
	}
	if failed, is := held.(unreadAttribute); is {
		return "", fmt.Errorf("read %s of %s: %w", name, naming(where), failed.cause)
	}
	if text, ok := asText(held); ok {
		return text, nil
	}
	return "", fmt.Errorf("%s holds %s in a type this reader cannot use: %T", naming(where), name, held)
}

func naming(where string) string {
	if where == "" {
		return "the file"
	}
	return where
}

// unreadAttribute remembers an attribute the library could not decode, so that
// asking for it fails with the reason instead of answering "absent".
type unreadAttribute struct{ cause error }

// asInt reads an attribute that holds a whole number, which is how a file writes a
// dimension id rather than a measurement.
func asInt(value any) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int32:
		return int(typed), true
	case int64:
		return int(typed), true
	case uint32:
		return int(typed), true
	case uint64:
		return int(typed), true
	case float32:
		return int(typed), true
	case float64:
		return int(typed), true
	case []int32:
		if len(typed) == 1 {
			return int(typed[0]), true
		}
	case []int64:
		if len(typed) == 1 {
			return int(typed[0]), true
		}
	case []float64:
		if len(typed) == 1 {
			return int(typed[0]), true
		}
	}
	return 0, false
}

func asText(value any) (string, bool) {
	switch typed := value.(type) {
	case string:
		return typed, true
	case []string:
		if len(typed) == 0 {
			return "", false
		}
		return strings.Join(typed, ""), true
	case []byte:
		return string(typed), true
	}
	return "", false
}

func asFloat(value any) (float64, bool) {
	switch typed := value.(type) {
	case float64:
		return typed, true
	case float32:
		return float64(typed), true
	case []float64:
		if len(typed) != 1 {
			return 0, false
		}
		return typed[0], true
	case []float32:
		if len(typed) != 1 {
			return 0, false
		}
		return float64(typed[0]), true
	case int64:
		return float64(typed), true
	case []int64:
		if len(typed) != 1 {
			return 0, false
		}
		return float64(typed[0]), true
	case uint64:
		return float64(typed), true
	case int32:
		return float64(typed), true
	}
	return 0, false
}
