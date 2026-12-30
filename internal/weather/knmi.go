// SPDX-License-Identifier: MIT

package weather

import (
	"fmt"

	"github.com/Jasper-Ben/RainVector/internal/geo"
	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
)

// KNMI adapts a verified radar_forecast product and its domain mask to the
// calculation core. The mask is not optional (ADR 0008): without it every
// cell outside the radar composite would read as a dry zero.
func KNMI(product *knmi.File, masked *knmi.MaskedForecast) (*Grid, error) {
	projection, err := product.Projection()
	if err != nil {
		return nil, err
	}
	if len(product.Steps) == 0 {
		return nil, fmt.Errorf("weather: %s carries no forecast steps", product.Source.Name)
	}
	steps := make([]Step, 0, len(product.Steps))
	for i, step := range product.Steps {
		if !step.ValidFrom.Before(step.ValidTo) {
			return nil, fmt.Errorf("weather: %s step %d has an empty validity interval", product.Source.Name, i)
		}
		index := i
		steps = append(steps, Step{
			From:        step.ValidFrom,
			To:          step.ValidTo,
			Calibration: step.Calibration,
			Values:      func() ([]uint16, error) { return masked.Values(index) },
		})
	}
	return &Grid{
		Placement: &geo.Projected{
			Projection:     projection,
			Rows:           product.Geometry.Rows,
			Columns:        product.Geometry.Columns,
			XOffset:        product.Geometry.XOffset,
			YOffset:        product.Geometry.YOffset,
			XSize:          product.Geometry.XSize,
			YSize:          product.Geometry.YSize,
			DimensionUnits: product.Geometry.DimUnits,
		},
		Steps:     steps,
		Reference: product.ReferenceTime,
		Sources: []string{
			fmt.Sprintf("forecast: %s dataset %s %s, file %s (SHA-256 %s)",
				knmi.Platform, knmi.RadarForecastDataset, knmi.RadarForecastVersion,
				product.Source.Name, product.Source.SHA256),
			fmt.Sprintf("domain mask: %s dataset %s %s, file %s (SHA-256 %s)",
				knmi.Platform, knmi.DomainMaskDataset, knmi.DomainMaskVersion,
				masked.MaskSource().Name, masked.MaskSource().SHA256),
			"data attribution: " + knmi.Attribution,
			"modification: accumulation depths divided by the forecast interval to precipitation rates",
			"interval semantics: the first step of the reference time holds measured rain for the five minutes before it; later steps are forecasts",
		},
	}, nil
}
