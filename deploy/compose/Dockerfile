# SPDX-License-Identifier: MIT
#
# One image, both halves of a cache. The same binary carries `serve` (the
# anonymous half, which reads a store and answers strangers over HTTP) and
# `ingest` (the provider half, which holds the key and writes that store),
# and the deployment runs it twice with different commands — which is how
# ADR 0003 keeps its promise inside one host: the process holding the key
# never listens, and the process that listens never reads the key.
# The builder base, pinned by tag and multi-platform digest for development.
# Release builds override it with the platform-specific digest they record
# (docs/releasing.md), so rebuilding uses the same bytes.
ARG GO_BASE=golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa
FROM ${GO_BASE} AS build
# What release this image is, stated by the builder (tools/release.sh names
# the tag and the commit) and printed by `rainvector-cache --version`. An
# image built without them — every development build — stays "dev".
ARG VERSION=dev
ARG REVISION=
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
# CGO stays off: the decoder and the calculation core are pure Go, so the
# result is a static binary and the runtime stage needs no libc.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X github.com/Jasper-Ben/RainVector/internal/version.Version=${VERSION} -X github.com/Jasper-Ben/RainVector/internal/version.Revision=${REVISION}" \
    -o /out/rainvector-cache ./cmd/rainvector-cache
# An empty directory, owned by the workload's uid: when the runtime
# initializes a named volume it copies the ownership of this path, and the
# store is the one directory this process must be able to write.
RUN mkdir -p /store && chown 10001:10001 /store

FROM scratch
# Scratch, because there is nothing to carry: a static Go binary and the CA
# bundle the ingestion half needs to trust KNMI's certificate. No shell, so
# no healthcheck command either — readiness is /readyz on the container's
# own port, which a host probe or an overlay port exposes (see README.md).
# A cache answers strangers, so the workload runs as a user that owns
# nothing: the store directory belongs to the uid the compose file sets on
# the volume, and no package in this image needs root at runtime.
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/rainvector-cache /usr/local/bin/rainvector-cache
COPY --from=build --chown=10001:10001 /store /var/lib/rainvector
USER 10001:10001
WORKDIR /var/lib/rainvector
ENTRYPOINT ["/usr/local/bin/rainvector-cache"]
