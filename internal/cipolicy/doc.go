// SPDX-License-Identifier: MIT

// Package cipolicy pins the policies the repository's hosted workflows must
// keep: the advisory checks workflow reaches the tests only through the
// flake's own check entry points, asks for nothing it does not need, and
// holds nothing that could gate a merge, a deployment or a release.
package cipolicy
