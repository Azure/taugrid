# taugrid-portal

`taugrid-portal` is the Tau experiment and observability web surface. It was
split out of the `tau` CLI so that submitting a workload no longer links an
embedded web frontend, a SQLite-backed experiment store, and a Kusto query
stack into the same binary a researcher runs from a laptop.

The verb surface is unchanged. Everything that was `taugrid-portal experiment ...` or
`taugrid-portal portal ...` is now `taugrid-portal experiment ...` and
`taugrid-portal portal ...`, with the same flags, output, and behaviour. The
hidden `exp` alias is preserved.

## Commands

| Command | Responsibility |
| --- | --- |
| `taugrid-portal experiment` | Track, import, query, compare, and visualize experiment state through expstore and Stellar. |
| `taugrid-portal portal` | Serve the read-only cross-system observability portal. |
| `taugrid-portal version` | Print build and version information. |

## Layout

| Path | Contents |
| --- | --- |
| `frontend` | React/TypeScript portal, client-side routing, and workspace-scoped server-state queries. |
| `internal/expstore` | The local-first experiment store: run packets, metrics, artifacts, search index. |
| `internal/expcockpit` | Stellar: snapshot construction and the embedded HTML/CSS/JS frontend. |
| `internal/expapi` | The HTTP server behind `experiment serve` and the mounted Stellar experience. |
| `internal/expimport` | TensorBoard, Weights & Biases, and JSONL metric importers. |
| `internal/expcapture` | Maps a `core/status` run profile into experiment store records. |
| `internal/autocapture` | Reconciles Kubernetes Job and RayJob state into experiment runs. |
| `internal/portalapi`, `internal/portal/*` | The portal HTTP surface and its per-board data sources. |
| `internal/artifactoffload`, `internal/blobstore`, `internal/jsonlutil` | Durable artifact upload and the JSONL plumbing that feeds it. |

Shared contracts — run status, queues, topology, run config, experiment
identity, workload labels — live in
[`../core`](../core) and are imported by both this binary and the tau
CLI.

## Stable boundaries

- Local expstore remains authoritative for run packets, artifacts, checkpoints,
  and recovery state. ADX/Kusto is a downstream analytics projection only, not
  the source of truth, and telemetry is not the only copy of non-scalar run
  state.
- The portal and Stellar are read-only. They never mutate cluster state.
- Secret values belong in Kubernetes Secret or Key Vault references, never in
  checked-in configs, ConfigMaps, annotations, logs, metrics, or screenshots.

## Online metrics history

The legacy `taugrid-portal experiment offload metrics` command remains only as
an offline/recovery compatibility tool. New workload sidecars use the
standalone `taugrid-metrics-collector`. The recovery command tails complete
JSONL rows. Empty iterations and valid rows containing only
metadata or non-scalar values do not stop the watcher. Their consumed bytes
are checkpointed so later scalar rows can be imported and exported without
replaying earlier history after a restart.

Online rows still require numeric `_step` and `_timestamp` fields. Malformed
JSONL and non-finite numeric metrics are fatal; the failing chunk is not
checkpointed, but successfully handled earlier chunks retain their offsets.
Standalone `experiment import jsonl` also rejects malformed
rows and non-finite numeric metrics, and still reports an error when a valid
history contains no scalar metrics.

The completion sentinel drains the final row even without a newline and
publishes terminal status. Without that sentinel, shutdown leaves an
unterminated row unread so a partial write is not mistaken for complete data.
Status retries use the same store identity and the sentinel's `completed_at`
timestamp (or its modification time when omitted), avoiding duplicate terminal
markers when no new scalars arrive.

## Build

Frontend development and Make-based builds require Node.js 22.20 or newer and npm in
addition to Go. Dependencies are locked in `frontend/package-lock.json`.
The frontend pins the public npm registry in `frontend/.npmrc`. Keep locked
package URLs on `https://registry.npmjs.org/` so contributors and dependency
automation do not need access to a package mirror. `npm run test:registry` checks
this contract and runs automatically before frontend builds.

```bash
cd portal
make build              # builds the frontend and ./bin/taugrid-portal
make test               # Go tests
make lint               # frontend type checking and Go linting
make frontend-dev       # Vite development server
make frontend-build     # regenerate the embedded production assets
```

For development, run `taugrid-portal portal serve` with your usual workspace
and data-source flags on `127.0.0.1:8080`, then open the URL printed by
`make frontend-dev` under `/portal/`. Vite proxies `/api` and `/stellar` to that
backend; it does not bypass workspace authentication or supply mock data.

`portal serve` handles SIGTERM and SIGINT by closing its listener and allowing
active HTTP requests up to five seconds to drain. If draining times out, it
closes remaining HTTP connections and reports a nonzero exit. This signal
handling is scoped to `portal serve`; metrics offload keeps its separate
termination handler so its final metrics/status flush is not cancelled.

React source lives in `frontend/`; generated, content-hashed assets live in
`internal/portalapi/assets/` and are embedded in the Go binary. Include regenerated
assets with frontend changes. This keeps direct `go build ./...` and
`go test ./...` usable without Node; those commands use the checked-in frontend
and do not rebuild it. CI rebuilds the frontend and rejects stale assets.

The container image is built from [`../images/taugrid-portal`](../images/taugrid-portal).
Its Node build stage regenerates the frontend before Go compilation; the final
distroless image still runs only the Go binary.

## Frontend boundaries

React owns the portal shell and boards under `/portal/`. React Router owns
navigation; TanStack Query owns remote data and workspace-scoped caches.
Transient controls remain component state rather than a second global store.
Workspace selection is URL state, not authorization: the Go backend and trusted
identity proxy remain responsible for access checks. Unavailable or remote
workspaces must not silently fall back to local data.

The **Experiments** tab opens the native React workspace at `/portal/experiments`
directly, without an intermediate Overview page or a second navigation sidebar.
It has one fixed data-driven flow: experiment search, cursor-paginated runs,
exact run detail, metric catalog, and one bounded chart series. Workspace,
project, experiment, run, metric, cursor, and step-range selections are
deep-linkable and are included in query cache identity so authorized data cannot
leak across workspace switches.

The native UI uses only the narrow canonical reads:

| Read | Route |
|---|---|
| Experiment search | `GET /api/v2/stellar/experiments/search` |
| Runs for one experiment | `GET /api/v2/stellar/experiments/{experiment_id}/runs` |
| Exact run detail | `GET /api/v2/stellar/runs/{run_id}` |
| Exact run metric catalog | `GET /api/v2/stellar/runs/{run_id}/metrics` |
| Exact bounded series | `GET /api/v2/stellar/runs/{run_id}/series?target=...&metric=...` |

List reads use bounded limits and opaque query-bound cursors. Responses carry
freshness, provenance, availability, partial-result warnings, and typed errors.
Use `window` for a relative duration or `start` and `end` for an absolute
half-open RFC3339 interval, up to 30 days. Keep the same range when following
`next_cursor`; relative windows are anchored to the first page until a new
search starts. Exact run and metric reads are independent of the list range
and of the Kusto discovery lookback: they resolve one run within the
authorized workspace and project. A `group` query parameter selects one exact
run group in the detail, metric catalog, and series routes; `group=` explicitly
selects the ungrouped run. With `group`, a supplied `target` must be the
experiment ID. Without `group`, a unique legacy link still works and an
ambiguous run returns HTTP 409. A group that does not match returns HTTP 404.
For local filtered searches and time-ranged live ADX experiment searches,
`metadata.continuation_reason` distinguishes ordinary pagination (`page`) from
a candidate scan budget (`scan_budget`).
A budget-limited page can be empty or shorter than the requested limit while
still carrying `next_cursor`; clients must follow the cursor to continue the
search. This budget limits candidate evaluation, not index initialization,
SQLite query planning, or the number of runs within one experiment.
Experiment search returns at most 1,000 experiments per cursor chain. When
more results or unevaluated candidates may exist, `metadata.termination_reason` is
`result_limit` and the response has no continuation; narrow the time range or
project and start a new search. Live ADX experiment search evaluates at most
2,000 catalog experiments per request. With a time range, results are ordered
by the latest catalog activity of their candidate runs, while `latest_run_at`
still describes verified runs; the two timestamps can differ. The opaque
cursor resumes that catalog order, including after an empty budget-limited
page. Without a time range, a budget-limited live ADX search may instead
terminate with `termination_reason=scan_budget` and no continuation.
This candidate budget does not bound the work of an individual ADX query or
the number of runs in one experiment. The existing request deadline also
applies. Experiment cursors created before the catalog-order change are
rejected; restart the search to obtain a new cursor.
See [Historical search design](HISTORY-SEARCH-DESIGN.md) for the rationale,
trade-offs, validation requirements, and future options.
A range decides which runs and experiments appear and which metric values they
show. Lifecycle uses retained evidence for the selected run in its own group.
Raw Kusto rows may identify their workspace with the legacy `tau_workspace`
tag when `workspace_id` is blank. The same workspace in either format is
treated as one identity; an explicit workspace takes precedence over the tag.
Legacy `source=auto` run search prefers the local result only when the workspace,
project, effective experiment, group, and run ID all match.
A run with eligible in-range activity can match `lifecycle=succeeded` even
when its latest status marker is before the start or at or after the end.
In Stellar, retained series can also satisfy a configured success requirement
such as `tau.success.min_step`. These series do not affect displayed metrics
or satisfy explicit metric filters outside the list range.
An out-of-range marker does not by itself add a run to the results.
For raw Kusto runs, the chosen terminal marker supplies its result link; if
it has no artifact or checkpoint URI, an older marker's link is not reused.
Typed ADX date-window searches require the opt-in `TauExpWindowMetricEventRows`
function from the adx-mon chart. Window metrics read scoped original events;
retained success gates aggregate deduplicated retained events for selected
successful runs. The series catalog supplies coverage bounds. If catalog evidence
shows that original observations are missing from the selected window, the
Portal reports partial coverage and does not use that run's partial statistics
for exact filtering. If the same run identity is present in more than one
cluster in the authorized catalog, the date search omits the ambiguous run
and reports it as partial. Both v2 lists set `metadata.partial` for these
coverage gaps even when there is no `next_cursor`. Coverage is checked per
source store, so another store's samples cannot mask a known missing observation.
The legacy live ADX endpoints, including `source=auto` backed by a live remote,
reject exact window metric filters rather than falling back to a different source.
Unscoped Kusto experiment discovery also honors the configured discovery
limit. For a preset or an absolute range, the limit applies to the length
of the selected interval, not its age. Historical ADX searches return a
timeout instead of an incomplete last page if the request deadline is reached
before the page can be verified.

Local history uses recorded run activity and indexed measurement wall times, not
metric import time. For a run first registered by a JSONL import, the timestamp
is kept for compatibility but does not count as activity. Importing into an
existing run leaves its creation evidence unchanged; older registrations with
unknown provenance are not reclassified. An experiment matches through its
runs; its creation time counts only when it has no runs. Experiment child filters,
counts and pagination use only workspace-visible runs eligible for the selected
range. For an existing local store, run
`taugrid-portal experiment index-measurements --store /path/to/store`. Run another
batch with `--after-file` set to the reported `next_file` until no continuation
remains. Review any warnings, then retry without `--after-file` to recheck files
that could not be indexed. Historical searches flag incomplete coverage until
the local index is ready, and omit window statistics for runs with unindexed
files. The command builds the observation-time and value indexes and restores
missing retained summaries used for lifecycle classification. A file whose
physical row count differs from the registered count is skipped with a warning
by both index backfill and retained summary recovery. Neither changes the
original metrics. Opening an existing store also creates an ordered run-history
index when needed; creating it may delay the first open of a large store.

Runs and RayJob history responses include `historyNextCursor` when another
durable-history page is available. Pass it as `cursor` with the same workspace
and range to request that page. Runs cursors also bind the effective historical
namespace and queue. Relative windows stay fixed across pages.
Durable page membership follows the selected observation and full durable
identity; the Runs board groups its rows by status. Live workloads appear only
on the first Runs page. A continuation page can be empty when its durable
records match live workloads. The data is not a snapshot, so concurrent
changes can affect subsequent pages. If durable history is unavailable, a
continuation request fails instead of returning the live-only first page.

Runs, RayJob, and Stellar cursors use the same signing key with separate token
domains. Set `TAUGRID_STELLAR_CURSOR_SIGNING_KEY` to a secret of at least 32
bytes shared by all Portal replicas. If unset, each process generates a key,
so cursors cannot reliably cross replicas or survive a restart. Unsigned older
Runs and RayJob cursors are rejected; restart the history search after upgrading.

Opening a RayJob from the list, or bookmarking a detail URL without a time
range, reads the retained timeline for that resource UID, subject to the
existing result limit. The list range and page are restored when returning from
a detail opened via the list. Explicit timeline ranges still apply; for a detail
opened directly, its range is preserved when returning to the Ray list.

The Cost endpoint (`GET /api/portal/cost`) accepts a positive `window` of up
to 30 days or both `start` and `end` aligned to whole UTC hours. It returns
HTTP 400 for an invalid window instead of substituting the default; values
longer than 30 days are no longer accepted. Omitting the range still uses the
default seven-day window.

Canonical v2 reads are typed-only and fail closed. Experiment and run discovery
call `TauExpSeriesCatalogRows()` and `TauExpRunCatalogRows()`; bounded series
reads call `TauExpMetricEventRows()`. ADX and Function failures remain visible
to clients. Raw `ExperimentMetrics` queries are retained only for explicit
legacy CLI/report compatibility consumers and are not a Portal v2 fallback.

Existing `/api/stellar`, `/api/v1/stellar`, broad v2 snapshot/search routes,
`/stellar`, CLI HTML/TUI/JSON, and report/artifact consumers remain compatible.
Dashboard-shaped routes advertise deprecation and a canonical successor.
The native UI no longer consumes summary/metric/full snapshot modes, section
layout customization, manual summary/page reconciliation, backend actions, or
backend presentation colors. Removing those compatibility contracts and the
legacy HTML renderer is deferred until their CLI/TUI/report consumers migrate.

### Typed catalog deployment

Deploy the typed event table/mapping, typed catalog materialized views, and the
three stable Functions before enabling Portal traffic. Workload sidecars require
the standalone collector image, an approved Workload Identity client ID, and
ADX queued-ingestion permissions. Rollback restores the previous Portal and
collector images/charts; there is no legacy read-source switch.

New `tau run` submissions attach the credential-free `tau.azure.com/launch`
annotation (`core/experiment.Launch` v1). Run-profile capture persists it in the
existing run-scoped `tau.launch` tag; metrics offload carries the same tag to
local/Kusto records. The tag uses `base64url:`-encoded JSON to preserve the legacy
comma-separated tag transport; snapshots also expose an optional `launch`
object. Old stores/backends remain readable. No runconfig or Python SDK schema
change is required. This capture allowlists resolved resource metadata and omits
environment, arbitrary config values, workload arguments and credential URLs.
The stored Tau command is a normalized CLI launch reference, **not** exact
original shell argv or the workload command; unsafe legacy commands are withheld.
Existing saved configs supply available fields when launch metadata is absent.

The native React UI and agents consume the same canonical `/api/v2/stellar/*`
API on the same TauGrid Portal service. The standard backend runs in-process:
no second Stellar service or `experimentsBackend.url` is required. For the
cluster's Kusto-backed deployment, both UI and API need configured ADX query
access and identity permissions, plus recorded experiments; serving the Portal
does not itself provision ADX or create experiment data. Local expstore remains
an option for local development.

An explicitly trusted, separately deployed backend is an optional advanced
override behind the portal's workspace authorization gate. The browser stays
same-origin in either case; it does not make cross-origin authenticated requests.

An external `experimentsUrl` by itself is only legacy navigation metadata, not
permission to proxy that server or fall back to the local store. Configure an
explicit trusted backend connection to use that source in the native workspace.

### Inherit a cluster-level ADX query connection

For the TauGrid umbrella installation, put this nonsecret connection in the
cluster's `taugrid-values.yaml` and pass it with `tau cluster install --values
taugrid-values.yaml` (or Helm's `--values` on install/upgrade):

```yaml
global:
  adx:
    queryConnection:
      endpoint: https://my-cluster.eastus2.kusto.windows.net
      database: Metrics
      clientID: 11111111-2222-3333-4444-555555555555
```

Helm records it once in the release. The default Portal inherits the query
endpoint/database and configures its ServiceAccount annotation and Workload
Identity pod label automatically. The native React UI and JSON examples below
then use that same in-process ADX backend, with fixed workspace
`taugrid-default`; no separate Stellar service or `experimentsBackend` is needed.
Existing experiment data/tables and network reachability are still required.

The platform must **first** provision a separate ADX Viewer-only identity,
enable cluster Azure Workload Identity, and federate that identity to the
cluster OIDC issuer, audience `api://AzureADTokenExchange`, and subject
`system:serviceaccount:tau-system:tau-portal` (adjust for overridden namespace/SA).
Do not reuse adx-mon's ingestion/admin identity. Installation does not create
Azure resources, federation, permissions, or data and cannot verify ADX roles.
Cost queries remain on the separately configured `CostTracking` database by
default and require Viewer permission there if used.

Nonempty `taugrid-core.portal.kusto.endpoint`/`.database` and an explicit
`taugrid-core.portal.serviceAccount.annotations.azure.workload.identity/client-id`
override inherited fields. Set the whole shared triple or leave it empty;
partial connections or empty explicit client-ID annotations fail rendering.
An absent connection preserves degraded Kusto behavior; local/auto mode does
not inherit it. The Service remains ClusterIP-only, and workspace-directory
routing is not enabled. See the [chart contract](../charts/taugrid/README.md#cluster-level-adx-query-connection)
for existing-ServiceAccount handling and override details.

### Direct JSON access for agents

For an authorized operator accessing a single-workspace deployment, the default
Service is `tau-portal`, ClusterIP-only, on port 80 in the install namespace
(`tau-system` by default). Keep this running in one terminal:

```bash
kubectl -n tau-system port-forward svc/tau-portal 8080:80
```

Open `http://127.0.0.1:8080/portal/experiments` for the UI, or use GET requests
from another terminal without browser cookies:

```bash
BASE=http://127.0.0.1:8080
curl --fail --silent --show-error "$BASE/api/portal/workspaces"

# Use an authorized workspace ID from discovery and your recorded project.
WORKSPACE=taugrid-default
PROJECT=my-project
curl --fail --silent --show-error --get "$BASE/api/v2/stellar/capabilities" \
  --data-urlencode "workspace=$WORKSPACE"
curl --fail --silent --show-error --get "$BASE/api/v2/stellar/experiments" \
  --data-urlencode "workspace=$WORKSPACE" --data-urlencode "project=$PROJECT" \
  --data-urlencode "limit=200"

# Set the experiment ID returned above, then select a run_id from runs.
EXPERIMENT=my-experiment
curl --fail --silent --show-error --get "$BASE/api/v2/stellar/runs" \
  --data-urlencode "workspace=$WORKSPACE" --data-urlencode "project=$PROJECT" \
  --data-urlencode "target=$EXPERIMENT" --data-urlencode "limit=200"
RUN=my-run-id
curl --fail --silent --show-error --get "$BASE/api/v2/stellar/snapshot" \
  --data-urlencode "workspace=$WORKSPACE" --data-urlencode "project=$PROJECT" \
  --data-urlencode "target=$RUN" --data-urlencode "mode=full" \
  --data-urlencode "include_static=true"

# Choose a recorded metric name from the snapshot's metric_options.
METRIC=train/loss
curl --fail --silent --show-error --get "$BASE/api/v2/stellar/series" \
  --data-urlencode "workspace=$WORKSPACE" --data-urlencode "target=$RUN" \
  --data-urlencode "run_id=$RUN" --data-urlencode "metric=$METRIC" \
  --data-urlencode "max_points=2000"
```

Inspect the full snapshot's `runs` entry matching `run_id` for recorded `configs`
and optional `launch`; there are no separate `/config` or `/metrics` routes.
Snapshots can include comparison runs, so do not assume every entry is the target
or treat a target missing from a capped snapshot as proof of absent evidence.
Discovery/search results are bounded: check `truncated`, and inspect snapshot
and series `warnings` and chart sampling metadata before claiming complete
coverage. Search `limit` defaults to 200 and is capped at 1000. Series
`max_points` defaults to 8000 (range 1–12000); use `start_step` and `end_step`
to narrow the window. Server run/metric-row caps still apply.

Use GET for these routes. Portal also allows target-bound `/artifacts` and
`/artifact` reads; broader backend capability advertisements do not grant access
to routes outside Portal's read allowlist or enable writes.

Cookie-free does **not** mean built-in Bearer/JWT authentication. Single-workspace
Portal has no application-level authentication: protect it with network controls
and Kubernetes RBAC, including access to port-forward. Managed workspace access
requires a trusted gateway that validates identity and supplies the configured
identity headers; agents must authenticate through that gateway, not self-assert
headers or bypass it with a direct connection. Use its authorized URL instead of
the port-forward URL for managed access.

### Separately deployed Stellar backends (optional advanced override)

Add the following to the authorized workspace record in the metadata-only
workspace directory:

```json
"experimentsBackend": {
  "url": "https://stellar.example/research",
  "bearerTokenFile": "/var/run/secrets/stellar/token"
}
```

The URL is the backend origin and optional base path, **not** its `/stellar`
page. The example forwards API requests beneath
`https://stellar.example/research/api/v2/stellar/`. Managed experiment sources
must be Kusto-backed, and the destination must enforce the same fixed workspace
ID as the directory record.

The optional token file is an upstream service credential mounted from a Secret,
not an agent access token or a token value in the workspace JSON.
Configure the destination's authentication
gateway to validate that credential when service authentication is required.
The portal does not forward browser cookies, viewer identity headers, bearer
tokens, or forwarded headers. Backend authority and token-file paths are not
included in browser discovery responses.

Use HTTPS for remote connections. Explicit HTTP connections are accepted only
for loopback or Kubernetes `.svc` / `.svc.cluster.local` service names; restrict
those services to trusted callers with network policy. Requests remain
read-only, workspace/source parameters are pinned server-side, upstream
redirects are rejected, and requests have a 15-second deadline. Unavailable
backends surface an error rather than using local data.

Native media requires an artifact attached to the requested, authorized target.
The native UI does not expose reports. Existing document API routes remain
compatible, but multi-file report bundles are not served through the managed
portal; document-only viewing does not load their relative assets.
