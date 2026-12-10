---
title: Releasing TauGrid
weight: 2
description: Human-authorized and reproducible release publication
---

{{< maturity status="ga" reviewed="2026-07-16" >}}

TauGrid release preparation updates:

- Coordinated release version and any independent SDK version changes.
- Installation documentation.
- `cli/releases/vX.Y.Z.md`.
- The reviewed source commit on `main`.

Maintainers then create and push an annotated SemVer tag on that exact source
commit. The tag push does not publish artifacts. A maintainer manually starts
**Complete TauGrid Release** from protected control code. That coordinator
publishes the coordinated images and charts, verifies their public provenance,
and publishes the verified GitHub Release assets last.

The public **Build TauGrid Release Assets** workflow provides independent
reproducibility checks and native Linux/Windows binary validation. It is
read only and cannot publish a release.

Never overwrite an existing release or asset. Do not update downstream minimum
versions until full public **Release readiness** verification succeeds.
Downloads support Linux amd64/arm64 and Windows amd64. macOS downloads are not
supported; source builds remain available.

Follow the exact
[`RELEASING.md`](https://github.com/Azure/taugrid/blob/main/cli/RELEASING.md)
checklist.
