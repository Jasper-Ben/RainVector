// SPDX-License-Identifier: MIT

package knmi

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Jasper-Ben/RainVector/internal/geo"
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

	if want := hex.EncodeToString(sum(original)); file.Source.SHA256 != want {
		t.Errorf("Source.SHA256 = %s, want %s, the digest of the bytes read", file.Source.SHA256, want)
	}

	// What this product's rasters must decode to, taken from a second handle so
	// that the subject below stays entirely unread: an implementation that
	// decodes a raster the first time it is asked could otherwise satisfy the
	// comparison from a cache it warmed above and still read the file again.
	reference, err := Open(path)
	if err != nil {
		t.Fatalf("open reference: %v", err)
	}
	expected := rasterDigest(t, reference)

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

	// The subject's rasters are read for the first time here, after the swap.
	// Nothing may still be reading through a handle Open gave up on its way out,
	// so drop everything unreachable before asking for the first raster.
	runtime.GC()
	if got := rasterDigest(t, file); got != expected {
		t.Errorf("the rasters changed after the file behind the snapshot did: %s became %s", expected, got)
	}
	// And the swap reached a snapshot opened after it, so the two openings above
	// really were different products rather than one fixture read twice.
	swapped, err := Open(path)
	if err != nil {
		t.Fatalf("open the swapped file: %v", err)
	}
	if got := rasterDigest(t, swapped); got == expected {
		t.Error("a snapshot opened after the swap reads the original product")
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

// TestProjectionStringIsWhatPROJReads: the archived descriptor states its ellipsoid
// axes in kilometres and never says so, which an ordinary PROJ reads as a planet six
// kilometres across. The statement is normalized into the units PROJ assumes — the same
// projection, spelled so that a reader which knows nothing about the archive can use it
// — and a descriptor that already says what it means is left exactly as it is.
func TestProjectionStringIsWhatPROJReads(t *testing.T) {
	archived := Geometry{
		Proj4:    legacyProjection,
		DimUnits: "KM,KM",
	}
	got := archived.ProjectionString()
	if got == legacyProjection {
		t.Fatal("the archived descriptor was handed on unchanged, so every PROJ reader would place the grid on a six-kilometre planet")
	}
	if !strings.Contains(got, "+a=6378140") || !strings.Contains(got, "+units=km") {
		t.Errorf("the normalized descriptor reads %q", got)
	}
	if _, err := geo.PolarStereographicFromProj4(got); err != nil {
		t.Errorf("the normalized descriptor is not a projection this repository can build: %v", err)
	}
	if _, err := archived.projection(); err != nil {
		t.Errorf("the archived grid no longer builds a projection: %v", err)
	}

	written := Geometry{Proj4: canonicalProjection, DimUnits: "KM,KM"}
	if again := written.ProjectionString(); again != canonicalProjection {
		t.Errorf("a descriptor that already says what it means was rewritten as %q", again)
	}
}
