# taugrid-core

The first-party Tau-owned bits of a TauGrid-on-AKS install.

Wraps the resources we wrote and want to ship as one helm release:

1. **Tau Stellar** — optional always-on experiment UI for test clusters. When
   enabled, it serves `taugrid-portal experiment serve --source=kusto` behind
   `svc/tau-stellar` on system nodes only. The deployed Kusto path is stateless
   and read-only; local expstore/PVC metric mode remains manual-only.
2. **Tau portal** — optional unified read-only observability portal. When
   enabled, it serves `taugrid-portal portal serve` behind `svc/tau-portal`, aggregating
   and cross-linking the runtime's dashboards (Experiments, Jobs/Queue, Cluster
   Health, Cluster Nodes, Ray, Cost) at `/portal`. Stellar is embedded as the
   Experiments board. See [Tau portal](#tau-portal) below.
3. **Image prewarm** — DaemonSet that pulls Tau's default GPU workload image on
   every GPU node so the first job on a fresh node skips the cold pull. It only
   helps when researchers submit without overriding `runtime.image`; workloads
   that build their own image want a peer-to-peer mirror instead (see
   [Peer-to-peer image distribution](#peer-to-peer-image-distribution)).
4. **Resource flavors** — optional static glue for clusters that want the chart to own those objects.
5. **Tau run lifecycle recorder** — optional, metadata-only projection of
   Jobs, RayJobs, and Kueue Workloads into ADX. It is disabled by default and
   requires explicit identity, endpoint, retention, and workload-TTL planning.

> `tau-core-controller` reconciles GPU topology labels from the standard
> `node.kubernetes.io/instance-type` label. Its Node watch covers both
> AKS-managed and AKS Flex nodes, including nodes that join after installation.
> The Tau CLI never writes Node labels.

## GPU class ResourceFlavors

`gpu_class` is a stable hardware-only API. TauGrid defines memory-accurate
classes for Azure A10, A100, H100, H200, GB200, and GB300 GPUs; `any` is
explicit unconstrained selection. For a specific class, Tau renders
`tau.azure.com/gpu-class=<class>` and Kueue must see the same exact value in the
selected ResourceFlavor's `spec.nodeLabels` and on matching GPU nodes.
ResourceFlavor names such as `ndm-a100-v4` and `nd-h200-v5` remain
platform-owned identifiers; Tau never infers a class from those names.

```yaml
resourceFlavors:
  enabled: true
  items:
    - name: nd-h200-v5
      nodeLabels:
        tau.azure.com/gpu-class: h200-141gb
      topologyName: default-node-topology
```

Keep placement/interconnect in workload topology (`unconstrained`,
`same-host`, `same-accelerator-domain`, `same-network-domain`, or `same-site`), not in the
class label. The sibling `tau-core-controller` chart continuously derives class
and series labels for its reviewed AKS GPU VM-size catalog. Install an
equivalent node-label reconciler when deploying this services chart alone.
For TAS-capable flavors, `topologyName` advertises the available hierarchy;
each workload chooses its own placement level. Expert-authored raw manifests
are not modified.

## What this chart does NOT install

This chart deliberately does not vendor or wrap upstream OSS charts.
Each one has its own opinionated values surface (taints, MIG profiles,
time-slicing, federated identity, cloud creds) we don't want to flatten
through a single values file. See the
[Getting started on Kubernetes guide](https://azure.github.io/taugrid/docs/platform-admin-guide/kubernetes/) for the
recommended OSS install order + pinned versions.

It also no longer installs the old cost oracle, PrometheusRule, or Grafana
dashboard. Those resources belonged to the removed `tau cost`/pricing surface,
not to the current vNext deploy contract.

### Peer-to-peer image distribution

**Decision:** to speed up large image pulls, such as the Ray image, across GPU
nodes, TauGrid plans to use [Gantry](https://github.com/Azure/unbounded/tree/main/deploy/gantry),
the peer-to-peer OCI mirror from the open-source
[unbounded](https://github.com/Azure/unbounded) project, instead of Spegel.
Prewarm remains the fast path for Tau's default image.

- **One hook for every node type.** Gantry plugs into containerd through
  `/etc/containerd/certs.d/<registry>/hosts.toml`. AKS nodes and AKS Flex
  workers both set containerd's `config_path` to `/etc/containerd/certs.d`.
- **Cold pulls are deduplicated.** Lease-based chairs and rendezvous hashing on
  the digest select a small set of nodes to pull each layer from the registry;
  the other nodes fetch it from peers. Spegel only serves content that some node
  already has, so a fleet-wide first pull still reaches the registry from every
  node.
- **No shared registry secret.** Authorization is requester-mediated: Gantry
  relays the registry's 401 challenge to containerd, which answers with the
  node's kubelet or credential-provider credentials.
- **Registry fallback.** Tag requests return 503 and requests for unconfigured
  registries return 404, so containerd falls back to the registry directly.

Gantry will ship in a follow-up as an opt-in component of the `taugrid`
umbrella chart (`components.gantry.enabled`, default `false`); this chart will
not install it.

## Install

This is the standalone services-chart path for platform owners who deliberately
manage its release separately. Do **not** use it on a cluster whose `taugrid`
umbrella release already enables the `taugrid-core` dependency: use
`tau cluster install` and merge service settings into that umbrella release's
canonical values source instead. Two releases cannot safely co-own Portal,
recorder, or their shared namespaced resources.

```bash
# Assumes Kueue + KubeRay are installed and GPU nodes expose nvidia.com/gpu.
# See https://azure.github.io/taugrid/docs/platform-admin-guide/kubernetes/
helm upgrade --install taugrid-core ./taugrid-core --kube-context my-cluster \
  --namespace tau-system --create-namespace
```

### Release namespace

Prewarm, Stellar, Portal, and the lifecycle recorder run in the Helm release namespace. This chart does not create that Namespace object; standalone installs must pass `--namespace <name> --create-namespace`, while `tau cluster install` does so automatically for the umbrella release. A Helm release cannot be moved to another namespace in place. Keep the existing namespace during upgrades, or use an explicit migration plan before uninstalling and reinstalling the release.

`lifecycleRecorder.targetNamespace` is never created here. It is the observed workload namespace, owned by `tau-core-controller` through a `TauWorkspace` or by external queue policy. Enabling the recorder against a namespace that does not exist fails with a message naming the value and those owners, instead of surfacing later as `namespaces "<name>" not found` on the recorder's Role.

### Historical RayJob logs

Enable discovery for `tau run logs` and `tau logs` after a completed RayJob's
head pod is deleted. Set these values in the existing release's canonical
Helm/GitOps configuration (under `taugrid-core:` for the umbrella chart):

```yaml
logging:
  enabled: true
  endpoint: https://actual-adx.westus2.kusto.windows.net
  database: Logs
  cluster: source-kubernetes-cluster
```

`endpoint` must be the actual ADX query URI used by adx-mon, not a URL guessed
from a Kubernetes context or Azure resource name. `cluster` must equal
adx-mon's `global.clusterName` / the ingested `ContainerLogs.Cluster` value.
The Ray driver sidecar writes `Logs:ContainerLogs`; use `Logs` unless the
workload's offload destination and ingestion routing were explicitly changed.
Do not copy the Portal's `Metrics` database. Terraform's AKS deployment
populates this block from the same ADX URI and source-cluster inputs as adx-mon.
Changing this block only publishes query metadata; it does not enable ingestion.

The chart owns one fixed `tau-log-connection` ConfigMap in its release
namespace, which must be the workspace connection's system namespace. Its
`data["connection.json"]` is a JSON object with schema `tau.logs.connection.v1`
and string `endpoint`, `database`, and `cluster` fields. One record describes
the local cluster, never a list of worker destinations. Keep this record and
adx-mon configuration consistent when changing destinations.

Roll out the updated CLI, controller, and configured chart together. The
controller's workspace-reader Role grants only `get` on this named ConfigMap;
it does not grant access to arbitrary system ConfigMaps. Cluster-wide
authorization installs must supply this permission through their existing
authorization policy. ADX login and database query authorization are separate
requirements, unchanged by discovery.

Discovery uses the selected/verified workspace route, including its custom
system namespace, only after local terminal RayJob logs become unavailable.
Individual `--kusto-endpoint`, `--kusto-database`, and `--kusto-cluster` flags
override the record. Fully specified flags bypass discovery, including on
older installations without the ConfigMap or permission to read it.
Missing, malformed, or forbidden records produce actionable errors rather
than guesses. Manager-side MultiKueue logs still require explicit endpoint
and database plus the selected worker's telemetry annotation; the manager's
local record is never used for a remote worker. The RayJob must still exist
with its recorded RayCluster name, and central `--follow` is not supported.

### Upgrading existing releases

Releases created before namespace unification may have first-party services and Tau system objects in different legacy namespaces. Moving release-owned Deployments, Services, RBAC, and identities recreates namespaced resources and can cause downtime. Helm does not move `TauWorkspace`, `TauQuotaRequest`, PVC, or Workload Identity state. Back up and migrate those objects explicitly before removing any legacy namespace.

The chart package and directory are now `taugrid-core`, but existing clusters
must keep their current Helm release name during this first rename step. For
example, upgrade an existing `taugrid-core` release with:

```bash
helm upgrade --install taugrid-core ./taugrid-core --kube-context my-cluster
```

Changing the release name to `taugrid-core` on an existing cluster would install
a second release instead of upgrading the current one. The checked-in Portal
GitOps overlays use `releaseName: taugrid-portal` so their ArgoCD and Helm
identities match the product name. Those overlays also set
`portal.resourceName` and `portal.serviceName` to `taugrid-portal`. The
non-overlapping names let the new Application create its Deployment and Service
without patching the former Deployment's immutable selector; the retired
Application can then prune its resources independently. Reverting the GitOps
rename restores the former Application and resource names with the same pinned
image. The former standalone Stellar GitOps application was retired; manually
managed `taugrid-core` releases must still keep that release name when upgrading
to this chart path. The ADO pipeline also
intentionally keeps its externally registered filename
`the release pipeline`. All namespaced resources now follow the Helm release namespace. The chart does not adopt Services or PVCs installed by superseded releases in other namespaces; decommission or migrate those resources separately. Enabling Stellar requires explicitly named existing platform-managed claims; it neither adopts old volumes nor provisions new ones. Standard Helm chart identity labels (`app.kubernetes.io/name` and `helm.sh/chart`) follow the package name and version.

Standalone Stellar is disabled in both generic and test-cluster defaults because the hosted experience now runs through Tau Portal. The retained values are an explicit compatibility/debug path in the Helm release namespace; researcher RayJobs, Kueue LocalQueues, and workload PVCs remain in TauWorkspace target namespaces. To render the deprecated standalone path, opt in explicitly. The chart defaults to the TauGrid Portal MCR release tag matching the chart version:

```bash
# Keep the existing taugrid-core release name for this test-cluster upgrade.
helm upgrade --install taugrid-core ./taugrid-core \
  --kube-context my-cluster \
  --namespace tau-system \
  --create-namespace \
  -f values-test-clusters.yaml \
  --set stellar.enabled=true \
  --set stellar.kusto.queryCommand=/usr/local/bin/query-kusto \
  --set stellar.serviceAccount.create=true \
  --set stellar.serviceAccount.name=tau-stellar
```

When explicitly enabled, the compatibility values schedule the pod with
`nodeSelector: kubernetes.azure.com/mode=system`, keep `svc/tau-stellar`
ClusterIP-only, and read scalar dashboard rows from ADX/Kusto. It does not mount
an expstore or workload `blob-training` PVC while `stellar.source=kusto`, and it
has no writable overlay backend. Standalone Stellar has no application-level
login and is an operator-debug compatibility path, not the researcher-facing
acceptance surface. The chart rejects a LoadBalancer; use the unified Portal
access contract below for supported browser access.

By default enabled Stellar uses `stellar.source=kusto`: training emits
`experiment_metrics` remote-write samples, adx-mon ingests them into
`Metrics.ExperimentMetrics`, and Stellar queries ADX/Kusto for scalar dashboards.
adx-mon is the ingest path only; it is not the dashboard query source.
The canonical telemetry naming/versioning contract is documented in
[`../../../../docs/tau/tau-telemetry-schema-versioning.md`](../../../../docs/tau/tau-telemetry-schema-versioning.md).

`stellar.source=kusto` requires either `stellar.kusto.metricsFile` for a manual
export or `stellar.kusto.queryCommand` for live ADX queries. The query command
must be present in the Tau image or supplied by the cluster, have identity/RBAC
to query ADX, and emit Stellar row JSON/JSONL or Kusto REST JSON. Set
`stellar.kusto.ingestion=remote-write` for the adx-mon `ExperimentMetrics` table.
Set `stellar.serviceAccount` plus `stellar.podLabels` for a dedicated query
identity, such as Azure Workload Identity, and grant that identity the ADX
database viewer role on the database that contains `Metrics.ExperimentMetrics`.
Use `stellar.extraInitContainers`, `stellar.extraVolumes`, and
`stellar.extraVolumeMounts` to mount a query adapter binary or projected
credentials into the main Stellar container without enabling local expstore
imports.

Hosted Stellar discovers experiments across all Tau/W&B project labels visible
to the query identity by default. Landing/search discovery uses
`stellar.discovery.since` (default `90d`) with `stellar.discovery.maxSince`
(default `365d`) as the unscoped safety cap; targeted dashboard URLs use
`stellar.kusto.targetSince` (default `365d`). To hard-scope a team deployment,
set `stellar.discovery.allowedProjects`; do not use the deprecated
`stellar.kusto.project` as a Kusto-level filter. For example, RAD-DINO rows under
`project=rad-dino-chexpert` are visible from the shared dashboard without
redeploying a `tau-submit`-scoped Stellar. Add `?project=rad-dino-chexpert` to a
URL when you want a request-level filter.

Use `stellar.source=local` or `stellar.source=auto` only for explicit
debug/offline recovery. Those modes require the existing platform-managed claim
named by `stellar.expstore.pvcName` and can enable the manual importer sidecar;
`source=kusto` intentionally rejects the importer so the current telemetry path
has one scalar source of truth. This chart never creates or deletes either
claim.

## Verify

```bash
kubectl --context my-cluster -n tau-system rollout status deployment/tau-stellar
kubectl --context my-cluster -n tau-system get svc tau-stellar
```

## Tau run lifecycle recorder

`lifecycleRecorder` is a single-replica, metadata-only
`tau run history record` Deployment for an operator-owned workload namespace.
It is disabled by default and deliberately has no test-cluster overlay or
identity defaults. Do not enable it on shared clusters until its dedicated
ingestion identity, namespace scope, and recovery/TTL behavior have been
reviewed.

The chart defaults to the MCR Tau release tag matching the chart version and
also accepts an immutable digest override when `lifecycleRecorder.image.tag` is
set to an empty string. It additionally requires a target namespace, cluster
label, ADX endpoint, a chart-created dedicated ServiceAccount, and chart-created
least-privilege RBAC. It creates a namespace-scoped Role granting only
`get/list/watch` on Jobs, RayJobs, and Kueue Workloads in that target namespace.
Workload Identity is mandatory; it requires a ServiceAccount client-id annotation
and stamps the AKS workload-identity pod label.

With `lifecycleRecorder.schemaManagement.enabled=true`, the chart creates an
adx-mon `ManagementCommand` in
`lifecycleRecorder.schemaManagement.namespace` (default `adx-mon`). adx-mon
idempotently creates the `TauExpRunLifecycle` table, its named JSON ingestion
mapping, and the dashboard function. The lifecycle contract persists
`experiment_id`, allowing queued, running, failed, and other lifecycle-only runs
to appear in the typed run catalog before metric evidence arrives. Install and authorize adx-mon before this
chart: its identity needs database-management permission on the recorder's ADX
database. The recorder retains only `Ingestor` permission and does not execute
database-management commands itself. This is opt-in so existing recorder
installs that do not have the adx-mon CRD continue to upgrade safely. Automatic
schema management currently supports only adx-mon's conventional `Metrics`
database and the canonical `TauExpRunLifecycle` table.

When enabled, a recorder init container waits for the ManagementCommand's
success condition before the recorder starts. This prevents short-lived runs
from being missed while an empty ADX database is being initialized. Check
completion with:

```bash
kubectl -n <schema-management-namespace> get managementcommand <schema-management-resource-name>
```

adx-mon reconciles ManagementCommands periodically (currently every 10 minutes).
The default readiness timeout is 25 minutes; a failed or unavailable command
keeps the recorder from starting. Check the command status or adx-mon logs to
resolve the error rather than disabling the gate.

The ManagementCommand carries the same lifecycle table and mapping contract as
the recorder's inline queued-ingestion mapping. Set
`lifecycleRecorder.schemaManagement.enabled=false` only when an existing
platform automation owns the identical lifecycle schema.

Keep `portal.runHistory.enabled=false` until this recorder is deployed and
successfully writing lifecycle rows. The Portal then reports Runs as `live-only`
instead of claiming that an empty but queryable table is durable history.
Enable both components together after the recorder contract is satisfied.

For the identity, retention, failure semantics, and secure deployment contract,
see [Tau run lifecycle recorder](../../../../docs/tau/tau-run-lifecycle-recorder.md).

## Tau portal

The portal is a single read-only web entry point that aggregates and
cross-links the runtime's dashboards. It runs as `taugrid-portal portal serve`
and serves the native React Experiments board and canonical `/api/v2/stellar/*`
JSON API using the same in-process backend. It is disabled by default in this
standalone chart; a separate Stellar Deployment is not required.

### Inherit the cluster's read-only ADX connection

The shared `global.adx.queryConnection` Helm contract is identical for the
standalone chart and the [TauGrid umbrella](../taugrid/README.md#cluster-level-adx-query-connection):

```yaml
global:
  adx:
    queryConnection:
      endpoint: https://my-cluster.eastus2.kusto.windows.net
      database: Metrics
      clientID: 11111111-2222-3333-4444-555555555555
portal:
  enabled: true
  serviceAccount:
    create: true
    name: tau-portal
```

Install in `tau-system` (or federate to the actual release namespace). The
identity must already exist, have ADX database Viewer permissions only, and be
federated to `system:serviceaccount:tau-system:tau-portal` for this cluster's OIDC
issuer and audience `api://AzureADTokenExchange`. The cluster must support Azure
Workload Identity. Never reuse adx-mon's admin/ingestion identity. Helm stores the
nonsecret connection and configures the pod/ServiceAccount, but creates no Azure
resources, federation, role assignments, tables, or data.

With `portal.source=kusto`, nonempty `portal.kusto.endpoint` and `.database`
override shared values per field; an explicit ServiceAccount client-ID annotation
overrides the shared identity. Empty explicit client-ID annotations and partial
shared connections fail rendering. Inheriting the identity requires
`portal.serviceAccount.create=true`; for an existing ServiceAccount, explicitly
set its name and client-ID annotation to match the externally managed object.
The chart derives `azure.workload.identity/use: "true"` on the pod.
`portal.kusto.queryCommand` remains an optional adapter override, and
`portal.kusto.costDatabase` remains unconstrained (Viewer access there is needed
for Cost). Empty shared values preserve existing degraded behavior; local/auto
sources do not inherit them. Workspace scope, ClusterIP exposure, and disabled
workspace-directory defaults are unchanged.

Portal canonical v2 experiment, run, and series reads require the stable typed
ADX Functions. Deploy `TauExpMetricEventRows()`,
`TauExpWindowMetricEventRows()`, `TauExpSeriesCatalogRows()`, and
`TauExpRunCatalogRows()` before routing Portal traffic. Function or ADX failures surface to clients; the chart has no legacy,
dual, shadow-read, or read-source switch.

The standalone `taugrid-metrics-collector` is not deployed by this chart. It is
the fixed `collector-v1` sidecar rendered into eligible `tau run` workloads,
with required `adx-required` delivery through the `adx-queued-v1` sink. Release
owners provide its immutable image digest and the workspace ADX ingestion
endpoint, database, and Workload Identity client ID to the Tau CLI/run config.
Do not add a chart-side collector selector, fallback image, or delivery-mode
switch.

### Explicit Portal-only configuration

```bash
helm upgrade --install taugrid-core ./taugrid-core \
  --kube-context my-cluster \
  --set portal.enabled=true \
  --set portal.serviceAccount.create=true \
  --set portal.serviceAccount.name=tau-portal \
  --set portal.rbac.create=true \
  --set portal.kusto.queryCommand=/usr/local/bin/query-kusto \
  --set portal.kusto.endpoint=<adx-endpoint> \
  --set portal.kusto.database=Metrics \
  --set portal.kusto.costDatabase=CostTracking
```

For a direct standalone `taugrid-core` installation, Portal is disabled by default and, when enabled, runs in the Helm release namespace behind a ClusterIP-only `svc/tau-portal`. The TauGrid umbrella distribution additionally enables Portal with a dedicated ServiceAccount and read-only RBAC. Portal has no application-level login, so the chart rejects `LoadBalancer` and requires a platform-owned authenticated HTTPS proxy for researcher browser access. Each board degrades independently, so a partial install still serves the rest:

- **Experiments / Cluster Health / Cost** read ADX/Kusto through the shared
  configuration. Set `portal.kusto.endpoint` for the native
  `DefaultAzureCredential` path, or set `portal.kusto.queryCommand` only when a
  platform intentionally supplies an adapter executable. Without either a
  reachable endpoint or adapter, Kusto-backed board APIs return 503 while the
  Kubernetes-backed boards continue to serve. Cluster Health reads
  `portal.kusto.database`; Cost reads allocation-based GPU-hours and estimated
  charges by TauWorkspace from `portal.kusto.costDatabase` (default
  `CostTracking`).
- **Jobs / Queue, Ray, and Cluster Nodes** read the Kubernetes API directly with
  the pod's ServiceAccount. The computed Jobs board is disabled by default; use
  `portal.jobs.scopeMode=workspace` with an authenticated workspace directory,
  or `operator` with explicit `{team, namespace, localQueue}` entries. Set
  `portal.rbac.create=true` (which requires
  `portal.serviceAccount.create=true`) to create a ClusterRole granting read
  access to core `services` (Ray dashboard discovery), `pods`, `events`, and
  RayClusters (Job detail ownership), core `nodes` (Cluster Nodes hardware
  inventory), aggregated `metrics.k8s.io` Node metrics (current Fleet CPU and
  memory utilization), and Kueue `localqueues`/`clusterqueues`/`workloads`
  (queue depth).
  Without the RBAC, those boards return 502 with the API server's forbidden
  error and the rest of the portal still serves; 503 is reserved for a portal
  that could not build a Kubernetes client at all.
- **GPU visibility** has two deliberately different authorization surfaces.
  `/api/portal/workspace-gpu-workloads` remains fail-closed: the server must
  resolve an authorized workspace namespace and LocalQueue before listing
  Tau-managed GPU workloads. `/api/portal/gpu-consumers` is cluster-wide and is
  disabled by default for compatibility with Portal images that predate the
  endpoint. Set `portal.gpuConsumers.enabled=true` only when the configured
  Portal image supports `--gpu-consumers-enabled`; the chart also requires
  `portal.access.mode=authenticated-proxy`.
  Every user admitted by that trusted proxy can see the same metadata-only
  inventory, including unmanaged owners. It remains disabled in
  `cluster-internal` mode. The Portal API does not perform a second user
  authentication check because the built-in Entra proxy intentionally forwards
  no identity headers. The underlying ClusterIP Service is therefore part of
  the trusted in-cluster deployment boundary and must not be exposed directly
  to untrusted tenants or external clients. The Portal ServiceAccount needs read-only list access
  to Pods, Jobs, ReplicaSets, Deployments, StatefulSets, DaemonSets, RayJobs,
  RayServices, RayClusters, and Kueue Workloads. The endpoint does not expose
  container images, commands, environment, arbitrary labels or annotations,
  logs, events, or Secrets. Canonical owner names are exposed; for a standalone
  Pod, the Pod is the canonical owner and its name is included.

`portal.jobs.scopeMode` is omitted from the rendered command by default, and
Portal binaries default the board to `disabled`, so the board stays off until an
operator sets a mode. Operator activation also requires ready TauCluster workload profiles whose
ClusterQueue binding matches each live LocalQueue; mismatches fail unavailable
instead of showing zero quota.

With `portal.workspaceDirectory.enabled=false` (the default), `portal.workspace`
(default `taugrid-default`) scopes the native experiment workspace. The legacy Ray/Runs
boards read cluster-wide unless `portal.workloadNamespace` is set; the
deprecated `portal.jobs.namespace` remains an explicit compatibility fallback.
It does not authorize the Jobs board. Viewer-authorized Jobs access requires
`portal.jobs.scopeMode=workspace`, team-qualified workspace records, and a
trusted authentication proxy supplying the configured identity headers.
Trusted test-cluster operator deployments can instead use `operator` mode with
explicit scopes. The chart mounts only metadata; it never mounts remote
kubeconfigs. Grant the portal's workload identity the ADX database viewer role
on both the metrics and cost-tracking databases.
For Azure Workload Identity, set
`portal.serviceAccount.annotations.azure.workload.identity/client-id`; the
chart derives the required Pod label from that annotation.

The experiment UI is native React within Portal, not an iframe. A workspace
record can set `experimentsBackend.url` to a trusted separate Stellar API origin
or base path. Use `portal.extraVolumes` and `portal.extraVolumeMounts` to mount an
optional `experimentsBackend.bearerTokenFile` from a Secret; the workspace
ConfigMap contains only its path. The browser never receives the backend
authority or credential. See [trusted backend configuration](../../portal/README.md#separately-deployed-stellar-backends)
for source, authentication, network, and report-document constraints.

### Researcher browser access

By default this chart installs no browser exposure. Platforms can either opt
into the [chart-managed Entra proxy](#opt-in-entra-authentication) below or
maintain their own authenticated proxy. Controllers, DNS, identity, issuer
policy and network isolation remain platform-owned in both cases.
A supported externally managed researcher endpoint has all of these properties:

1. A stable HTTPS URL and trusted certificate.
2. Entra-aware authentication before any Portal route is served.
3. Private or otherwise reviewed network reachability, with no direct path that
   bypasses the proxy and reaches the ClusterIP backend.
4. Identity headers stripped from browser requests and replaced with claims
   produced by the trusted proxy. This is mandatory when
   `portal.workspaceDirectory` consumes `X-MS-CLIENT-PRINCIPAL-*`.
5. The overlay records `portal.access.mode=authenticated-proxy` and the exact
   browser URL in `portal.access.externalURL`.

The access values declare the deployment contract and fail unsafe chart
configurations; alone they do not provision or probe an external proxy.

Until that platform path exists, keep
`portal.access.mode=cluster-internal` and leave `externalURL` empty. In that
state there is intentionally no supported researcher browser signoff.
`kubectl port-forward` is an operator diagnostic only and must not be used as
researcher acceptance evidence. Historical IP addresses are not an endpoint
contract.

### Opt-in Entra authentication

`portal.entraAuth.enabled` defaults to `false`. When enabled, the chart adds a
dedicated workload-identity oauth2-proxy, Certificate, Gateway, and HTTPRoute in
the release namespace. Every public path terminates at oauth2-proxy; its only
upstream is the existing Portal ClusterIP Service. Ray views served through
Portal remain behind the same login.

This mode provides **shared viewer authentication**, not per-user data
authorization. Every admitted viewer receives the read scope of Portal's
existing Kubernetes and ADX identities. The chart rejects workspace-directory
authentication because it cannot provide the required trusted identity-header
mapping.

Minimum configuration:

| Field | Requirement |
|---|---|
| `portal.access.mode` | `authenticated-proxy` |
| `portal.access.externalURL` | HTTPS origin with no port, query, or path |
| `portal.gpuConsumers.enabled` | `true` only with a Portal image that supports `--gpu-consumers-enabled` |
| `portal.entraAuth.tenantID`, `.clientID` | Single-tenant Entra Web app UUIDs |
| `portal.entraAuth.cookieSecret` | Existing release-namespace Secret with a random 32-byte key |
| `portal.entraAuth.gatewayClassName`, `.issuerRef` | Existing Gateway controller and cert-manager issuer |
| `portal.entraAuth.image` | Approved callback-log-safe image pinned by `sha256:` digest; tags are rejected |

The generated callback is
`<portal.access.externalURL>/oauth2/callback`. The Entra federated credential
subject is
`system:serviceaccount:<release-namespace>:<portal.resourceName>-oauth2-proxy`
with audience `api://AzureADTokenExchange`. The proxy requests only `openid`
and uses the mandatory `sub` claim for its session identity; it does not require
optional `email` or `profile` claims.

Security invariants:

- Portal remains ClusterIP-only with no direct public or Ray Service route.
- Client and cookie secrets are never accepted inline in Helm values.
- Cookies are host-only, Secure, HttpOnly, SameSite=Lax, and contain no OAuth
  access, refresh, or ID tokens.
- Request logging is disabled. The image must include the callback-log privacy
  fix; stock oauth2-proxy v7.15.2 can log callback queries, cookies, and
  authorization headers on missing-CSRF failures.
- ClusterIP is not network isolation. Operators must restrict in-cluster access
  to both Portal and oauth2-proxy and restrict who can attach Gateway routes.

For prerequisites, Entra configuration, complete values, acceptance checks, and
rollback, use the
[setup guide](../../site/content/en/docs/platform-admin-guide/setup-guides/enable-portal.md#opt-into-chart-managed-entra-browser-login)
and [umbrella example](../../examples/portal-entra-auth/values.yaml). Merge the
example into the release's complete canonical values file and retain those
values on every `tau cluster install` upgrade.

### Browser signoff

Browser signoff uses only the declared URL:

```text
https://<platform-owned-host>/portal
```

The researcher must be challenged for identity (or use an existing authenticated
browser session), reach the expected workspace and namespace-scoped data, and
open proxied boards without a kubeconfig, raw `kubectl`, or port-forward.

The embedded **Ray** board is a transport proxy to the actual Ray dashboard.
Portal access does not install Prometheus or Grafana and does not make Ray's
optional metrics panels available. Missing Prometheus/Grafana integration is a
separate Ray observability deployment prerequisite; track and validate it
separately when those panels are part of acceptance.

### Verify (portal, platform operator)

```bash
kubectl --context my-cluster -n <release-namespace> rollout status deployment/tau-portal
kubectl --context my-cluster -n <release-namespace> get svc tau-portal
```
