#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# The check entry point for the Go module: build, vet, format and test every
# package. `nix flake check` runs this script inside a sandbox built from the
# pinned toolchain and module sources; a hosted runner can run the same script
# directly with any Go 1.27 or newer toolchain on PATH.
set -euo pipefail

usage() {
    cat <<'EOF'
Usage: bash tools/check.sh

Builds, vets, format-checks and tests every package in the module, using the
committed fixtures in testdata. No credentials and no network access are
required. Exits non-zero at the first failing step.

Run it with the pinned toolchain in either of these ways:
    nix flake check                            # sandboxed, no host Go needed
    nix develop --command bash tools/check.sh  # same checks in the shell
EOF
}

fail() {
    printf 'rainvector-check: %s\n' "$*" >&2
    exit 1
}

case $# in
    0) ;;
    1) if [[ $1 == --help || $1 == -h ]]; then usage; exit 0; else usage >&2; exit 2; fi ;;
    *) usage >&2; exit 2 ;;
esac

cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

# A repository Go configuration must not change what a check run decides: the
# toolchain comes from the environment, never from ~/.config/go/env or a
# go.work file next to the checkout.
export LC_ALL=C GOTOOLCHAIN=local GOENV=off GOWORK=off
command -v go >/dev/null || fail 'put a Go 1.27 or newer toolchain on PATH, or run nix flake check'

step() { printf '\n==> %s\n' "$*"; }

step 'Build every package'
go build ./...

step 'Vet every package'
go vet ./...

step 'Check formatting'
# The module's own directories, so vendored dependencies under $src/vendor
# (which the Nix driver adds) are not reported as first-party style drift.
mapfile -t source_dirs < <(go list -f '{{.Dir}}' ./...)
if ((${#source_dirs[@]} == 0)); then
    fail 'the module offered no Go packages to check'
fi
if ! unformatted=$(gofmt -l "${source_dirs[@]}"); then
    fail 'gofmt could not check the module sources'
fi
if [[ -n $unformatted ]]; then
    printf '%s\n' "$unformatted" >&2
    fail 'run gofmt -w on the files listed above'
fi

step 'Test every package'
# -count=1 ignores any cached result from a previous run, so a green check is a
# run of the tests, not a replay of one.
go test -count=1 ./...

printf '\nPASS: build, vet, formatting and tests for every package in the module\n'
