// SPDX-License-Identifier: MIT

package snapshot

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	core "github.com/Jasper-Ben/RainVector/internal/forecast"
	"github.com/Jasper-Ben/RainVector/internal/geo"
)

// The independent fixture: tools/rainvector_protocol/encode.py implements
// docs/protocol.md from the Python side and wrote the payload committed under
// testdata/protocol, together with the values a reader must reach. Nothing here
// consults the Go encoder, so agreement means the format means what it says and
// not that one program agreed with itself.
//
// Regenerate it inside nix develop:
//
//	python3 tools/rainvector_protocol/encode.py \
//	  --out testdata/protocol/rainvector-snapshot-v1.bin.zz \
//	  --expected testdata/protocol/rainvector-snapshot-v1.json
func TestIndependentFixtureDecodesToWhatItPromises(t *testing.T) {
	payload, fixture := readFixture(t)
	snap, err := Open(payload)
	if err != nil {
		t.Fatalf("the Go reader refused a payload written by the independent encoder: %v", err)
	}

	if got, want := len(snap.Metadata().Steps), len(fixture.Steps); got != want {
		t.Fatalf("the payload carries %d steps, the fixture promises %d", got, want)
	}
	if !snap.ReferenceTime().Equal(fixture.ReferenceTime) {
		t.Errorf("reference time = %s, want %s", snap.ReferenceTime().UTC(), fixture.ReferenceTime.UTC())
	}
	if got, want := snap.Region(), (Region{Provider: "knmi", Dataset: "radar_forecast", DatasetVersion: "2.0", ID: "nl"}); got != want {
		t.Errorf("region = %+v, want %+v", got, want)
	}

	for index, want := range fixture.Steps {
		got := snap.Metadata().Steps[index]
		if !got.From.Equal(want.From) || !got.To.Equal(want.To) {
			t.Errorf("step %d interval = %s..%s, want %s..%s", index,
				got.From.UTC(), got.To.UTC(), want.From.UTC(), want.To.UTC())
		}
		if got.Scale.Float() != want.Scale || got.Offset.Float() != want.Offset {
			t.Errorf("step %d arithmetic = %.17e·PV+%.17e, want %.17e·PV+%.17e", index,
				got.Scale.Float(), got.Offset.Float(), want.Scale, want.Offset)
		}
	}

	// Every cell of every step: a value the fixture lists must arrive as that
	// rate, and one it leaves out must arrive as unknown. Both halves matter —
	// a reader that forgot the mask would report a whole country of covered
	// cells and never fail this test on the values alone.
	wanted := map[sampleKey]float64{}
	for _, one := range fixture.Samples {
		wanted[sampleKey{one.Row, one.Column, one.Step}] = one.Rate
	}
	geometry := snap.Metadata().Grid
	// The placement arithmetic and the inverse projection are done here, in the
	// reference direction, so the cell this test samples is one the test located
	// rather than one the reader under test picked.
	projection, err := geo.PolarStereographicFromProj4(geometry.CRS)
	if err != nil {
		t.Fatalf("projection %q: %v", geometry.CRS, err)
	}
	var checked, covered, unknown int
	for step := range fixture.Steps {
		for row := range geometry.Rows {
			for column := range geometry.Columns {
				east := geometry.XOffset.Float() + (float64(column)+0.5)*geometry.XSize.Float()
				north := -geometry.YOffset.Float() + (float64(row)+0.5)*geometry.YSize.Float()
				latitude, longitude := projection.Inverse(east, north)
				got, err := snap.At(core.Coordinate{Latitude: latitude, Longitude: longitude},
					fixture.Steps[step].From.Add(time.Minute))
				if err != nil {
					t.Fatalf("sample row %d column %d step %d: %v", row, column, step, err)
				}
				rate, listed := wanted[sampleKey{row, column, step}]
				checked++
				if !listed {
					unknown++
					if got.Available {
						t.Errorf("row %d column %d step %d: the fixture says nothing is known there, got %v mm/h",
							row, column, step, got.RateMMPerHour)
					}
					continue
				}
				covered++
				if !got.Available {
					t.Errorf("row %d column %d step %d: the fixture promises %v mm/h, got an unknown",
						row, column, step, rate)
					continue
				}
				if math.Abs(got.RateMMPerHour-rate) > math.Max(1e-12, math.Abs(rate)*1e-12) {
					t.Errorf("row %d column %d step %d: rate = %v mm/h, want %v", row, column, step, got.RateMMPerHour, rate)
				}
				if got.IntervalFrom.Equal(got.IntervalTo) {
					t.Errorf("row %d column %d step %d: an empty interval", row, column, step)
				}
			}
		}
	}
	if checked < 400 || covered < 350 || unknown == 0 {
		t.Errorf("checked %d samples, %d covered and %d unknown from a fixture of %d promised values",
			checked, covered, unknown, len(fixture.Samples))
	}
}

func TestIndependentFixtureCarriesTheDocumentedHeader(t *testing.T) {
	payload, fixture := readFixture(t)
	_, body := splitPayload(t, payload)
	header := mustHeader(t, payload)

	if header.Format != Format {
		t.Errorf("the fixture declares format %q, not %q", header.Format, Format)
	}
	if header.Body.Bytes != fixture.Body.Bytes || header.Body.MaskBits != fixture.Body.MaskBits {
		t.Errorf("the fixture header says %d bytes of %d mask bits, its own values file says %d of %d",
			header.Body.Bytes, header.Body.MaskBits, fixture.Body.Bytes, fixture.Body.MaskBits)
	}
	if header.Body.Compression != Compression {
		t.Errorf("the fixture is coded %q, which no reader of this format is promised", header.Body.Compression)
	}
	inflated := inflatedBody(t, body, fixture.Body.Bytes)
	if got := PayloadDigest(inflated); got != fixture.Body.SHA256 {
		t.Errorf("the samples digest the values file states is %s, the body hashes to %s", fixture.Body.SHA256, got)
	}
}

type sampleKey struct{ row, column, step int }

type fixtureFile struct {
	Fixture       string    `json:"fixture"`
	ReferenceTime time.Time `json:"referenceTime"`
	Body          struct {
		Bytes       int    `json:"bytes"`
		Compression string `json:"compression"`
		MaskBits    int    `json:"maskBits"`
		SHA256      string `json:"sha256"`
	} `json:"body"`
	Grid struct {
		Rows    int     `json:"rows"`
		Columns int     `json:"columns"`
		XOffset float64 `json:"xOffset"`
		XSize   float64 `json:"xSize"`
		YOffset float64 `json:"yOffset"`
		YSize   float64 `json:"ySize"`
		CRS     string  `json:"crs"`
	} `json:"grid"`
	Steps []struct {
		From   time.Time `json:"from"`
		To     time.Time `json:"to"`
		Scale  float64   `json:"scale"`
		Offset float64   `json:"offset"`
	} `json:"steps"`
	Samples []struct {
		Row    int     `json:"row"`
		Column int     `json:"column"`
		Step   int     `json:"step"`
		Rate   float64 `json:"rate"`
	} `json:"samples"`
}

func readFixture(t *testing.T) ([]byte, *fixtureFile) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "testdata", "protocol")
	payload, err := os.ReadFile(filepath.Join(directory, "rainvector-snapshot-v1.bin.zz"))
	if err != nil {
		t.Fatalf("the committed protocol fixture is missing: %v\n"+
			"regenerate it with tools/rainvector_protocol/encode.py", err)
	}
	raw, err := os.ReadFile(filepath.Join(directory, "rainvector-snapshot-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	fixture := &fixtureFile{}
	if err := json.Unmarshal(raw, fixture); err != nil {
		t.Fatalf("the fixture values file is unreadable: %v", err)
	}
	if fixture.Fixture != Format {
		t.Fatalf("the values file describes %q", fixture.Fixture)
	}
	if len(fixture.Samples) == 0 {
		t.Fatal("the values file promises no samples")
	}
	if fixture.Grid.Rows*fixture.Grid.Columns*len(fixture.Steps) <= len(fixture.Samples) {
		t.Error("the values file lists every cell as known, so the mask cannot be checked")
	}
	return payload, fixture
}
