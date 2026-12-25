// SPDX-License-Identifier: MIT

package storage

import (
	"path/filepath"
	"testing"
)

// The tests in this package damage a shelf on purpose — a rotated byte, a
// vanished object, a pointer truncated mid-write — and to do that they need the
// shelf's own addresses. rootOf and pathOf are the filesystem's, which is why
// they live in a test file rather than in the package: a bucket-backed store
// has no directory to reach into, and the tests that stand it up damage the
// bucket through its own API instead (s3_test.go).
func rootOf(t *testing.T, s *Store) string {
	t.Helper()
	shelf, ok := s.b.(*filesystem)
	if !ok {
		t.Fatalf("this test damages a shelf by hand and needs a directory, not a %s", s.b.shelf())
	}
	return shelf.root
}

// pathOf is a key as a directory spells it.
func pathOf(t *testing.T, s *Store, key string) string {
	t.Helper()
	return filepath.Join(rootOf(t, s), filepath.FromSlash(key))
}
