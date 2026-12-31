// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expkusto

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/core/exptelemetry"
	"github.com/Azure/taugrid/core/internal/kql"
)

func TestKustoQueryLiteralsEscapeBackslashesAndQuotes(t *testing.T) {
	for _, value := range []string{`metric\') or true //`, `metric\`, `metric'name`, "指标\\'\t\nname"} {
		literal := kql.QuoteString(value)
		for _, test := range []struct {
			name  string
			build func() (string, error)
			want  string
		}{
			{"typed metrics", func() (string, error) {
				return BuildTypedMetricsQuery(MetricsQueryOptions{MetricNames: []string{value}})
			}, "metric_name in (" + literal + ")"},
			{"experiment catalog", func() (string, error) {
				return BuildExperimentCatalogQuery(CatalogQueryOptions{MetricNames: []string{value}})
			}, "metric_name in (" + literal + ")"},
			{"run catalog", func() (string, error) {
				return BuildRunCatalogQuery(CatalogQueryOptions{MetricNames: []string{value}})
			}, "metric_name in (" + literal + ")"},
			{"series catalog", func() (string, error) {
				return BuildSeriesCatalogQuery(CatalogQueryOptions{MetricNames: []string{value}})
			}, "metric_name in (" + literal + ")"},
			{"history scope", func() (string, error) {
				return BuildRunHistoryQuery(RunHistoryQueryOptions{WorkspaceID: value})
			}, "workspace_id == " + literal},
			{"timeline identity", func() (string, error) {
				return BuildRunHistoryTimelineQuery(RunHistoryQueryOptions{}, value)
			}, "resource_uid == " + literal},
		} {
			t.Run(test.name+"/"+strconv.Quote(value), func(t *testing.T) {
				query, err := test.build()
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(query, test.want) {
					t.Fatalf("query does not encode the supplied value as a Kusto literal:\n%s", query)
				}
			})
		}
	}
}

func TestKQLStringEscapesControlCharacters(t *testing.T) {
	if got, want := kqlString("metric\nname"), `@'metric' '\u000a' @'name'`; got != want {
		t.Fatalf("KQL string literal = %q, want %q", got, want)
	}
}

func TestBuildRangedExperimentSearchDoesNotClipRetainedStatus(t *testing.T) {
	start := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	for _, ingestion := range []string{"projection", "remote-write"} {
		t.Run(ingestion, func(t *testing.T) {
			query, err := BuildExperimentSearchQuery(MetricsQueryOptions{
				WorkspaceID: "workspace-a", Project: "project-a", Start: start, End: start.Add(time.Hour), Ingestion: ingestion,
			})
			if err != nil {
				t.Fatal(err)
			}
			membership, evidence, found := strings.Cut(query, "let page_runs =")
			if !found || !strings.Contains(membership, kqlDateTime(start)) || strings.Contains(evidence, kqlDateTime(start)) {
				t.Fatalf("only membership may be bounded by the range start:\n%s", query)
			}
			if !strings.Contains(evidence, kqlDateTime(start.Add(time.Hour))) {
				t.Fatalf("freshness evidence lost its post-range bound:\n%s", evidence)
			}
		})
	}
}

func TestExactMetricsQueryScopesExplicitEmptyGroupBeforeDownsampling(t *testing.T) {
	group := ""
	opts := MetricsQueryOptions{
		WorkspaceID: "workspace-a", Project: "project-a", Target: "experiment-b", ExactExperimentID: "experiment-a",
		RunIDs: []string{"shared"}, MetricNames: []string{"loss"}, ExactRun: true, ExactRunGroupID: &group,
	}
	for _, transport := range []struct {
		name  string
		build func(MetricsQueryOptions) (string, error)
	}{
		{"projection", BuildMetricsQuery},
		{"remote-write", func(opts MetricsQueryOptions) (string, error) {
			opts.Ingestion = "remote-write"
			return BuildMetricsQuery(opts)
		}},
		{"typed", BuildTypedMetricsQuery},
	} {
		t.Run(transport.name, func(t *testing.T) {
			query, err := transport.build(opts)
			if err != nil {
				t.Fatal(err)
			}
			scoped, _, _ := strings.Cut(query, ");\n")
			if !strings.Contains(scoped, "| where run_group_id == ''") ||
				!strings.Contains(scoped, "tostring(column_ifexists('question_id', '')), tostring(run_group_id)) == 'experiment-a'") ||
				strings.Contains(query, "experiment-b") || strings.Contains(query, "ago(") {
				t.Errorf("missing resolved group in exact query scope:\n%s", query)
			}
		})
	}
}

func TestBuildRunHistoryQuerySelectsInRangeMembershipBeforeLatestState(t *testing.T) {
	start := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	query, err := BuildRunHistoryQuery(RunHistoryQueryOptions{Start: start, End: end, Limit: 25})
	if err != nil {
		t.Fatal(err)
	}
	retained, afterRetained, ok := strings.Cut(query, ");\nlet eligible = retained\n")
	if !ok || strings.Contains(retained, "| where observed_at") {
		t.Fatalf("range must select identities without truncating retained lifecycle evidence:\n%s", query)
	}
	for _, want := range []string{
		"| where observed_at >= datetime(2026-09-16T10:00:00Z) and observed_at < datetime(2026-09-16T11:00:00Z)",
		"| distinct cluster, namespace, durable_identity;",
		"let scoped = materialize(\nretained\n| join kind=leftsemi eligible on cluster, namespace, durable_identity",
		"| summarize arg_max(terminal_rank, *) by cluster, namespace, durable_identity",
	} {
		if !strings.Contains(afterRetained, want) {
			t.Fatalf("range history query missing %q:\n%s", want, query)
		}
	}
}

func TestBuildRunHistoryQueryPaginatesAfterTerminalSelection(t *testing.T) {
	observed := time.Date(2026, 9, 18, 18, 10, 0, 123, time.UTC)
	query, err := BuildRunHistoryQuery(RunHistoryQueryOptions{
		After: &RunHistoryCursor{ObservedAt: observed, Cluster: `cluster\'a`, Namespace: "ns", DurableID: "id-1"},
		Limit: 51,
	})
	if err != nil {
		t.Fatal(err)
	}
	selection := strings.Index(query, "| summarize arg_max(terminal_rank, *)")
	boundary := strings.Index(query, "| where observed_at < ")
	order := strings.Index(query, "| order by observed_at desc")
	if selection < 0 || boundary <= selection || order <= boundary {
		t.Fatalf("cursor must follow terminal selection and precede ordering:\n%s", query)
	}
	for _, want := range []string{
		"observed_at < todatetime('2026-09-18T18:10:00.000000123Z')",
		"strcmp(cluster, @'cluster\\''a') > 0",
		"cluster == @'cluster\\''a'",
		"strcmp(namespace, 'ns') > 0",
		"namespace == 'ns'",
		"strcmp(durable_id, 'id-1') > 0",
		"| take 51",
	} {
		if !strings.Contains(query, want) {
			t.Errorf("history cursor query missing %q:\n%s", want, query)
		}
	}
	for _, invalid := range []RunHistoryCursor{
		{DurableID: "id"}, {ObservedAt: observed},
	} {
		if _, err := BuildRunHistoryQuery(RunHistoryQueryOptions{After: &invalid}); err == nil {
			t.Fatalf("invalid cursor was accepted: %+v", invalid)
		}
		query, err = BuildRunHistoryQuery(RunHistoryQueryOptions{Limit: 1000, FetchExtra: true})
		if err != nil || !strings.Contains(query, "| take 1001\n") {
			t.Fatalf("fetch-extra must retain one sentinel beyond the maximum page: %v\n%s", err, query)
		}
	}
}

func TestBuildRunHistoryTimelineQueryAppliesHalfOpenRangeBeforeLimit(t *testing.T) {
	start := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	query, err := BuildRunHistoryTimelineQuery(RunHistoryQueryOptions{
		Start: start, End: end, Limit: 25,
	}, "uid-1")
	if err != nil {
		t.Fatal(err)
	}
	rangeIndex := strings.Index(query, "| where observed_at >= datetime(2026-09-16T10:00:00Z) and observed_at < datetime(2026-09-16T11:00:00Z)")
	takeIndex := strings.Index(query, "| take 25")
	if rangeIndex < 0 || takeIndex < 0 || rangeIndex > takeIndex {
		t.Fatalf("timeline range must be applied before the limit:\n%s", query)
	}
}

func TestBuildMetricsQueryScopesAndDownsamples(t *testing.T) {
	query, err := BuildMetricsQuery(MetricsQueryOptions{
		WorkspaceID:  "sample",
		Project:      "sample-project",
		RunGroupID:   "reference-group",
		RunIDs:       []string{"seed-1", "seed-2"},
		MetricNames:  []string{"train/return"},
		Since:        "24h",
		TargetPoints: 10000,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"TauExpMetrics",
		"let target_points = 10000",
		"| where exported_at > ago(24h)",
		"| where workspace_id == 'sample'",
		"| where ['project'] == 'sample-project'",
		"| where run_group_id == 'reference-group'",
		"| where run_id in ('seed-1', 'seed-2')",
		"| where metric_name in ('train/return')",
		"arg_max(exported_at, *)",
		"source_point_count=count()",
		"step_bucket=bin(step, step_bin)",
		"summarize arg_min(value, *)",
		"summarize arg_max(value, *)",
		"union endpoints, minima, maxima",
		"| project ['project'], experiment_id, run_group_id, run_id, metric_name, step, wall_time, value, unit, source, split, metric_file_id, metric_file_path",
		"order by run_group_id asc, run_id asc",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("query missing %q:\n%s", want, query)
		}
	}
}

func TestBuildExperimentSearchQueryAppliesCustomHalfOpenRange(t *testing.T) {
	start := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	for _, ingestion := range []string{"projection", "remote-write"} {
		t.Run(ingestion, func(t *testing.T) {
			query, err := BuildExperimentSearchQuery(MetricsQueryOptions{
				Start: start, End: end, Ingestion: ingestion, Limit: 25,
			})
			if err != nil {
				t.Fatal(err)
			}
			timeColumn := "wall_time"
			if ingestion == "remote-write" {
				timeColumn = "Timestamp"
			}
			if !strings.Contains(query, timeColumn+" >= todatetime('2026-09-16T10:00:00Z') and "+timeColumn+" < todatetime('2026-09-16T11:00:00Z')") {
				t.Fatalf("query missing custom half-open range:\n%s", query)
			}
			if strings.Contains(query, "ago(7d)") {
				t.Fatalf("custom range was narrowed to the default lookback:\n%s", query)
			}
		})
	}
	if _, err := BuildExperimentSearchQuery(MetricsQueryOptions{
		Since: "1d", Start: start, End: end,
	}); err == nil {
		t.Fatal("expected since/custom range conflict")
	}
}

func TestBuildMetricsQueryConvertsProjectionWallTimeForCustomRange(t *testing.T) {
	start := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	query, err := BuildMetricsQuery(MetricsQueryOptions{Start: start, End: end, Ingestion: "projection"})
	if err != nil {
		t.Fatal(err)
	}
	const predicate = "| where todatetime(wall_time) >= todatetime('2026-09-16T10:00:00Z') and todatetime(wall_time) < todatetime('2026-09-16T11:00:00Z')"
	if !strings.Contains(query, predicate) {
		t.Fatalf("projection raw wall_time must be converted before range comparison:\n%s", query)
	}
}

func TestBuildTypedMetricsQueryUsesStableFunctionAndBoundedScope(t *testing.T) {
	start, end := int64(10), int64(100)
	query, err := BuildTypedMetricsQuery(MetricsQueryOptions{
		WorkspaceID:  "workspace-a",
		Projects:     []string{"project-a"},
		Target:       "run-a",
		TargetType:   "run",
		MetricNames:  []string{"train/loss"},
		StartStep:    &start,
		EndStep:      &end,
		TargetPoints: 256,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		exptelemetry.MetricEventRowsFunction + "()",
		"workspace_id == 'workspace-a'",
		"['project'] == 'project-a'",
		"run_id == 'run-a'",
		"metric_name in ('train/loss')",
		"step >= 10",
		"step <= 100",
		"let target_points = 256",
		"summarize arg_max(exported_at, *)",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("typed query missing %q:\n%s", want, query)
		}
	}
	if strings.Contains(query, exptelemetry.RemoteWriteTable) || strings.Contains(query, "ExperimentMetrics") {
		t.Fatalf("typed query referenced a legacy metrics source:\n%s", query)
	}
}

func TestBuildMetricsQuerySupportsAdxMonRemoteWrite(t *testing.T) {
	query, err := BuildMetricsQuery(MetricsQueryOptions{
		WorkspaceID:  "sample",
		Project:      "sample-project",
		RunGroupID:   "reference-group",
		RunIDs:       []string{"seed-1"},
		MetricNames:  []string{"train/return"},
		Ingestion:    "remote-write",
		TargetPoints: 10000,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ExperimentMetrics",
		"| where Timestamp > ago(7d)",
		"cluster=tostring(Cluster)",
		"Labels.source_store_id",
		"Labels['project']",
		"Labels.metric_name",
		"Labels.metric_file_id",
		"Labels.metric_file_path",
		"Labels.workspace_id",
		"Value",
		"| where ['project'] == 'sample-project'",
		"| where workspace_id == 'sample'",
		"| where run_group_id == 'reference-group'",
		"| where run_id in ('seed-1')",
		"arg_max(exported_at, *)",
		"step_bucket=bin(step, step_bin)",
		"summarize arg_min(value, *)",
		"summarize arg_max(value, *)",
		"| project ['project'], experiment_id, run_group_id, run_id, metric_name, step, wall_time, value, unit, source, split, metric_file_id, metric_file_path, source_store_id, cluster",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("remote-write query missing %q:\n%s", want, query)
		}
	}
}

func TestBuildMetricsQueryScopesRangeBeforeExtremaPreselection(t *testing.T) {
	start, end := int64(100), int64(900)
	query, err := BuildMetricsQuery(MetricsQueryOptions{
		Project:                     "sample-project",
		Target:                      "sample-project-wandb-migration",
		MetricNames:                 []string{"train/return"},
		StartStep:                   &start,
		EndStep:                     &end,
		TargetPoints:                1200,
		IncludeValidationMilestones: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"| where step >= 100",
		"| where step <= 900",
		"let milestone_steps = scoped",
		"metric_name startswith 'eval/'",
		"union endpoints, minima, maxima, milestones",
		"validation_milestone=coalesce(validation_milestone, false)",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("range/milestone query missing %q:\n%s", want, query)
		}
	}
	if strings.Index(query, "| where step <= 900") > strings.Index(query, "let bucketed = deduped") {
		t.Fatalf("step range must be applied before extrema preselection:\n%s", query)
	}
}

func TestBuildMetricsQueryScopesMilestonesToFullSeriesIdentity(t *testing.T) {
	query, err := BuildMetricsQuery(MetricsQueryOptions{
		Projects:                    []string{"project-a", "project-b"},
		MetricNames:                 []string{"train/loss"},
		TargetPoints:                1200,
		IncludeValidationMilestones: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := "source_store_id, metric_file_id, ['project'], experiment_id, run_group_id, run_id, workspace_id, step"
	for _, want := range []string{
		"| distinct " + identity,
		"| join kind=inner milestone_steps on " + identity,
		"| join kind=leftouter milestone_steps on " + identity,
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("milestone query must preserve full series identity %q:\n%s", want, query)
		}
	}
	if strings.Contains(query, "milestone_steps on run_id, step") {
		t.Fatalf("milestone query must not join reused run IDs across project/workspace scopes:\n%s", query)
	}
}

func TestBuildMetricsQueryRawRowsSkipDisplayAggregation(t *testing.T) {
	query, err := BuildMetricsQuery(MetricsQueryOptions{
		Project:      "sample-project",
		RunIDs:       []string{"seed-1"},
		MetricNames:  []string{"train/return"},
		TargetPoints: 1200,
		Raw:          true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"deduped", "point_count=1", "source_point_count=1"} {
		if !strings.Contains(query, want) {
			t.Fatalf("raw query missing %q:\n%s", want, query)
		}
	}
	for _, unwanted := range []string{"let bucketed", "arg_min(value", "arg_max(value"} {
		if strings.Contains(query, unwanted) {
			t.Fatalf("raw query must not contain display aggregation %q:\n%s", unwanted, query)
		}
	}
}

func TestBuildMetricsQueryRejectsReversedRange(t *testing.T) {
	start, end := int64(10), int64(9)
	if _, err := BuildMetricsQuery(MetricsQueryOptions{StartStep: &start, EndStep: &end}); err == nil {
		t.Fatal("expected reversed step range to fail")
	}
}

func TestBuildMetricsQuerySupportsAutoTargetFilter(t *testing.T) {
	query, err := BuildMetricsQuery(MetricsQueryOptions{
		Project:      "sample-project",
		Target:       "sample-project-wandb-migration",
		TargetType:   "auto",
		MetricNames:  []string{"train/return"},
		TargetPoints: 10000,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "| where (column_ifexists('experiment_id', '') == 'sample-project-wandb-migration' or column_ifexists('question_id', '') == 'sample-project-wandb-migration') or run_group_id == 'sample-project-wandb-migration' or run_id == 'sample-project-wandb-migration'"
	if !strings.Contains(query, want) {
		t.Fatalf("query missing auto target filter %q:\n%s", want, query)
	}
}

func TestBuildMetricsQueryExperimentFilterMatchesBothSpellings(t *testing.T) {
	query, err := BuildMetricsQuery(MetricsQueryOptions{
		Project:      "sample-project",
		Target:       "experiment-alpha",
		TargetType:   "experiment",
		MetricNames:  []string{"train/return"},
		TargetPoints: 10000,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "| where (column_ifexists('experiment_id', '') == 'experiment-alpha' or column_ifexists('question_id', '') == 'experiment-alpha')"
	if !strings.Contains(query, want) {
		t.Fatalf("query missing experiment target filter %q:\n%s", want, query)
	}
	if !strings.Contains(query, "experiment_id=experimentIdOf") {
		t.Fatalf("query does not alias the resolved experiment column:\n%s", query)
	}
}

func TestBuildExperimentSearchQueryRollsUpMetricRows(t *testing.T) {
	query, err := BuildExperimentSearchQuery(MetricsQueryOptions{
		Project:     "sample-project",
		MetricNames: []string{"train/return"},
		Since:       "30d",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"TauExpMetrics",
		"| where wall_time > ago(30d)",
		"| where project_id == 'sample-project'",
		"| where metric_name in ('train/return')",
		"| summarize latest_wall_time=max(wall_time) by project_id, experiment_id, workspace_id",
		"| top 201 by latest_wall_time desc",
		"arg_max(wall_time, *) by project_id, experiment_id, run_group_id, run_id, metric_name",
		"| project ['project']=project_id, experiment_id, run_group_id, run_id, metric_name, step, wall_time, value, unit, source, split, metric_file_id, metric_file_path, source_store_id, cluster, tags",
		"order by wall_time desc, project_id asc,",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("experiment search query missing %q:\n%s", want, query)
		}
	}
	for _, unwanted := range []string{"let target_points", "step=bin(step, step_bin)", "point_count=count()"} {
		if strings.Contains(query, unwanted) {
			t.Fatalf("experiment search query should not include dashboard rollup %q:\n%s", unwanted, query)
		}
	}
}

func TestBuildExperimentSearchQuerySupportsRemoteWrite(t *testing.T) {
	query, err := BuildExperimentSearchQuery(MetricsQueryOptions{
		Project:   "sample-project",
		Ingestion: "remote-write",
		Since:     "24h",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"ExperimentMetrics",
		"| where Timestamp > ago(24h)",
		"cluster=tostring(Cluster)",
		"Labels['project']",
		"experiment_id=coalesce(tostring(Labels.experiment_id), tostring(Labels.question_id), '')",
		"| where project_id == 'sample-project'",
		"| where isnotempty(project_id) and isnotempty(experiment_id) and isnotempty(run_id) and isnotempty(metric_name)",
		"| top 201 by latest_wall_time desc",
		"summarize hint.strategy=shuffle arg_max(wall_time, *) by project_id, experiment_id, run_group_id, run_id, metric_name",
		"| project ['project']=project_id, experiment_id, run_group_id, run_id, metric_name",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("remote-write experiment search query missing %q:\n%s", want, query)
		}
	}
	rollup := strings.Index(query, "| summarize hint.strategy=shuffle arg_max(wall_time, *)")
	top := strings.Index(query, "| top 201 by latest_wall_time desc")
	if rollup < 0 || top < 0 || rollup > top {
		t.Fatalf("remote-write experiment search must reduce the source to latest run metrics before selecting experiments:\n%s", query)
	}
	if strings.Count(query, "ExperimentMetrics\n") != 1 {
		t.Fatalf("remote-write experiment search must scan ExperimentMetrics once:\n%s", query)
	}
	for _, unwanted := range []string{"let scoped = materialize(", "arg_max(exported_at, *) by source_store_id"} {
		if strings.Contains(query, unwanted) {
			t.Fatalf("remote-write experiment search must not use high-cardinality deduplication %q:\n%s", unwanted, query)
		}
	}
}

func TestBuildRunLifecycleQueryJoinsLifecycleWithRemoteWriteMetrics(t *testing.T) {
	query, err := BuildRunLifecycleQuery(RunLifecycleQueryOptions{
		WorkspaceID: "sample",
		Project:     "sample-project",
		Target:      "seed-1",
		TargetType:  "run",
		Ingestion:   "remote-write",
		Since:       "24h",
		StaleAfter:  "20m",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"let stale_after = 20m",
		"TauExpRunLifecycleDashboardRows()",
		"| where observed_at > ago(24h)",
		"| where ['project'] == 'sample-project'",
		"| where workspace_id == 'sample'",
		"| where run_id == 'seed-1'",
		"ExperimentMetrics",
		"| where Timestamp > ago(24h)",
		"Labels['project']",
		"Labels.workspace_id",
		"on project_id, run_group_id, run_id, workspace_id",
		"metric_latest_time=max(wall_time)",
		"join kind=leftouter metric_rows",
		"latest_activity_time=coalesce(latest_metric_time, pod_start_time, kueue_admitted_time, created_time, observed_at)",
		"effective_state=case",
		"'stale'",
		"artifact_uri, checkpoint_uri",
		"outcome_state=iff(state in ('succeeded', 'failed', 'cancelled')",
		"liveness_state=case",
		"'not_responding'",
		"latest_evidence_time=latest_activity_time",
		"workload_absence_confirmed=false",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("run lifecycle query missing %q:\n%s", want, query)
		}
	}
}

func TestBuildRunHistoryQueryScopesBeforeDedupe(t *testing.T) {
	query, err := BuildRunHistoryQuery(RunHistoryQueryOptions{
		Table:       "TauExpRunLifecycle",
		Cluster:     "west'us",
		Namespace:   "research",
		LocalQueue:  "gpu-priority",
		WorkspaceID: "sample",
		Kind:        "RayJob",
		Limit:       25,
	})
	if err != nil {
		t.Fatal(err)
	}
	const want = `let scoped = materialize(
TauExpRunLifecycle
| where cluster == @'west''us'
| where namespace == 'research'
| where local_queue == 'gpu-priority'
| where workspace_id == 'sample'
| where tolower(owning_resource_kind) == 'rayjob'
| extend durable_identity=iff(isnotempty(durable_id), durable_id, iff(isnotempty(resource_uid), resource_uid, run_id))
| where isnotempty(durable_identity)
| extend observation_identity=iff(isnotempty(observation_id), observation_id, strcat(durable_identity, ':', state, ':', tostring(observed_at)))
| summarize arg_max(observed_at, *) by cluster, namespace, durable_identity, observation_identity
);
let latest_by_state = scoped
| extend is_terminal=tolower(state) in ('succeeded', 'failed', 'cancelled')
| summarize arg_max(observed_at, *) by cluster, namespace, durable_identity, is_terminal;
latest_by_state
| extend terminal_rank=iff(is_terminal, 1, 0)
| summarize arg_max(terminal_rank, *) by cluster, namespace, durable_identity
| project observed_at, observation_id, run_id, durable_id=durable_identity, workspace_id, result_scope, ['project'], experiment_id=tostring(column_ifexists('experiment_id', '')), run_group_id, tags, owning_resource_kind, owning_resource_name, namespace, cluster, local_queue, cluster_queue, workload_kind, resource_uid, resource_version, generation, submit_time, created_time, kueue_admitted_time, pod_start_time, first_metric_time, latest_metric_time, completion_time, state, reason, message, artifact_uri, checkpoint_uri, image, image_digest, config_hash, code_sha, tau_command, result_path, result_pvc, experiment_tracking, experiment_source, controller_version
| order by observed_at desc, cluster asc, namespace asc, durable_id asc
| take 25
`
	if query != want {
		t.Fatalf("run history query changed:\nwant:\n%s\ngot:\n%s", want, query)
	}
}

func TestBuildRunHistoryTimelineQueryLimitsNewestEventsThenRestoresDisplayOrder(t *testing.T) {
	query, err := BuildRunHistoryTimelineQuery(RunHistoryQueryOptions{Kind: "RayJob", Limit: 25}, "uid-1")
	if err != nil {
		t.Fatal(err)
	}
	kind := strings.Index(query, "| where tolower(owning_resource_kind) == 'rayjob'")
	resource := strings.Index(query, "| where resource_uid == 'uid-1'")
	desc := strings.Index(query, "| order by observed_at desc")
	take := strings.Index(query, "| take 25")
	asc := strings.LastIndex(query, "| order by observed_at asc")
	if kind < 0 || resource < 0 || desc < 0 || take < 0 || asc < 0 || !(kind < resource && resource < desc && desc < take && take < asc) {
		t.Fatalf("timeline query must filter kind before limiting newest events, then restore ascending order:\n%s", query)
	}
}

func TestBuildRunHistoryQueryKeepsIdenticalRunIDsDistinctAcrossScopes(t *testing.T) {
	query, err := BuildRunHistoryQuery(RunHistoryQueryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"durable_identity=iff(isnotempty(durable_id), durable_id, iff(isnotempty(resource_uid), resource_uid, run_id))",
		"| where isnotempty(durable_identity)",
		"| summarize arg_max(observed_at, *) by cluster, namespace, durable_identity, is_terminal",
		"durable_id=durable_identity",
		"| take 200",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("run history query missing %q:\n%s", want, query)
		}
	}
	if strings.Contains(query, "by run_id") {
		t.Fatalf("run history must not globally dedupe run_id:\n%s", query)
	}
}

func TestBuildRunHistoryQueryFallsBackWhenRunIDIsEmpty(t *testing.T) {
	query, err := BuildRunHistoryQuery(RunHistoryQueryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := "durable_identity=iff(isnotempty(durable_id), durable_id, iff(isnotempty(resource_uid), resource_uid, run_id))"
	if !strings.Contains(query, want) {
		t.Fatalf("run history query must use durable_id and resource_uid before run_id:\n%s", query)
	}
}

func TestBuildRunHistoryQueryKeepsTerminalStateMonotonic(t *testing.T) {
	query, err := BuildRunHistoryQuery(RunHistoryQueryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"tolower(state) in ('succeeded', 'failed', 'cancelled')",
		"| summarize arg_max(observed_at, *) by cluster, namespace, durable_identity, is_terminal",
		"| extend terminal_rank=iff(is_terminal, 1, 0)",
		"| summarize arg_max(terminal_rank, *) by cluster, namespace, durable_identity",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("run history terminal monotonicity missing %q:\n%s", want, query)
		}
	}
}

func TestBuildRunHistoryQueryProjectsDurableMetadata(t *testing.T) {
	query, err := BuildRunHistoryQuery(RunHistoryQueryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{
		"workspace_id",
		"result_scope",
		"local_queue",
		"cluster_queue",
		"workload_kind",
		"image",
		"image_digest",
		"config_hash",
		"code_sha",
		"tau_command",
		"result_path",
		"result_pvc",
		"experiment_tracking",
		"experiment_source",
	} {
		if !strings.Contains(query, field) {
			t.Fatalf("run history query missing durable metadata field %q:\n%s", field, query)
		}
	}
}

func TestBuildRunHistoryQueryToleratesPreExperimentIDSchema(t *testing.T) {
	query, err := BuildRunHistoryQuery(RunHistoryQueryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := "experiment_id=tostring(column_ifexists('experiment_id', ''))"
	if !strings.Contains(query, want) {
		t.Fatalf("run history query must tolerate lifecycle tables without experiment_id using %q:\n%s", want, query)
	}
}

func TestBuildRunHistoryQueryValidatesTableAndLimits(t *testing.T) {
	if _, err := BuildRunHistoryQuery(RunHistoryQueryOptions{Table: "bad; table"}); err == nil {
		t.Fatal("expected invalid table error")
	}
	if _, err := BuildRunHistoryQuery(RunHistoryQueryOptions{Limit: -1}); err == nil {
		t.Fatal("expected invalid limit error")
	}
	query, err := BuildRunHistoryQuery(RunHistoryQueryOptions{Limit: 1001})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(query, "| take 1000") {
		t.Fatalf("run history limit must be capped:\n%s", query)
	}
}

func TestBuildMetricsQueryAllowsUnscopedProject(t *testing.T) {
	query, err := BuildMetricsQuery(MetricsQueryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{
		"| where ['project'] ==",
		"| where project_id ==",
		"| where project_id in",
	} {
		if strings.Contains(query, unwanted) {
			t.Fatalf("unscoped query should not include project filter %q:\n%s", unwanted, query)
		}
	}
}

func TestBuildExperimentSearchQuerySupportsMultipleAllowedProjects(t *testing.T) {
	query, err := BuildExperimentSearchQuery(MetricsQueryOptions{
		Projects: []string{"vit-enc-vision", "tau-submit"},
		Limit:    50,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"| where project_id in ('vit-enc-vision', 'tau-submit')",
		"| top 51 by latest_wall_time desc",
		"| summarize latest_wall_time=max(wall_time) by project_id",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("multi-project discovery query missing %q:\n%s", want, query)
		}
	}
}

func TestBuildExperimentSearchQueryWithEmptyProjectIsBounded(t *testing.T) {
	query, err := BuildExperimentSearchQuery(MetricsQueryOptions{Since: "90d", Limit: 25})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"| where wall_time > ago(90d)",
		"| summarize latest_wall_time=max(wall_time) by project_id",
		"| top 26 by latest_wall_time desc",
		"| join kind=inner (top_experiments) on project_id",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("unscoped discovery query missing %q:\n%s", want, query)
		}
	}
	for _, unwanted := range []string{
		"| where project_id ==",
		"| where ['project'] ==",
	} {
		if strings.Contains(query, unwanted) {
			t.Fatalf("unscoped discovery query should not include project filter %q:\n%s", unwanted, query)
		}
	}
}

func TestBuildSchemaKQLDocumentsDashboardContracts(t *testing.T) {
	projection := BuildProjectionDashboardSchemaKQL()
	for _, want := range []string{
		defaultProjectionDashboardFunction,
		DefaultProjectionTable,
		"metric_file_id",
		"experiment_id=experimentIdOf",
		"['project'], experiment_id=experimentIdOf, run_group_id, run_id, metric_name",
	} {
		if !strings.Contains(projection, want) {
			t.Fatalf("projection schema KQL missing %q:\n%s", want, projection)
		}
	}

	remoteWrite, err := BuildRemoteWriteSchemaKQL(SchemaOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		defaultRemoteWriteMetricName,
		DefaultRemoteWriteTable,
		"Timestamp: datetime, SeriesId: long, Labels: dynamic, Value: real",
		"Cluster: string",
	} {
		if !strings.Contains(remoteWrite, want) {
			t.Fatalf("remote-write schema KQL missing %q:\n%s", want, remoteWrite)
		}
	}
	lifecycle, err := BuildRunLifecycleSchemaKQL(SchemaOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		DefaultRunLifecycleTable,
		defaultRunLifecycleDashboardFunction,
		RunLifecycleIngestionMappingName,
		".create-or-alter table TauExpRunLifecycle ingestion json mapping",
		"Metrics alone cannot answer queued/running/failed/stale states",
		"owning_resource_kind",
		"kueue_admitted_time",
		"first_metric_time",
		"latest_metric_time",
		"artifact_uri",
		"checkpoint_uri",
		"State values: submitted, queued, admitted, running, succeeded, failed, cancelled, stale",
		"durable_id: string",
		"workspace_id: string",
		"result_scope: string",
		"experiment_id: string",
		"local_queue: string",
		"cluster_queue: string",
		"workload_kind: string",
		"image: string",
		"image_digest: string",
		"config_hash: string",
		"code_sha: string",
		"tau_command: string",
		"result_path: string",
		"result_pvc: string",
		"experiment_tracking: string",
		"experiment_source: string",
		"['project'], experiment_id, run_group_id",
		"by cluster, namespace, durable_identity, is_terminal",
		"arg_max(terminal_rank, *) by cluster, namespace, durable_identity",
	} {
		if !strings.Contains(lifecycle, want) {
			t.Fatalf("run lifecycle schema KQL missing %q:\n%s", want, lifecycle)
		}
	}
}

func TestRunLifecycleIngestionMappingKQLIsSchemaOwnedAndIdempotent(t *testing.T) {
	mapping, err := BuildRunLifecycleIngestionMappingKQL(SchemaOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		".create-or-alter table TauExpRunLifecycle ingestion json mapping",
		RunLifecycleIngestionMappingName,
		`"column":"observed_at","datatype":"datetime","path":"$.observed_at"`,
		`"column":"experiment_id","datatype":"string","path":"$.experiment_id"`,
		`"column":"tags","datatype":"dynamic","path":"$.tags"`,
		`"column":"generation","datatype":"long","path":"$.generation"`,
		`"column":"experiment_id","datatype":"string","path":"$.experiment_id"`,
	} {
		if !strings.Contains(mapping, want) {
			t.Fatalf("lifecycle ingestion mapping missing %q:\n%s", want, mapping)
		}
	}
	if got := RunLifecycleIngestionMapping(); len(got) == 0 {
		t.Fatal("lifecycle ingestion mapping must not be empty")
	}

	if _, err := BuildRunLifecycleIngestionMappingKQL(SchemaOptions{RunLifecycleTable: "not-valid-name"}); err == nil {
		t.Fatal("invalid lifecycle table name was accepted")
	}
}

func TestKQLStringLiteralEscapesSingleQuotes(t *testing.T) {
	if got, want := kqlStringLiteral(`a'b`), `@'a''b'`; got != want {
		t.Fatalf("KQL string literal = %q, want %q", got, want)
	}
}

func TestTelemetryNameConstantsPreserveKustoContracts(t *testing.T) {
	if DefaultDatabase != "Metrics" || DefaultRemoteWriteTable != "ExperimentMetrics" {
		t.Fatalf("hosted fleet contract = %s.%s, want Metrics.ExperimentMetrics", DefaultDatabase, DefaultRemoteWriteTable)
	}
	if defaultRemoteWriteMetricName != "experiment_metrics" {
		t.Fatalf("remote-write metric name = %q, want experiment_metrics", defaultRemoteWriteMetricName)
	}
	if DefaultProjectionTable != "TauExpMetrics" || defaultProjectionDashboardFunction != "TauExpMetricsDashboardRows" {
		t.Fatalf("projection compatibility contract = %s -> %s()", DefaultProjectionTable, defaultProjectionDashboardFunction)
	}

	remoteWrite, err := BuildRemoteWriteSchemaKQL(SchemaOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{defaultRemoteWriteMetricName, DefaultRemoteWriteTable} {
		if !strings.Contains(remoteWrite, want) {
			t.Fatalf("remote-write schema missing %q:\n%s", want, remoteWrite)
		}
	}
	if strings.Contains(remoteWrite, DefaultProjectionTable) || strings.Contains(remoteWrite, defaultProjectionDashboardFunction) {
		t.Fatalf("remote-write schema must not depend on projection compatibility names:\n%s", remoteWrite)
	}

	projection := BuildProjectionDashboardSchemaKQL()
	for _, want := range []string{DefaultProjectionTable, defaultProjectionDashboardFunction + "()"} {
		if !strings.Contains(projection, want) {
			t.Fatalf("projection schema missing %q:\n%s", want, projection)
		}
	}
	if strings.Contains(projection, defaultRemoteWriteMetricName) {
		t.Fatalf("projection schema must not name hosted remote-write metric %q:\n%s", defaultRemoteWriteMetricName, projection)
	}
}

func TestExactRunMetricReadsOmitOnlyTheImplicitLookback(t *testing.T) {
	startStep, endStep := int64(100), int64(200)
	base := MetricsQueryOptions{
		WorkspaceID: "workspace-a", Projects: []string{"project-a"}, Target: "experiment-a", TargetType: "experiment",
		RunIDs: []string{"needle"}, MetricNames: []string{"train/loss"}, StartStep: &startStep, EndStep: &endStep,
		TargetPoints: MinTargetPoints, ExactRun: true,
	}
	builders := map[string]func(MetricsQueryOptions) (string, error){
		"typed": BuildTypedMetricsQuery,
		"projection": func(opts MetricsQueryOptions) (string, error) {
			opts.Ingestion = "projection"
			return BuildMetricsQuery(opts)
		},
		"remote-write": func(opts MetricsQueryOptions) (string, error) {
			opts.Ingestion = "remote-write"
			return BuildMetricsQuery(opts)
		},
	}
	start := time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC)
	for name, build := range builders {
		query, err := build(base)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(query, "ago(") || strings.Contains(query, ">= todatetime(") {
			t.Fatalf("%s exact read kept a time predicate:\n%s", name, query)
		}
		for _, want := range []string{"run_id in ('needle')", "== 'experiment-a'", "step >= 100", "step <= 200", "workspace_id == 'workspace-a'"} {
			if !strings.Contains(query, want) {
				t.Fatalf("%s exact read missing %q:\n%s", name, want, query)
			}
		}
		broad := base
		broad.ExactRun = false
		if query, err := build(broad); err != nil || !strings.Contains(query, "ago(7d)") {
			t.Fatalf("%s non-exact read lost its default lookback (err=%v):\n%s", name, err, query)
		}
		for reason, mutate := range map[string]func(*MetricsQueryOptions){
			"missing run": func(opts *MetricsQueryOptions) { opts.RunIDs = nil },
			"blank run":   func(opts *MetricsQueryOptions) { opts.RunIDs = []string{""} },
			"since":       func(opts *MetricsQueryOptions) { opts.Since = "30d" },
			"absolute":    func(opts *MetricsQueryOptions) { opts.Start, opts.End = start, start.Add(time.Hour) },
		} {
			opts := base
			mutate(&opts)
			if _, err := build(opts); err == nil {
				t.Fatalf("%s %s: exact metric read was accepted", name, reason)
			}
		}
	}
}
