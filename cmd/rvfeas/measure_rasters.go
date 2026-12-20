// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/Jasper-Ben/RainVector/internal/provider/knmi"
)

type measureRastersCmd struct {
	File string `arg:"" help:"KNMI product file." type:"existingfile"`
}

func (cmd *measureRastersCmd) Run() error {
	product, err := knmi.Open(cmd.File)
	if err != nil {
		return err
	}
	defer product.Close()

	var cells int
	start := time.Now()
	for i := range product.Steps {
		raster, err := product.Steps[i].Values()
		if err != nil {
			return err
		}
		cells += len(raster)
	}
	duration := time.Since(start)

	rss, err := peakRSSKiB()
	if err != nil {
		return err
	}
	fmt.Printf("rasters=%d cells=%d decode-ms=%.3f peak-rss-kib=%d gomaxprocs=%d\n",
		len(product.Steps), cells, duration.Seconds()*1e3, rss, runtime.GOMAXPROCS(0))
	return nil
}

// VmHWM is Linux's process-wide RSS high-water mark, not a Go heap count
// or an instantaneous sample. Android gives an ADB shell process its own /proc entry.
func peakRSSKiB() (int64, error) {
	const path = "/proc/self/status"
	status, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("read process peak RSS: %w", err)
	}
	for line := range bytes.SplitSeq(status, []byte{'\n'}) {
		if value, ok := bytes.CutPrefix(line, []byte("VmHWM:")); ok {
			var rss int64
			if _, err := fmt.Sscanf(string(value), "%d kB", &rss); err == nil && rss > 0 {
				return rss, nil
			}
			return 0, fmt.Errorf("invalid peak RSS in %s: %q", path, value)
		}
	}
	return 0, fmt.Errorf("no VmHWM peak RSS counter in %s", path)
}
