---
title: Release contract
weight: 4
description: How Tau CLI binaries and source-aligned SDK releases are published
---

{{< maturity status="ga" reviewed="2026-08-17" >}}

TauGrid uses canonical annotated SemVer tags (`vX.Y.Z`) on reviewed `main`
commits. A tag push never publishes artifacts. A maintainer manually starts
**Complete TauGrid Release** from protected control code.

The protected coordinator:

1. Resolves the annotated tag to its exact source SHA and stable version.
2. Builds the allowlisted CLI, SDK, installer, license, checksum, image, and
   chart artifact set from that source.
3. Publishes the four coordinated image indexes and invokes the protected
   chart publisher.
4. Verifies the public image and chart provenance through the read-only
   verifier's `--artifacts-only` gate.
5. Creates or resumes a matching GitHub draft, verifies every asset name,
   checksum, and byte, then publishes the GitHub Release last.
6. Runs full public **Release readiness** verification.

The public **Build TauGrid Release Assets** workflow independently validates
the tag and release notes, runs Go and Python gates, compares two binary and SDK
wheel builds, and exercises native Linux and Windows binaries. It produces
short-lived workflow artifacts only. It cannot create, update, or publish a
GitHub Release.

The `tau` and `tau-gen` downloads support macOS amd64/arm64, Linux amd64/arm64,
and Windows amd64, all cross-compiled on Linux with `CGO_ENABLED=0`. Local
macOS source builds with CGO remain available for Keychain token caching.

The Python SDK keeps its own package version, but its source-aligned
`tau-*.whl` is published in the same GitHub Release as the CLI.

See
[`cli/RELEASING.md`](https://github.com/Azure/taugrid/blob/main/cli/RELEASING.md).
