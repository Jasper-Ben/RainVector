// SPDX-License-Identifier: MIT

// Package version carries the release stamp every first-party binary prints
// when asked which build it is. A release build replaces both values at link
// time (tools/release.sh names the flags); anything built without them —
// every development build, every smoke image — stays "dev", so an unstamped
// binary can never be mistaken for a released one (issue #20).
package version

import "fmt"

var (
	// Version is the release tag the binary was built from, "dev" when it
	// was not built from one.
	Version = "dev"
	// Revision is the full commit hash the release build was cut from,
	// empty when nothing named it.
	Revision = ""
)

// String states the version, and the commit behind it when one was named,
// in the spelling the CLI prints and the release records quote.
func String() string {
	if Revision == "" {
		return Version
	}
	return fmt.Sprintf("%s (%s)", Version, Revision)
}
