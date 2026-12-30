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

	winterForecast     = "RAD_NL25_RAC_FM_202602150000.h5"
	winterAccumulation = "RAD_NL25_RAC_RT_202602150000.h5"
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
	// The first step's own span is what a nowcast's "measured" window is, and it
	// is read from the payload's header rather than from an accessor: the answer
	// reports it beside the predicted span, so the boundary that survives the
	// round trip is the one that matters (GLOSSARY "Coverage").
	if first := snap.Metadata().Steps[0]; !first.From.Equal(raw.Steps[0].From) || !first.To.Equal(raw.Steps[0].To) {
		t.Errorf("first step = %s..%s, want %s..%s", first.From.UTC(), first.To.UTC(),
			raw.Steps[0].From.UTC(), raw.Steps[0].To.UTC())
	}

	geometry := &product.Geometry
	// The probes are placed by the provider's own geometry and brought to a
	// place by the projection, so every sample is asked about a cell the test
	// chose rather than one the reader under test would have chosen.
	projection, err := product.Projection()
	if err != nil {
		t.Fatalf("projection: %v", err)
	}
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
		latitude, longitude := projection.Inverse(east, north)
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
		{
			// Two dimensions that each fit an int, whose product does not. A
			// reader that multiplied first would see a small cell count here and
			// size its allocation, its body length and its row stride from
			// arithmetic that wrapped on the way (docs/protocol.md: limits).
			name: "dimensions whose product does not fit an int",
			mutate: func(header *Metadata) {
				header.Grid.Rows, header.Grid.Columns = 1<<40, 1<<24
			},
			wants: "cells",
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

// TestOpenRefusesAHeaderThatSaysMoreThanTheFormat: a key this version never
// defined means the payload was written by something reading a different
// contract, and the format string alone cannot catch that — a key can be added
// inside one version. Sampling numbers whose meaning a reader has not read is a
// guess presented as weather.
func TestOpenRefusesAHeaderThatSaysMoreThanTheFormat(t *testing.T) {
	payload := mustPairPayload(t, wetForecast, wetAccumulation)
	header, body := splitPayload(t, payload)

	padded := append([]byte(nil), header[:len(header)-1]...)
	padded = append(padded, []byte(`,"experiment":"a key no version of this format defined"}`)...)
	if _, err := Open(joinPayload(padded, body)); err == nil {
		t.Error("a payload naming a field this format never defined was opened without a complaint")
	} else if !strings.Contains(err.Error(), "metadata") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
}

// TestOpenRefusesABodyThatStoppedShort is the truncated-download case, which is
// the one a reader must not shrug at: DEFLATE can yield the declared length of
// samples and still have been cut off before its final block, and a forecast
// whose tail went missing looks exactly like a quiet horizon otherwise
// (docs/protocol.md: integrity checks).
func TestOpenRefusesABodyThatStoppedShort(t *testing.T) {
	payload := mustPairPayload(t, wetForecast, wetAccumulation)
	header, body := splitPayload(t, payload)
	if len(body) < 64 {
		t.Skipf("this payload's body is %d bytes, too small to truncate meaningfully", len(body))
	}
	if _, err := Open(joinPayload(header, body[:len(body)*3/4])); err == nil {
		t.Error("a body that stopped before the end of its stream was accepted")
	} else if !strings.Contains(err.Error(), "inflat") {
		t.Errorf("the failure names the wrong problem: %v", err)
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

// TestOpenRefusesAGridThatIsNotThisDomain is the reason a payload's projection is not
// merely parsed: every one of these stays self-consistent with the offsets and cell
// sizes beside it, and describes a piece of the world that is not the Netherlands.
// The samples decode, the rates are plausible, and the rain is somewhere else.
func TestOpenRefusesAGridThatIsNotThisDomain(t *testing.T) {
	payload := mustPairPayload(t, wetForecast, wetAccumulation)
	for _, test := range []struct {
		name  string
		field string
		value any
		wants string
	}{
		{name: "a meridian turned away from Greenwich", field: "crs",
			value: "+proj=stere +lat_0=90 +lon_0=10 +lat_ts=60 +a=6378137 +b=6356752 +x_0=0 +y_0=0 +units=km",
			wants: "meridian"},
		{name: "another standard parallel", field: "crs",
			value: "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=50 +a=6378137 +b=6356752 +x_0=0 +y_0=0 +units=km",
			wants: "true scale"},
		{name: "an ellipsoid that is not WGS84", field: "crs",
			value: "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6377397.155 +b=6356078.96281816 +x_0=0 +y_0=0 +units=km",
			wants: "eccentricity"},
		{name: "rows that run north instead of south", field: "ySize",
			value: "1.00000000000000000e+00", wants: "south"},
		{name: "cells measured in metres", field: "dimensionUnits", value: "M,M", wants: "dimensionUnits"},
		{name: "a projection that emits metres beside a kilometre grid", field: "crs",
			value: "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +x_0=0 +y_0=0 +units=m",
			wants: "emits m"},
		{name: "an Earth at half the scale, which no angle or shape can tell", field: "crs",
			value: "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=3189.0685 +b=3178.376 +x_0=0 +y_0=0 +units=km",
			wants: "scaled"},
		{name: "a grid shifted off the projection's origin", field: "crs",
			value: "+proj=stere +lat_0=90 +lon_0=0 +lat_ts=60 +a=6378137 +b=6356752 +x_0=100 +y_0=0 +units=km",
			wants: "shifted"},
		{name: "a grid placed by its cell centres", field: "pixelRegistration", value: "CC", wants: "pixelRegistration"},
	} {
		revised := withGridField(t, payload, test.field, test.value)
		if _, err := Open(revised); err == nil {
			t.Errorf("%s: a payload describing another piece of the world was opened without a complaint", test.name)
			continue
		} else if !strings.Contains(err.Error(), test.wants) {
			t.Errorf("%s: the failure names the wrong problem: %v", test.name, err)
		}
	}
}

// TestOpenRefusesBytesAfterTheBodysStream is the second half of the framing: the
// metadata ends at its object and the body ends at its stream, so no bytes exist whose
// meaning the format does not state. A DEFLATE reader stops at its final block on its
// own, which is what lets a reader notice what was appended after it.
func TestOpenRefusesBytesAfterTheBodysStream(t *testing.T) {
	payload := mustPairPayload(t, wetForecast, wetAccumulation)
	header, body := splitPayload(t, payload)

	tailed := joinPayload(header, append(append([]byte(nil), body...), 0x00))
	if _, err := Open(tailed); err == nil {
		t.Error("bytes appended after the body's DEFLATE stream were read as though they belonged to it")
	} else if !strings.Contains(err.Error(), "follow the body") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
}

// TestOpenRefusesAMetadataRegionWithTwoValues: the framed region holds one JSON
// object, and a second value inside it is not something a reader can decide the
// meaning of.
func TestOpenRefusesAMetadataRegionWithTwoValues(t *testing.T) {
	payload := mustPairPayload(t, wetForecast, wetAccumulation)
	header, body := splitPayload(t, payload)

	doubled := append(append([]byte(nil), header...), []byte(`{"format":"rainvector-snapshot-v1"}`)...)
	if _, err := Open(joinPayload(doubled, body)); err == nil {
		t.Error("a metadata region holding two values was opened without a complaint")
	} else if !strings.Contains(err.Error(), "followed by") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}

	// A stray closing delimiter is the other way the region can fail to end where
	// the object does, and `Decoder.More` alone does not see it.
	stray := append(append([]byte(nil), header...), '}')
	if _, err := Open(joinPayload(stray, body)); err == nil {
		t.Error("a metadata region with a stray closing brace was opened without a complaint")
	} else if !strings.Contains(err.Error(), "followed by") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
}

// withGridField states one payload's grid field differently, leaving the samples and
// their digest alone: the way a payload from a program that misunderstood the domain
// looks to a reader.
func withGridField(t *testing.T, payload []byte, field string, value any) []byte {
	t.Helper()
	header, body := splitPayload(t, payload)
	var metadata map[string]any
	if err := json.Unmarshal(header, &metadata); err != nil {
		t.Fatalf("the committed payload's metadata does not read: %v", err)
	}
	grid, ok := metadata["grid"].(map[string]any)
	if !ok {
		t.Fatal("the committed payload's metadata has no grid to change")
	}
	grid[field] = value
	revised, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	return joinPayload(revised, body)
}

// TestThePinnedDomainIsTheOneTheProviderPublishes keeps the numbers a client and a
// publisher both refuse anything else by honest. They are not folklore about the KNMI
// product: they are measured from the provider's published pairs, and if the product
// moves, this test fails before a client ever rejects a real forecast.
func TestThePinnedDomainIsTheOneTheProviderPublishes(t *testing.T) {
	for _, pair := range [][2]string{{wetForecast, wetAccumulation}, {winterForecast, winterAccumulation}} {
		opened, err := Open(mustPairPayload(t, pair[0], pair[1]))
		if err != nil {
			t.Fatalf("%s: %v", pair[0], err)
		}
		if err := KNMIRadarDomain.Check(opened); err != nil {
			t.Errorf("%s: the domain this repository pins refuses a forecast the provider actually publishes, so every client would too: %v",
				pair[0], err)
		}
	}
}

// TestCheckRefusesACroppedForecastOfTheRightRegion is the promise a label cannot keep:
// the forecast below names the Netherlands, sits on its projection and its reference
// time, and covers twenty cells of it for ten minutes.
func TestCheckRefusesACroppedForecastOfTheRightRegion(t *testing.T) {
	forecast := tinyForecast()
	forecast.Grid.Rows, forecast.Grid.Columns = 4, 5
	cells := forecast.Grid.Rows * forecast.Grid.Columns
	forecast.Covers = func(row, column int) bool { return true }
	for index := range forecast.Steps {
		step := index
		forecast.Steps[index].Values = func() ([]uint16, error) {
			codes := make([]uint16, cells)
			for cell := range codes {
				codes[cell] = uint16((step + cell) % 40)
			}
			return codes, nil
		}
	}
	payload, err := Encode(forecast)
	if err != nil {
		t.Fatalf("the cropped forecast does not even encode: %v", err)
	}
	opened, err := Open(payload)
	if err != nil {
		t.Fatalf("the cropped forecast is not a readable payload: %v", err)
	}
	if err := KNMIRadarDomain.Check(opened); err == nil {
		t.Error("a forecast covering a corner of the domain was accepted as the whole of it")
	} else if !strings.Contains(err.Error(), "4 by 5") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
}

// TestCheckRefusesAForecastWhoseTimeIsOneLongStep: a horizon is two endpoints, and
// twenty-five intervals of five minutes and one interval of two hours agree about both
// of them. What a trip integrates is the sequence, and what a nowcast starts from is the
// measurement in the first of them (DESIGN.md 4.1, DESIGN.md 6.3).
func TestCheckRefusesAForecastWhoseTimeIsOneLongStep(t *testing.T) {
	reference := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	merged := []Step{{From: reference.Add(-5 * time.Minute), To: reference.Add(115 * time.Minute)}}
	if err := KNMIRadarDomain.checkTimes(merged, reference); err == nil {
		t.Error("one step of two hours was accepted as twenty-five intervals of five minutes")
	} else if !strings.Contains(err.Error(), "step 1 covers 2h0m0s") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}

	predictedOnly := []Step{{From: reference, To: reference.Add(5 * time.Minute)}}
	if err := KNMIRadarDomain.checkTimes(predictedOnly, reference); err == nil {
		t.Error("a forecast that never states what it measured was accepted")
	} else if !strings.Contains(err.Error(), "first interval ends") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}

	var measured []Step
	for index := range 25 {
		measured = append(measured, Step{
			From: reference.Add(time.Duration(index-1) * 5 * time.Minute),
			To:   reference.Add(time.Duration(index) * 5 * time.Minute),
		})
	}
	if err := KNMIRadarDomain.checkTimes(measured, reference); err != nil {
		t.Errorf("the sequence the provider publishes was refused: %v", err)
	}
}

// TestCheckRefusesAnotherProductsGrid is the identity half of the promise, and the one
// a store cannot catch by itself: the manifest is filed under the region the payload
// names, so a payload with this grid and somebody else's dataset version is published,
// advertised and then refused by every client that reads it. The publisher has to refuse
// it before the pointer moves.
func TestCheckRefusesAnotherProductsGrid(t *testing.T) {
	forecast := tinyForecast()
	forecast.Region.DatasetVersion = "9.9"
	payload, err := Encode(forecast)
	if err != nil {
		t.Fatalf("the other product's forecast does not encode: %v", err)
	}
	opened, err := Open(payload)
	if err != nil {
		t.Fatalf("the other product's forecast is not a readable payload: %v", err)
	}
	if err := KNMIRadarDomain.Check(opened); err == nil {
		t.Error("a payload from another revision of the product was accepted as this one")
	} else if !strings.Contains(err.Error(), "9.9") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
}

// TestCheckRefusesAForecastThatRunsTooFar: a forecast with a twenty-sixth step is not a
// longer look at the same sky. The intervals beyond two hours were not measured by the
// product this domain describes, and a payload that states them under this region's
// name is describing something else.
func TestCheckRefusesAForecastThatRunsTooFar(t *testing.T) {
	reference := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	var longer []Step
	for index := range 26 {
		longer = append(longer, Step{
			From: reference.Add(time.Duration(index-1) * 5 * time.Minute),
			To:   reference.Add(time.Duration(index) * 5 * time.Minute),
		})
	}
	if err := KNMIRadarDomain.checkTimes(longer, reference); err == nil {
		t.Error("an extra interval was accepted as the product's two hours")
	} else if !strings.Contains(err.Error(), "26 steps") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
}

// TestSourcesNameOneForecast: provenance that names two files as the forecast leaves
// every reader to choose which claim to check the snapshot against, and the reader that
// publishes a manifest and the reader that installs one would not be forced to choose
// the same one.
func TestSourcesNameOneForecast(t *testing.T) {
	two := Provenance{Sources: []Source{
		{Role: RoleForecast, File: "RAD_NL25_RAC_FM_202612130600.h5"},
		{Role: RoleForecast, File: "RAD_NL25_RAC_FM_202612130555.h5"},
	}}
	if err := checkSources(two); err == nil {
		t.Error("provenance naming two forecast files was accepted")
	} else if !strings.Contains(err.Error(), "2 files") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
	if err := checkSources(Provenance{}); err == nil {
		t.Error("provenance naming no files at all was accepted")
	}
	if err := checkSources(Provenance{Sources: []Source{
		{Role: RoleForecast, File: "RAD_NL25_RAC_FM_202612130600.h5"},
		{Role: RoleDomainMask, File: "RAD_NL25_RAC_RT_202612130600.h5"},
	}}); err != nil {
		t.Errorf("the pair this format is made from was refused: %v", err)
	}

	forecast := tinyForecast()
	duplicate := forecast.Provenance.Sources[0]
	duplicate.File = "RAD_NL25_RAC_FM_202612130555.h5"
	forecast.Provenance.Sources = append(forecast.Provenance.Sources, duplicate)
	if _, err := Encode(forecast); err == nil {
		t.Error("a snapshot could be written with two forecast files in its provenance")
	}
}

// TestOpenRefusesProvenanceThatCannotBeChecked is the promise that makes the rest of
// provenance worth reading: the files a snapshot came from have to be identified by
// their content and their publication moment, or nobody can ask afterwards whether
// those files are still the ones the provider lists. The edits below keep the payload's
// length and framing exactly as they were and change only what the metadata says, so
// what is being tested is a reader meeting a payload, not this test's own writer.
func TestOpenRefusesProvenanceThatCannotBeChecked(t *testing.T) {
	payload, err := Encode(tinyForecast())
	if err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	if !bytes.Contains(payload, []byte(digest)) {
		t.Fatal("the fixture payload does not state a source digest to overwrite")
	}
	blind := bytes.Replace(payload, []byte(digest), []byte(strings.Repeat(" ", 64)), 1)
	if len(blind) != len(payload) {
		t.Fatal("the edited payload changed length, so it is no longer the same payload read twice")
	}
	if _, err := Open(blind); err == nil {
		t.Error("a payload that names its source file but cannot say which version of it was read was accepted")
	} else if !strings.Contains(err.Error(), "SHA-256") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}

	stamped := `2026-12-13T06:01:00Z`
	if !bytes.Contains(payload, []byte(stamped)) {
		t.Fatal("the fixture payload does not state a publication moment to overwrite")
	}
	undated := bytes.Replace(payload, []byte(stamped), []byte("0001-01-01T00:00:00Z"), 1)
	if _, err := Open(undated); err == nil {
		t.Error("a payload whose source files are dated at the year one was accepted")
	} else if !strings.Contains(err.Error(), "publication time") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
}

// TestCheckNamesTheFilesItsProvenanceClaims: the roles say which file did what, the
// dataset names say which product they came from, and the two timestamps say the record
// was copied from a listing entry rather than composed. A payload can carry a record
// whose role says one thing and whose dataset says another, or whose dates describe a
// pairing no provider produced, and neither the publisher nor the client would notice
// unless the domain says what its own records look like.
func TestCheckNamesTheFilesItsProvenanceClaims(t *testing.T) {
	reference := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	published := func(minutes int) time.Time {
		return reference.Add(time.Duration(minutes) * time.Minute)
	}
	forecastRecord := Source{
		Role: RoleForecast, Dataset: "radar_forecast", DatasetVersion: "2.0",
		File:    "RAD_NL25_RAC_FM_202612130600.h5",
		Created: published(2), LastModified: published(2),
	}
	maskRecord := Source{
		Role: RoleDomainMask, Dataset: "nl_rdr_data_rtcor_5m", DatasetVersion: "1.0",
		File:    "RAD_NL25_RAC_RT_202612130600.h5",
		Created: published(1), LastModified: published(1),
	}
	pair := func(forecast, mask Source) Provenance {
		return Provenance{Sources: []Source{forecast, mask}}
	}
	if err := KNMIRadarDomain.checkRecords(pair(forecastRecord, maskRecord), reference); err != nil {
		t.Errorf("the pair this product is made from was refused: %v", err)
	}

	bare := forecastRecord
	bare.Dataset = ""
	if err := KNMIRadarDomain.checkRecords(pair(bare, maskRecord), reference); err == nil {
		t.Error("a forecast record that names no dataset was accepted")
	} else if !strings.Contains(err.Error(), "no dataset") {
		t.Errorf("the failure hides the absent field: %v", err)
	}

	other := forecastRecord
	other.DatasetVersion = "1.0"
	if err := KNMIRadarDomain.checkRecords(pair(other, maskRecord), reference); err == nil {
		t.Error("a forecast record from another revision of the product was accepted under this region's name")
	} else if !strings.Contains(err.Error(), "1.0") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}

	// A record marked as the mask that is actually a copy of the forecast record: the
	// role says one thing and the dataset another, and the dataset is the address.
	borrowed := forecastRecord
	borrowed.Role = RoleDomainMask
	borrowed.File = maskRecord.File
	if err := KNMIRadarDomain.checkRecords(pair(forecastRecord, borrowed), reference); err == nil {
		t.Error("a domain-mask record naming the forecast's dataset was accepted")
	} else if !strings.Contains(err.Error(), "nl_rdr_data_rtcor_5m") {
		t.Errorf("the failure does not name the dataset a mask has to come from: %v", err)
	}

	if err := KNMIRadarDomain.checkRecords(Provenance{Sources: []Source{forecastRecord}}, reference); err == nil {
		t.Error("a forecast with no accumulation in its provenance was accepted as this product")
	} else if !strings.Contains(err.Error(), "0 accumulations") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}

	// The dates: one listing entry each, the accumulation after the minutes it
	// measured, and before the forecast written from it.
	touched := maskRecord
	touched.LastModified = touched.Created.Add(3 * time.Hour)
	if err := KNMIRadarDomain.checkRecords(pair(forecastRecord, touched), reference); err == nil {
		t.Error("an accumulation whose listing entry says it was rewritten after publication was accepted as original")
	} else if !strings.Contains(err.Error(), "overwritten") {
		t.Errorf("the failure does not name the event it is refusing: %v", err)
	}

	// Issue #11: a rewritten record becomes statement rather than request
	// when the payload attests a bracketed retrieval — both files re-issued
	// under brackets, the whole product corrected. The attestation buys the
	// rewrite no credibility it could not otherwise have, so the mask
	// moving alone, with the forecast's record still original, stays the
	// refusal it was.
	bracketed := func(s Source) Source {
		s.LastModified = s.Created.Add(time.Hour)
		s.Bracketed = true
		return s
	}
	if err := KNMIRadarDomain.checkRecords(pair(bracketed(forecastRecord), bracketed(maskRecord)), reference); err != nil {
		t.Errorf("a corrected pair, attested by brackets on both records, was refused: %v", err)
	}
	if err := KNMIRadarDomain.checkRecords(pair(forecastRecord, bracketed(maskRecord)), reference); err == nil {
		t.Error("a mask corrected under its forecast's silence was attested into acceptance")
	} else if !strings.Contains(err.Error(), "one-sided") {
		t.Errorf("the failure hides the one-sidedness: %v", err)
	}
	if err := KNMIRadarDomain.checkRecords(pair(bracketed(forecastRecord), maskRecord), reference); err != nil {
		t.Errorf("a re-issued forecast over the unchanged accumulation was refused: %v", err)
	}
	laterMask := bracketed(maskRecord)
	laterMask.LastModified = forecastRecord.Created.Add(2 * time.Hour)
	alreadyCorrected := bracketed(forecastRecord)
	if err := KNMIRadarDomain.checkRecords(pair(alreadyCorrected, laterMask), reference); err == nil {
		t.Error("a mask corrected after the forecast's own correction was attested into acceptance")
	} else if !strings.Contains(err.Error(), "one-sided") {
		t.Errorf("the refusal hides the one-sidedness: %v", err)
	}
	impossible := bracketed(forecastRecord)
	impossible.LastModified = impossible.Created.Add(-time.Hour)
	if err := KNMIRadarDomain.checkRecords(pair(impossible, maskRecord), reference); err == nil ||
		!strings.Contains(err.Error(), "before its publication") {
		t.Errorf("an attestation dating modification before publication: %v", err)
	}

	tooEarly := maskRecord
	tooEarly.Created, tooEarly.LastModified = reference.Add(-time.Hour), reference.Add(-time.Hour)
	if err := KNMIRadarDomain.checkRecords(pair(forecastRecord, tooEarly), reference); err == nil {
		t.Error("an accumulation published before the minutes it measured had ended was accepted")
	} else if !strings.Contains(err.Error(), "cannot be the accumulation") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}

	afterItsForecast := maskRecord
	afterItsForecast.Created = forecastRecord.Created.Add(time.Minute)
	afterItsForecast.LastModified = afterItsForecast.Created
	if err := KNMIRadarDomain.checkRecords(pair(forecastRecord, afterItsForecast), reference); err == nil {
		t.Error("an accumulation published after the forecast that was compared to it was accepted")
	} else if !strings.Contains(err.Error(), "no earlier than the forecast") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
}

// TestEncodeRefusesCodesNothingCanRead is the same bound as the reader's, on the way
// out: a writer that produced a third no-data code would hand the next program a payload
// it had to refuse, and the two implementations would disagree about what the same
// weather encodes to.
func TestEncodeRefusesCodesNothingCanRead(t *testing.T) {
	forecast := tinyForecast()
	forecast.Steps[0].NoData = append(forecast.Steps[0].NoData, 65530)
	if _, err := Encode(forecast); err == nil {
		t.Error("a step reserving three codes for no data encoded, and Open would refuse the payload")
	} else if !strings.Contains(err.Error(), "3 codes") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
}

// TestCheckStepsRefusesCodesNothingCanRead: a step may reserve the missing value and
// out of image. A third code would be a third meaning, and a reader that sampled only
// the first two would report it as rainfall.
func TestCheckStepsRefusesCodesNothingCanRead(t *testing.T) {
	reference := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	three := []Step{{
		From:   reference.Add(-5 * time.Minute),
		To:     reference,
		Scale:  0.12,
		NoData: []uint16{65532, 65533, 65534},
	}}
	if err := checkStepsForRead(three, reference); err == nil {
		t.Error("a step reserving three codes for no data was accepted, and the third would be read as rain")
	} else if !strings.Contains(err.Error(), "3 codes") {
		t.Errorf("the failure names the wrong problem: %v", err)
	}
}
