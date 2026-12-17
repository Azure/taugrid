---
title: Run config reference
weight: 2
description: Direct config-first workload intent
---

{{< maturity status="ga" reviewed="2026-07-16" >}}

This page documents the **direct run config**: the normal, hand-written
`tau.yaml` that `tau run --config` reads to submit a workload. See
[direct run config vs. managed workflow manifest](../glossary/#run-config-vs-manifest)
for how this differs from the SDK-generated, `schema_version: 1` manifest that
`tau.train`/`tau.serve` render. Both can use a `tau.yaml` filename; inspect
the schema, not the filename. Use the managed workflow shape only when TauGrid
needs to own workflow semantics such as staged train/eval lineage.

Normal research projects check in direct config:

```yaml
name: train
engine: rayjob
entrypoint: train.py

runtime:
  image: <pinned-image>

compute:
  workers: 2
  gpus_per_worker: 8

storage:
  data_pvc: training-data
  output: /data/checkpoints/workflows/train
```

`storage.data_pvc` names an existing Bound PVC in the resolved workload
namespace. TauGrid references and mounts that claim; the platform owner provisions
and owns the PVC, StorageClass, CSI configuration, and backing storage,
choosing the backend and managing its lifecycle. The compatible CSI node
component must register on every node eligible for the selected workload
profile. A `Bound` claim alone does not prove that pods can mount it.

TauGrid's PVC fields are Kubernetes abstractions, not a promise that a cloud
provider's managed CSI addon supports every node type. In particular,
AKS-managed Azure CSI addons are expected on normal AKS agent pools but are not
supported by TauGrid as the storage implementation for Flex or other externally
registered nodes. TauGrid helps operators deploy and validate a compatible
deployment-managed driver for those nodes. See
[AKS storage drivers and Flex nodes](../../platform-admin-guide/aks-setup/#aks-storage-drivers-and-flex-nodes).

When durable output, checkpoint recovery, and metrics/artifact offload are not
needed, omit `storage.data_pvc`. TauGrid still provides the pod-local `/mnt`
`emptyDir` scratch path through `TAU_HOT_DIR`; its contents disappear with the
pod.

When the selected workload profile declares `hotVolume`, `/mnt` on each direct
Job pod and each Ray worker is a node-local volume from the profile's
StorageClass instead of an `emptyDir`. It is a generic ephemeral volume of
`storage.hot_size`, or of the profile's `defaultSize` when `hot_size` is unset,
and it is deleted with the pod. Those pods set `fsGroup: 65532` with
`fsGroupChangePolicy: OnRootMismatch` so a non-root workload can write to
`/mnt`. A direct Job then mounts `/mnt` even without `storage.data_pvc`.
TauGrid rejects a `hot_size` above the profile's `maxSize`. Kueue doesn't
count hot storage when it assigns pods to nodes, so a pod whose node lacks room
stays Pending with `did not have enough free storage`; `tau run status` reports
this under Pod scheduling. Choose a `hot_size` that fits on every node of the
profile's flavors. The Ray head keeps
an `emptyDir`, because it requests no GPUs and can run on system nodes. A
custom mount at `/mnt` replaces the hot volume. Managed workflow configs don't
use the hot volume.

Before the workload starts, each pod with a hot claim checks `/mnt` and logs
what backs it:

```text
tau storage: /mnt source=/dev/mapper/vg0-hot1 fstype=xfs size_kib=1073217536 avail_kib=1073209344 backing=dedicated
```

`size_kib` is the volume size or its quota. `backing` is `dedicated` when `/mnt`
is its own volume. It is `container-root` when `/mnt` is a directory in the
image, and `kubelet-disk` when `/mnt` shares a device with the pod's
`/etc/hosts`, as an `emptyDir` on the kubelet's disk does. TauGrid sets
`TAU_HOT_REQUIRE_LOCAL=1` on these pods, so the pod fails instead of falling
back to `/data` when any of the following holds:

- the backing isn't `dedicated`;
- `/mnt` is missing or not writable;
- `/mnt` has 1 GiB or less free;
- a 64 MiB write runs slower than 50 MB/s.

On a Ray worker, the check runs before `ray start`, so the worker never joins
the cluster. Direct Jobs that mount `/data` without a hot claim run the same
check, but they fall back to `/data` when it fails.

A claim is released only when its pod is deleted, and Kueue doesn't account for
hot storage. So a direct Job with a hot claim keeps its finished pods for 600
seconds instead of the workspace or built-in retention, and its pod logs go
with them. Set `run.ttl_seconds_after_finished` to keep them longer; the claims
then hold their node-local capacity for that whole period.

## Jobs without workload profiles

When `TauCluster.spec.queues.shareTeamQuotas` is enabled, or
`TauCluster.spec.queues.capacityTeamRef` selects your workspace's team,
and `spec.workloadProfiles` is empty, a connected team-linked workspace supports
direct batch Jobs without a preset:

```yaml
name: train
engine: job
entrypoint: train.py
runtime:
  image: <pinned-image>
compute:
  gpus: 1
  cpu_request: "1"
  memory_request: 1Gi
```

Run `tau run --config tau.yaml` from a repository connected to the workspace.
`compute.gpus` is required; set it to `0` for a CPU Job. CPU Jobs must also set
`compute.cpu_request` or `compute.memory_request` (or the matching limit);
otherwise Tau rejects the run because Kueue cannot admit a pod without resource
requests. The workspace and cluster
must be Ready with current observed generations, the cluster must use Reconcile
mode, and routing must use the workspace's managed LocalQueue and ClusterQueue.
Jobs remain suspended until Kueue admits them against the shared team pool;
GPU requests and limits equal the explicit count. CPU and memory retain their
normal explicit-resource validation. No workload-profile identity is stamped.
Placement defaults to `unconstrained` for the pool's topology-aware flavors;
an explicit `policy.topology` is preserved. CPU-only Jobs use the same GPU-node
pool and tolerate its GPU-node taints without requesting a GPU.

This path does not accept `policy.shape`, replace an explicitly requested
`policy.profile`, or bypass a nonempty profile catalog. RayJobs and managed
workflows still require a ready workload profile. Client dry-run still reads
live workspace and cluster policy; offline profile snapshots remain a separate
client-dry-run-only contract.

Direct batch Jobs can stage an immutable reference directory from another image,
skipping ConfigMap creation:

```yaml
engine: job
storage:
  image_assets:
    - name: pinned-reference-assets
      image: <registry>/<repository>@sha256:<64-hex-digest>
      source_path: /opt/source-assets
      mount_path: /opt/reference
```

TauGrid renders each asset as a pinned init-container image that runs
`/bin/cp -a` into an `emptyDir`, then mounts that volume read-only in the main
container. Source images must provide `/bin/cp`. Names and paths are validated,
TauGrid-reserved paths cannot be replaced, and mutable image tags are rejected.
`storage.image_assets` is intentionally limited to direct `engine: job`
configs; managed workflows and RayJob configs reject it.

Direct Jobs can also stage their complete source tree from an immutable OCI
image:

```yaml
name: source-backed-job
engine: job
entrypoint: experiments/train.py
run:
  ttl_seconds_after_finished: 3600
  source:
    image: <registry>/<repository>@sha256:<64-hex-digest>
    path: /workspace
```

TauGrid copies `run.source.path` into an `emptyDir` with an init container, mounts
the per-pod working copy at `/tau/source`, and runs `entrypoint` relative to
that directory, keeping source bytes out of environment variables and
ConfigMaps entirely. The source image must provide `/bin/sh`, `cp`, and `chmod`; mutable
tags, absolute entrypoints, RayJob dispatch, managed workflows, and combining
`run.source` with `run.working_dir` are rejected before rendering. The init
container normalizes working-copy permissions and sets the executable bit on
the entrypoint before a potentially non-root workload container starts. Build and push the source image once,
then reuse its digest in every run config. Kubernetes uses the workload's
configured private-registry authentication; do not put registry credentials or
signed download URLs in the config.

Direct Jobs can set the main container's initial working directory directly,
skipping shell-specific `cd` logic in the entrypoint:

```yaml
engine: job
entrypoint: train.py
runtime:
  image: <pinned-image>
  working_dir: /workspace/project
```

`runtime.working_dir` must be a clean absolute path inside the image. TauGrid
passes it straight through as Kubernetes `container.workingDir`, relaying the
configured path unparsed; the image owns creating that directory and
providing its own local files. It is Job-only and cannot be combined with
`run.source`. Ray's `run.working_dir` remains a
different, host-relative field that packages a local project into Ray
`runtime_env`.

For example, build a source-only image whose `/workspace` contains the checked
out tree, push it to the platform's private registry, and resolve the immutable
digest before generating run configs:

```bash
docker buildx build --push -t "$SOURCE_REPOSITORY:$GIT_SHA" -f Dockerfile.source .
SOURCE_DIGEST="$(docker buildx imagetools inspect \
  "$SOURCE_REPOSITORY:$GIT_SHA" --format '{{.Manifest.Digest}}')"
printf '%s@%s\n' "$SOURCE_REPOSITORY" "$SOURCE_DIGEST"
```

`run.ttl_seconds_after_finished` is an optional retention period from 1 through
2,147,483,647 seconds for a completed or failed direct Job or RayJob. It maps to
`spec.ttlSecondsAfterFinished`; omission keeps TauGrid's 28800-second Job default,
600 seconds for a Job with a hot-volume claim, or 15 seconds for a RayJob.
The Job TTL starts only after every regular container has finished running.

For direct RayJobs, `runtime.rdma.enabled: true` stages `libibverbs`,
`librdmacm`, `libnl3`, and verbs providers into each worker using an
`mcr.microsoft.com/azurelinux/base/core:3.0` init container. This requires
package-repository access during pod startup. Workers mount the staged libraries,
prepend `/opt/ib/lib` to `LD_LIBRARY_PATH` at worker startup while preserving
the image's inherited path or the explicit `runtime.env` override, set
`IBV_DRIVERS_PATH`, and receive
32 GiB shared memory. Heads and runs without RDMA keep their existing behavior.
This stages userspace libraries only; the platform must supply compatible RDMA
devices and drivers.

Direct Jobs and RayJobs can set `runtime.shm_size` to any positive Kubernetes
quantity (for example `16Gi` or `64Gi`) to mount a memory-backed `emptyDir`
volume (`dshm`) at `/dev/shm` with that `sizeLimit`, overriding the built-in
default. When `runtime.shm_size` is omitted, TauGrid mounts `/dev/shm` at
`16Gi` (or `32Gi` with `runtime.rdma.enabled: true`) for multi-GPU direct Jobs,
multi-process or multi-node `torchrun` Jobs, and RayJobs. Single-GPU and CPU
direct Jobs omit `dshm` unless `runtime.shm_size` is set. Managed workflow
configs reject `runtime.shm_size`.

Literal environment values are limited to 64 KiB each and 128 KiB in aggregate
before workload creation. TauGrid's generated embedded-payload environment entries
are also capped at 64 KiB. Use `run.source` or `storage.image_assets` for
content instead of embedding archives in `runtime.env`.

Main field groups:

| Group | Purpose |
|---|---|
| `name`, `engine`, `entrypoint` | Workload identity and execution mode; `script` aliases `entrypoint`, and the nested `run.*` block adds immutable Job source staging and Ray project-directory shipping |
| `runtime` | Image, direct-Job container working directory, packages, environment, and optional restricted pod security; top-level `image` is a lowest-priority alias for `runtime.image` |
| `compute` | Worker, GPU, CPU, and memory intent |
| `execution` | Launcher, node/process topology, launcher configs, and Ray Tune search settings |
| `policy` | Explicit operator/accounting overrides |
| `storage` | Durable data, output, checkpoint, and extra mounts |
| `metrics` | Published JSONL metric paths and the opt-in offload sidecar |
| `resilience` | Automatic retry filters, backoff, and checkpoint path; see [recovery](../../platform-admin-guide/recovery/) |
| `profiler` | Bounded rank-scoped profiling |
| `experiment` | Project, experiment name, and group |
| `workflow` | Delegation to an SDK-generated managed workflow manifest |

Validate the installed contract. `--config` always names an explicit file;
`tau run` itself instead takes an optional positional `TARGET` (for example
`tau run train`) that resolves `tau/train.yaml`; the two serve different
purposes, so keep validating against an explicit path:

```bash
tau run validate --config tau.yaml
tau run schema -o json
tau run explain-config
```

For the full submit-to-evidence loop against a named target, see
[first run](../../developer-guide/first-run/).

The installed CLI is the final schema authority: use `tau run schema`.

## Workload priority

`policy.priority_tier` selects one of the TauGrid-owned priority pairs:

| Tier | Kueue admission class | Pod scheduling class |
|---|---|---|
| `default` | `taugrid-default` (1000) | `taugrid-default` (1000) |
| `priority` | `taugrid-priority` (1200) | `taugrid-priority` (1200) |

The compatibility field `policy.priority` is an alias. A run-level tier can
override the priority pair supplied by a selected workload profile; the
profile remains authoritative for queue, resources, topology, and
applicability. Do not combine a tier with
`policy.workload_priority_class`, `policy.pod_priority_class`, or
`policy.disable_default_priorities`.

For direct `engine: job` and `engine: rayjob` configs,
`policy.pod_preemption_policy` accepts `Never` or `PreemptLowerPriority`.
Tau sets `preemptionPolicy` on every generated Job pod and every Ray head and
worker pod. Omitted or empty values leave the field absent. Connected submissions
require a named selected pod PriorityClass whose `preemptionPolicy` matches the
requested value; Kubernetes rejects a pod policy that overrides the class.
This setting is not supported by managed workflows.

The exact-class fields remain available for operator-managed compatibility,
but ordinary consumers should use the built-in tiers rather than creating
priority classes. Kueue admission priority controls queue ordering and
workload preemption. Pod priority controls Kubernetes scheduling and pod
preemption after admission; neither proves that an admitted workload is
currently running.

## Restricted pod security

Set `runtime.security.mode: restricted` when the workload images can run as non-root:

```yaml
runtime:
  image: <pinned-image>
  security:
    mode: restricted
```

TauGrid applies the Kubernetes Restricted Pod Security fields to the Job or RayJob pod and every generated main, sidecar, and init container. Missing container user and group IDs default to numeric `65532`; explicit nonzero IDs are preserved. Rendering fails if a profile requests root, privileged mode, privilege escalation, or added capabilities, and the image must support the selected non-root identity.

## Config identity

TauGrid records one hash of the validated direct config on submitted Jobs and RayJobs. The hash covers runtime, resources, environment, storage, and other run behavior, so resume can warn when the config changed. Script and packaged-source content use separate payload-digest annotations.
