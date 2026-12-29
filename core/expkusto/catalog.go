// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expkusto

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/taugrid/core/exptelemetry"
)

const (
	maxCatalogQueryLimit = 1000
	kqlProjectColumn     = "['project']"
)

type CatalogQueryOptions struct {
	WorkspaceID       string
	Project           string
	Projects          []string
	Target            string
	TargetType        string
	RunGroupID        string
	ExactRunGroupID   *string
	RunIDs            []string
	RunIdentities     []CatalogRunIdentity
	MetricNames       []string
	Since             string
	Start             time.Time
	End               time.Time
	Limit             int
	AfterAt           string
	AfterProject      string
	AfterRunID        string
	AfterRunGroupID   *string
	AfterExperimentID string
	// ExactRun marks a read of run identities the caller already resolved
	// within its authorized scope. It omits the implicit relative lookback
	// and therefore requires RunIDs or RunIdentities and rejects explicit
	// Since/Start/End bounds, so it can never become an unbounded scan.
	ExactRun bool
}

type CatalogRunIdentity struct {
	WorkspaceID  *string // Non-nil scopes this identity to one workspace, including the empty legacy scope.
	Project      string
	ExperimentID string
	RunID        string
	RunGroupID   *string
}

func BuildSeriesCatalogQuery(opts CatalogQueryOptions) (string, error) {
	opts, projects, err := normalizeCatalogQueryOptions(opts)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("let scoped_catalog = materialize(\n")
	b.WriteString(exptelemetry.SeriesCatalogRowsFunction + "()\n")
	writeCatalogFilters(&b, opts, projects, true)
	writeCatalogRunIdentityFilter(&b, opts.RunIdentities)
	b.WriteString(");\n")
	b.WriteString("let top_experiments = scoped_catalog\n")
	b.WriteString("| summarize latest_activity_at=max(latest_activity_at) by workspace_id, " + kqlProjectColumn + ", experiment_id\n")
	fmt.Fprintf(&b, "| top %d by latest_activity_at desc;\n", opts.Limit+1)
	b.WriteString("scoped_catalog\n")
	b.WriteString("| join kind=inner top_experiments on workspace_id, " + kqlProjectColumn + ", experiment_id\n")
	b.WriteString("| project catalog_version, workspace_id, cluster, source_store_id, " + kqlProjectColumn + ", experiment_id, run_group_id, run_id, metric_name, first_activity_at, latest_activity_at, min_step, max_step, latest_step, latest_value, unit, source, split, latest_file_id, latest_file_path, step=tolong(latest_step), wall_time=todatetime(latest_activity_at), value=todouble(latest_value), metric_file_id=latest_file_id, metric_file_path=latest_file_path, tags=''\n")
	b.WriteString("| order by latest_activity_at desc, " + kqlProjectColumn + " asc, experiment_id asc, run_group_id asc, run_id asc, metric_name asc\n")
	return b.String(), nil
}

func writeCatalogRunIdentityFilter(b *strings.Builder, identities []CatalogRunIdentity) {
	predicates := make([]string, 0, len(identities))
	for _, identity := range identities {
		identityPredicate := fmt.Sprintf(
			"(%s == %s and experiment_id == %s and run_id == %s",
			kqlProjectColumn, kqlIdentity(strings.TrimSpace(identity.Project)),
			kqlIdentity(strings.TrimSpace(identity.ExperimentID)), kqlIdentity(strings.TrimSpace(identity.RunID)),
		)
		if identity.WorkspaceID != nil {
			identityPredicate += " and workspace_id == " + kqlIdentity(*identity.WorkspaceID)
		}
		if identity.RunGroupID != nil {
			identityPredicate += " and run_group_id == " + kqlIdentity(*identity.RunGroupID)
		}
		predicates = append(predicates, identityPredicate+")")
	}
	if len(predicates) > 0 {
		fmt.Fprintf(b, "| where %s\n", strings.Join(predicates, " or "))
	}
}

func BuildRunCatalogQuery(opts CatalogQueryOptions) (string, error) {
	opts, projects, err := normalizeCatalogQueryOptions(opts)
	if err != nil {
		return "", err
	}
	if opts.AfterAt != "" && opts.AfterRunID == "" {
		return "", fmt.Errorf("--after-run-id is required with --after-at")
	}

	var b strings.Builder
	if len(opts.MetricNames) > 0 {
		b.WriteString("let matching_catalog_runs = " + exptelemetry.SeriesCatalogRowsFunction + "()\n")
		fmt.Fprintf(&b, "| where metric_name in (%s)\n", kqlStringList(opts.MetricNames))
		b.WriteString("| distinct workspace_id, cluster, " + kqlProjectColumn + ", experiment_id, run_group_id, run_id;\n")
	}
	b.WriteString(exptelemetry.RunCatalogRowsFunction + "()\n")
	if len(opts.MetricNames) > 0 {
		b.WriteString("| join kind=inner matching_catalog_runs on workspace_id, cluster, " + kqlProjectColumn + ", experiment_id, run_group_id, run_id\n")
	}
	writeCatalogFilters(&b, opts, projects, false)
	writeCatalogRunIdentityFilter(&b, opts.RunIdentities)
	b.WriteString("| extend cursor_sort_at=coalesce(created_time, submit_time, first_activity_at, latest_activity_at)\n")
	if opts.AfterAt != "" {
		afterAt := "todatetime(" + kqlString(opts.AfterAt) + ")"
		afterRun := catalogStringAfter("run_id", opts.AfterRunID)
		if opts.AfterRunGroupID != nil {
			afterRun += fmt.Sprintf(" or (run_id == %s and %s)", kqlIdentity(opts.AfterRunID), catalogStringAfter("run_group_id", *opts.AfterRunGroupID))
			afterRun = "(" + afterRun + ")"
		}
		fmt.Fprintf(&b, "| where cursor_sort_at < %s or (cursor_sort_at == %s and (%s or (%s == %s and %s)))\n",
			afterAt, afterAt,
			catalogStringAfter(kqlProjectColumn, opts.AfterProject),
			kqlProjectColumn, kqlIdentity(opts.AfterProject), afterRun)
	}
	b.WriteString("| project catalog_version, workspace_id, cluster, source_store_id, " + kqlProjectColumn + ", experiment_id, run_group_id, run_id, first_activity_at, latest_activity_at, first_metric_at, latest_metric_at, latest_observation_at, terminal_at, state, reason, message, durable_id, result_scope, owning_resource_kind, owning_resource_name, namespace, local_queue, cluster_queue, workload_kind, resource_uid, submit_time, created_time, kueue_admitted_time, pod_start_time, completion_time, artifact_uri, checkpoint_uri, image, image_digest, config_hash, code_sha, tau_command, result_path, result_pvc, experiment_tracking, experiment_source, controller_version, metric_series_count, has_metrics, has_lifecycle, metric_name='', step=long(null), wall_time=todatetime(latest_activity_at), value=real(null), unit='', source='', split='', metric_file_id='', metric_file_path='', tags=tostring(tags), cursor_sort_at\n")
	b.WriteString("| order by cursor_sort_at desc, " + kqlProjectColumn + " asc, run_id asc, run_group_id asc\n")
	fmt.Fprintf(&b, "| take %d\n", opts.Limit)
	return b.String(), nil
}

func BuildExperimentCatalogQuery(opts CatalogQueryOptions) (string, error) {
	opts, projects, err := normalizeCatalogQueryOptions(opts)
	if err != nil {
		return "", err
	}
	if opts.AfterAt != "" && opts.AfterExperimentID == "" {
		return "", fmt.Errorf("--after-experiment-id is required with --after-at")
	}
	var b strings.Builder
	if len(opts.MetricNames) > 0 {
		b.WriteString("let matching_catalog_runs = " + exptelemetry.SeriesCatalogRowsFunction + "()\n")
		fmt.Fprintf(&b, "| where metric_name in (%s)\n", kqlStringList(opts.MetricNames))
		b.WriteString("| distinct workspace_id, cluster, " + kqlProjectColumn + ", experiment_id, run_group_id, run_id;\n")
	}
	b.WriteString("let scoped_runs = materialize(\n")
	b.WriteString(exptelemetry.RunCatalogRowsFunction + "()\n")
	if len(opts.MetricNames) > 0 {
		b.WriteString("| join kind=inner matching_catalog_runs on workspace_id, cluster, " + kqlProjectColumn + ", experiment_id, run_group_id, run_id\n")
	}
	writeCatalogFilters(&b, opts, projects, false)
	writeCatalogRunIdentityFilter(&b, opts.RunIdentities)
	b.WriteString(");\n")
	b.WriteString("let page_experiments = scoped_runs\n")
	b.WriteString("| summarize experiment_cursor_at=max(latest_activity_at) by workspace_id, " + kqlProjectColumn + ", experiment_id\n")
	if opts.AfterAt != "" {
		afterAt := "todatetime(" + kqlString(opts.AfterAt) + ")"
		fmt.Fprintf(&b, "| where experiment_cursor_at < %s or (experiment_cursor_at == %s and (%s or (%s == %s and %s)))\n",
			afterAt, afterAt,
			catalogStringAfter(kqlProjectColumn, opts.AfterProject),
			kqlProjectColumn, kqlIdentity(opts.AfterProject),
			catalogStringAfter("experiment_id", opts.AfterExperimentID))
	}
	b.WriteString("| order by experiment_cursor_at desc, " + kqlProjectColumn + " asc, experiment_id asc\n")
	fmt.Fprintf(&b, "| take %d;\n", opts.Limit)
	b.WriteString("scoped_runs\n")
	b.WriteString("| join kind=inner page_experiments on workspace_id, " + kqlProjectColumn + ", experiment_id\n")
	b.WriteString("| project catalog_version, workspace_id, cluster, source_store_id, " + kqlProjectColumn + ", experiment_id, run_group_id, run_id, first_activity_at, latest_activity_at, first_metric_at, latest_metric_at, latest_observation_at, terminal_at, state, reason, message, durable_id, result_scope, owning_resource_kind, owning_resource_name, namespace, local_queue, cluster_queue, workload_kind, resource_uid, submit_time, created_time, kueue_admitted_time, pod_start_time, completion_time, artifact_uri, checkpoint_uri, image, image_digest, config_hash, code_sha, tau_command, result_path, result_pvc, experiment_tracking, experiment_source, controller_version, metric_series_count, has_metrics, has_lifecycle, metric_name='', step=long(null), wall_time=todatetime(latest_activity_at), value=real(null), unit='', source='', split='', metric_file_id='', metric_file_path='', tags=tostring(tags), experiment_cursor_at\n")
	b.WriteString("| order by experiment_cursor_at desc, " + kqlProjectColumn + " asc, experiment_id asc, run_id asc\n")
	return b.String(), nil
}

func catalogStringAfter(column, value string) string {
	return fmt.Sprintf("strcmp(%s, %s) > 0", column, kqlIdentity(value))
}

func normalizeCatalogQueryOptions(opts CatalogQueryOptions) (CatalogQueryOptions, []string, error) {
	opts.WorkspaceID = strings.TrimSpace(opts.WorkspaceID)
	opts.Project = strings.TrimSpace(opts.Project)
	opts.Target = strings.TrimSpace(opts.Target)
	opts.TargetType = strings.ToLower(strings.TrimSpace(opts.TargetType))
	opts.RunGroupID = strings.TrimSpace(opts.RunGroupID)
	opts.Since = strings.TrimSpace(opts.Since)
	opts.AfterAt = strings.TrimSpace(opts.AfterAt)
	opts.AfterProject = strings.TrimSpace(opts.AfterProject)
	opts.AfterRunID = strings.TrimSpace(opts.AfterRunID)
	opts.AfterExperimentID = strings.TrimSpace(opts.AfterExperimentID)
	if err := validateCatalogRange(opts.Since, opts.Start, opts.End); err != nil {
		return CatalogQueryOptions{}, nil, err
	}
	if opts.AfterAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, opts.AfterAt); err != nil {
			return CatalogQueryOptions{}, nil, fmt.Errorf("--after-at must be an RFC3339 timestamp")
		}
		if opts.AfterProject == "" {
			return CatalogQueryOptions{}, nil, fmt.Errorf("--after-project is required with --after-at")
		}
	}
	if opts.TargetType == "" {
		opts.TargetType = "auto"
	}
	switch opts.TargetType {
	case "auto", "experiment", "run_group", "run":
	default:
		return CatalogQueryOptions{}, nil, fmt.Errorf("--target-type must be auto, experiment, run_group, or run")
	}
	for _, identity := range opts.RunIdentities {
		if strings.TrimSpace(identity.Project) == "" || strings.TrimSpace(identity.ExperimentID) == "" || strings.TrimSpace(identity.RunID) == "" {
			return CatalogQueryOptions{}, nil, fmt.Errorf("catalog run identity requires a project, experiment ID, and run ID")
		}
	}
	if opts.ExactRun {
		if !hasExactRunID(opts.RunIDs) && len(opts.RunIdentities) == 0 {
			return CatalogQueryOptions{}, nil, fmt.Errorf("exact run reads require run IDs")
		}
		if opts.Since != "" || !opts.Start.IsZero() {
			return CatalogQueryOptions{}, nil, fmt.Errorf("exact run reads cannot be combined with --since or --start/--end")
		}
	} else if opts.Since == "" && opts.Start.IsZero() {
		opts.Since = "7d"
	}
	if opts.Since != "" {
		if _, err := catalogSinceExpression(opts.Since); err != nil {
			return CatalogQueryOptions{}, nil, err
		}
	}
	if opts.Limit == 0 {
		opts.Limit = 200
	}
	if opts.Limit < 0 {
		return CatalogQueryOptions{}, nil, fmt.Errorf("--limit must be non-negative")
	}
	opts.Limit = min(opts.Limit, maxCatalogQueryLimit)
	return opts, normalizedProjects(opts.Project, opts.Projects), nil
}

func writeCatalogFilters(b *strings.Builder, opts CatalogQueryOptions, projects []string, includeMetrics bool) {
	if !opts.Start.IsZero() {
		fields := []string{"created_time", "submit_time", "pod_start_time", "completion_time", "terminal_at",
			"first_activity_at", "latest_activity_at", "first_metric_at", "latest_metric_at", "latest_observation_at"}
		if includeMetrics {
			fields = []string{"first_activity_at", "latest_activity_at"}
		}
		predicates := make([]string, 0, len(fields))
		start := kqlDateTime(opts.Start)
		end := kqlDateTime(opts.End)
		for _, field := range fields {
			predicates = append(predicates, fmt.Sprintf("(%s >= %s and %s < %s)", field, start, field, end))
		}
		predicates = append(predicates, fmt.Sprintf("(first_activity_at < %s and latest_activity_at >= %s)", end, start))
		fmt.Fprintf(b, "| where %s\n", strings.Join(predicates, " or "))
	} else if opts.Since != "" {
		since, _ := catalogSinceExpression(opts.Since)
		fmt.Fprintf(b, "| where latest_activity_at > %s\n", since)
	}
	if opts.WorkspaceID != "" {
		fmt.Fprintf(b, "| where workspace_id == %s\n", kqlIdentity(opts.WorkspaceID))
	}
	writeProjectFilter(b, kqlProjectColumn, projects)
	if opts.Target != "" {
		target := kqlIdentity(opts.Target)
		switch opts.TargetType {
		case "experiment":
			fmt.Fprintf(b, "| where experiment_id == %s\n", target)
		case "run_group":
			fmt.Fprintf(b, "| where run_group_id == %s\n", target)
		case "run":
			fmt.Fprintf(b, "| where run_id == %s\n", target)
		default:
			fmt.Fprintf(b, "| where experiment_id == %s or run_group_id == %s or run_id == %s\n", target, target, target)
		}
	}

	writeRunGroupFilter(b, opts.RunGroupID, opts.ExactRunGroupID)
	if len(opts.RunIDs) > 0 {
		fmt.Fprintf(b, "| where run_id in (%s)\n", kqlList(opts.RunIDs, kqlIdentity))
	}
	if includeMetrics && len(opts.MetricNames) > 0 {
		fmt.Fprintf(b, "| where metric_name in (%s)\n", kqlStringList(opts.MetricNames))
	}
}

func validateCatalogRange(since string, start, end time.Time) error {
	if start.IsZero() && end.IsZero() {
		return nil
	}
	if strings.TrimSpace(since) != "" {
		return fmt.Errorf("--since cannot be combined with --start/--end")
	}
	if start.IsZero() || end.IsZero() || !end.After(start) || end.Sub(start) > 30*24*time.Hour {
		return fmt.Errorf("--start and --end must define an increasing range no longer than 30 days")
	}
	return nil
}

func kqlDateTime(value time.Time) string {
	return "todatetime(" + kqlString(value.UTC().Format(time.RFC3339Nano)) + ")"
}

func catalogSinceExpression(value string) (string, error) {
	value = strings.TrimSpace(value)
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return "todatetime(" + kqlString(parsed.UTC().Format(time.RFC3339Nano)) + ")", nil
	}
	if strings.HasSuffix(value, "d") || strings.HasSuffix(value, "w") {
		amount, err := strconv.ParseFloat(value[:len(value)-1], 64)
		if err != nil || amount < 0 || math.IsNaN(amount) || math.IsInf(amount, 0) {
			return "", fmt.Errorf("--since must be RFC3339, a Go duration, Nd, or Nw")
		}
		return "ago(" + value + ")", nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration < 0 {
		return "", fmt.Errorf("--since must be RFC3339, a Go duration, Nd, or Nw")
	}
	return "ago(" + value + ")", nil
}
