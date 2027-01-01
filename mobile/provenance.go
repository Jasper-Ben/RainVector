// SPDX-License-Identifier: MIT

package mobile

import (
	"strconv"
	"strings"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
)

// provenancePart separates the app's presentation from the facts carried by
// an immutable snapshot. Unknown transformation text remains source data.
type provenancePart struct {
	Code string   `json:"code"`
	Args []string `json:"args,omitempty"`
}

func (products installedSet) provenanceParts() []provenancePart {
	var parts []provenancePart
	seen := make(map[string]bool)
	add := func(part provenancePart) {
		key := part.Code + "\x00" + strings.Join(part.Args, "\x00")
		if !seen[key] {
			seen[key] = true
			parts = append(parts, part)
		}
	}
	for _, product := range products {
		if product.opened == nil {
			continue
		}
		provenance := product.opened.Metadata().Provenance
		for _, source := range provenance.Sources {
			record := ""
			if source.Dataset != "" && source.DatasetVersion != "" {
				record = knmi.DatasetRecordURL(source.Dataset, source.DatasetVersion)
			}
			add(provenancePart{Code: "source", Args: []string{
				source.Role, source.Dataset, source.DatasetVersion, record, source.File,
				source.SHA256, strconv.FormatInt(source.Bytes, 10),
			}})
		}
		add(provenancePart{Code: "attribution", Args: []string{
			provenance.Provider, provenance.Attribution, provenance.License, provenance.LicenseURL,
		}})
		for _, text := range provenance.Transformations {
			add(transformationPart(text))
		}
		add(provenancePart{Code: "normalization", Args: []string{provenance.NormalizationVersion}})
	}
	return parts
}

// Recognize the exact statements emitted by existing snapshot writers. A
// statement from another writer is preserved as data rather than guessed.
func transformationPart(text string) provenancePart {
	switch text {
	case "accumulation depths divided by the forecast interval to interval-average rates":
		return provenancePart{Code: "radar-rates"}
	case "cells the domain mask excludes marked unknown":
		return provenancePart{Code: "radar-mask"}
	case "the domain mask taken from the accumulation ending at the reference time":
		return provenancePart{Code: "radar-mask-reference"}
	case "the file's own regular latitude-longitude lattice, stated as the corner of cell (0, 0) and one step per axis, with row 0 the southernmost":
		return provenancePart{Code: "model-grid"}
	case "the model's rectangle is the mask, which excludes no cells":
		return provenancePart{Code: "model-mask"}
	}
	if value, ok := between(text, "accumulation depths divided by the ", " they fell in to interval-average rates"); ok {
		if interval, err := time.ParseDuration(value); err == nil {
			return provenancePart{Code: "model-rates", Args: []string{strconv.FormatInt(int64(interval), 10)}}
		}
	}
	if value, ok := between(text, "rates quantized to ", " mm/h about the dry point; a cell the file left without a value is unknown, never zero"); ok {
		return provenancePart{Code: "model-quantization", Args: []string{value}}
	}
	if value, ok := between(text, "the model cycle ", ", carried here because the catalogue describes the model as the most recent cycle and names none"); ok {
		if cycle, err := strconv.Unquote(value); err == nil {
			return provenancePart{Code: "model-cycle", Args: []string{cycle}}
		}
	}
	return provenancePart{Code: "external-modification", Args: []string{text}}
}

func between(text, prefix, suffix string) (string, bool) {
	value, ok := strings.CutPrefix(text, prefix)
	if !ok {
		return "", false
	}
	value, ok = strings.CutSuffix(value, suffix)
	return value, ok
}
