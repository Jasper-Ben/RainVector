#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
#
# The check entry point for the Go module: build, vet, format and test every
# package. `nix flake check` runs this script inside a sandbox built from the
# pinned toolchain and module sources on Linux (x86_64 or aarch64); a hosted
# runner can run the same script directly with any Go 1.27 or newer toolchain
# on PATH.
set -euo pipefail

usage() {
    cat <<'EOF'
Usage: bash tools/check.sh

Builds, vets, format-checks and tests every package in the module, using the
committed fixtures in testdata. No credentials and no private infrastructure
are involved; the dependencies are the ones named by go.sum. Exits non-zero at
the first failing step.

Run it with the pinned toolchain in either of these ways:
    nix flake check                            # sandboxed, Linux only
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

# What a check run decides must not depend on whose machine it runs on. The
# toolchain comes from the environment, never from ~/.config/go/env or a go.work
# file beside the checkout, and GOFLAGS is emptied rather than filtered because
# an inherited flag that selects which code runs would otherwise report a green
# check over tests it never ran: GOFLAGS=-run='^$' makes `go test` call every
# package one with no tests and still exit 0. Nothing is lost by clearing it.
# The Nix driver needs no flag from it: its build tree holds a vendor directory
# beside a go.mod that declares Go 1.27, so module resolution is vendored
# without being told, and the caches it does need are exported by the builder.
export LC_ALL=C GOTOOLCHAIN=local GOENV=off GOWORK=off GOFLAGS=

command -v go >/dev/null || fail 'put a Go 1.27 or newer toolchain on PATH, or run nix flake check'

step() { printf '\n==> %s\n' "$*"; }

step 'Build every package'
go build ./...

step 'Vet every package'
go vet ./...

step 'Check formatting'
# Only the module's own packages: the vendored dependencies the Nix driver
# copies into the build tree are not first-party style drift.
if ! listing=$(go list -f '{{.Dir}}' ./...); then
    fail 'could not list the packages of the module'
fi
source_dirs=( )
while IFS= read -r dir; do
    if [[ -n $dir ]]; then
        source_dirs+=("$dir")
    fi
done <<<"$listing"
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
