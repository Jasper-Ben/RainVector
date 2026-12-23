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

	// Bracketed says the writer of this record read it, fetched the file's
	// bytes, and read it again without it changing — so those bytes are the
	// provider's current answer under this name, whatever the file's history.
	// Retrieval code sets it after completing the two lookups, and install
	// logs carry it so the offline pairing check sees the same attestation the
	// install ran on; a record of a mere listing (created equal to
	// lastModified or absent) needs nothing here.
	Bracketed bool `json:"bracketed,omitempty"`

	// SHA256 is the digest of the bytes an installer actually wrote to
	// disk — a local attestation, not a provider fact, because the Open
	// Data listing states none. Offline checks honour it, so bytes
	// silently replaced after installation cannot hide behind a record
	// whose timestamps still seem to fit them (#11: same-size corruption
	// is invisible to a size-and-timestamp check).
	SHA256 string `json:"sha256,omitempty"`
}

// digestMismatch names a file whose bytes no longer answer the digest its
// record attests — bytes replaced after installation. Records from a
// listing or written by hand state no digest and cannot complain.
func digestMismatch(r FileRevision, decodedSHA256, name string) error {
	if r.SHA256 == "" || r.SHA256 == decodedSHA256 {
		return nil
	}
	return fmt.Errorf("knmi: %s no longer holds the bytes its record attests: they were replaced after installation", name)
}

func (r FileRevision) original(size int64) bool {
	return r.Size == size && !r.Created.IsZero() && r.Created.Equal(r.LastModified)
}

// verified reports whether this record says something checkable about the
// bytes at hand. An original publication proves itself; a rewritten file is
// trusted only through a bracketed retrieval, and only at the size that
// retrieval saw.
func (r FileRevision) verified(size int64) bool {
	// The bracketed branch also refuses the impossible record: no file's
	// modification predates its appearance, and a bracket around bytes
	// whose record says otherwise is a fabricated attestation, not a
	// verified one — the same rule the payload reader enforces at
	// snapshot check time, stated once for every path (#11).
	return r.original(size) ||
		(r.Bracketed && r.Size == size && !r.Created.IsZero() && !r.LastModified.Before(r.Created))
}

// rewritten says the file was overwritten after it appeared — the event the
// records' two timestamps exist to notice.
func (r FileRevision) rewritten() bool {
	return !r.Created.IsZero() && !r.Created.Equal(r.LastModified)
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
	// The ordering below reads Created, which a correction never changes, so
	// it holds for a corrected file exactly as for an original one. What a
	// correction changes is LastModified — and that is why a corrected file is
	// accepted only with a bracketed retrieval behind its record: the bracket,
	// not the record's history, is what says these bytes are what the provider
	// now serves under this name (#11, resolving the fog #9 left).
	if !forecastRevision.verified(f.Source.Bytes) || !observationRevision.verified(observation.Source.Bytes) ||
		observationRevision.Created.Before(f.ReferenceTime) || !observationRevision.Created.Before(forecastRevision.Created) {
		return nil, fmt.Errorf("knmi: cannot verify accumulation %s was published before its forecast, as an original or by a retrieval bracketed around the bytes", name)
	}
	// A record that names a digest speaks for specific bytes, and the
	// digest that counts is the one taken of the bytes actually decoded
	// into this product — not a re-read of a path, which a concurrent
	// refresh could have replaced in the meantime. This is the shared
	// statement of that rule: refresh, ingest, manual publication and the
	// offline evaluation all pass through here (#11).
	if err := digestMismatch(forecastRevision, f.Source.SHA256, f.Source.Name); err != nil {
		return nil, err
	}
	if err := digestMismatch(observationRevision, observation.Source.SHA256, name); err != nil {
		return nil, err
	}
	// A corrected accumulation is accepted only beside a forecast
	// re-issued afterwards. A mask that moved while its forecast stood
	// still is the exact arrangement the measurements doc named
	// unresolvable: the corrected accumulation's newly covered dry zero,
	// corroborated only by the old forecast's zero at that cell — a zero
	// that was never a measurement of it (#11;
	// docs/feasibility/knmi-domain-mask.md). A forecast corrected *before*
	// the mask moved is the same arrangement by a different calendar: its
	// zeros were written against the coverage the mask no longer claims.
	// A forecast re-issued after the mask is the harmless case: whatever
	// the correction found, the answer to it is in the composite, and
	// content pairing binds the pair to the minutes the mask measured.
	if observationRevision.rewritten() && !observationRevision.LastModified.Before(forecastRevision.LastModified) {
		return nil, fmt.Errorf("knmi: accumulation %s was rewritten after publication at %s while forecast %s was last re-issued at %s, and a one-sided mask correction cannot be paired by content alone", name, observationRevision.LastModified.UTC().Format(time.RFC3339), f.Source.Name, forecastRevision.LastModified.UTC().Format(time.RFC3339))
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
