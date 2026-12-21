// SPDX-License-Identifier: MIT

package snapshot

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	core "github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/geo"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/weather"
)

// The seam is the payload: one normalized KNMI forecast goes in, a file of
// bytes comes out, and a reader that never saw a KNMI file must reach the same
// samples, the same unknowns and the same provenance. The oracle is the path
// that already ships — decoding the provider pair — which the feasibility notes
// verified cell for cell against h5py.

const (
	wetForecast     = "RAD_NL25_RAC_FM_202612130600.h5"
	wetAccumulation = "RAD_NL25_RAC_RT_202612130600.h5"
)

func TestSnapshotSaysWhatTheProviderPairSays(t *testing.T) {
	product, masked := openPair(t, wetForecast, wetAccumulation)
	raw, err := weather.KNMI(product, masked)
	if err != nil {
		t.Fatalf("normalize the pair the way the CLI does: %v", err)
	}

	normalized, err := KNMI(product, masked)
	if err != nil {
		t.Fatalf("describe the pair as a snapshot: %v", err)
	}
	snap, err := Open(mustEncode(t, normalized))
	if err != nil {
		t.Fatalf("open the encoded snapshot: %v", err)
	}

	if got := snap.ReferenceTime(); !got.Equal(raw.ReferenceTime()) {
		t.Errorf("reference time = %s, want %s", got.UTC(), raw.ReferenceTime().UTC())
	}
	if from, to := snap.Validity(); !from.Equal(product.ReferenceTime) || !to.Equal(raw.Steps[len(raw.Steps)-1].To) {
		t.Errorf("validity = %s..%s, want %s..%s", from.UTC(), to.UTC(),
			product.ReferenceTime.UTC(), raw.Steps[len(raw.Steps)-1].To.UTC())
	}
	if from, to := snap.Measured(); !from.Equal(raw.Steps[0].From) || !to.Equal(raw.Steps[0].To) {
		t.Errorf("measured span = %s..%s, want %s..%s", from.UTC(), to.UTC(),
			raw.Steps[0].From.UTC(), raw.Steps[0].To.UTC())
	}

	geometry := &product.Geometry
	probes := []struct {
		row, column int
		note        string
	}{
		{row: 150, column: 100, note: "the cell the outage accumulation excludes"},
		{row: 382, column: 350, note: "a known zero near the middle"},
		{row: 0, column: 0, note: "the first cell, over water"},
		{row: geometry.Rows - 1, column: geometry.Columns - 1, note: "the last cell"},
		{row: 500, column: 640, note: "the coast"},
		{row: 360, column: 340, note: "inland"},
		{row: 400, column: 360, note: "inland, south-east"},
		{row: 420, column: 320, note: "inland, south-west"},
		{row: 340, column: 330, note: "inland, north"},
	}
	times := []time.Time{
		product.ReferenceTime.Add(2 * time.Minute),  // in the step of measured rain
		product.ReferenceTime.Add(7 * time.Minute),  // a forecast interval
		product.ReferenceTime.Add(90 * time.Minute), // deeper in the horizon
		product.ReferenceTime.Add(3 * time.Hour),    // past every step
	}

	var probed, covered, unknowns int
	for _, probe := range probes {
		east, north := geometry.CellCenter(probe.row, probe.column)
		latitude, longitude := snap.Projection().Inverse(east, north)
		at := core.Coordinate{Latitude: latitude, Longitude: longitude}
		for _, when := range times {
			want, err := raw.At(at, when)
			if err != nil {
				t.Fatalf("sample the provider pair: %v", err)
			}
			got, err := snap.At(at, when)
			if err != nil {
				t.Fatalf("sample the snapshot: %v", err)
			}
			probed++
			label := probe.note + " at " + when.UTC().Format(time.RFC3339)
			if got.Available != want.Available {
				t.Errorf("%s: available = %t, want %t", label, got.Available, want.Available)
				continue
			}
			if !got.IntervalFrom.Equal(want.IntervalFrom) || !got.IntervalTo.Equal(want.IntervalTo) {
				t.Errorf("%s: interval = %s..%s, want %s..%s", label,
					got.IntervalFrom.UTC(), got.IntervalTo.UTC(),
					want.IntervalFrom.UTC(), want.IntervalTo.UTC())
			}
			if !got.Available {
				unknowns++
				continue
			}
			covered++
			if tolerance := math.Max(1e-12, math.Abs(want.RateMMPerHour)*1e-12); math.Abs(got.RateMMPerHour-want.RateMMPerHour) > tolerance {
				t.Errorf("%s: rate = %v mm/h, want %v", label, got.RateMMPerHour, want.RateMMPerHour)
			}
		}
	}
	if probed < 20 || covered < 10 || unknowns == 0 {
		t.Errorf("probed %d samples, %d covered and %d unknown; the fixture should offer all three",
			probed, covered, unknowns)
	}

	provenance := strings.Join(snap.Provenance(), "\n")
	for _, want := range []string{
		product.Source.Name, product.Source.SHA256,
		masked.MaskSource().Name, masked.MaskSource().SHA256,
		"CC BY 4.0",
	} {
		if !strings.Contains(provenance, want) {
			t.Errorf("provenance does not name %q:\n%s", want, provenance)
		}
	}
}

func TestOpenRefusesAPayloadWhoseBytesChanged(t *testing.T) {
	payload := mustPairPayload(t, wetForecast, wetAccumulation)
	if len(payload) < 2000 {
		t.Fatalf("the wet payload is only %d bytes", len(payload))
	}

	broken := append([]byte{}, payload...)
	broken[len(broken)-1000] ^= 0xff
	if _, err := Open(broken); err == nil {
		t.Error("a payload whose bytes changed opened without a complaint")
	} else if !strings.Contains(err.Error(), "digest") && !strings.Contains(err.Error(), "inflated") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}

	_, body := splitPayload(t, payload)
	header := mustHeader(t, payload)
	if want := sha256.Sum256(inflatedBody(t, body, header.Body.Bytes)); hex.EncodeToString(want[:]) != header.Body.SHA256 {
		t.Error("the declared body digest is not the digest of the body")
	}
}

func TestOpenRefusesAHeaderThatLiesAboutItsBody(t *testing.T) {
	payload := mustPairPayload(t, wetForecast, wetAccumulation)

	lying := mutate(t, payload, func(header *Metadata) { header.Body.Bytes += 2 })
	if _, err := Open(lying); err == nil {
		t.Error("a body length that disagrees with the grid opened without a complaint")
	} else if !strings.Contains(err.Error(), "body") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}

	// A body shorter than the grid it claims, with an honest declared length:
	// only the arithmetic between grid and length can catch this one.
	metadata, body := splitPayload(t, payload)
	short := joinPayload(metadata, body[:len(body)-9])
	if _, err := Open(short); err == nil {
		t.Error("a truncated body opened without a complaint")
	} else if !strings.Contains(err.Error(), "digest") && !strings.Contains(err.Error(), "body") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
}

func TestOpenRefusesWhatItCannotBound(t *testing.T) {
	payload := mustPairPayload(t, wetForecast, wetAccumulation)

	for _, test := range []struct {
		name   string
		mutate func(*Metadata)
		wants  string
	}{
		{
			name:   "a grid no machine can hold",
			mutate: func(header *Metadata) { header.Grid.Columns = 1 << 24 },
			wants:  "cells",
		},
		{
			name: "more steps than a reader will count",
			mutate: func(header *Metadata) {
				header.Steps = append(header.Steps, make([]Step, MaxSteps)...)
			},
			wants: "steps",
		},
		{
			name:   "a codec nobody specified",
			mutate: func(header *Metadata) { header.Body.Compression = "xz" },
			wants:  "coded",
		},
		{
			name:   "steps that leave a hole between them",
			mutate: func(header *Metadata) { header.Steps = append(header.Steps[:1], header.Steps[2:]...) },
			wants:  "start where",
		},
		{
			name:   "a sample that is not two bytes wide",
			mutate: func(header *Metadata) { header.Variable.BytesPerSample = 4 },
			wants:  "sample",
		},
		{
			name:   "a projection nobody verified",
			mutate: func(header *Metadata) { header.Grid.CRS = "+proj=tmerc +lat_0=52 +lon_0=5 +units=km" },
			wants:  "stere",
		},
	} {
		mutated := mutate(t, payload, test.mutate)
		if _, err := Open(mutated); err == nil {
			t.Errorf("%s: opened without a complaint", test.name)
		} else if !strings.Contains(err.Error(), test.wants) {
			t.Errorf("%s: the failure names the wrong problem: %v", test.name, err)
		}
	}
}

func TestOpenRefusesAFormatItDoesNotKnow(t *testing.T) {
	payload := mustPairPayload(t, wetForecast, wetAccumulation)

	unknown := append([]byte{}, payload...)
	copy(unknown, "RVSNAP9\x00")
	if _, err := Open(unknown); err == nil {
		t.Error("an unknown magic opened without a complaint")
	} else if !strings.Contains(err.Error(), "magic") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}

	mutated := mutate(t, payload, func(header *Metadata) { header.Format = "rainvector-snapshot-v2" })
	if _, err := Open(mutated); err == nil {
		t.Error("an unknown payload format opened without a complaint")
	} else if !strings.Contains(err.Error(), "format") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
}

// TestEncodeRefusesWhatItCannotState keeps the encoder honest about the one
// claim that makes the format lossless: no known code may look like a missing
// one, and every step must be a step of the same grid.
func TestEncodeRefusesWhatItCannotState(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*Forecast)
		wants  string
	}{
		{
			name:   "the same no-data code stated twice",
			mutate: func(forecast *Forecast) { forecast.Steps[0].NoData = []uint16{65535, 65535} },
			wants:  "twice",
		},
		{
			name:   "no code for no data at all",
			mutate: func(forecast *Forecast) { forecast.Steps[0].NoData = nil },
			wants:  "no data",
		},
		{
			name:   "a raster of the wrong size",
			mutate: func(forecast *Forecast) { forecast.Steps[0].Values = shortValues() },
			wants:  "cells",
		},
		{
			name:   "a step that does not end after it starts",
			mutate: func(forecast *Forecast) { forecast.Steps[0].To = forecast.Steps[0].From },
			wants:  "interval",
		},
		{
			name:   "steps that leave a gap between them",
			mutate: func(forecast *Forecast) { forecast.Steps[1].From = forecast.Steps[1].From.Add(time.Minute) },
			wants:  "interval",
		},
		{
			name:   "a scale that turns rain upside down",
			mutate: func(forecast *Forecast) { forecast.Steps[0].Scale = -1 },
			wants:  "scale",
		},
		{
			name:   "no steps at all",
			mutate: func(forecast *Forecast) { forecast.Steps = nil },
			wants:  "steps",
		},
		{
			name:   "a grid nobody described",
			mutate: func(forecast *Forecast) { forecast.Grid.Columns = 0 },
			wants:  "columns",
		},
		{
			name:   "a source with no digest to name",
			mutate: func(forecast *Forecast) { forecast.Provenance.Sources[0].SHA256 = "" },
			wants:  "digest",
		},
	} {
		encoded := tinyForecast()
		test.mutate(encoded)
		if _, err := Encode(encoded); err == nil {
			t.Errorf("%s: encoded without a complaint", test.name)
		} else if !strings.Contains(err.Error(), test.wants) {
			t.Errorf("%s: the failure names the wrong problem: %v", test.name, err)
		}
	}
}

// TestTinySnapshotSaysExactlyWhatItMeans checks the rules a 25 MiB fixture
// cannot isolate: one mask bit, the second step's offset, and the code that
// means nothing at all.
func TestTinySnapshotSaysExactlyWhatItMeans(t *testing.T) {
	encoded := tinyForecast()
	payload, err := Encode(encoded)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	snap, err := Open(payload)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	for _, probe := range []struct {
		row, column, step int
		rate              float64
		available         bool
	}{
		{row: 0, column: 0, step: 0, rate: 0, available: true},
		{row: 2, column: 1, step: 0, rate: 5 * 0.12, available: true},
		{row: 1, column: 1, step: 0, available: false}, // excluded by the mask
		{row: 1, column: 1, step: 1, available: false}, // the mask is one mask for every step
		{row: 2, column: 1, step: 1, available: false}, // the provider's missing code
		{row: 0, column: 1, step: 1, rate: 20*0.12 + 0.25, available: true},
	} {
		got, err := snap.At(centreOf(encoded, probe.row, probe.column),
			encoded.Steps[probe.step].From.Add(time.Minute))
		if err != nil {
			t.Fatalf("sample row %d column %d: %v", probe.row, probe.column, err)
		}
		if got.Available != probe.available {
			t.Errorf("row %d column %d step %d: available = %t, want %t",
				probe.row, probe.column, probe.step, got.Available, probe.available)
			continue
		}
		if !probe.available {
			continue
		}
		if math.Abs(got.RateMMPerHour-probe.rate) > 1e-12 {
			t.Errorf("row %d column %d step %d: rate = %v mm/h, want %v",
				probe.row, probe.column, probe.step, got.RateMMPerHour, probe.rate)
		}
	}

	provenance := strings.Join(snap.Provenance(), "\n")
	for _, want := range []string{"SYNTHETIC.h5", "CC BY 4.0", strings.Repeat("a", 64)} {
		if !strings.Contains(provenance, want) {
			t.Errorf("provenance does not name %q:\n%s", want, provenance)
		}
	}
}

// TestPayloadCarriesTheDocumentedLayout pins the byte order an independent
// implementation reads: magic, metadata length, metadata, then one DEFLATE
// stream holding the mask bitmap, the high plane and the low plane in that
// order. docs/protocol.md is the contract; this is the proof.
func TestPayloadCarriesTheDocumentedLayout(t *testing.T) {
	payload, err := Encode(tinyForecast())
	if err != nil {
		t.Fatal(err)
	}
	if got := string(payload[:len(magic)]); got != magic {
		t.Errorf("magic = %q, want %q", got, magic)
	}

	_, body := splitPayload(t, payload)
	header := mustHeader(t, payload)
	cells := header.Grid.Rows * header.Grid.Columns
	if want := maskBytes(cells) + 2*len(header.Steps)*cells; header.Body.Bytes != want {
		t.Errorf("declared body length = %d, want mask plus two planes = %d", header.Body.Bytes, want)
	}
	if header.Body.MaskBits != cells {
		t.Errorf("mask bits = %d, want the %d cells of one step", header.Body.MaskBits, cells)
	}

	inflated := inflatedBody(t, body, header.Body.Bytes)
	mask := inflated[:maskBytes(cells)]
	if got, want := mask[0], byte(0b0011_0111); got != want {
		t.Errorf("mask = %08b, want %08b: five cells covered, cell 3 excluded", got, want)
	}
	planes := inflated[maskBytes(cells):]
	high, low := planes[:2*cells], planes[2*cells:]
	for i, code := range high[:2*cells-1] {
		if code != 0 {
			t.Fatalf("high plane byte %d = %d, want 0", i, code)
		}
	}
	if got, want := high[len(high)-1], byte(65534>>8); got != want {
		t.Errorf("high plane byte %d = %d, want %d, the missing-value code", len(high)-1, got, want)
	}
	if wantLow := []byte{0, 1, 2, 3, 4, 5, 10, 20, 30, 40, 50, 254}; !bytes.Equal(low, wantLow) {
		t.Errorf("low plane = %v, want %v", low, wantLow)
	}
	if digest := sha256.Sum256(inflated); hex.EncodeToString(digest[:]) != header.Body.SHA256 {
		t.Error("the declared body digest is not the digest of the body")
	}
}

// TestMetadataNumbersSurviveTheWire is why the format writes its own number
// form: JSON's own differs between languages, and a drift of one bit moves the
// grid every sample is placed on.
func TestMetadataNumbersSurviveTheWire(t *testing.T) {
	payload, err := Encode(tinyForecast())
	if err != nil {
		t.Fatal(err)
	}
	metadata, _ := splitPayload(t, payload)

	var raw map[string]any
	if err := json.Unmarshal(metadata, &raw); err != nil {
		t.Fatal(err)
	}
	grid := raw["grid"].(map[string]any)
	canonical := regexp.MustCompile(`^-?\d\.\d{17}e[+-]\d{2,}$`)
	for _, field := range []string{"xOffset", "yOffset", "xSize", "ySize"} {
		text, ok := grid[field].(string)
		if !ok {
			t.Fatalf("grid.%s = %#v, want a canonical decimal string", field, grid[field])
		}
		if !canonical.MatchString(text) {
			t.Errorf("grid.%s = %q, want the documented %s form", field, text, "%.17e")
		}
	}
	var header Metadata
	if err := json.Unmarshal(metadata, &header); err != nil {
		t.Fatal(err)
	}
	if header.Grid.YSize.Float() >= 0 {
		t.Errorf("ySize = %v, want a negative size while the northing decreases", header.Grid.YSize.Float())
	}
	if got, want := header.Steps[0].Scale.Float(), 0.12; got != want {
		t.Errorf("step scale = %v, want the exact %v the forecast states", got, want)
	}
}

// tinyForecast is a hand-built snapshot input: a 3x2 grid over two steps, one
// mask that excludes a single cell, and codes small enough to read by eye.
func tinyForecast() *Forecast {
	return &Forecast{
		// The first step ends at the reference time, which is what a nowcast's
		// first step is: the five minutes it measured.
		ReferenceTime: time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
		Region:        Region{Provider: "knmi", Dataset: "radar_forecast", DatasetVersion: "2.0", ID: "nl"},
		Grid: Grid{
			Rows: 3, Columns: 2,
			XOffset: 0, YOffset: 3650, XSize: 1, YSize: -1,
			DimensionUnits: "KM,KM", ParAxes: "X,Y", Registration: "LU", DisplayOrigin: "UL",
			CRS: "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +x_0=0 +y_0=0 +units=km",
		},
		// Cell 3 (row 1, column 1) is the one the mask excludes.
		Covers: func(row, column int) bool { return !(row == 1 && column == 1) },
		Steps: []Step{
			{
				From:   time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC),
				To:     time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
				Scale:  0.12,
				Offset: 0,
				NoData: []uint16{65534, 65535},
				Values: func() ([]uint16, error) { return []uint16{0, 1, 2, 3, 4, 5}, nil },
			},
			{
				From:   time.Date(2026, 12, 13, 6, 5, 0, 0, time.UTC),
				To:     time.Date(2026, 12, 13, 6, 10, 0, 0, time.UTC),
				Scale:  0.12,
				Offset: 0.25,
				NoData: []uint16{65534, 65535},
				Values: func() ([]uint16, error) { return []uint16{10, 20, 30, 40, 50, 65534}, nil },
			},
		},
		Provenance: Provenance{
			Provider: "KNMI", Attribution: "KNMI, CC BY 4.0", License: "CC BY 4.0",
			NormalizationVersion: "1",
			Transformations:      []string{"accumulation depths divided by the forecast interval"},
			Sources: []Source{{
				Role: "forecast", Dataset: "radar_forecast", DatasetVersion: "2.0",
				File: "SYNTHETIC.h5", SHA256: strings.Repeat("a", 64), Bytes: 12,
				Created:      time.Date(2026, 12, 13, 6, 1, 0, 0, time.UTC),
				LastModified: time.Date(2026, 12, 13, 6, 1, 0, 0, time.UTC),
			}},
		},
	}
}

// shortValues is one cell short of the grid, which is the mistake a truncated
// or mismatched raster makes.
func shortValues() func() ([]uint16, error) {
	return func() ([]uint16, error) { return []uint16{0, 1, 2, 3, 4}, nil }
}

// centreOf names the position of one cell of a synthetic grid the way a
// consumer reaches it: through the projection, not through the grid array.
func centreOf(forecast *Forecast, row, column int) core.Coordinate {
	east := forecast.Grid.XOffset.Float() + (float64(column)+0.5)*forecast.Grid.XSize.Float()
	north := -forecast.Grid.YOffset.Float() + (float64(row)+0.5)*forecast.Grid.YSize.Float()
	projection, err := geo.PolarStereographicFromProj4(forecast.Grid.CRS)
	if err != nil {
		panic(err)
	}
	latitude, longitude := projection.Inverse(east, north)
	return core.Coordinate{Latitude: latitude, Longitude: longitude}
}

// fixture helpers /////////////////////////////////////////////////////////////////////////////

func openPair(t *testing.T, forecastName, accumulationName string) (*knmi.File, *knmi.MaskedForecast) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	file := func(name string) string { return filepath.Join(root, "testdata", "knmi", name) }
	product, err := knmi.Open(file(forecastName))
	if err != nil {
		t.Fatalf("open the forecast fixture: %v", err)
	}
	observation, err := knmi.Open(file(accumulationName))
	if err != nil {
		t.Fatalf("open the accumulation fixture: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "testdata", "knmi", "domain-mask-revisions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var revisions map[string]knmi.FileRevision
	if err := json.Unmarshal(raw, &revisions); err != nil {
		t.Fatal(err)
	}
	masked, err := product.WithDomainMask(observation,
		revisions[product.Source.Name], revisions[observation.Source.Name])
	if err != nil {
		t.Fatalf("pair the fixtures: %v", err)
	}
	return product, masked
}

func mustKNMI(t *testing.T, product *knmi.File, masked *knmi.MaskedForecast) *Forecast {
	t.Helper()
	normalized, err := KNMI(product, masked)
	if err != nil {
		t.Fatalf("describe the pair as a snapshot: %v", err)
	}
	return normalized
}

// mustPairPayload normalizes a real KNMI pair and writes it out, which is the
// path a cache publisher takes.
func mustPairPayload(t *testing.T, forecastName, accumulationName string) []byte {
	t.Helper()
	product, masked := openPair(t, forecastName, accumulationName)
	return mustEncode(t, mustKNMI(t, product, masked))
}

func mustEncode(t *testing.T, forecast *Forecast) []byte {
	t.Helper()
	payload, err := Encode(forecast)
	if err != nil {
		t.Fatalf("encode the snapshot: %v", err)
	}
	return payload
}

func splitPayload(t *testing.T, payload []byte) ([]byte, []byte) {
	t.Helper()
	if len(payload) < len(magic)+4 {
		t.Fatalf("payload is %d bytes", len(payload))
	}
	if got := string(payload[:len(magic)]); got != magic {
		t.Fatalf("magic = %q", got)
	}
	n := int(binary.LittleEndian.Uint32(payload[len(magic):]))
	if 12+n > len(payload) {
		t.Fatal("the metadata length runs past the payload")
	}
	return payload[12 : 12+n], payload[12+n:]
}

func joinPayload(metadata, body []byte) []byte {
	out := make([]byte, 12+len(metadata)+len(body))
	copy(out, magic)
	binary.LittleEndian.PutUint32(out[len(magic):], uint32(len(metadata)))
	copy(out[12:], metadata)
	copy(out[12+len(metadata):], body)
	return out
}

func inflatedBody(t *testing.T, body []byte, declared int) []byte {
	t.Helper()
	reader := flate.NewReader(bytes.NewReader(body))
	defer reader.Close()
	out, err := io.ReadAll(io.LimitReader(reader, int64(declared)+1))
	if err != nil {
		t.Fatalf("inflate: %v", err)
	}
	if len(out) != declared {
		t.Fatalf("inflated %d bytes, declared %d", len(out), declared)
	}
	return out
}

func mutate(t *testing.T, payload []byte, change func(*Metadata)) []byte {
	t.Helper()
	metadata, body := splitPayload(t, payload)
	var header Metadata
	if err := json.Unmarshal(metadata, &header); err != nil {
		t.Fatal(err)
	}
	change(&header)
	rewritten, err := json.Marshal(&header)
	if err != nil {
		t.Fatal(err)
	}
	return joinPayload(rewritten, body)
}

func mustHeader(t *testing.T, payload []byte) Metadata {
	t.Helper()
	metadata, _ := splitPayload(t, payload)
	var header Metadata
	if err := json.Unmarshal(metadata, &header); err != nil {
		t.Fatal(err)
	}
	return header
}
