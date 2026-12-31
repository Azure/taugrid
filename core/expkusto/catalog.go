// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expkusto

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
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
	return buildSeriesCatalogQuery(opts, false)
}

func buildSeriesCatalogQuery(opts CatalogQueryOptions, selectedKeys bool) (string, error) {
	opts, projects, err := normalizeCatalogQueryOptions(opts)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("let scoped_catalog = materialize(\n")
	b.WriteString(exptelemetry.SeriesCatalogRowsFunction + "()\n")
	writeCatalogFilters(&b, opts, projects, true)
	if selectedKeys {
		b.WriteString("| where tostring(pack_array(workspace_id, ['project'], experiment_id, run_group_id, run_id)) in (retained_keys)\n")
	} else {
		writeCatalogRunIdentityFilter(&b, opts.RunIdentities)
	}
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

func BuildRetainedSeriesCatalogQuery(opts CatalogQueryOptions, successIdentities []CatalogRunIdentity) (string, error) {
	if !opts.ExactRun || len(opts.RunIdentities) == 0 || len(opts.RunIdentities) > maxCatalogQueryLimit {
		return "", fmt.Errorf("retained series requires 1 to %d exact run identities", maxCatalogQueryLimit)
	}
	if len(successIdentities) == 0 || len(successIdentities) > maxCatalogQueryLimit {
		return "", fmt.Errorf("retained success evidence requires 1 to %d run identities", maxCatalogQueryLimit)
	}
	opts, projects, err := normalizeCatalogQueryOptions(opts)
	if err != nil {
		return "", err
	}
	selected, err := scopedCatalogKeys(opts, projects, opts.RunIdentities, "retained series")
	if err != nil {
		return "", err
	}
	success, err := scopedCatalogKeys(opts, projects, successIdentities, "retained series")
	if err != nil {
		return "", err
	}
	selectedSet := make(map[[5]string]bool, len(selected))
	for _, key := range selected {
		selectedSet[key] = true
	}
	for _, key := range success {
		if !selectedSet[key] {
			return "", fmt.Errorf("retained success identity is outside the selected runs")
		}
	}
	selectedJSON, err := json.Marshal(selected)
	if err != nil {
		return "", fmt.Errorf("encode retained run identities: %w", err)
	}
	successJSON, err := json.Marshal(success)
	if err != nil {
		return "", fmt.Errorf("encode retained success identities: %w", err)
	}
	catalog, err := buildSeriesCatalogQuery(opts, true)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "let retained_keys=print keys=dynamic(%s) | mv-expand keys | project lookup_key=tostring(keys);\n", selectedJSON)
	fmt.Fprintf(&b, "let retained_success_keys=print keys=dynamic(%s) | mv-expand keys | project lookup_key=tostring(keys);\n", successJSON)
	b.WriteString("let retained_metrics = " + exptelemetry.MetricEventRowsFunction + "()\n")
	writeCatalogScopeFilters(&b, opts, projects, false)
	b.WriteString("| where tostring(pack_array(workspace_id, ['project'], experiment_id, run_group_id, run_id)) in (retained_success_keys)\n")
	b.WriteString("| where isnotempty(metric_name)\n")
	b.WriteString("| summarize sample_count=count(), finite_count=countif(isfinite(value)), retained_max_value=maxif(value, isfinite(value)), retained_max_step=max(step) by workspace_id, cluster, source_store_id, ['project'], experiment_id, run_group_id, run_id, metric_name;\n")
	b.WriteString(catalog)
	b.WriteString("| join kind=leftouter retained_metrics on workspace_id, cluster, source_store_id, ['project'], experiment_id, run_group_id, run_id, metric_name\n")
	b.WriteString("| extend retained_success=tostring(pack_array(workspace_id, ['project'], experiment_id, run_group_id, run_id)) in (retained_success_keys)\n")
	b.WriteString("| extend sample_count=iff(retained_success, coalesce(sample_count, 0), long(null)), finite_count=iff(retained_success, coalesce(finite_count, 0), long(null)), max_value=retained_max_value, max_step=iff(retained_success, retained_max_step, max_step), latest_value=iff(isfinite(latest_value), latest_value, real(null)), value=iff(isfinite(value), value, real(null))\n")
	b.WriteString("| project-away retained_success\n")
	return b.String(), nil
}

func scopedCatalogKeys(opts CatalogQueryOptions, projects []string, identities []CatalogRunIdentity, label string) ([][5]string, error) {
	keys := make([][5]string, 0, len(identities))
	for _, identity := range identities {
		workspace := opts.WorkspaceID
		if identity.WorkspaceID != nil {
			workspace = strings.TrimSpace(*identity.WorkspaceID)
		}
		project := strings.TrimSpace(identity.Project)
		if (identity.WorkspaceID == nil && workspace == "") || identity.RunGroupID == nil {
			return nil, fmt.Errorf("%s requires a workspace and group for each run identity", label)
		}
		if (opts.WorkspaceID != "" && workspace != opts.WorkspaceID) || (len(projects) > 0 && !slices.Contains(projects, project)) {
			return nil, fmt.Errorf("%s identity is outside the query scope", label)
		}
		if project == "" || strings.TrimSpace(identity.ExperimentID) == "" || strings.TrimSpace(identity.RunID) == "" {
			return nil, fmt.Errorf("%s requires a complete run identity", label)
		}
		keys = append(keys, [5]string{workspace, project, strings.TrimSpace(identity.ExperimentID), strings.TrimSpace(*identity.RunGroupID), strings.TrimSpace(identity.RunID)})
	}
	return keys, nil
}

// BuildWindowSeriesCatalogQuery groups in-window samples from a bounded batch
// of complete run identities, separately from retained lifecycle evidence.
func BuildWindowSeriesCatalogQuery(opts CatalogQueryOptions) (string, error) {
	opts, projects, err := normalizeCatalogQueryOptions(opts)
	if err != nil {
		return "", err
	}
	if opts.Start.IsZero() || len(opts.RunIdentities) == 0 || len(opts.RunIdentities) > maxCatalogQueryLimit {
		return "", fmt.Errorf("window series catalog requires absolute bounds and 1 to %d run identities", maxCatalogQueryLimit)
	}
	keys, err := scopedCatalogKeys(opts, projects, opts.RunIdentities, "window series catalog")
	if err != nil {
		return "", err
	}
	var workspaces, scopedProjects []string
	for _, key := range keys {
		workspaces = append(workspaces, key[0])
		scopedProjects = append(scopedProjects, key[1])
	}
	slices.Sort(workspaces)
	slices.Sort(scopedProjects)
	workspaceJSON, err := json.Marshal(slices.Compact(workspaces))
	if err != nil {
		return "", fmt.Errorf("encode window series workspaces: %w", err)
	}
	projectJSON, err := json.Marshal(slices.Compact(scopedProjects))
	if err != nil {
		return "", fmt.Errorf("encode window series projects: %w", err)
	}
	keyJSON, err := json.Marshal(keys)
	if err != nil {
		return "", fmt.Errorf("encode window series identities: %w", err)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s(dynamic(%s), dynamic(%s), dynamic(%s), %s, %s)\n",
		exptelemetry.WindowMetricEventRowsFunction, workspaceJSON, projectJSON,
		keyJSON, kqlDateTime(opts.Start), kqlDateTime(opts.End))
	b.WriteString("| where isnotempty(metric_name)\n")
	b.WriteString("| extend series_key=tostring(pack_array(workspace_id, ['project'], experiment_id, run_group_id, run_id, metric_name, cluster))\n")
	b.WriteString("| partition hint.strategy=native by series_key (\n")
	b.WriteString("  extend finite=isfinite(value)\n")
	b.WriteString("  | sort by finite desc, step desc nulls last, wall_time desc, event_id desc\n")
	b.WriteString("  | extend sample_rank=row_number()\n")
	b.WriteString("  | summarize first_activity_at=min(wall_time), latest_activity_at=max(wall_time), min_step=min(step), max_step=max(step), sample_count=count(), finite_count=countif(finite), arg_min(sample_rank, step, value) by workspace_id, ['project'], experiment_id, run_group_id, run_id, metric_name, cluster, source_store_id\n")
	b.WriteString("  | summarize first_activity_at=min(first_activity_at), latest_activity_at=max(latest_activity_at), min_step=min(min_step), max_step=max(max_step), sample_count=sum(sample_count), finite_count=sum(finite_count), arg_min(sample_rank, step, value), store_bounds=make_list(bag_pack('source_store_id', source_store_id, 'first_activity_at', first_activity_at, 'latest_activity_at', latest_activity_at)) by workspace_id, ['project'], experiment_id, run_group_id, run_id, metric_name, cluster\n")
	b.WriteString("  | project-away sample_rank\n")
	b.WriteString("  | extend latest_step=iff(finite_count > 0, step, long(null)), latest_value=iff(finite_count > 0, value, real(null))\n")
	b.WriteString("  | project-away step, value\n")
	b.WriteString(")\n")
	b.WriteString("| extend store_bounds=tostring(store_bounds)\n")
	b.WriteString("| project-reorder workspace_id, ['project'], experiment_id, run_group_id, run_id, metric_name, first_activity_at, latest_activity_at, min_step, max_step, sample_count, finite_count, latest_step, latest_value, cluster\n")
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
	writeCatalogClusterScope(&b, opts, projects)
	if len(opts.MetricNames) > 0 {
		b.WriteString("let matching_catalog_runs = " + exptelemetry.SeriesCatalogRowsFunction + "()\n")
		fmt.Fprintf(&b, "| where metric_name in (%s)\n", kqlStringList(opts.MetricNames))
		b.WriteString("| distinct workspace_id, cluster, " + kqlProjectColumn + ", experiment_id, run_group_id, run_id;\n")
	}
	writeCatalogRunSource(&b, opts)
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
	b.WriteString("| project catalog_version, workspace_id, cluster, source_store_id, " + kqlProjectColumn + ", experiment_id, run_group_id, run_id, first_activity_at, latest_activity_at, first_metric_at, latest_metric_at, latest_observation_at, terminal_at, state, reason, message, durable_id, result_scope, owning_resource_kind, owning_resource_name, namespace, local_queue, cluster_queue, workload_kind, resource_uid, submit_time, created_time, kueue_admitted_time, pod_start_time, completion_time, artifact_uri, checkpoint_uri, image, image_digest, config_hash, code_sha, tau_command, result_path, result_pvc, experiment_tracking, experiment_source, controller_version, metric_series_count, has_metrics, has_lifecycle, metric_name='', step=long(null), wall_time=todatetime(latest_activity_at), value=real(null), unit='', source='', split='', metric_file_id='', metric_file_path='', tags=tostring(tags), cursor_sort_at")
	writeCatalogClusterProjection(&b, opts)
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
	writeCatalogClusterScope(&b, opts, projects)
	if len(opts.MetricNames) > 0 {
		b.WriteString("let matching_catalog_runs = " + exptelemetry.SeriesCatalogRowsFunction + "()\n")
		fmt.Fprintf(&b, "| where metric_name in (%s)\n", kqlStringList(opts.MetricNames))
		b.WriteString("| distinct workspace_id, cluster, " + kqlProjectColumn + ", experiment_id, run_group_id, run_id;\n")
	}
	b.WriteString("let scoped_runs = materialize(\n")
	writeCatalogRunSource(&b, opts)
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
	b.WriteString("| project catalog_version, workspace_id, cluster, source_store_id, " + kqlProjectColumn + ", experiment_id, run_group_id, run_id, first_activity_at, latest_activity_at, first_metric_at, latest_metric_at, latest_observation_at, terminal_at, state, reason, message, durable_id, result_scope, owning_resource_kind, owning_resource_name, namespace, local_queue, cluster_queue, workload_kind, resource_uid, submit_time, created_time, kueue_admitted_time, pod_start_time, completion_time, artifact_uri, checkpoint_uri, image, image_digest, config_hash, code_sha, tau_command, result_path, result_pvc, experiment_tracking, experiment_source, controller_version, metric_series_count, has_metrics, has_lifecycle, metric_name='', step=long(null), wall_time=todatetime(latest_activity_at), value=real(null), unit='', source='', split='', metric_file_id='', metric_file_path='', tags=tostring(tags), experiment_cursor_at")
	writeCatalogClusterProjection(&b, opts)
	b.WriteString("| order by experiment_cursor_at desc, " + kqlProjectColumn + " asc, experiment_id asc, run_id asc\n")
	return b.String(), nil
}

const catalogLogicalRunColumns = "workspace_id, " + kqlProjectColumn + ", experiment_id, run_group_id, run_id"

func writeCatalogClusterScope(b *strings.Builder, opts CatalogQueryOptions, projects []string) {
	if opts.Start.IsZero() {
		return
	}
	b.WriteString("let authorized_runs = materialize(\n" + exptelemetry.RunCatalogRowsFunction + "()\n")
	writeCatalogScopeFilters(b, opts, projects, false)
	writeCatalogRunIdentityFilter(b, opts.RunIdentities)
	b.WriteString(");\nlet cluster_conflicts = authorized_runs\n")
	b.WriteString("| summarize clusters=make_set(cluster, 2) by " + catalogLogicalRunColumns + "\n")
	b.WriteString("| where array_length(clusters) > 1\n| project " + catalogLogicalRunColumns + ", ambiguous_cluster=true;\n")
}

func writeCatalogRunSource(b *strings.Builder, opts CatalogQueryOptions) {
	if opts.Start.IsZero() {
		b.WriteString(exptelemetry.RunCatalogRowsFunction + "()\n")
		return
	}
	b.WriteString("authorized_runs\n| lookup kind=leftouter cluster_conflicts on " + catalogLogicalRunColumns + "\n")
}

func writeCatalogClusterProjection(b *strings.Builder, opts CatalogQueryOptions) {
	if !opts.Start.IsZero() {
		b.WriteString(", ambiguous_cluster=coalesce(ambiguous_cluster, false)")
	}
	b.WriteByte('\n')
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
	writeCatalogScopeFilters(b, opts, projects, includeMetrics)
}

func writeCatalogScopeFilters(b *strings.Builder, opts CatalogQueryOptions, projects []string, includeMetrics bool) {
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
