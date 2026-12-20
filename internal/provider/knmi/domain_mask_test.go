// SPDX-License-Identifier: MIT

package knmi

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	outageForecast    = "RAD_NL25_RAC_FM_202610151200.h5"
	outageObservation = "RAD_NL25_RAC_RT_202610151200.h5"
)

func TestMaskedForecastDistinguishesUnknownFromDryDuringOutage(t *testing.T) {
	forecast := openDomainFixture(t, outageForecast)
	observation := openDomainFixture(t, outageObservation)
	name, err := forecast.DomainMaskFilename()
	if err != nil || name != outageObservation {
		t.Fatalf("companion for %s: %q, %v; want %s", outageForecast, name, err, outageObservation)
	}
	revisions := domainRevisions(t)
	masked, err := forecast.WithDomainMask(observation, revisions[forecast.Source.Name], revisions[observation.Source.Name])
	if err != nil {
		t.Fatal(err)
	}
	// The next interval, not just the analysis, must carry the domain mask.
	const step = 1
	values, err := masked.Values(step)
	if err != nil {
		t.Fatal(err)
	}
	for _, cell := range []struct {
		row, column int
		want        ValueState
	}{
		{0, 0, OutOfImage},     // Always outside the composite.
		{150, 100, OutOfImage}, // Outside only during the outage; forecast writes zero.
		{382, 350, Known},      // Genuinely dry zero inside the composite.
	} {
		mm, state := forecast.Steps[step].Calibration.DecodeRaw(values[cell.row*forecast.Geometry.Columns+cell.column])
		if state != cell.want || (state == Known && mm != 0) {
			t.Errorf("cell (%d,%d): depth %g, state %v; want zero only if state is %v", cell.row, cell.column, mm, state, cell.want)
		}
	}
}

func TestMaskedForecastReadsArchivedGrid(t *testing.T) {
	forecast := openDomainFixture(t, "RAD_NL25_RAC_FM_202602150000.h5")
	observation := openDomainFixture(t, "RAD_NL25_RAC_RT_202602150000.h5")
	revisions := domainRevisions(t)
	masked, err := forecast.WithDomainMask(observation, revisions[forecast.Source.Name], revisions[observation.Source.Name])
	if err != nil {
		t.Fatal(err)
	}
	if masked.Covers(0, 0) || !masked.Covers(382, 350) {
		t.Error("the archive's corner must be unknown and its centre covered")
	}
	if masked.Covers(-1, 0) || masked.Covers(0, forecast.Geometry.Columns) {
		t.Error("positions outside the grid must be unknown")
	}

	projection, err := forecast.Projection()
	if err != nil {
		t.Fatal(err)
	}
	lat, lon := projection.Inverse(forecast.Geometry.CellCenter(0, 0))
	// Independent PROJ result for the historical kilometre descriptor.
	if math.Abs(lat-55.96935170849608) > 5e-9 || math.Abs(lon-0.007847727811714292) > 5e-9 {
		t.Errorf("archived cell (0,0) projects to (%g,%g)", lat, lon)
	}
}

func TestMaskedForecastRequiresMatchingObservation(t *testing.T) {
	forecast := openDomainFixture(t, "RAD_NL25_RAC_FM_202612130600.h5")
	observation := openDomainFixture(t, "RAD_NL25_RAC_RT_202612130600.h5")

	shifted := *observation
	shifted.Geometry.XOffset++
	changedStatus := *observation
	changedStatus.Radars = append([]Radar(nil), observation.Radars...)
	changedStatus.Radars[0].Operational = !changedStatus.Radars[0].Operational
	newer := openDomainFixture(t, "RAD_NL25_RAC_RT_202612130605.h5")
	changedAnalysis := *newer
	changedAnalysis.ReferenceTime, changedAnalysis.ProductEnd = observation.ReferenceTime, observation.ProductEnd
	revisions := domainRevisions(t)
	forecastRevision := revisions[forecast.Source.Name]
	for _, tc := range []struct {
		name        string
		observation *File
	}{
		{"missing", nil},
		{"five minutes newer", newer},
		{"forecast instead of accumulation", forecast},
		{"shifted grid", &shifted},
		{"different radar status", &changedStatus},
		{"same time but different analysis", &changedAnalysis},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var revision FileRevision
			if tc.observation != nil {
				revision = revisions[tc.observation.Source.Name]
				if tc.observation == &changedAnalysis {
					revision = revisions[observation.Source.Name]
					revision.Size = tc.observation.Source.Bytes
				}
			}
			if masked, err := forecast.WithDomainMask(tc.observation, forecastRevision, revision); err == nil || masked != nil {
				t.Fatal("an unverified pair produced a usable forecast")
			}
		})
	}
}

func TestMaskedForecastRejectsUpdatedOrUnverifiedPair(t *testing.T) {
	forecast := openDomainFixture(t, outageForecast)
	observation := openDomainFixture(t, outageObservation)
	revisions := domainRevisions(t)
	forecastRevision, observationRevision := revisions[outageForecast], revisions[outageObservation]

	updated := observationRevision
	updated.LastModified = forecastRevision.Created.Add(time.Second)
	laterOriginal := observationRevision
	laterOriginal.Created, laterOriginal.LastModified = updated.LastModified, updated.LastModified
	for _, tc := range []struct {
		name     string
		revision FileRevision
	}{
		{"unverified", FileRevision{}},
		{"updated accumulation", updated},
		{"accumulation published after forecast", laterOriginal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if masked, err := forecast.WithDomainMask(observation, forecastRevision, tc.revision); err == nil || masked != nil {
				t.Fatal("an ambiguous revision produced a usable forecast")
			}
		})
	}
}

func domainRevisions(t testing.TB) map[string]FileRevision {
	t.Helper()
	raw, err := os.ReadFile("../../../testdata/knmi/domain-mask-revisions.json")
	if err != nil {
		t.Fatal(err)
	}
	var revisions map[string]FileRevision
	if err := json.Unmarshal(raw, &revisions); err != nil {
		t.Fatal(err)
	}
	return revisions
}

func BenchmarkPairDomainMask(b *testing.B) {
	forecast := openDomainFixture(b, outageForecast)
	path := filepath.Join("../../../testdata/knmi", outageObservation)
	revisions := domainRevisions(b)
	b.ReportAllocs()
	for b.Loop() {
		observation, err := Open(path)
		if err != nil {
			b.Fatal(err)
		}
		_, err = forecast.WithDomainMask(observation, revisions[outageForecast], revisions[outageObservation])
		observation.Close()
		if err != nil {
			b.Fatal(err)
		}
	}
}

func openDomainFixture(t testing.TB, filename string) *File {
	t.Helper()
	p, err := Open(filepath.Join("../../../testdata/knmi", filename))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}
