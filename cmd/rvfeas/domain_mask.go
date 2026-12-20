// SPDX-License-Identifier: MIT

package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
)

type domainMaskCmd struct {
	Forecast     string `arg:"" type:"existingfile" help:"KNMI radar_forecast 2.0 HDF5 file."`
	Accumulation string `arg:"" optional:"" type:"existingfile" help:"Exact-time KNMI accumulation HDF5 file."`
	Revisions    string `type:"existingfile" help:"JSON map from file names to KNMI Open Data revision records, required when pairing."`
}

func (cmd *domainMaskCmd) Run() error {
	forecast, err := knmi.Open(cmd.Forecast)
	if err != nil {
		return err
	}
	defer forecast.Close()
	if cmd.Accumulation == "" {
		name, err := forecast.DomainMaskFilename()
		if err != nil {
			return err
		}
		fmt.Printf("%s/%s/%s\n", knmi.DomainMaskDataset, knmi.DomainMaskVersion, name)
		return nil
	}

	observation, err := knmi.Open(cmd.Accumulation)
	if err != nil {
		return err
	}
	defer observation.Close()
	if cmd.Revisions == "" {
		return fmt.Errorf("pairing requires --revisions with KNMI Open Data file records")
	}
	raw, err := os.ReadFile(cmd.Revisions)
	if err != nil {
		return err
	}
	var revisions map[string]knmi.FileRevision
	if err := json.Unmarshal(raw, &revisions); err != nil {
		return fmt.Errorf("read KNMI file revisions: %w", err)
	}
	masked, err := forecast.WithDomainMask(observation, revisions[forecast.Source.Name], revisions[observation.Source.Name])
	if err != nil {
		return err
	}
	// The diagnostic hashes row-major 0/1 bytes so an independent reader can
	// compare every mask cell without relying on a snapshot encoding.
	g := &forecast.Geometry
	h := sha256.New()
	row := make([]byte, g.Columns)
	var covered int
	for r := range g.Rows {
		clear(row)
		for c := range row {
			if masked.Covers(r, c) {
				row[c] = 1
				covered++
			}
		}
		h.Write(row)
	}
	fmt.Printf("covered=%d/%d mask-sha256=%x source=%s\n", covered, g.Rows*g.Columns, h.Sum(nil), masked.MaskSource().Name)
	return nil
}
