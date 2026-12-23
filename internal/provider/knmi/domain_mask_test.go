// SPDX-License-Identifier: MIT

package knmi

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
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
	return p
}

// TestAPairCorrectedAfterPublicationPairsWhenTheRetrievalWasVerified answers
// the fog #9 left for this issue: a file KNMI overwrote can no longer prove a
// pairing from its listing record alone, but a retrieval that read the record
// both before and after the bytes proves those bytes are the provider's
// current answer under that name, and the pairing checks then bind the pair to
// the five minutes both files declare inside themselves. What remains refused
// is the unverified case the existing tests pin.
func TestAPairCorrectedAfterPublicationPairsWhenTheRetrievalWasVerified(t *testing.T) {
	forecast := openDomainFixture(t, outageForecast)
	observation := openDomainFixture(t, outageObservation)
	revisions := domainRevisions(t)
	forecastRevision, observationRevision := revisions[outageForecast], revisions[outageObservation]

	// KNMI corrected the product after publication: both files were
	// re-issued, and the records now say so. Bracketed around the
	// downloads, the records are the provider's current word on these
	// exact bytes.
	observationRevision.LastModified = observationRevision.Created.Add(time.Hour)
	forecastRevision.LastModified = forecastRevision.Created.Add(time.Hour)
	observationRevision.Bracketed = true
	forecastRevision.Bracketed = true
	masked, err := forecast.WithDomainMask(observation, forecastRevision, observationRevision)
	if err != nil {
		t.Fatalf("a verified retrieval of a corrected pair was refused: %v", err)
	}
	// The mask is the accumulation's own verdict, not the record's: the corner
	// stays unknown, the outage cell stays unknown, and genuinely dry ground
	// stays covered, exactly as with original records.
	if masked.Covers(0, 0) || masked.Covers(150, 100) || !masked.Covers(382, 350) {
		t.Error("the corrected pair's mask disagrees with the original pair's")
	}
}

// TestAMaskCorrectedBesideAnUnchangedForecastIsRefused pins the direction of
// the fog's residue: it is the accumulation's coverage that can move under a
// forecast, and a rewritten mask record with a still-standing forecast record
// beside it is the one arrangement no retrieval bracket can fix — the
// agreement the pairing would check is exactly the agreement the trap fakes
// at the newly covered cells (#11; docs/feasibility/knmi-domain-mask.md).
func TestAMaskCorrectedBesideAnUnchangedForecastIsRefused(t *testing.T) {
	forecast := openDomainFixture(t, outageForecast)
	observation := openDomainFixture(t, outageObservation)
	revisions := domainRevisions(t)
	forecastRevision, observationRevision := revisions[outageForecast], revisions[outageObservation]
	observationRevision.LastModified = observationRevision.Created.Add(time.Hour)
	observationRevision.Bracketed = true
	forecastRevision.Bracketed = true
	if _, err := forecast.WithDomainMask(observation, forecastRevision, observationRevision); err == nil {
		t.Fatal("a corrected accumulation paired an untouched forecast")
	} else if !strings.Contains(err.Error(), "one-sided") {
		t.Errorf("the refusal says %q, want it to name the one-sidedness", err)
	}

	// The other asymmetry is the harmless one: a re-issued forecast over a
	// mask nobody touched is still bound by the content check to the
	// minutes that mask measured.
	forecastRevision, observationRevision = revisions[outageForecast], revisions[outageObservation]
	forecastRevision.LastModified = forecastRevision.Created.Add(time.Hour)
	forecastRevision.Bracketed = true
	observationRevision.Bracketed = true
	if _, err := forecast.WithDomainMask(observation, forecastRevision, observationRevision); err != nil {
		t.Errorf("a re-issued forecast over the unchanged accumulation was refused: %v", err)
	}

	// A bracket cannot vouch for a record that contradicts itself: no
	// file's modification predates its appearance, and an attestation
	// wrapped around such a record attests the retrieval, not the bytes.
	forecastRevision, observationRevision = revisions[outageForecast], revisions[outageObservation]
	forecastRevision.LastModified = forecastRevision.Created.Add(-time.Hour)
	forecastRevision.Bracketed = true
	observationRevision.Bracketed = true
	if _, err := forecast.WithDomainMask(observation, forecastRevision, observationRevision); err == nil {
		t.Error("a bracketed record dating its file's modification before the file appeared was accepted")
	}

	// And the third arrangement is the first one again by a different
	// calendar: both files corrected, but the mask's rewrite after the
	// forecast's. The forecast's zeros answer the coverage that stood
	// before the move, not the one after it.
	forecastRevision, observationRevision = revisions[outageForecast], revisions[outageObservation]
	forecastRevision.LastModified = forecastRevision.Created.Add(time.Hour)
	observationRevision.LastModified = forecastRevision.LastModified.Add(time.Minute)
	forecastRevision.Bracketed = true
	observationRevision.Bracketed = true
	if _, err := forecast.WithDomainMask(observation, forecastRevision, observationRevision); err == nil {
		t.Error("a mask corrected after the forecast's own correction was accepted")
	} else if !strings.Contains(err.Error(), "one-sided") {
		t.Errorf("the refusal says %q, want it to name the one-sidedness", err)
	}
}
