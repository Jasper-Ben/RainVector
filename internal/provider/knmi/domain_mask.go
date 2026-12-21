// SPDX-License-Identifier: MIT

package knmi

import (
	"fmt"
	"slices"
	"time"
)

const (
	// DomainMaskDataset and DomainMaskVersion identify the KNMI Open Data input
	// paired with radar_forecast 2.0. Request the whole regional file.
	DomainMaskDataset = "nl_rdr_data_rtcor_5m"
	DomainMaskVersion = "1.0"

	maskProduct  = "RAD_NL25_COR_NA"
	maskInterval = 5 * time.Minute
)

// DomainMaskFilename names the accumulation file ending at this forecast's
// reference time. Derive it from content, not the local filename or a trip.
func (f *File) DomainMaskFilename() (string, error) {
	if f.Product != maskProduct || f.Interval != maskInterval ||
		len(f.Steps) < 2 || !f.Steps[0].HasLabel ||
		!f.Steps[0].ValidTo.Equal(f.ReferenceTime) || !f.ReferenceTime.Equal(f.ReferenceTime.Truncate(maskInterval)) {
		return "", fmt.Errorf("knmi: %s is not a supported five-minute precipitation forecast", f.Source.Name)
	}
	for i := range f.Steps {
		if step := &f.Steps[i]; step.RasterProduct() != maskProduct {
			return "", fmt.Errorf("knmi: %s step %d is not %s precipitation", f.Source.Name, step.Index, maskProduct)
		}
	}
	return "RAD_NL25_RAC_RT_" + f.ReferenceTime.UTC().Format("200601021504") + ".h5", nil
}

// MaskedForecast keeps the coverage of the input analysis attached to all of
// its nowcast intervals. Pairing decides that coverage once, into a bitmap, so
// neither product's file is needed afterwards: the forecast's rasters read from
// the bytes Open took in, and the accumulation is left with nothing to give but
// the bitmap, which says which cells it supports and not how much fell there.
type MaskedForecast struct {
	forecast    *File
	covered     []byte
	source      Source
	forecastRev FileRevision
	maskRev     FileRevision
}

// FileRevision is the file's entry in the KNMI Open Data listing. The caller
// must obtain the entry for the requested filename and verify it is unchanged
// across retrieval. Content hashes in Source identify the bytes, not whether
// KNMI has overwritten the original file at that name.
type FileRevision struct {
	Size         int64     `json:"size"`
	Created      time.Time `json:"created"`
	LastModified time.Time `json:"lastModified"`
}

func (r FileRevision) original(size int64) bool {
	return r.Size == size && !r.Created.IsZero() && r.Created.Equal(r.LastModified)
}

// WithDomainMask pairs a forecast with its exact-time precipitation observation.
// A failed pairing yields no usable forecast; callers can retain an earlier
// snapshot with its own mask, but must not reuse that mask for this forecast.
func (f *File) WithDomainMask(observation *File, forecastRevision, observationRevision FileRevision) (*MaskedForecast, error) {
	name, err := f.DomainMaskFilename()
	if err != nil {
		return nil, err
	}
	if observation == nil {
		return nil, fmt.Errorf("knmi: %s requires accumulation %s", f.Source.Name, name)
	}
	if observation.Product != maskProduct || observation.RasterProduct != maskProduct ||
		len(observation.Steps) != 1 || observation.Steps[0].HasLabel ||
		!observation.ReferenceTime.Equal(f.ReferenceTime.Add(-maskInterval)) || !observation.ProductEnd.Equal(f.ReferenceTime) {
		return nil, fmt.Errorf("knmi: %s is not the five-minute accumulation ending at %s", observation.Source.Name, f.ReferenceTime.UTC())
	}
	if !sameMaskGrid(f.Geometry, observation.Geometry) {
		return nil, fmt.Errorf("knmi: forecast and accumulation use different grids")
	}
	if !slices.Equal(f.Radars, observation.Radars) {
		return nil, fmt.Errorf("knmi: forecast and accumulation list different radar metadata")
	}
	if !forecastRevision.original(f.Source.Bytes) || !observationRevision.original(observation.Source.Bytes) ||
		observationRevision.Created.Before(f.ReferenceTime) || !observationRevision.Created.Before(forecastRevision.Created) {
		return nil, fmt.Errorf("knmi: cannot verify original accumulation %s was published before its original forecast", name)
	}

	analysis, measured := &f.Steps[0], &observation.Steps[0]
	if analysis.Calibration.Scale != measured.Calibration.Scale || analysis.Calibration.Offset != measured.Calibration.Offset {
		return nil, fmt.Errorf("knmi: forecast analysis and accumulation use different precipitation scaling")
	}
	observed, err := measured.Values()
	if err != nil {
		return nil, err
	}
	initial, err := analysis.Values()
	if err != nil {
		return nil, err
	}
	covered := make([]byte, (len(observed)+7)/8)
	for i, raw := range observed {
		if raw == measured.Calibration.OutOfImage || raw == measured.Calibration.MissingRaw {
			continue
		}
		// Corroborate the original publication records with the analysis.
		// Zero agreement alone could not detect an overwritten accumulation.
		if raw != initial[i] || raw == analysis.Calibration.OutOfImage || raw == analysis.Calibration.MissingRaw {
			return nil, fmt.Errorf("knmi: forecast analysis and accumulation disagree at row %d column %d", i/f.Geometry.Columns, i%f.Geometry.Columns)
		}
		covered[i/8] |= 1 << (i % 8)
	}
	return &MaskedForecast{forecast: f, covered: covered, source: observation.Source,
		forecastRev: forecastRevision, maskRev: observationRevision}, nil
}

// Revisions returns what the provider's own listing said about the two files
// this forecast was made from, in the order forecast then domain mask. The
// pairing already refused to proceed unless both name unchanged originals, so a
// snapshot's provenance can state a retrieval time without repeating the check
// (DESIGN.md 5.2, ADR 0008).
func (m *MaskedForecast) Revisions() (forecast, domainMask FileRevision) {
	return m.forecastRev, m.maskRev
}

func sameMaskGrid(a, b Geometry) bool {
	return a.Rows == b.Rows && a.Columns == b.Columns &&
		a.XOffset == b.XOffset && a.YOffset == b.YOffset && a.XSize == b.XSize && a.YSize == b.YSize &&
		a.Registration == b.Registration && a.DisplayOrigin == b.DisplayOrigin &&
		a.ParAxes == b.ParAxes && a.DimUnits == b.DimUnits && a.Proj4 == b.Proj4
}

// MaskSource identifies the accumulation revision used for coverage.
func (m *MaskedForecast) MaskSource() Source { return m.source }

// Covers reports whether the accumulation supports this grid cell. A forecast
// step may still mark it missing. Coordinates outside the grid are unknown.
func (m *MaskedForecast) Covers(row, column int) bool {
	g := &m.forecast.Geometry
	if row < 0 || column < 0 || row >= g.Rows || column >= g.Columns {
		return false
	}
	return m.covers(row*g.Columns + column)
}

// Values reads a zero-based step in row-major order. Cells excluded by the
// mask carry the step's out-of-image code, regardless of the stored value.
func (m *MaskedForecast) Values(step int) ([]uint16, error) {
	if step < 0 || step >= len(m.forecast.Steps) {
		return nil, fmt.Errorf("knmi: step index %d is outside the forecast", step)
	}
	s := &m.forecast.Steps[step]
	values, err := s.Values()
	if err != nil {
		return nil, err
	}
	for i := range values {
		if !m.covers(i) {
			values[i] = s.Calibration.OutOfImage
		}
	}
	return values, nil
}

func (m *MaskedForecast) covers(i int) bool { return m.covered[i/8]&(1<<(i%8)) != 0 }
