// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"testing"
)

// The cache binary carries the same stamp as the CLI, so an operator can ask
// a running container which release it is before trusting its store (issue #20).
func TestVersionNamesTheBuild(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"--version"}, &out); err != nil {
		t.Fatalf("--version: %v", err)
	}
	if got := out.String(); got != "rainvector-cache dev\n" {
		t.Errorf("--version printed %q, want the program name and the unstamped development version", got)
	}
}
