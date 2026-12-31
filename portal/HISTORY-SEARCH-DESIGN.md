# Portal historical search and bounded discovery

## Purpose and scope

[Azure/taugrid#297](https://github.com/Azure/taugrid/pull/297) adds historical
time ranges to Portal experiment and workload history, and improves the
validation and presentation of those reads. The goal is to help users inspect
previous workload activity and metrics, not to turn Portal into a general
large-scale analytics or bulk export system. ADX remains an analytics
projection; the local store remains authoritative for run packets and
recovery state.

This document records the PR's goals and the follow-up bounded-search choices.
The numerical limits are initial product choices to validate with realistic
workloads, not measured capacity guarantees.

## Delivery assessment

The PR and its intended follow-up fixes deliver the core goal: users can
inspect a selected historical interval, continue through workload history,
and discover experiments within explicit product limits. This is bounded
discovery, not a guarantee of complete bulk retrieval, a consistent snapshot,
or a fixed query cost. The limitations and possible improvements below do
not by themselves expand the current PR's scope.

## Features, motivation, and benefits

| Area | Behavior and purpose | Benefit |
| --- | --- | --- |
| Historical ranges | Relative windows or absolute half-open intervals are validated and propagated through supported reads. Experiments default to seven days; a selected history window is at most 30 days wide. | Users can inspect a specific past incident without confusing old samples with current ones. A historical interval may itself be older than 30 days. |
| Experiment discovery | A run's activity determines range membership; displayed metrics and ordinary metric filters use eligible observations in the window. An experiment generally matches through its eligible child runs. In the local store, an experiment with no runs can also match by its creation time when no child filters apply. | Searches reflect what actually happened in the selected interval rather than only when an experiment was created or imported. |
| Lifecycle and success | Available retained terminal and success evidence is used for eligible runs, even outside the selected window; it does not make an otherwise ineligible run appear. | A historical run can retain its correct terminal classification without leaking out-of-window metrics into displayed values or filters. |
| Workload history | Runs and RayJob history expose continuation cursors, and their relative ranges stay anchored across pages. Live workloads are included on the first Runs page. | Older durable records remain reachable without silently treating an initial limit as the end of history. |
| RayJob details | Entering details from the list reads the retained timeline by default, subject to the existing result limit; an explicitly selected detail range remains effective. Returning to the list preserves its context. | A list's time filter alone does not remove older events from the detail timeline. |
| Coverage and errors | Missing window functions fail clearly; incomplete observations and ambiguous identities are reported instead of silently presented as complete. User-controlled KQL literals use the shared encoder. | Users can distinguish missing evidence from a negative result, and query input is encoded consistently. |
| Cost history | The Cost board defaults to seven days and supports historical windows up to 30 days. Explicit start and end times must align to whole UTC hours; availability and sample coverage are reported. | Users can inspect estimated costs and GPU usage for a past interval without treating missing samples as complete data. |
| Live boards | Live-only boards communicate their live scope; the historical range does not imply that Kueue or other live views provide historical replay. | The UI does not promise historical data where the source only offers a current view. |
| Local search | Candidate scans are budgeted and resumable, and summaries are read in batches. Missing measurement indexes remain visible. | Selective searches can make progress without hiding incomplete data; expensive index setup is still possible. |

Workload history cursors bind the effective history scope, range, and page
boundary and are authenticated separately from Stellar cursors. Both use
`TAUGRID_STELLAR_CURSOR_SIGNING_KEY`; replicas must share a secret of at least
32 bytes to continue across processes. Without it, process-generated keys
invalidate cursors across restarts or replicas. Older unsigned workload
cursors must be restarted after upgrade.

## Deployment prerequisites

Durable Runs and RayJob history requires lifecycle data in the configured
history table, typically supplied by a lifecycle recorder, and Portal's
`--run-history-enabled` setting. Ray list requests also require Kubernetes
access and a successful service listing, even when durable history is available.

Typed ADX window searches require the opt-in
`TauExpWindowMetricEventRows` function in addition to the event and catalog
functions. Follow the [ADX setup guide](../site/content/en/docs/platform-admin-guide/setup-guides/prepare-adx-kusto.md)
for the complete chart values and readiness checks.

Existing local stores may need measurement-index backfill. The [Portal guide](README.md)
describes `taugrid-portal experiment index-measurements`, continuation batches,
retries, and coverage warnings.

## Experiment search boundary

The v2 experiment list defaults to 50 entries per page and allows at most
1,000 returned experiments in one cursor chain. If further matches are known
or unevaluated candidates remain, the final page sets `metadata.termination_reason` to
`result_limit`, marks the response partial, and omits `next_cursor`. Users
can start another search with a narrower range or project. The cap applies to
experiment discovery, not to exact run details, Runs history, or Ray history.
An old experiment cursor must be restarted after this contract change.

Live ADX discovery evaluates at most 2,000 catalog experiments per request.
For time-ranged live ADX searches, a budget-limited page returns its verified
matches and a cursor at the last scanned catalog key, using
`continuation_reason=scan_budget`. This can be an empty page. Local
candidate-budget continuations use the same reason. Neither path advances
past a matching item that was not returned. For live ADX searches without a
time range, the previous `termination_reason=scan_budget` behavior remains.
These are different from ordinary `page` continuation, incomplete measurement
coverage, and timeouts.

The limits do not change source retention, eliminate older terminal evidence,
or promise that every search reaches 1,000 results. A fixed request deadline
also applies; when reached, the API reports a timeout rather than claiming
that a partially verified page is complete. Relative window boundaries are
fixed for the cursor chain, but data may change between pages: this is not a
snapshot.

## ADX alternatives and trade-offs

The raw experiment directory is ordered by its latest catalog activity, which
can differ from the latest activity of runs verified to belong to the window.
Using a verified-activity cursor as a raw directory cursor can therefore skip
experiments. Ranged live ADX results now use the directory's
`(experiment_cursor_at, project, experiment_id)` key and carry that key in
the signed cursor, while continuing to display verified run activity
separately. Application-side verification can resume at the directory
position rather than restarting at the first candidate. This intentionally
changes the visible order when directory activity differs from verified
activity; local and non-ranged searches retain their existing ordering.
Run identity, window membership, filters, coverage, and retained evidence
remain independent of the order key. Existing experiment cursors must be
restarted. The directory query aggregates before applying the cursor, so
direct continuation does not imply that ADX itself avoids repeated scans.
The existing result cap and candidate budget remain in place.

Earlier isolated ADX tests with synthetic data found that metadata and
membership variants still performed substantial repeated work: a tested
metadata variant scanned approximately 240,046 and 480,046 rows per query for
20,000 and 40,000 experiments respectively. A faster restricted variant did
not implement all identity, coverage, and filtering semantics. These are
fixture-specific observations, not production capacity or latency guarantees.
An adversarial local simulation of a client-held frontier required retaining
19,950 identities after checking 20,000 candidates; it does not prove that
every dataset has this cost.

`materialize()` is scoped to one query; ordinary query result caching does not
reliably reuse different cursor queries. ADX database cursors cannot reliably
act as a change detector for all newly ingested data. Partitioning and query
hints may improve specific workloads, but do not by themselves establish
correct global ordering after window verification.

No shared query snapshot, new service, or new materialized data model is added.
ADX stored query results are a possible later option if measured usage warrants
their cost. They introduce shared state and snapshot semantics, and require a
design for authorization changes, expiration, storage, cleanup, concurrency,
and failures; the creation command also cannot be canceled. They are not a
drop-in cache for the present live-data contract.

## Limits and validation

- The 2,000-candidate limit is per request, not an ADX row, CPU, memory, or
  I/O limit. One catalog query can still scan more data, and one experiment
  can contain many runs. Offline metric-file reads do not use the live ADX
  candidate budget.
- Ranged requests may reverify candidates fetched beyond the last returned
  match, and each directory query may repeat source aggregation. A sparse
  filter can reach the budget with no matches; its cursor is continuation,
  not proof that no result exists. Non-ranged searches retain their previous
  ordering and budget behavior.
- Local index initialization, SQLite planning, and a single experiment with
  many runs are not bounded by the local candidate budget.
- Exact retained success evidence can require additional ADX work. Older
  evidence is bounded by the configured source retention, not by an implicit
  30-day lifecycle cutoff.
- Ranged Runs and Ray history queries first deduplicate retained lifecycle
  observations in scope, then determine which identities have observations
  in the window. A 30-day selection does not bound that retained-data work
  to 30 days.
- A RayJob detail timeline returns the most recent events up to the configured
  history limit, which defaults to 200 and is capped at 1,000. It has no
  continuation or truncation indicator, so older events can be omitted even
  without a detail time range.
- Ray history list scope currently does not include the configured local
  queue, while the detail scope does. Records from another queue in the same
  workspace, cluster, and namespace can therefore appear in the list and not
  in details. Deployments relying on queue-level isolation should assess this
  mismatch; the intended queue authorization contract needs a separate
  decision.
- Coverage warnings and partial results must remain visible. An experiment
  search deadline or dependency failure is an error, not proof of an empty
  history. Runs and Ray first pages can instead return live data with a
  history-unavailable state when durable history fails; continuation requests
  fail rather than silently restarting.
- For discovery without a project filter or configured allowed-project list,
  `MaxDiscoverySince` limits the width of an explicit start/end interval or,
  for `since`, the lookback from now. It does not impose an absolute age
  limit on an explicitly dated interval. This check is skipped when either
  project restriction is present. Changing that behavior is outside this PR.

Validate against fixed synthetic datasets with at least 20,000 and 40,000
experiments, plus a single experiment with many runs. Include seven- and
30-day windows, sparse filters, equal sort keys, coverage gaps, terminal
evidence outside the window, and activity revisions. Compare every returned
page with a reference result and check that all stop reasons are explicit.
Measure first and subsequent page latency, ADX scanned rows and CPU, source
calls, candidate counts, and timeout rate. Measure cumulative work for a
complete permitted cursor chain as well as individual requests. Evaluate
warm and cold conditions and multiple repetitions.

P95 of five seconds for the first and commonly used pages is a proposed
validation target, not an established service-level objective. Tune the
result and scan budgets only after measurement, and record the workload,
environment, failures, and trade-offs. Earlier passing isolated ADX probes
do not establish this end-to-end target.

### Earlier bounded-path ADX measurements

The earlier, verified-activity bounded Go catalog path was exercised against an isolated synthetic ADX
database, not production data. Each of 40,000 experiments had two runs and
two metric samples per run; the fixture's activity was concentrated in one
day. The test read 20 pages of 50 and compared all 1,000 experiment IDs and
their order against an independent query for that fixture.

| Measurement | Result and qualification |
| --- | --- |
| 20 pages, 40,000 experiments | All 1,000 IDs matched. First page was 3.74 seconds; the sample P95 was 6.09 seconds over 20 page requests. The run issued 87 ADX queries and reported approximately 47.36 million total scanned rows. |
| Seven- and 30-day first pages | 3.26 and 3.36 seconds respectively, on the same one-day synthetic activity distribution. These are single measurements, not representative long-window P95s. |
| Sparse unmatched filter | The 2,000-candidate budget returned an explicit incomplete result in 15.97 seconds. The earlier 5,000-candidate trial reached the 30-second request deadline instead. |
| One experiment with 1,500 runs | Its reported run count matched the fixture; the single request took 6.06 seconds. This does not bound the cost of larger experiments. |

This 40,000-experiment sample **did not meet** the proposed five-second P95
target. The budget limits application-level verification, not repeated ADX
scans; the scan count above demonstrates that cost remains significant.
These tests exercised the Go catalog path and synthetic fixture, not a
production workload or a full browser-to-ADX benchmark. Broader distributions,
single-experiment run counts, concurrency, and cold-cache behavior still need
validation before treating these numbers as a service objective.

### Directory-order validation

A separate Go prototype retained window verification and resumed by the
directory key before the production implementation. An isolated ADX
counterexample returned experiments A, B by directory activity while the
previous verified-activity ordering returned B, A. This is a real contract
difference, not just a cursor encoding change.

On the 20,000-experiment synthetic fixture, 20 pages of 50 matched an
independent directory-order reference. The first page took 2.16 seconds and
the sample P95 was 2.66 seconds; 60 ADX queries reported approximately
19.28 million scanned rows. With 40,000 experiments, all 1,000 IDs again
matched; the first page took 4.21 seconds, the 20-page sample P95 was 3.63
seconds, and 60 ADX queries reported approximately 39.20 million scanned
rows and 35.42 seconds of aggregate query CPU. Two consecutive empty pages
also advanced safely under a 128-candidate scan budget. A separate selective
search reached its expected match after two empty pages with a 64-candidate
budget. These were isolated Go-path measurements, not browser-to-ADX
measurements or a production latency guarantee. A 64-candidate fetch batch
verified 1,280 candidates for 1,000 returned experiments; batch overfetch can
still repeat some verification across pages.

The implemented Portal HTTP handler was also tested against the isolated
20,000-experiment fixture: 20 pages matched all 1,000 IDs in an independent
directory-order reference, including a separate ordering counterexample.
Two runs measured 2.44 and 2.30 seconds for the first page, and 2.77 and
3.13 seconds for their respective 20-page sample P95s. Each used 60 ADX
queries and scanned approximately 19.28 million rows; aggregate query CPU
was 17.50 and 22.42 seconds respectively. This uses the HTTP handler in
process, not a browser or networked Portal deployment. It is not a production
SLO or a representative concurrency measurement.

These synthetic measurements do not establish production performance or prove
every filter, identity, missing-observation, and concurrent-write case. The
implemented order differs from local and previous ADX verified-activity
ordering. It does not remove the existing safety limits or stop ADX from
rescanning its source.

## Possible future improvements

1. Reduce repeated ADX work while preserving complete identity, window,
   filter, coverage, and final ordering semantics. Benchmark alternatives
   against the same oracle and cumulative-work measurements.
2. Provide efficient exact experiment-ID lookup and better range/project
   guidance for users who encounter a budget, without weakening workspace
   authorization.
3. If real usage justifies it, evaluate an explicitly approved shared query
   snapshot, including lifecycle, per-request authorization, quotas, expiry,
   cleanup, and a documented change to consistency semantics.
4. Address local index initialization and unusually large per-experiment run
   sets independently of the candidate-page budget.
5. Define and consistently enforce the intended Ray local-queue scope in
   history list, cursor, and detail reads; add regression tests for the
   selected contract.
6. Expose Ray timeline truncation or provide detail pagination if users need
   timelines beyond the existing result limit.
7. Record benchmark source revisions, fixture generation, commands, and raw
   results, then measure the combined changes under representative workloads.
   Verify Kusto and Go history ordering consistently for supported identity
   strings; the existing mixed-case reader test assumes the source order.
