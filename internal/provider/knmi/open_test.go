// SPDX-License-Identifier: MIT

package knmi

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOpenKeepsTheBytesItWasGiven: a snapshot is a fixed set of bytes, not a
// file an evaluation keeps going back to. If it were, a comparison's first
// candidate could be answered from one version of the weather and its last
// from another while both claimed one provenance line — so Open reads the file
// once and decodes from what it read, however much later a raster is sampled.
func TestOpenKeepsTheBytesItWasGiven(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forecast.h5")
	original, err := os.ReadFile(wetForecastFile)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatalf("stage fixture: %v", err)
	}

	file, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer file.Close()

	if want := hex.EncodeToString(sum(original)); file.Source.SHA256 != want {
		t.Errorf("Source.SHA256 = %s, want %s, the digest of the bytes read", file.Source.SHA256, want)
	}
	before := rasterDigest(t, file)

	// Swap the file out from under the open snapshot: another real product on
	// the same grid, so a decoder still reading the path would answer rather
	// than fail, and the mixing would be silent.
	replacement, err := os.ReadFile(wetRadarFile)
	if err != nil {
		t.Fatalf("read companion fixture: %v", err)
	}
	if err := os.WriteFile(path, replacement, 0o600); err != nil {
		t.Fatalf("replace file: %v", err)
	}
	if sumEqual(replacement, original) {
		t.Fatal("the swap put the same bytes back")
	}

	if after := rasterDigest(t, file); after != before {
		t.Errorf("the rasters changed after the file behind the snapshot did: %s became %s", before, after)
	}
}

// TestOpenRefusesAFileTooLargeToRead: the bytes are kept in memory, so they are
// bounded before they are read (DESIGN.md 8). A sparse file stands in for a
// wrong one without filling the disk.
func TestOpenRefusesAFileTooLargeToRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "huge.h5")
	handle, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := handle.Truncate(maxProductBytes + 1); err != nil {
		handle.Close()
		t.Fatalf("truncate: %v", err)
	}
	handle.Close()

	if _, err := Open(path); err == nil {
		t.Fatal("a 64 MiB file opened instead of being refused")
	} else if !strings.Contains(err.Error(), "refusing") {
		t.Errorf("err = %v, want it to say the file is refused", err)
	}
}

// rasterDigest digests every raster of a product exactly as a sampler would
// read it: through the step, on demand, in whatever order the evaluation asks.
func rasterDigest(t *testing.T, file *File) string {
	t.Helper()
	digest := sha256.New()
	chunk := make([]byte, 8192)
	for index, step := range file.Steps {
		codes, err := step.Values()
		if err != nil {
			t.Fatalf("step %d: %v", index, err)
		}
		digest.Write([]byte{byte(index)})
		for start := 0; start < len(codes); {
			end := min(start+len(chunk)/2, len(codes))
			for i, code := range codes[start:end] {
				binary.LittleEndian.PutUint16(chunk[2*i:], code)
			}
			digest.Write(chunk[:2*(end-start)])
			start = end
		}
	}
	return hex.EncodeToString(digest.Sum(nil))
}

func sum(raw []byte) []byte {
	at := sha256.Sum256(raw)
	return at[:]
}

func sumEqual(a, b []byte) bool {
	return string(sum(a)) == string(sum(b))
}
