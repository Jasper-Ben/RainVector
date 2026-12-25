<!-- SPDX-License-Identifier: MIT -->

# Go dependency licence record

Recorded per DESIGN.md 10: every direct dependency of the Go module, its
licence, and why it is acceptable. Transitive Go modules arrive only through
these; `go.sum` pins their content hashes, so a substituted module fails the
build rather than the review. The versions below are the ones `go.mod` names.

| Dependency | Version | Licence | Role |
| --- | --- | --- | --- |
| `github.com/alecthomas/kong` | v1.14.0 | MIT | command-line grammar for every binary |
| `github.com/scigolib/hdf5` | v0.16.1 | MIT | pure-Go HDF5 reader, so decoding needs no cgo on any platform (ADR 0007) |
| `github.com/eclipse/paho.mqtt.golang` | v1.5.2 | EPL-2.0 OR BSD-3-Clause (EDL 1.0) | notification subscription (ADR 0009) |
| `github.com/aws/aws-sdk-go-v2` | v1.51.2 | Apache-2.0 | shared AWS SDK types and configuration (DESIGN.md 8.1) |
| `github.com/aws/aws-sdk-go-v2/config` | v1.34.3 | Apache-2.0 | credential chain: shared file, variables, instance identity |
| `github.com/aws/aws-sdk-go-v2/service/s3` | v1.119.3 | Apache-2.0 | bucket calls, including the conditional writes ADR 0003 depends on |
| `github.com/aws/smithy-go` | v1.32.0 | Apache-2.0 | the middleware the S3 client is assembled from |

MIT, Apache-2.0 and BSD-3-Clause are permissive and do not require changing
RainVector's MIT licence (ADR 0002). Distributions must retain the applicable
upstream licence texts and notices. All AWS modules pinned in `go.mod`, including
the transitive ones, use Apache-2.0. Paho's `LICENSE` and `NOTICE.md` offer
EPL-2.0 or the Eclipse Distribution License 1.0 (BSD-3-Clause); the latter is
the permissive option for redistribution.

Re-record this table when `go.mod`'s direct block changes: `go mod tidy` keeps
the block honest about which modules are imported, which is what makes the table
checkable against it.
