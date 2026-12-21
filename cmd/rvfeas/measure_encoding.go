// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// measureEncodingCmd answers the question DESIGN.md 13 leaves open: what does a
// normalized RainVector snapshot actually cost on a real forecast, and which
// layout is worth its complexity? Every number it prints comes from one real
// KNMI pair, never a synthetic grid.
type measureEncodingCmd struct {
	Forecast     string `arg:"" type:"existingfile" help:"KNMI radar_forecast 2.0 HDF5 file."`
	Accumulation string `arg:"" type:"existingfile" help:"Exact-time KNMI accumulation HDF5 file carrying the domain mask."`
	Revisions    string `type:"existingfile" help:"JSON map from file names to KNMI Open Data revision records."`
	Dump         string `help:"Directory to write each candidate byte stream into, so an external codec (for example zstd) can be measured on the same bytes." type:"path"`
}

// noDataCode is the code the payload reserves for "this cell says nothing":
// excluded by the domain mask or marked missing by the provider. Measuring the
// real files has to show that no known sample can land on it.
const noDataCode = 65535

// candidate is one way to lay the same samples out as bytes. Every compression
// is applied identically to every layout, so a difference is the layout's.
type candidate struct {
	name string
	raw  []byte
}

func (cmd *measureEncodingCmd) Run() error {
	forecast, observation, revisions, err := openPair(cmd.Forecast, cmd.Accumulation, cmd.Revisions)
	if err != nil {
		return err
	}
	masked, err := forecast.WithDomainMask(observation,
		revisions[forecast.Source.Name], revisions[observation.Source.Name])
	if err != nil {
		return err
	}

	geometry := &forecast.Geometry
	cells := geometry.Rows * geometry.Columns
	codes := make([][]uint16, len(forecast.Steps))
	source := make([][]uint16, len(forecast.Steps))
	covered := make([]bool, cells)
	for i := range covered {
		covered[i] = masked.Covers(i/geometry.Columns, i%geometry.Columns)
	}
	var coveredCells int
	for _, isCovered := range covered {
		if isCovered {
			coveredCells++
		}
	}

	// What a snapshot would carry per cell, and how exactly a fixed
	// quantization grid can state it: the format decision turns on whether the
	// source values already sit on such a grid.
	var (
		rateMin, rateMax = math.Inf(1), math.Inf(-1)
		distinct         = map[uint16]int{}
		shared           = forecast.Steps[0].Calibration
		identical        = true
		collisions       int
	)
	for i, step := range forecast.Steps {
		values, err := masked.Values(i)
		if err != nil {
			return err
		}
		if len(values) != cells {
			return fmt.Errorf("%s step %d holds %d cells, want %d", forecast.Source.Name, i, len(values), cells)
		}
		codes[i] = values
		if source[i], err = step.Values(); err != nil {
			return err
		}
		if step.Calibration != shared {
			identical = false
		}
		perHour := 3600 / step.ValidTo.Sub(step.ValidFrom).Seconds()
		for _, raw := range values {
			mm, state := step.Calibration.DecodeRaw(raw)
			if state != knmi.Known {
				continue
			}
			rate := mm * perHour
			rateMin, rateMax = math.Min(rateMin, rate), math.Max(rateMax, rate)
			distinct[raw]++
			if raw == noDataCode {
				collisions++
			}
		}
	}

	fmt.Printf("file=%s bytes=%d steps=%d cells=%dx%d reference=%s\n",
		forecast.Source.Name, forecast.Source.Bytes, len(forecast.Steps),
		geometry.Rows, geometry.Columns, forecast.ReferenceTime.UTC().Format(time.RFC3339))
	fmt.Printf("mask: covered=%d/%d (%.2f%%) source=%s\n",
		coveredCells, cells, 100*float64(coveredCells)/float64(cells), masked.MaskSource().Name)
	fmt.Printf("calibration: formula=%q same-for-every-step=%t known-values-on-%d=%d\n",
		shared.Formula, identical, noDataCode, collisions)
	fmt.Printf("rates: distinct-raw-codes=%d min-mm-per-h=%.6f max-mm-per-h=%.6f\n",
		len(distinct), rateMin, rateMax)
	for i, step := range forecast.Steps {
		if i > 0 && step.Calibration == forecast.Steps[i-1].Calibration {
			continue
		}
		fmt.Printf("  step %d calibration formula=%q scale=%g offset=%g missing=%d out-of-image=%d\n",
			i, step.Calibration.Formula, step.Calibration.Scale, step.Calibration.Offset,
			step.Calibration.MissingRaw, step.Calibration.OutOfImage)
	}

	if err := measure(layOut(codes, source, covered), cmd.Dump); err != nil {
		return err
	}
	if err := measureSnapshot(forecast, masked, cmd.Dump); err != nil {
		return err
	}
	if cmd.Dump != "" {
		fmt.Printf("\ndump: %s\n  an external codec on one candidate, for example:\n"+
			"  zstd -19 -k -o /tmp/x.zst %s/codes-u16le.bin && ls -l /tmp/x.zst\n",
			cmd.Dump, filepath.Clean(cmd.Dump))
	}
	return nil
}

// openPair reads the two products and the KNMI publication records that prove
// they are the originals the pairing rule needs.
func openPair(forecastPath, accumulationPath, revisionsPath string) (*knmi.File, *knmi.File, map[string]knmi.FileRevision, error) {
	forecast, err := knmi.Open(forecastPath)
	if err != nil {
		return nil, nil, nil, err
	}
	observation, err := knmi.Open(accumulationPath)
	if err != nil {
		return nil, nil, nil, err
	}
	if revisionsPath == "" {
		return nil, nil, nil, fmt.Errorf("pairing requires --revisions with KNMI Open Data file records")
	}
	raw, err := os.ReadFile(revisionsPath)
	if err != nil {
		return nil, nil, nil, err
	}
	var revisions map[string]knmi.FileRevision
	if err := json.Unmarshal(raw, &revisions); err != nil {
		return nil, nil, nil, fmt.Errorf("read KNMI file revisions: %w", err)
	}
	return forecast, observation, revisions, nil
}

// layOut writes the same masked samples out every way worth a measurement.
//
// Two questions decide the payload. Where does the domain mask go: folding it
// into the samples overwrites 12% of a grid the source filled with plain zeros
// with the out-of-image code, which is far less compressible than the zeros it
// replaces, so it is measured against a mask bitmap of its own. And does
// splitting each sample into byte planes pay for itself: the high plane of
// these samples is nearly constant, the low plane is where the weather is.
func layOut(masked, source [][]uint16, covered []bool) []candidate {
	var folded []byte
	for _, step := range masked {
		folded = append(folded, littleEndian(step)...)
	}
	var samples []byte
	for _, step := range source {
		samples = append(samples, littleEndian(step)...)
	}
	mask := packBits(covered)
	high, low := planes(source)
	foldedHigh, foldedLow := planes(masked)
	return []candidate{
		{name: "folded-codes-u16le", raw: folded},
		{name: "folded-planes-u16le", raw: append(foldedHigh, foldedLow...)},
		{name: "mask-bitmap+codes-u16le", raw: append(append([]byte{}, mask...), samples...)},
		{name: "mask-bitmap+planes-u16le", raw: append(append([]byte{}, mask...), append(high, low...)...)},
	}
}

// measure compresses each candidate with the codec the module can use without a
// new dependency, and times both directions of the pair a client performs.
func measure(list []candidate, dump string) error {
	if dump != "" {
		if err := os.MkdirAll(dump, 0o755); err != nil {
			return err
		}
	}
	for _, one := range list {
		fmt.Printf("\n%s: raw=%d\n", one.name, len(one.raw))
		for _, level := range []int{flate.BestSpeed, flate.DefaultCompression, flate.BestCompression} {
			start := time.Now()
			buffer := bytes.NewBuffer(nil)
			compiler, err := flate.NewWriter(buffer, level)
			if err != nil {
				return err
			}
			if _, err := compiler.Write(one.raw); err != nil {
				return err
			}
			if err := compiler.Close(); err != nil {
				return err
			}
			compressed := buffer.Bytes()
			encoded := time.Since(start)

			start = time.Now()
			reader := flate.NewReader(bytes.NewReader(compressed))
			plain := make([]byte, 0, len(one.raw))
			chunk := make([]byte, 1<<16)
			for {
				n, err := reader.Read(chunk)
				plain = append(plain, chunk[:n]...)
				if err != nil {
					break
				}
			}
			reader.Close()
			if !bytes.Equal(plain, one.raw) {
				return fmt.Errorf("%s: deflate round-trip changed the bytes", one.name)
			}
			decoded := time.Since(start)

			fmt.Printf("  deflate-%d: %d bytes (%.2f%% of raw) encode=%.2fms decode=%.2fms\n",
				level, len(compressed), 100*float64(len(compressed))/float64(len(one.raw)),
				encoded.Seconds()*1e3, decoded.Seconds()*1e3)
			if dump != "" && level == flate.BestCompression {
				if err := os.WriteFile(filepath.Join(dump, one.name+".bin"), one.raw, 0o644); err != nil {
					return err
				}
			}
		}
		digest := sha256.Sum256(one.raw)
		fmt.Printf("  raw-sha256=%x\n", digest)
	}
	return nil
}

// measureSnapshot encodes and reads back the layout the format actually chose,
// because the candidates above say what a layout costs, not what the published
// file costs: it also carries a metadata header and a DEFLATE stream of its own.
func measureSnapshot(product *knmi.File, masked *knmi.MaskedForecast, directory string) error {
	normalized, err := snapshot.KNMI(product, masked)
	if err != nil {
		return err
	}
	start := time.Now()
	payload, err := snapshot.Encode(normalized)
	if err != nil {
		return err
	}
	encoded := time.Since(start)
	heapAfterEncode := heapMiB()
	if directory != "" {
		name := filepath.Join(directory, snapshot.Format+".bin")
		if err := os.WriteFile(name, payload, 0o600); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "wrote %s (%d bytes)\n", name, len(payload))
	}

	start = time.Now()
	opened, err := snapshot.Open(payload)
	if err != nil {
		return err
	}
	geometry := &product.Geometry
	latitude, longitude := opened.Projection().Inverse(geometry.CellCenter(geometry.Rows/2, geometry.Columns/2))
	if _, err := opened.At(positionAt(latitude, longitude), product.ReferenceTime.Add(time.Minute)); err != nil {
		return err
	}
	first := time.Since(start)
	heapAfterOpen := heapMiB()

	// A comparison walks the whole horizon, so the steady cost is what every
	// candidate of every window then pays: sample one position through every
	// step and report the process high-water mark.
	for _, step := range product.Steps {
		if _, err := opened.At(positionAt(latitude, longitude),
			step.ValidFrom.Add(time.Minute)); err != nil {
			return err
		}
	}
	all := time.Since(start)
	heapSampled := heapMiB()
	runtime.KeepAlive(opened) // only a keep-alive after the measurement keeps it live during the collection
	rss, err := peakRSSKiB()
	if err != nil {
		return err
	}

	// The process has also decoded the provider pair by now, so its peak is not
	// the snapshot reader's bill. The Go heap at three points is: what the
	// payload costs to hold, what opening it costs, and what a whole-horizon
	// sweep leaves behind once the planes have been released.
	fmt.Printf("\nsnapshot-v1: payload=%d bytes encode=%.2fms open-and-sample=%.2fms whole-horizon=%.2fms peak-rss-kib=%d\n",
		len(payload), encoded.Seconds()*1e3, first.Seconds()*1e3, all.Seconds()*1e3, rss)
	fmt.Printf("  heap: after-encode=%.1f MiB after-open=%.1f MiB after-every-step=%.1f MiB\n",
		heapAfterEncode/float64(1<<20), heapAfterOpen/float64(1<<20), heapSampled/float64(1<<20))
	return nil
}

// heapMiB is the live Go heap after a collection, measured at the points that
// answer what a reader costs rather than what the whole measurement costs.
func heapMiB() float64 {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return float64(stats.HeapAlloc)
}

func littleEndian(step []uint16) []byte {
	buffer := make([]byte, 2*len(step))
	for i, code := range step {
		binary.LittleEndian.PutUint16(buffer[2*i:], code)
	}
	return buffer
}

// planes splits every sample into its high and low byte, keeping each plane
// contiguous so a codec sees runs of one byte instead of alternation.
func planes(codes [][]uint16) ([]byte, []byte) {
	var cells int
	for _, step := range codes {
		cells += len(step)
	}
	low := make([]byte, 0, cells)
	for _, step := range codes {
		for _, code := range step {
			low = append(low, byte(code))
		}
	}
	high := make([]byte, 0, cells)
	for _, step := range codes {
		for _, code := range step {
			high = append(high, byte(code>>8))
		}
	}
	return high, low
}

// positionAt lifts a position into the type the sampler asks for.
func positionAt(latitude, longitude float64) forecast.Coordinate {
	return forecast.Coordinate{Latitude: latitude, Longitude: longitude}
}

func packBits(bits []bool) []byte {
	packed := make([]byte, (len(bits)+7)/8)
	for i, bit := range bits {
		if bit {
			packed[i/8] |= 1 << (i % 8)
		}
	}
	return packed
}
