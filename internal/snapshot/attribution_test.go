// SPDX-License-Identifier: MIT

package snapshot_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
	"github.com/Jasper-Ben/RainVector/internal/snapshot"
)

// The attribution promise of issue #51: redistributed radar data names
// KNMI and the licence, links the two dataset records the pair came from —
// not merely the catalogue they are filed in — and says what RainVector
// did to the numbers. Fair use is a promise about what the redistributed
// data itself carries, so the claim is checked from the payload out, the
// way a client reads it.

func attributedPair(t *testing.T) *snapshot.Forecast {
	t.Helper()
	dir := t.TempDir()
	stamp := "202612130600"
	forecastPath := filepath.Join(dir, "RAD_NL25_RAC_FM_"+stamp+".h5")
	maskPath := filepath.Join(dir, "RAD_NL25_RAC_RT_"+stamp+".h5")
	forecast, err := os.ReadFile("../../testdata/knmi/RAD_NL25_RAC_FM_" + stamp + ".h5")
	if err != nil {
		t.Fatal(err)
	}
	mask, err := os.ReadFile("../../testdata/knmi/RAD_NL25_RAC_RT_" + stamp + ".h5")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(forecastPath, forecast, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(maskPath, mask, 0o600); err != nil {
		t.Fatal(err)
	}
	product, err := knmi.Open(forecastPath)
	if err != nil {
		t.Fatal(err)
	}
	observation, err := knmi.Open(maskPath)
	if err != nil {
		t.Fatal(err)
	}
	reference := time.Date(2026, 12, 13, 6, 0, 0, 0, time.UTC)
	masked, err := product.WithDomainMask(observation,
		knmi.FileRevision{Size: int64(len(forecast)), Created: reference.Add(2 * time.Minute), LastModified: reference.Add(2 * time.Minute)},
		knmi.FileRevision{Size: int64(len(mask)), Created: reference.Add(90 * time.Second), LastModified: reference.Add(90 * time.Second)})
	if err != nil {
		t.Fatal(err)
	}
	forecastSnapshot, err := snapshot.KNMI(product, masked)
	if err != nil {
		t.Fatal(err)
	}
	return forecastSnapshot
}

func TestThePayloadLinksTheDatasetRecordsItRedistributes(t *testing.T) {
	forecast := attributedPair(t)
	raw, err := snapshot.Encode(forecast)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := snapshot.Open(raw)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Join(opened.Provenance(), "\n")
	for _, want := range []string{
		"https://dataplatform.knmi.nl/dataset/radar-forecast-2-0",
		"https://dataplatform.knmi.nl/dataset/nl-rdr-data-rtcor-5m-1-0",
		"KNMI",
		"CC BY 4.0",
		"modification: ",
	} {
		if !strings.Contains(lines, want) {
			t.Errorf("the client-visible provenance does not carry %q:\n%s", want, lines)
		}
	}
	// The links are spelled from the dataset name and version the payload
	// carries — the v1 format names no record URL field, and an old reader
	// refuses unknown fields, so the link must live in what v1 already
	// states. The record name is therefore derived, and stated twice.
	if got := knmi.DatasetRecordURL(knmi.RadarForecastDataset, knmi.RadarForecastVersion); got != "https://dataplatform.knmi.nl/dataset/radar-forecast-2-0" {
		t.Errorf("the forecast record link is %q", got)
	}
	if got := knmi.DatasetRecordURL(knmi.DomainMaskDataset, knmi.DomainMaskVersion); got != "https://dataplatform.knmi.nl/dataset/nl-rdr-data-rtcor-5m-1-0" {
		t.Errorf("the accumulation record link is %q", got)
	}
	var sources int
	for _, source := range opened.Metadata().Provenance.Sources {
		if source.Role == snapshot.RoleForecast || source.Role == snapshot.RoleDomainMask {
			sources++
		}
	}
	if sources != 2 {
		t.Errorf("the payload names %d pair sources, want both", sources)
	}
}
