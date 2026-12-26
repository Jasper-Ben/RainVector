// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"testing"
)

// A traveler verifying which build they hold asks the binary itself, not
// the filename: the release stamps the tag into the executable (issue #20),
// and an unstamped build — every development build — says so rather than
// pretending to be a release.
func TestVersionNamesTheBuild(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"--version"}, &out); err != nil {
		t.Fatalf("--version: %v", err)
	}
	if got := out.String(); got != "rainvector dev\n" {
		t.Errorf("--version printed %q, want the program name and the unstamped development version", got)
	}
}
