# SPDX-License-Identifier: MIT
#
# The controlled provider's image: the same repo, a different door. Scratch,
# like the cache: a static binary is all it is. The smoke reaches the
# control and status endpoints through the port the overlay publishes; the
# fixtures are not baked in either — the overlay mounts testdata/knmi at
# /fixtures, so this image holds no weather of its own.
FROM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' \
    -o /out/rvtestprovider ./cmd/rvtestprovider

FROM scratch
COPY --from=build /out/rvtestprovider /usr/local/bin/rvtestprovider
ENTRYPOINT ["/usr/local/bin/rvtestprovider"]
