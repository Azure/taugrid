// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expcockpit

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/taugrid/core/experiment"
	"github.com/Azure/taugrid/core/expkusto"
	"github.com/Azure/taugrid/core/exptelemetry"
	"github.com/Azure/taugrid/core/kustoquery"
	"github.com/Azure/taugrid/portal/internal/expstore"
	"github.com/Azure/taugrid/portal/internal/portalbin"
)

const defaultKustoRunStaleAfter = 15 * time.Minute
const defaultKustoDiscoverySince = "90d"
const defaultKustoMaxDiscoverySince = "365d"
const defaultKustoTargetSince = "365d"
const noAllowedKustoProjectMatch = "__tau_no_allowed_project_match__"

func KustoStorePathForIngestion(ingestion string) string {
	switch KustoIngestionOrDefault(ingestion) {
	case "remote-write":
		return "kusto://" + expkusto.DefaultRemoteWriteTable
	default:
		return "kusto://" + expkusto.DefaultProjectionTable
	}
}

func KustoIngestionOrDefault(ingestion string) string {
	switch strings.ToLower(strings.TrimSpace(ingestion)) {
	case "remote-write":
		return "remote-write"
	default:
		return "projection"
	}
}

type KustoMetricRow struct {
	CatalogVersion      string `json:"catalog_version,omitempty"`
	WorkspaceID         string `json:"workspace_id,omitempty"`
	Cluster             string `json:"cluster,omitempty"`
	AmbiguousCluster    bool   `json:"ambiguous_cluster,omitempty"`
	SourceStoreID       string `json:"source_store_id"`
	StoreBounds         string `json:"store_bounds,omitempty"`
	parsedStoreBounds   []catalogStoreBounds
	Project             string   `json:"project"`
	ExperimentID        string   `json:"experiment_id"`
	RunGroupID          string   `json:"run_group_id"`
	RunID               string   `json:"run_id"`
	MetricName          string   `json:"metric_name"`
	Step                int64    `json:"step"`
	WallTime            string   `json:"wall_time"`
	Value               float64  `json:"value"`
	Unit                string   `json:"unit"`
	Source              string   `json:"source"`
	Split               string   `json:"split"`
	MetricFileID        string   `json:"metric_file_id"`
	MetricFilePath      string   `json:"metric_file_path"`
	SourcePointCount    int      `json:"source_point_count,omitempty"`
	ValidationMilestone bool     `json:"validation_milestone,omitempty"`
	Tags                string   `json:"tags"`
	FirstActivityAt     string   `json:"first_activity_at,omitempty"`
	LatestActivityAt    string   `json:"latest_activity_at,omitempty"`
	FirstMetricAt       string   `json:"first_metric_at,omitempty"`
	LatestMetricAt      string   `json:"latest_metric_at,omitempty"`
	LatestObservationAt string   `json:"latest_observation_at,omitempty"`
	MinStep             *int64   `json:"min_step,omitempty"`
	MaxStep             *int64   `json:"max_step,omitempty"`
	LatestStep          *int64   `json:"latest_step,omitempty"`
	LatestValue         *float64 `json:"latest_value,omitempty"`
	MaxValue            *float64 `json:"max_value,omitempty"`
	SampleCount         int64    `json:"sample_count,omitempty"`
	FiniteCount         int64    `json:"finite_count,omitempty"`
	State               string   `json:"state,omitempty"`
	Reason              string   `json:"reason,omitempty"`
	Message             string   `json:"message,omitempty"`
	SubmitTime          string   `json:"submit_time,omitempty"`
	CreatedTime         string   `json:"created_time,omitempty"`
	PodStartTime        string   `json:"pod_start_time,omitempty"`
	TerminalAt          string   `json:"terminal_at,omitempty"`
	CompletionTime      string   `json:"completion_time,omitempty"`
	ResultScope         string   `json:"result_scope,omitempty"`
	ImageDigest         string   `json:"image_digest,omitempty"`
	ConfigHash          string   `json:"config_hash,omitempty"`
	CodeSHA             string   `json:"code_sha,omitempty"`
	MetricSeriesCount   int64    `json:"metric_series_count,omitempty"`
	HasMetrics          bool     `json:"has_metrics,omitempty"`
	HasLifecycle        bool     `json:"has_lifecycle,omitempty"`
	// LifecycleEvidence marks a retained lifecycle row returned alongside a
	// ranged legacy search. It feeds lifecycle classification only and never
	// contributes membership, metric values, or ordering.
	LifecycleEvidence bool `json:"lifecycle_evidence,omitempty"`
}

func (r *KustoMetricRow) UnmarshalJSON(data []byte) error {
	type alias KustoMetricRow
	aux := struct {
		*alias
		LegacyExperimentID string `json:"question_id"`
	}{alias: (*alias)(r)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if r.ExperimentID == "" {
		r.ExperimentID = aux.LegacyExperimentID
	}
	return nil
}

type KustoSource struct {
	MetricsFile       string
	Metrics           []KustoMetricRow
	StorePath         string
	Project           string
	WorkspaceID       string
	AllowedProjects   []string
	FeaturedProjects  []string
	Endpoint          string
	Database          string
	Ingestion         string
	Since             string
	DiscoverySince    string
	MaxDiscoverySince string
	TargetSince       string
	TargetPoints      int
	QueryCommand      string
	QueryArgs         []string
	NativeQuery       func(ctx context.Context, query string) (string, error)
	StaleAfter        time.Duration
	Now               func() time.Time
}

func (s KustoSource) hasRemoteQuery() bool {
	return strings.TrimSpace(s.QueryCommand) != "" || s.NativeQuery != nil
}

func (s KustoSource) BuildSeries(ctx context.Context, opts SeriesOptions) (SeriesDetail, error) {
	return s.buildSeries(ctx, opts, false)
}

func (s KustoSource) BuildTypedSeries(ctx context.Context, opts SeriesOptions) (SeriesDetail, error) {
	return s.buildSeries(ctx, opts, true)
}

func (s KustoSource) buildSeries(ctx context.Context, opts SeriesOptions, typed bool) (SeriesDetail, error) {
	opts.Target = strings.TrimSpace(opts.Target)
	opts.Metric = strings.TrimSpace(opts.Metric)
	opts.RunID = strings.TrimSpace(opts.RunID)
	opts.Project = strings.TrimSpace(opts.Project)
	opts.ExperimentID = strings.TrimSpace(opts.ExperimentID)
	if opts.ExactRun && opts.RunID == "" {
		return SeriesDetail{}, fmt.Errorf("%w: exact series reads require a resolved run", expstore.ErrInvalidArgument)
	}
	if opts.Target == "" {
		return SeriesDetail{}, fmt.Errorf("dashboard target is required")
	}
	if opts.Metric == "" {
		return SeriesDetail{}, fmt.Errorf("metric query parameter is required")
	}
	if opts.MaxPoints <= 0 {
		opts.MaxPoints = chartMaxRenderedPoints
	}
	var err error
	s, err = s.scopedToWorkspace(opts.Workspace)
	if err != nil {
		return SeriesDetail{}, err
	}
	rows, err := s.loadSeriesRows(ctx, opts, typed)
	if err != nil {
		return SeriesDetail{}, err
	}
	rows = filterKustoRowsByWorkspace(rows, s.WorkspaceID)
	projects, err := s.rawProjectScope(ctx, opts.Project)
	if err != nil {
		return SeriesDetail{}, err
	}
	rows = filterKustoRowsByProjects(rows, projects)
	if opts.ExactRun {
		rows = filterKustoRowsByIdentity(rows, opts)
	} else {
		rows, _ = filterKustoRows(rows, opts.Target)
	}
	rows = filterKustoSeriesRows(rows, opts)
	if len(rows) == 0 {
		return SeriesDetail{}, expstore.ErrNotFound
	}
	if opts.MaxMetricRows > 0 && len(rows) > opts.MaxMetricRows {
		rows = rows[:opts.MaxMetricRows]
	}

	runRows := rows
	if opts.RunID != "" {
		runRows = filterKustoRowsByRunID(rows, opts.RunID)
		if len(runRows) == 0 {
			return SeriesDetail{}, expstore.ErrNotFound
		}
	}
	groups := kustoRunGroups(runRows)
	runs, truncated := kustoRuns(runRows, opts.MaxRuns, s.effectiveNow(), s.effectiveStaleAfter())
	allowedRuns := map[string]bool{}
	for _, run := range runs {
		allowedRuns[run.RunID] = true
	}
	points := kustoMetricPoints(runRows, allowedRuns)
	chart := buildChartWithRunColorsBudgetAndInterval(points, opts.Metric, groupClassMap(groups), runColorMapForRuns(runs), opts.MaxPoints, opts.StepInterval)
	chart.StepInterval = opts.StepInterval
	warnings := []string{"source=kusto series are extrema-preserving display projections; Kusto source rows remain authoritative"}
	if truncated {
		warnings = append(warnings, fmt.Sprintf("runs truncated to %d matching runs", len(runs)))
	}
	detail := SeriesDetail{
		SchemaVersion: SchemaVersion,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		Target:        opts.Target,
		Metric:        opts.Metric,
		RunID:         opts.RunID,
		StartStep:     opts.StartStep,
		EndStep:       opts.EndStep,
		StepInterval:  opts.StepInterval,
		MaxPoints:     opts.MaxPoints,
		Chart:         chart,
		Warnings:      warnings,
	}
	if s.hasRemoteQuery() {
		rawQuery, err := s.buildKustoSeriesQueryForSource(ctx, opts, true, typed)
		if err != nil {
			return SeriesDetail{}, err
		}
		detail.RawQuery = rawQuery
		detail.RawQuerySource = "kusto"
	}
	return detail, nil
}

func (s KustoSource) loadSeriesRows(ctx context.Context, opts SeriesOptions, typed bool) ([]KustoMetricRow, error) {
	if len(s.Metrics) > 0 {
		if typed {
			return nil, fmt.Errorf("typed series require a live Kusto query")
		}
		return s.Metrics, nil
	}
	if s.hasRemoteQuery() {
		return s.runKustoSeriesCommandForSource(ctx, opts, typed)
	}
	if strings.TrimSpace(s.MetricsFile) != "" {
		return LoadKustoMetricRows(s.MetricsFile)
	}
	return nil, fmt.Errorf("source=kusto has no --kusto-metrics-file, --kusto-endpoint, or --kusto-query-command configured")
}

func filterKustoSeriesRows(rows []KustoMetricRow, opts SeriesOptions) []KustoMetricRow {
	out := make([]KustoMetricRow, 0, len(rows))
	for _, row := range rows {
		if opts.RunID != "" && row.RunID != opts.RunID {
			continue
		}
		if row.MetricName != opts.Metric && !isValidationMilestoneMetric(row.MetricName) {
			continue
		}
		if opts.StartStep != nil && row.Step < *opts.StartStep {
			continue
		}
		if opts.EndStep != nil && row.Step > *opts.EndStep {
			continue
		}
		out = append(out, row)
	}
	return out
}

// filterKustoRowsByIdentity keeps rows of one resolved run. Search reports a
// legacy run without an experiment ID under its run group, so the experiment
// is matched the same way; an empty resolved project or experiment adds no
// constraint beyond the existing scope.
func filterKustoRowsByIdentity(rows []KustoMetricRow, opts SeriesOptions) []KustoMetricRow {
	out := make([]KustoMetricRow, 0, len(rows))
	for _, row := range rows {
		if row.RunID != opts.RunID || (opts.Project != "" && row.Project != opts.Project) {
			continue
		}
		if opts.ExactRunGroupID != nil && strings.TrimSpace(row.RunGroupID) != *opts.ExactRunGroupID {
			continue
		}
		if opts.ExperimentID != "" && firstNonEmptyString(strings.TrimSpace(row.ExperimentID), strings.TrimSpace(row.RunGroupID)) != opts.ExperimentID {
			continue
		}
		out = append(out, row)
	}
	return out
}

func filterKustoRowsByRunID(rows []KustoMetricRow, runID string) []KustoMetricRow {
	out := make([]KustoMetricRow, 0, len(rows))
	for _, row := range rows {
		if row.RunID == runID {
			out = append(out, row)
		}
	}
	return out
}

func (s KustoSource) BuildSnapshot(ctx context.Context, opts Options) (Snapshot, error) {
	opts.Target = strings.TrimSpace(opts.Target)
	var err error
	s, err = s.scopedToWorkspace(opts.Workspace)
	if err != nil {
		return Snapshot{}, err
	}
	if opts.Target == "" {
		return Snapshot{}, fmt.Errorf("dashboard target is required")
	}

	rows, err := s.loadSnapshotRows(ctx, opts)
	if err != nil {
		return Snapshot{}, err
	}
	rows = filterKustoRowsByWorkspace(rows, s.WorkspaceID)
	rawProjects, err := s.rawProjectScope(ctx, opts.Project)
	if err != nil {
		return Snapshot{}, err
	}
	rows = filterKustoRowsByProjects(rows, rawProjects)
	rows = filterKustoRowsByProjects(rows, s.effectiveProjectScope(opts.Project))
	if len(rows) == 0 {
		return Snapshot{}, expstore.ErrNotFound
	}
	select {
	case <-ctx.Done():
		return Snapshot{}, ctx.Err()
	default:
	}

	filtered, targetType := filterKustoRows(rows, opts.Target)
	if len(filtered) == 0 {
		return Snapshot{}, expstore.ErrNotFound
	}
	if strings.TrimSpace(opts.Project) == "" {
		projects := kustoRowsProjects(filtered)
		if len(projects) > 1 {
			return Snapshot{}, fmt.Errorf("ambiguous Kusto target %q matched multiple projects (%s); add project= to the request", opts.Target, strings.Join(projects, ", "))
		}
	}
	metricOptionRows := filtered
	warnings := []string{fmt.Sprintf("source=kusto uses %s scalar rows; local-only artifacts, observations, and run context are unavailable unless exported separately", strings.TrimPrefix(KustoStorePathForIngestion(s.Ingestion), "kusto://"))}
	if !opts.SkipMetricCatalog && opts.Mode != SnapshotModeSummary {
		discoveryRows, err := s.loadRowsForMetricOptions(ctx, opts)
		if err != nil {
			return Snapshot{}, err
		}
		if len(discoveryRows) > 0 {
			discoveryRows = filterKustoRowsByWorkspace(discoveryRows, s.WorkspaceID)
			discoveryRows = filterKustoRowsByProjects(discoveryRows, rawProjects)
			discoveryRows = filterKustoRowsByProjects(discoveryRows, s.effectiveProjectScope(opts.Project))
			if scopedRows, _ := filterKustoRows(discoveryRows, opts.Target); len(scopedRows) > 0 {
				metricOptionRows = scopedRows
			}
		}
	}
	if opts.MaxMetricRows > 0 && len(filtered) > opts.MaxMetricRows {
		warnings = append(warnings, fmt.Sprintf("metric points truncated to %d of %d Kusto rows", opts.MaxMetricRows, len(filtered)))
		filtered = filtered[:opts.MaxMetricRows]
	}

	catalogRows := filtered
	if len(metricOptionRows) > 0 {
		catalogRows = metricOptionRows
	}
	now := s.effectiveNow()
	staleAfter := s.effectiveStaleAfter()
	groups := kustoRunGroups(catalogRows)
	runs, runsTruncated := kustoRuns(catalogRows, opts.MaxRuns, now, staleAfter)
	if runsTruncated {
		warnings = append(warnings, fmt.Sprintf("runs truncated to %d matching runs", len(runs)))
	}
	runColors := runColorMapForRuns(runs)
	applyRunColors(runs, runColors)
	allowedRuns := map[string]bool{}
	for _, run := range runs {
		allowedRuns[run.RunID] = true
	}
	points := kustoMetricPoints(filtered, allowedRuns)
	catalogPoints := kustoMetricPoints(catalogRows, allowedRuns)
	groupClasses := groupClassMap(groups)
	metricOptions := buildMetricOptionsFromPoints(catalogPoints, opts.Metric)
	experiment := kustoExperiment(filtered, opts.Target, targetType)
	if catalogExperiment := kustoExperiment(catalogRows, opts.Target, targetType); catalogExperiment != nil {
		experiment = catalogExperiment
	}
	status := kustoStatus(s.sourcePath(), opts.Target, targetType, experiment, groups, runs, catalogRows)
	if opts.Mode == SnapshotModeSummary {
		actions := kustoActions(s.sourcePath(), opts.Target, targetType, experiment, "")
		summary := buildExperimentSummary(opts.Target, targetType, experiment, groups, runs, nil, ChartView{}, nil, "", actions.NextCommand)
		snapshot := Snapshot{
			SchemaVersion: SchemaVersion,
			PayloadMode:   string(SnapshotModeSummary),
			GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
			StorePath:     s.sourcePath(),
			Target:        opts.Target,
			TargetType:    targetType,
			Manifest:      kustoManifest(experiment, filtered),
			Status:        status,
			Summary:       summary,
			Experiment:    experiment,
			RunGroups:     groups,
			Runs:          runs,
			MetricOptions: metricOptions,
			Actions:       actions,
			SeedCoverage:  summary.SeedCoverage,
			Warnings:      warnings,
		}
		if len(points) == 0 {
			snapshot.Warnings = append(snapshot.Warnings, "no scalar metrics were found for this target")
		}
		return snapshot, nil
	}

	if opts.Mode == SnapshotModeMetric {
		metric := requestedMetric(points, opts.Metric)
		metricPoints := filterMetricPoints(points, metric)
		cards := summarizeCards(metricPoints, groupClasses)
		chart := buildChartWithRunColors(metricPoints, metric, groupClasses, runColors)
		metricOptions = markMetricOptionSelected(metricOptions, chart.MetricName)
		sweep := buildSweepWithRunColors(metricPoints, chart.MetricName, runs, nil, groupClasses, runColors)
		decision := buildDecisionMetricContext(points, chart.MetricName, groupClasses)
		bestGroup := decision.BestGroupID
		actions := kustoActions(s.sourcePath(), opts.Target, targetType, experiment, chart.MetricName)
		summary := buildExperimentSummary(opts.Target, targetType, experiment, groups, runs, decision.Cards, decisionChart(chart, decision.MetricName), nil, bestGroup, kustoActions(s.sourcePath(), opts.Target, targetType, experiment, decision.MetricName).NextCommand)
		if summary.NextCommand != "" {
			actions.NextCommand = summary.NextCommand
		}
		compare := buildCompareInsights(decision.Points, decision.MetricName, runs, nil, nil, nil, bestGroup)
		snapshot := Snapshot{
			SchemaVersion: SchemaVersion,
			PayloadMode:   string(SnapshotModeMetric),
			GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
			StorePath:     s.sourcePath(),
			Target:        opts.Target,
			TargetType:    targetType,
			Manifest:      kustoManifest(experiment, filtered),
			Status:        status,
			Summary:       summary,
			Experiment:    experiment,
			RunGroups:     groups,
			Runs:          runs,
			Cards:         cards,
			Chart:         chart,
			MetricOptions: metricOptions,
			Sweep:         sweep,
			Compare:       compare,
			Actions:       actions,
			BestGroupID:   bestGroup,
			SeedCoverage:  summary.SeedCoverage,
			Warnings:      warnings,
		}
		if len(points) == 0 {
			snapshot.Warnings = append(snapshot.Warnings, "no scalar metrics were found for this target")
		}
		return snapshot, nil
	}
	cards := summarizeCards(points, groupClasses)
	chart := buildChartWithRunColors(points, opts.Metric, groupClasses, runColors)
	metricOptions = markMetricOptionSelected(metricOptions, chart.MetricName)
	sweep := buildSweepWithRunColors(points, chart.MetricName, runs, nil, groupClasses, runColors)
	decision := buildDecisionMetricContext(points, chart.MetricName, groupClasses)
	bestGroup := decision.BestGroupID
	actions := kustoActions(s.sourcePath(), opts.Target, targetType, experiment, chart.MetricName)
	summary := buildExperimentSummary(opts.Target, targetType, experiment, groups, runs, decision.Cards, decisionChart(chart, decision.MetricName), nil, bestGroup, kustoActions(s.sourcePath(), opts.Target, targetType, experiment, decision.MetricName).NextCommand)
	if summary.NextCommand != "" {
		actions.NextCommand = summary.NextCommand
	}
	compare := buildCompareInsights(decision.Points, decision.MetricName, runs, nil, nil, nil, bestGroup)
	snapshot := Snapshot{
		SchemaVersion: SchemaVersion,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		StorePath:     s.sourcePath(),
		Target:        opts.Target,
		TargetType:    targetType,
		Manifest:      kustoManifest(experiment, filtered),
		Status:        status,
		Summary:       summary,
		Experiment:    experiment,
		RunGroups:     groups,
		Runs:          runs,
		Cards:         cards,
		Chart:         chart,
		MetricOptions: metricOptions,
		Sweep:         sweep,
		Compare:       compare,
		Actions:       actions,
		BestGroupID:   bestGroup,
		SeedCoverage:  summary.SeedCoverage,
		Warnings:      warnings,
	}
	if len(points) == 0 {
		snapshot.Warnings = append(snapshot.Warnings, "no scalar metrics were found for this target")
	}
	return snapshot, nil
}

func normalizeKustoExperimentSearchOptions(opts expstore.ExperimentSearchOptions) expstore.ExperimentSearchOptions {
	opts.Query = strings.TrimSpace(opts.Query)
	opts.Workspace = strings.TrimSpace(opts.Workspace)
	opts.Project = strings.TrimSpace(opts.Project)
	opts.Lifecycle = strings.ToLower(strings.TrimSpace(opts.Lifecycle))
	switch opts.Lifecycle {
	case "success", "successful", "completed":
		opts.Lifecycle = "succeeded"
	}
	return opts
}

func normalizeKustoRunSearchOptions(opts expstore.RunSearchOptions) expstore.RunSearchOptions {
	opts.Target = strings.TrimSpace(opts.Target)
	opts.ExactExperimentID = strings.TrimSpace(opts.ExactExperimentID)
	opts.ExactRunID = strings.TrimSpace(opts.ExactRunID)
	opts.Query = strings.TrimSpace(opts.Query)
	opts.Workspace = strings.TrimSpace(opts.Workspace)
	opts.Project = strings.TrimSpace(opts.Project)
	opts.RunGroupID = strings.TrimSpace(opts.RunGroupID)
	opts.State = normalizeKustoLifecycle(opts.State)
	opts.Lifecycle = normalizeKustoLifecycle(opts.Lifecycle)
	return opts
}

// validateKustoExactRead keeps exact reads narrow: they omit the discovery
// lookback only because they name one run and carry no range or cursor.
func validateKustoExactRead(opts expstore.RunSearchOptions) error {
	if opts.ExactRunID == "" {
		return fmt.Errorf("%w: exact run reads require a run ID", expstore.ErrInvalidArgument)
	}
	if strings.TrimSpace(opts.Since) != "" || !opts.Start.IsZero() || !opts.End.IsZero() || opts.Window != 0 ||
		opts.CursorAt != "" || opts.CursorID != "" || opts.CursorRunGroupID != nil {
		return fmt.Errorf("%w: exact run reads cannot be combined with time ranges or cursors", expstore.ErrInvalidArgument)
	}
	return nil
}

func validateKustoSearchRange(since string, start, end time.Time) error {
	if start.IsZero() && end.IsZero() {
		return nil
	}
	if strings.TrimSpace(since) != "" {
		return fmt.Errorf("since cannot be combined with start/end")
	}
	if start.IsZero() || end.IsZero() || !end.After(start) || end.Sub(start) > 30*24*time.Hour {
		return fmt.Errorf("start and end must define an increasing range no longer than 30 days")
	}
	return nil
}

func normalizeKustoSearchLimit(limit int) (int, error) {
	switch {
	case limit < 0:
		return 0, fmt.Errorf("limit must be non-negative")
	case limit == 0:
		return 200, nil
	default:
		return min(limit, 1000), nil
	}
}

func (s KustoSource) SearchExperiments(ctx context.Context, opts expstore.ExperimentSearchOptions) (expstore.ExperimentSearchResult, error) {
	return s.searchExperiments(ctx, opts, false)
}

func (s KustoSource) searchExperiments(ctx context.Context, opts expstore.ExperimentSearchOptions, canonical bool) (expstore.ExperimentSearchResult, error) {
	opts = normalizeKustoExperimentSearchOptions(opts)
	if err := validateKustoSearchRange(opts.Since, opts.Start, opts.End); err != nil {
		return expstore.ExperimentSearchResult{}, fmt.Errorf("%w: %v", expstore.ErrInvalidArgument, err)
	}
	var err error
	s, err = s.scopedToWorkspace(opts.Workspace)
	if err != nil {
		return expstore.ExperimentSearchResult{}, err
	}
	opts.Limit, err = normalizeKustoSearchLimit(opts.Limit)
	if err != nil {
		return expstore.ExperimentSearchResult{}, err
	}
	if strings.TrimSpace(opts.Since) == "" && opts.Start.IsZero() && s.hasRemoteQuery() {
		opts.Since = s.effectiveDiscoverySince()
	}
	if s.hasRemoteQuery() {
		if err := s.validateDiscoveryRange(opts); err != nil {
			return expstore.ExperimentSearchResult{}, err
		}
	}
	rows, warnings, err := s.loadRowsForExperimentSearch(ctx, opts)
	if err != nil {
		return expstore.ExperimentSearchResult{}, err
	}
	rows = filterKustoRowsByWorkspace(rows, s.WorkspaceID)
	rawProjects, err := s.rawProjectScope(ctx, opts.Project)
	if err != nil {
		return expstore.ExperimentSearchResult{}, err
	}
	rows = filterKustoRowsByProjects(rows, rawProjects)
	rows = filterKustoRowsByProjects(rows, s.effectiveProjectScope(opts.Project))
	rows, retained := splitKustoLifecycleEvidenceRows(rows)
	if opts.Since != "" {
		var sinceWarnings []string
		rows, sinceWarnings, err = filterKustoRowsSince(rows, opts.Since)
		if err != nil {
			return expstore.ExperimentSearchResult{}, err
		}
		warnings = append(warnings, sinceWarnings...)
	}
	var evidence kustoLifecycleEvidence
	var successRows map[kustoSearchRunIdentity][]KustoMetricRow
	if !opts.Start.IsZero() {
		candidates := rows
		var rangeWarnings []string
		rows, rangeWarnings = filterKustoRowsTimeRange(rows, opts.Start, opts.End)
		warnings = append(warnings, rangeWarnings...)
		evidence = collectKustoLifecycleEvidence(opts.End, opts.MetricNames, rows, candidates, retained)
		if canonical {
			successRows = fileCatalogSuccessRows(rows, candidates)
		}
	}
	summaries := kustoExperimentSummaries(rows, evidence, successRows, opts, s.sourcePath(), s.effectiveNow(), s.effectiveStaleAfter())
	if opts.Lifecycle != "" {
		warnings = append(warnings, "source=kusto derives lifecycle from tau/run_status markers plus metric freshness; queued runs without metrics are not visible")
		summaries = filterKustoExperimentSummariesByLifecycle(summaries, opts.Lifecycle)
	}
	sort.SliceStable(summaries, func(i, j int) bool {
		left, right := catalogTime(summaries[i].LatestRunAt), catalogTime(summaries[j].LatestRunAt)
		if !left.Equal(right) {
			return left.After(right)
		}
		if summaries[i].Project != summaries[j].Project {
			return summaries[i].Project < summaries[j].Project
		}
		return summaries[i].ExperimentID < summaries[j].ExperimentID
	})
	if canonical {
		summaries = catalogExperimentsAfterCursor(summaries, opts.CursorAt, opts.CursorID)
	}
	truncated := len(summaries) > opts.Limit
	if truncated {
		summaries = summaries[:opts.Limit]
	}
	return expstore.ExperimentSearchResult{
		SchemaVersion: expstore.ExperimentSearchSchemaVersion,
		GeneratedAt:   time.Now().UTC().Format(time.RFC3339),
		StorePath:     s.sourcePath(),
		Total:         len(summaries),
		Truncated:     truncated,
		Experiments:   summaries,
		Warnings:      warnings,
	}, nil
}

func (s KustoSource) SearchRuns(ctx context.Context, opts expstore.RunSearchOptions) (expstore.RunSearchResult, error) {
	return s.searchRuns(ctx, opts, false, false)
}

// SearchRunsForMerge preserves full run identity for a subsequent local/remote merge.
func (s KustoSource) SearchRunsForMerge(ctx context.Context, opts expstore.RunSearchOptions) (expstore.RunSearchResult, error) {
	return s.searchRuns(ctx, opts, false, true)
}

func (s KustoSource) searchRuns(ctx context.Context, opts expstore.RunSearchOptions, canonical, preserveIdentity bool) (expstore.RunSearchResult, error) {
	opts = normalizeKustoRunSearchOptions(opts)
	if err := validateKustoSearchRange(opts.Since, opts.Start, opts.End); err != nil {
		return expstore.RunSearchResult{}, fmt.Errorf("%w: %v", expstore.ErrInvalidArgument, err)
	}
	var err error
	s, err = s.scopedToWorkspace(opts.Workspace)
	if err != nil {
		return expstore.RunSearchResult{}, err
	}
	opts.Limit, err = normalizeKustoSearchLimit(opts.Limit)
	if err != nil {
		return expstore.RunSearchResult{}, err
	}
	if strings.TrimSpace(opts.Since) == "" && opts.Start.IsZero() && s.hasRemoteQuery() {
		opts.Since = s.effectiveTargetSince()
	}
	rows, warnings, err := s.loadRowsForRunSearch(ctx, opts)
	if err != nil {
		return expstore.RunSearchResult{}, err
	}
	rows = filterKustoRowsByWorkspace(rows, s.WorkspaceID)
	rawProjects, err := s.rawProjectScope(ctx, opts.Project)
	if err != nil {
		return expstore.RunSearchResult{}, err
	}
	rows = filterKustoRowsByProjects(rows, rawProjects)
	rows = filterKustoRowsByProjects(rows, s.effectiveProjectScope(opts.Project))
	rows, retained := splitKustoLifecycleEvidenceRows(rows)
	if opts.Since != "" {
		var sinceWarnings []string
		rows, sinceWarnings, err = filterKustoRowsSince(rows, opts.Since)
		if err != nil {
			return expstore.RunSearchResult{}, err
		}
		warnings = append(warnings, sinceWarnings...)
	}
	var evidence kustoLifecycleEvidence
	var successRows map[kustoSearchRunIdentity][]KustoMetricRow
	if !opts.Start.IsZero() {
		candidates := rows
		var rangeWarnings []string
		rows, rangeWarnings = filterKustoRowsTimeRange(rows, opts.Start, opts.End)
		warnings = append(warnings, rangeWarnings...)
		evidence = collectKustoLifecycleEvidence(opts.End, opts.MetricNames, rows, candidates, retained)
		if canonical {
			successRows = fileCatalogSuccessRows(rows, candidates)
		}
	}
	ranked := kustoRunSearchRuns(rows, evidence, successRows, opts, preserveIdentity || canonical || !opts.Start.IsZero(), s.sourcePath(), s.effectiveNow(), s.effectiveStaleAfter())
	sort.SliceStable(ranked, func(i, j int) bool {
		left, right := ranked[i], ranked[j]
		if canonical {
			leftAt, rightAt := catalogTime(left.CreatedAt), catalogTime(right.CreatedAt)
			if !leftAt.Equal(rightAt) {
				return leftAt.After(rightAt)
			}
			if left.Project != right.Project {
				return left.Project < right.Project
			}
			if left.RunID == right.RunID {
				return strings.TrimSpace(left.RunGroupID) < strings.TrimSpace(right.RunGroupID)
			}
		} else if left.orderAt != right.orderAt {
			return left.orderAt > right.orderAt
		}
		return left.RunID < right.RunID
	})
	runs := make([]expstore.RunSearchRun, 0, len(ranked))
	for _, run := range ranked {
		runs = append(runs, run.RunSearchRun)
	}
	if canonical {
		runs = catalogRunsAfterCursor(runs, opts.CursorAt, opts.CursorID, opts.CursorRunGroupID)
	}
	truncated := len(runs) > opts.Limit
	total := len(runs)
	if truncated {
		runs = runs[:opts.Limit]
	}
	return expstore.RunSearchResult{
		SchemaVersion: expstore.RunSearchSchemaVersion,
		GeneratedAt:   s.effectiveNow().UTC().Format(time.RFC3339),
		StorePath:     s.sourcePath(),
		Target:        strings.TrimSpace(opts.Target),
		Total:         total,
		Truncated:     truncated,
		Runs:          runs,
		Warnings:      warnings,
	}, nil
}

func (s KustoSource) SearchCatalogExperiments(ctx context.Context, opts expstore.ExperimentSearchOptions) (expstore.ExperimentSearchResult, error) {
	opts = normalizeKustoExperimentSearchOptions(opts)
	if opts.ScanBudget < 0 {
		return expstore.ExperimentSearchResult{}, fmt.Errorf("%w: scan budget must not be negative", expstore.ErrInvalidArgument)
	}
	if opts.ScanBatchSize < 0 {
		return expstore.ExperimentSearchResult{}, fmt.Errorf("%w: scan batch size must not be negative", expstore.ErrInvalidArgument)
	}
	if err := validateKustoSearchRange(opts.Since, opts.Start, opts.End); err != nil {
		return expstore.ExperimentSearchResult{}, fmt.Errorf("%w: %v", expstore.ErrInvalidArgument, err)
	}
	if err := validateKustoCatalogMetricFilters(opts.MetricFilters); err != nil {
		return expstore.ExperimentSearchResult{}, err
	}
	if !s.hasRemoteQuery() {
		if strings.TrimSpace(s.MetricsFile) != "" {
			return s.searchExperiments(ctx, opts, true)
		}
		return expstore.ExperimentSearchResult{}, fmt.Errorf("typed experiment catalog requires a live Kusto query transport or Kusto metrics file")
	}
	var err error
	s, err = s.scopedToWorkspace(opts.Workspace)
	if err != nil {
		return expstore.ExperimentSearchResult{}, err
	}
	opts.Limit, err = normalizeKustoSearchLimit(opts.Limit)
	if err != nil {
		return expstore.ExperimentSearchResult{}, err
	}
	if strings.TrimSpace(opts.Since) == "" && opts.Start.IsZero() {
		opts.Since = s.effectiveDiscoverySince()
	}
	if err := s.validateDiscoveryRange(opts); err != nil {
		return expstore.ExperimentSearchResult{}, err
	}
	projects, err := s.rawProjectScope(ctx, opts.Project)
	if err != nil {
		return expstore.ExperimentSearchResult{}, err
	}
	const sourceBatchSize = 1000
	scanned := 0
	firstBatch := true
	afterAt := opts.CursorAt
	afterProject, afterExperiment := catalogCursorParts(opts.CursorID)
	ranged := !opts.Start.IsZero()
	summariesByKey := map[string]expstore.ExperimentSummary{}
	warnings := []string{}
	windowCoverageIncomplete := false
	sourceExhausted := false
	prefixVerified := false
	catalogMetricNames := opts.MetricNames
	if ranged {
		catalogMetricNames = nil
	}
	var continuation catalogPageCursor
	scanLimited := false
	for !sourceExhausted && !prefixVerified {
		if err := ctx.Err(); err != nil {
			return expstore.ExperimentSearchResult{}, err
		}
		batchSize := sourceBatchSize
		if firstBatch && opts.ScanBatchSize > 0 {
			batchSize = min(batchSize, opts.ScanBatchSize)
		}
		firstBatch = false
		if opts.ScanBudget > 0 {
			batchSize = min(batchSize, opts.ScanBudget-scanned)
		}
		query, err := expkusto.BuildExperimentCatalogQuery(expkusto.CatalogQueryOptions{
			WorkspaceID: s.WorkspaceID, Projects: projects, Target: opts.Target,
			MetricNames: catalogMetricNames, Since: opts.Since, Start: opts.Start, End: opts.End, Limit: batchSize,
			AfterAt: afterAt, AfterProject: afterProject, AfterExperimentID: afterExperiment,
		})
		if err != nil {
			return expstore.ExperimentSearchResult{}, err
		}
		runRows, err := s.executeKustoQueryCommand(ctx, query)
		if contextErr := ctx.Err(); contextErr != nil {
			return expstore.ExperimentSearchResult{}, contextErr
		}
		if err != nil {
			return expstore.ExperimentSearchResult{}, err
		}
		if err := validateKustoCatalogRowsScope(runRows, s.WorkspaceID, projects); err != nil {
			return expstore.ExperimentSearchResult{}, err
		}
		if len(runRows) == 0 {
			sourceExhausted = true
			break
		}
		cursors := catalogExperimentCursors(runRows)
		pageCursor, pageCount := cursors[len(cursors)-1], len(cursors)
		cursorByKey := make(map[string]catalogPageCursor, len(cursors))
		for _, cursor := range cursors {
			if ranged && (cursor.ID == "" || catalogTime(cursor.At).IsZero()) {
				return expstore.ExperimentSearchResult{}, fmt.Errorf("typed experiment catalog returned a candidate without a valid ordering key")
			}
			cursorByKey[catalogExperimentKey(cursor.Project, cursor.ID)] = cursor
		}
		scanned += pageCount
		if !opts.Start.IsZero() {
			var rangeWarnings []string
			runRows, rangeWarnings = filterKustoRowsTimeRange(runRows, opts.Start, opts.End)
			warnings = append(warnings, rangeWarnings...)
		}
		metricRows, err := s.catalogMetricRowsForRuns(ctx, projects, expstore.RunSearchOptions{
			Target: opts.Target, Project: opts.Project, Workspace: opts.Workspace,
			MetricNames: opts.MetricNames, Since: opts.Since, Limit: opts.Limit,
			Start: opts.Start, End: opts.End,
		}, runRows)
		if contextErr := ctx.Err(); contextErr != nil {
			return expstore.ExperimentSearchResult{}, contextErr
		}
		if err != nil {
			return expstore.ExperimentSearchResult{}, err
		}
		if !opts.Start.IsZero() {
			var coverageIncomplete bool
			var coverageWarnings []string
			runRows, metricRows.listed, coverageIncomplete, coverageWarnings = verifyCatalogWindowMembership(runRows, metricRows.listed, metricRows.evidence, opts.Start, opts.End)
			windowCoverageIncomplete = windowCoverageIncomplete || coverageIncomplete
			warnings = append(warnings, coverageWarnings...)
		}
		runOpts := expstore.RunSearchOptions{
			Target: opts.Target, Workspace: opts.Workspace, Query: opts.Query, Project: opts.Project,
			Lifecycle: opts.Lifecycle, Tags: opts.Tags, MetricNames: opts.MetricNames,
			MetricFilters: opts.MetricFilters, Since: opts.Since, Start: opts.Start, End: opts.End, Limit: opts.Limit,
		}
		var summaries []expstore.ExperimentSummary
		if opts.Start.IsZero() {
			runs := catalogRunSearchRuns(runRows, metricRows, runOpts)
			summaries = catalogExperimentSummaries(runRows, runs, s.sourcePath())
		} else {
			runs := catalogRunSearchRuns(runRows, metricRows, expstore.RunSearchOptions{
				Workspace: opts.Workspace, Project: opts.Project, Target: opts.Target,
			})
			matching := make(map[string]bool)
			for _, run := range runs {
				if kustoRunSearchMatches(run, runOpts) {
					matching[catalogExperimentKey(run.Project, run.ExperimentID)] = true
				}
			}
			for _, summary := range catalogExperimentSummaries(runRows, runs, s.sourcePath()) {
				if matching[catalogExperimentKey(summary.Project, summary.ExperimentID)] {
					summaries = append(summaries, summary)
				}
			}
		}
		for _, summary := range summaries {
			if ranged {
				cursor, ok := cursorByKey[catalogExperimentKey(summary.Project, summary.ExperimentID)]
				if !ok {
					return expstore.ExperimentSearchResult{}, fmt.Errorf("typed experiment catalog returned a summary without a matching ordering key")
				}
				summary.CatalogCursorAt = cursor.At
			}
			summariesByKey[catalogExperimentKey(summary.Project, summary.ExperimentID)] = summary
		}
		if !ranged {
			prefixVerified = len(summariesByKey) > opts.Limit
		} else {
			prefixVerified = len(summariesByKey) >= opts.Limit
		}
		if pageCount < batchSize {
			sourceExhausted = true
		} else if pageCursor.At == afterAt && pageCursor.Project == afterProject && pageCursor.ID == afterExperiment {
			return expstore.ExperimentSearchResult{}, fmt.Errorf("typed experiment catalog pagination did not advance")
		} else {
			afterAt, afterProject, afterExperiment = pageCursor.At, pageCursor.Project, pageCursor.ID
		}
		if opts.ScanBudget > 0 && scanned >= opts.ScanBudget && !sourceExhausted && !prefixVerified {
			if ranged {
				continuation = pageCursor
				scanLimited = true
				warnings = append(warnings, "Experiment search reached its candidate budget; continue searching or narrow the time range or project.")
				break
			}
			return expstore.ExperimentSearchResult{
				SchemaVersion:            expstore.ExperimentSearchSchemaVersion,
				GeneratedAt:              s.effectiveNow().Format(time.RFC3339),
				StorePath:                s.sourcePath(),
				Truncated:                true,
				ScanLimited:              true,
				Experiments:              []expstore.ExperimentSummary{},
				Warnings:                 append(warnings, "Experiment search reached its candidate budget before the result order could be verified; narrow the time range or project."),
				WindowCoverageIncomplete: windowCoverageIncomplete,
			}, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return expstore.ExperimentSearchResult{}, err
	}
	summaries := rankCatalogExperiments(summariesByKey, ranged)
	truncated := len(summaries) > opts.Limit || !sourceExhausted
	if len(summaries) > opts.Limit {
		summaries = summaries[:opts.Limit]
	}
	continuationID := ""
	if scanLimited {
		continuationID = catalogExperimentKey(continuation.Project, continuation.ID)
	}
	return expstore.ExperimentSearchResult{
		WindowCoverageIncomplete: windowCoverageIncomplete,
		CatalogOrder:             ranged,
		ScanLimited:              scanLimited,
		ContinuationAt:           continuation.At,
		ContinuationID:           continuationID,
		SchemaVersion:            expstore.ExperimentSearchSchemaVersion,
		GeneratedAt:              s.effectiveNow().Format(time.RFC3339),
		StorePath:                s.sourcePath(),
		Total:                    len(summaries),
		Truncated:                truncated,
		Experiments:              summaries,
		Warnings:                 warnings,
	}, nil
}

func rankCatalogExperiments(byKey map[string]expstore.ExperimentSummary, catalogOrder bool) []expstore.ExperimentSummary {
	ranked := make([]expstore.ExperimentSummary, 0, len(byKey))
	for _, summary := range byKey {
		ranked = append(ranked, summary)
	}
	slices.SortFunc(ranked, func(left, right expstore.ExperimentSummary) int {
		leftAt, rightAt := left.LatestRunAt, right.LatestRunAt
		if catalogOrder {
			leftAt, rightAt = left.CatalogCursorAt, right.CatalogCursorAt
		}
		if order := catalogTime(rightAt).Compare(catalogTime(leftAt)); order != 0 {
			return order
		}
		if order := cmp.Compare(left.Project, right.Project); order != 0 {
			return order
		}
		return cmp.Compare(left.ExperimentID, right.ExperimentID)
	})
	return ranked
}

func catalogExperimentSummaries(rows []KustoMetricRow, runs []expstore.RunSearchRun, source string) []expstore.ExperimentSummary {
	type accumulator struct {
		summary expstore.ExperimentSummary
		groups  map[string]bool
		metrics map[string]bool
	}
	latestActivity := map[string]string{}
	for _, row := range rows {
		key := catalogExperimentKey(row.Project, row.ExperimentID)
		if catalogTime(row.LatestActivityAt).After(catalogTime(latestActivity[key])) {
			latestActivity[key] = row.LatestActivityAt
		}
	}
	byExperiment := map[string]*accumulator{}
	for _, run := range runs {
		experimentID := firstNonEmptyString(run.ExperimentID, run.RunGroupID, run.RunID)
		key := strings.TrimSpace(run.Project) + "\x00" + experimentID
		item := byExperiment[key]
		if item == nil {
			item = &accumulator{
				summary: expstore.ExperimentSummary{
					ExperimentRecord: expstore.ExperimentRecord{
						ExperimentID: experimentID, Project: run.Project, Name: experimentID, Source: source,
						CreatedAt: run.CreatedAt, UpdatedAt: firstNonEmptyString(run.CompletedAt, run.StartedAt, run.CreatedAt),
					},
					StateCounts: map[string]int{}, LifecycleCounts: map[string]int{},
				},
				groups: map[string]bool{}, metrics: map[string]bool{},
			}
			byExperiment[key] = item
		}
		item.summary.RunCount++
		if run.RunGroupID != "" {
			item.groups[run.RunGroupID] = true
		}
		item.summary.StateCounts[firstNonEmptyString(run.State, "unknown")]++
		item.summary.LifecycleCounts[firstNonEmptyString(run.LifecycleState, "unknown")]++
		latest := firstNonEmptyString(latestActivity[catalogExperimentKey(run.Project, experimentID)], run.CompletedAt, run.StartedAt, run.CreatedAt)
		if catalogTime(latest).After(catalogTime(item.summary.LatestRunAt)) {
			item.summary.LatestRunAt = latest
			item.summary.UpdatedAt = latest
		}
		if run.CreatedAt != "" && (item.summary.CreatedAt == "" ||
			catalogTime(run.CreatedAt).Before(catalogTime(item.summary.CreatedAt))) {
			item.summary.CreatedAt = run.CreatedAt
		}
		for _, metric := range run.MetricNames {
			if metric != "" {
				item.metrics[metric] = true
			}
		}
	}
	out := make([]expstore.ExperimentSummary, 0, len(byExperiment))
	for _, item := range byExperiment {
		item.summary.RunGroupCount = len(item.groups)
		item.summary.MetricNames = make([]string, 0, len(item.metrics))
		for metric := range item.metrics {
			item.summary.MetricNames = append(item.summary.MetricNames, metric)
		}
		sort.Strings(item.summary.MetricNames)
		out = append(out, item.summary)
	}
	return out
}

func (s KustoSource) SearchCatalogRuns(ctx context.Context, opts expstore.RunSearchOptions) (expstore.RunSearchResult, error) {
	opts = normalizeKustoRunSearchOptions(opts)
	if err := validateKustoSearchRange(opts.Since, opts.Start, opts.End); err != nil {
		return expstore.RunSearchResult{}, fmt.Errorf("%w: %v", expstore.ErrInvalidArgument, err)
	}
	if err := validateKustoCatalogMetricFilters(opts.MetricFilters); err != nil {
		return expstore.RunSearchResult{}, err
	}
	if opts.ExactRead {
		if err := validateKustoExactRead(opts); err != nil {
			return expstore.RunSearchResult{}, err
		}
	}
	if !s.hasRemoteQuery() {
		if strings.TrimSpace(s.MetricsFile) != "" {
			return s.searchRuns(ctx, opts, true, true)
		}
		return expstore.RunSearchResult{}, fmt.Errorf("typed run catalog requires a live Kusto query transport or Kusto metrics file")
	}
	var err error
	s, err = s.scopedToWorkspace(opts.Workspace)
	if err != nil {
		return expstore.RunSearchResult{}, err
	}
	opts.Limit, err = normalizeKustoSearchLimit(opts.Limit)
	if err != nil {
		return expstore.RunSearchResult{}, err
	}
	if !opts.ExactRead && strings.TrimSpace(opts.Since) == "" && opts.Start.IsZero() {
		opts.Since = s.effectiveTargetSince()
	}
	if opts.Since != "" {
		if _, err := parseKustoLookbackDuration(opts.Since, s.effectiveNow()); err != nil {
			return expstore.RunSearchResult{}, fmt.Errorf("%w: %v", expstore.ErrInvalidArgument, err)
		}
	}
	projects, err := s.rawProjectScope(ctx, opts.Project)
	if err != nil {
		return expstore.RunSearchResult{}, err
	}
	const sourceBatchSize = 1000
	afterAt := opts.CursorAt
	afterProject, afterRun := catalogCursorParts(opts.CursorID)
	afterGroup := opts.CursorRunGroupID
	runsByKey := map[kustoSearchRunIdentity]expstore.RunSearchRun{}
	warnings := []string{}
	windowCoverageIncomplete := false
	sourceExhausted := false
	catalogMetricNames := opts.MetricNames
	ranged := !opts.Start.IsZero()
	if ranged {
		catalogMetricNames = nil
	}
	for len(runsByKey) <= opts.Limit && !sourceExhausted {
		if err := ctx.Err(); ranged && err != nil {
			return expstore.RunSearchResult{}, err
		}
		query, err := expkusto.BuildRunCatalogQuery(expkusto.CatalogQueryOptions{
			WorkspaceID: s.WorkspaceID, Projects: projects, Target: firstNonEmptyString(opts.ExactExperimentID, opts.Target),
			TargetType: catalogTargetType(opts), RunIDs: compactExactRunID(opts.ExactRunID),
			RunGroupID: opts.RunGroupID, ExactRunGroupID: opts.ExactRunGroupID, MetricNames: catalogMetricNames, Since: opts.Since,
			Start: opts.Start, End: opts.End, ExactRun: opts.ExactRead,
			Limit: sourceBatchSize, AfterAt: afterAt, AfterProject: afterProject, AfterRunID: afterRun, AfterRunGroupID: afterGroup,
		})
		if err != nil {
			return expstore.RunSearchResult{}, err
		}
		rows, err := s.executeKustoQueryCommand(ctx, query)
		if contextErr := ctx.Err(); ranged && contextErr != nil {
			return expstore.RunSearchResult{}, contextErr
		}
		if err != nil {
			return expstore.RunSearchResult{}, err
		}
		if err := validateKustoCatalogRowsScope(rows, s.WorkspaceID, projects); err != nil {
			return expstore.RunSearchResult{}, err
		}
		if len(rows) == 0 {
			sourceExhausted = true
			break
		}
		pageCount := len(rows)
		pageCursor := catalogRunPageCursor(rows)
		if opts.ExactRead {
			matches := rows[:0]
			for _, row := range rows {
				if row.RunID == opts.ExactRunID && (opts.ExactRunGroupID == nil || strings.TrimSpace(row.RunGroupID) == *opts.ExactRunGroupID) {
					matches = append(matches, row)
				}
			}
			rows = matches
		}
		if ranged {
			var rangeWarnings []string
			rows, rangeWarnings = filterKustoRowsTimeRange(rows, opts.Start, opts.End)
			warnings = append(warnings, rangeWarnings...)
		}
		metricRows, err := s.catalogMetricRowsForRuns(ctx, projects, opts, rows)
		if contextErr := ctx.Err(); ranged && contextErr != nil {
			return expstore.RunSearchResult{}, contextErr
		}
		if err != nil {
			return expstore.RunSearchResult{}, err
		}
		if ranged {
			var coverageIncomplete bool
			var coverageWarnings []string
			rows, metricRows.listed, coverageIncomplete, coverageWarnings = verifyCatalogWindowMembership(rows, metricRows.listed, metricRows.evidence, opts.Start, opts.End)
			windowCoverageIncomplete = windowCoverageIncomplete || coverageIncomplete
			warnings = append(warnings, coverageWarnings...)
		}
		for _, run := range catalogRunSearchRuns(rows, metricRows, opts) {
			key := kustoSearchRunKey(KustoMetricRow{Project: run.Project, ExperimentID: run.ExperimentID,
				RunGroupID: run.RunGroupID, RunID: run.RunID}, true)
			runsByKey[key] = run
		}
		if pageCount < sourceBatchSize {
			sourceExhausted = true
		} else if pageCursor.At == afterAt && pageCursor.Project == afterProject && pageCursor.ID == afterRun &&
			(afterGroup == nil || pageCursor.Group == *afterGroup) {
			return expstore.RunSearchResult{}, fmt.Errorf("typed run catalog pagination did not advance")
		} else {
			afterAt, afterProject, afterRun = pageCursor.At, pageCursor.Project, pageCursor.ID
			afterGroup = &pageCursor.Group
		}
	}
	runs := make([]expstore.RunSearchRun, 0, len(runsByKey))
	for _, run := range runsByKey {
		runs = append(runs, run)
	}
	sort.SliceStable(runs, func(i, j int) bool {
		left, right := catalogTime(runs[i].CreatedAt), catalogTime(runs[j].CreatedAt)
		if !left.Equal(right) {
			return left.After(right)
		}
		if runs[i].Project != runs[j].Project {
			return runs[i].Project < runs[j].Project
		}
		if runs[i].RunID == runs[j].RunID {
			return strings.TrimSpace(runs[i].RunGroupID) < strings.TrimSpace(runs[j].RunGroupID)
		}
		return runs[i].RunID < runs[j].RunID
	})
	total := len(runs)
	truncated := total > opts.Limit || !sourceExhausted
	if total > opts.Limit {
		runs = runs[:opts.Limit]
	}
	if err := ctx.Err(); ranged && err != nil {
		return expstore.RunSearchResult{}, err
	}
	return expstore.RunSearchResult{
		WindowCoverageIncomplete: windowCoverageIncomplete,
		SchemaVersion:            expstore.RunSearchSchemaVersion,
		GeneratedAt:              s.effectiveNow().Format(time.RFC3339),
		StorePath:                s.sourcePath(),
		Target:                   strings.TrimSpace(opts.Target),
		Total:                    total,
		Truncated:                truncated,
		Runs:                     runs,
		Warnings:                 warnings,
	}, nil
}

type catalogMetricRows struct {
	listed   []KustoMetricRow
	evidence []KustoMetricRow
	retained map[kustoSearchRunIdentity][]expstore.MetricSummaryRecord
}

type catalogStoreBounds struct {
	StoreID string `json:"source_store_id"`
	First   string `json:"first_activity_at"`
	Last    string `json:"latest_activity_at"`
}

const (
	catalogWindowCoverageWarning = "ADX window metric coverage is incomplete for one or more runs; catalog activity is present but original samples are missing."
	catalogWindowClusterWarning  = "ADX window search omitted ambiguous run identities that span more than one cluster."
)

func verifyCatalogWindowMembership(candidates, samples, evidence []KustoMetricRow, start, end time.Time) ([]KustoMetricRow, []KustoMetricRow, bool, []string) {
	type sampleBounds struct{ first, last time.Time }
	type seriesKey struct {
		run    kustoSearchRunIdentity
		metric string
		store  string
	}
	extend := func(bounds sampleBounds, row KustoMetricRow) sampleBounds {
		if at := catalogTime(row.FirstActivityAt); !at.IsZero() && (bounds.first.IsZero() || at.Before(bounds.first)) {
			bounds.first = at
		}
		if at := catalogTime(row.LatestActivityAt); at.After(bounds.last) {
			bounds.last = at
		}
		return bounds
	}
	observed := make(map[kustoSearchRunIdentity]sampleBounds, len(samples))
	series := make(map[seriesKey]sampleBounds, len(samples))
	clusters := make(map[kustoSearchRunIdentity]string, len(candidates))
	ambiguous := make(map[kustoSearchRunIdentity]bool)
	for _, rows := range [][]KustoMetricRow{candidates, samples, evidence} {
		for _, row := range rows {
			key := kustoSearchRunKey(row, true)
			cluster := strings.TrimSpace(row.Cluster)
			if previous, ok := clusters[key]; ok && previous != cluster {
				ambiguous[key] = true
			} else {
				clusters[key] = cluster
			}
			if row.AmbiguousCluster {
				ambiguous[key] = true
			}
		}
	}
	for _, row := range samples {
		key := kustoSearchRunKey(row, true)
		observed[key] = extend(observed[key], row)
		for _, bounds := range row.parsedStoreBounds {
			metric := seriesKey{run: key, metric: row.MetricName, store: bounds.StoreID}
			series[metric] = extend(series[metric], KustoMetricRow{FirstActivityAt: bounds.First, LatestActivityAt: bounds.Last})
		}
	}
	inWindow := func(raw string) bool {
		at := catalogTime(raw)
		return !at.IsZero() && !at.Before(start) && at.Before(end)
	}
	eligible := candidates[:0]
	incomplete := make(map[kustoSearchRunIdentity]bool)
	missingEndpoint := func(bounds sampleBounds, first, last string) bool {
		return (inWindow(first) && (bounds.first.IsZero() || bounds.first.After(catalogTime(first)))) ||
			(inWindow(last) && bounds.last.Before(catalogTime(last)))
	}
	for _, row := range evidence {
		key := kustoSearchRunKey(row, true)
		if !ambiguous[key] && missingEndpoint(series[seriesKey{
			run: key, metric: row.MetricName, store: row.SourceStoreID,
		}], row.FirstActivityAt, row.LatestActivityAt) {
			incomplete[key] = true
		}
	}
	for _, row := range candidates {
		key := kustoSearchRunKey(row, true)
		if ambiguous[key] {
			continue
		}
		bounds, hasSamples := observed[key]
		firstKnown := inWindow(row.FirstMetricAt)
		lastKnown := inWindow(row.LatestMetricAt)
		if missingEndpoint(bounds, row.FirstMetricAt, row.LatestMetricAt) {
			incomplete[key] = true
		}
		if hasSamples {
			eligible = append(eligible, row)
			continue
		}
		lifecycleStart := catalogTime(firstNonEmptyString(row.PodStartTime, row.CreatedTime, row.SubmitTime))
		coveredByLifecycle := false
		if row.HasLifecycle && !lifecycleStart.IsZero() && lifecycleStart.Before(end) {
			for _, raw := range []string{row.LatestObservationAt, row.CompletionTime, row.TerminalAt} {
				if at := catalogTime(raw); !at.Before(lifecycleStart) && !at.Before(start) {
					coveredByLifecycle = true
					break
				}
			}
		}
		if firstKnown || lastKnown || incomplete[key] || coveredByLifecycle ||
			inWindow(row.CreatedTime) || inWindow(row.SubmitTime) || inWindow(row.PodStartTime) ||
			inWindow(row.CompletionTime) || inWindow(row.TerminalAt) || inWindow(row.LatestObservationAt) ||
			inWindow(row.FirstActivityAt) || inWindow(row.LatestActivityAt) {
			eligible = append(eligible, row)
		}
	}
	listed := samples[:0]
	for _, row := range samples {
		key := kustoSearchRunKey(row, true)
		if !isKustoRunStatusMetric(row) && !incomplete[key] && !ambiguous[key] {
			listed = append(listed, row)
		}
	}
	var warnings []string
	if len(incomplete) != 0 {
		warnings = append(warnings, catalogWindowCoverageWarning)
	}
	if len(ambiguous) != 0 {
		warnings = append(warnings, catalogWindowClusterWarning)
	}
	return eligible, listed, len(incomplete) != 0 || len(ambiguous) != 0, warnings
}

func (s KustoSource) catalogMetricRowsForRuns(ctx context.Context, projects []string, opts expstore.RunSearchOptions, runs []KustoMetricRow) (catalogMetricRows, error) {
	listed, err := s.readCatalogSeries(ctx, projects, opts, runs)
	if err != nil {
		return catalogMetricRows{}, err
	}
	metrics := catalogMetricRows{listed: listed}
	if opts.ExactRead {
		return metrics, nil
	}
	evidenceRuns := runs
	if opts.Start.IsZero() {
		evidenceRuns = nil
		for _, row := range runs {
			if normalizeKustoLifecycle(row.State) == "succeeded" {
				evidenceRuns = append(evidenceRuns, row)
			}
		}
	}
	if len(evidenceRuns) == 0 {
		return metrics, nil
	}
	// The range controls membership, display, and explicit filters, not the
	// retained success gates of a run that already belongs to this page.
	retained, err := s.readCatalogSeriesBatch(ctx, projects, expstore.RunSearchOptions{ExactRead: true}, evidenceRuns, true)
	if err != nil {
		return catalogMetricRows{}, fmt.Errorf("read retained Kusto success evidence: %w", err)
	}
	if !opts.Start.IsZero() {
		metrics.evidence = retained
	}
	metrics.retained = catalogMetricSummariesByRun(retained)
	for _, row := range evidenceRuns {
		key := kustoSearchRunKey(row, true)
		if _, ok := metrics.retained[key]; !ok {
			metrics.retained[key] = nil
		}
	}
	return metrics, nil
}

func (s KustoSource) readCatalogSeries(ctx context.Context, projects []string, opts expstore.RunSearchOptions, runs []KustoMetricRow) ([]KustoMetricRow, error) {
	return s.readCatalogSeriesBatch(ctx, projects, opts, runs, false)
}

func (s KustoSource) readCatalogSeriesBatch(ctx context.Context, projects []string, opts expstore.RunSearchOptions, runs []KustoMetricRow, retained bool) ([]KustoMetricRow, error) {
	const batchSize = 1000
	keys := make([]kustoSearchRunIdentity, 0, len(runs))
	seen := make(map[kustoSearchRunIdentity]bool, len(runs))
	successful := make(map[kustoSearchRunIdentity]bool, len(runs))
	for _, row := range runs {
		key := kustoSearchRunKey(row, true)
		if strings.TrimSpace(row.ExperimentID) == "" || key.project == "" || key.runID == "" {
			return nil, fmt.Errorf("Kusto catalog series requires a complete project, experiment, and run identity")
		}
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
		if normalizeKustoLifecycle(row.State) == "succeeded" {
			successful[key] = true
		}
	}
	var out []KustoMetricRow
	for batch := range slices.Chunk(keys, batchSize) {
		runIDs := make([]string, 0, len(batch))
		identities := make([]expkusto.CatalogRunIdentity, 0, len(batch))
		var successIdentities []expkusto.CatalogRunIdentity
		selected := make(map[kustoSearchRunIdentity]bool, len(batch))
		for _, key := range batch {
			identity := expkusto.CatalogRunIdentity{Project: key.project, ExperimentID: key.experimentID, RunID: key.runID, RunGroupID: &key.runGroupID}
			if s.WorkspaceID == "" {
				identity.WorkspaceID = &key.workspaceID
			}
			identities = append(identities, identity)
			if successful[key] {
				successIdentities = append(successIdentities, identity)
			}
			runIDs = append(runIDs, key.runID)
			selected[key] = true
		}
		buildQuery := expkusto.BuildSeriesCatalogQuery
		if !opts.Start.IsZero() {
			buildQuery = expkusto.BuildWindowSeriesCatalogQuery
		} else if retained && len(successIdentities) > 0 {
			buildQuery = func(opts expkusto.CatalogQueryOptions) (string, error) {
				return expkusto.BuildRetainedSeriesCatalogQuery(opts, successIdentities)
			}
		}
		query, err := buildQuery(expkusto.CatalogQueryOptions{
			WorkspaceID: s.WorkspaceID, Projects: projects, RunIDs: catalogUniqueSortedStrings(runIDs), RunIdentities: identities,
			Since: opts.Since, Start: opts.Start, End: opts.End, ExactRun: opts.ExactRead, Limit: batchSize,
		})
		if err != nil {
			return nil, err
		}
		rows, err := s.executeKustoQueryCommand(ctx, query)
		if err != nil {
			if !opts.Start.IsZero() {
				return nil, fmt.Errorf("window metric query failed; verify that %s is deployed and accessible: %w", exptelemetry.WindowMetricEventRowsFunction, err)
			}
			return nil, err
		}
		if err := validateKustoCatalogRowsScope(rows, s.WorkspaceID, projects); err != nil {
			return nil, err
		}
		for _, row := range rows {
			if strings.TrimSpace(row.ExperimentID) != "" && selected[kustoSearchRunKey(row, true)] {
				if row.StoreBounds != "" {
					if err := json.Unmarshal([]byte(row.StoreBounds), &row.parsedStoreBounds); err != nil {
						return nil, fmt.Errorf("decode window source-store coverage: %w", err)
					}
				}
				out = append(out, row)
			}
		}
	}
	return out, nil
}

func catalogRunsAfterCursor(runs []expstore.RunSearchRun, cursorAt, cursorID string, cursorGroup *string) []expstore.RunSearchRun {
	cursorTime := catalogTime(cursorAt)
	if cursorTime.IsZero() {
		return runs
	}
	cursorProject, cursorRun := catalogCursorParts(cursorID)
	filtered := runs[:0]
	for _, run := range runs {
		runTime := catalogTime(run.CreatedAt)
		groupAfter := cursorGroup != nil && strings.TrimSpace(run.RunGroupID) > *cursorGroup
		if runTime.Before(cursorTime) || (runTime.Equal(cursorTime) &&
			(run.Project > cursorProject || (run.Project == cursorProject &&
				(run.RunID > cursorRun || (run.RunID == cursorRun && groupAfter))))) {
			filtered = append(filtered, run)
		}
	}
	return filtered
}

func catalogExperimentsAfterCursor(experiments []expstore.ExperimentSummary, cursorAt, cursorID string) []expstore.ExperimentSummary {
	filtered := experiments[:0]
	for _, experiment := range experiments {
		if catalogExperimentAfterCursor(experiment, cursorAt, cursorID) {
			filtered = append(filtered, experiment)
		}
	}
	return filtered
}

func catalogExperimentAfterCursor(experiment expstore.ExperimentSummary, cursorAt, cursorID string) bool {
	cursorTime := catalogTime(cursorAt)
	if cursorTime.IsZero() {
		return true
	}
	project, id := catalogCursorParts(cursorID)
	at := catalogTime(experiment.LatestRunAt)
	return at.Before(cursorTime) || (at.Equal(cursorTime) &&
		(experiment.Project > project || (experiment.Project == project && experiment.ExperimentID > id)))
}

func validateKustoCatalogRowsScope(rows []KustoMetricRow, workspace string, projects []string) error {
	workspace = strings.TrimSpace(workspace)
	allowedProjects := map[string]bool{}
	for _, project := range projects {
		allowedProjects[strings.TrimSpace(project)] = true
	}
	for _, row := range rows {
		if workspace != "" && strings.TrimSpace(row.WorkspaceID) != workspace {
			return fmt.Errorf("Kusto typed catalog response contained workspace %q outside configured scope", row.WorkspaceID)
		}
		if len(allowedProjects) > 0 && !allowedProjects[strings.TrimSpace(row.Project)] {
			return fmt.Errorf("Kusto typed catalog response contained project %q outside configured scope", row.Project)
		}
	}
	return nil
}

func catalogRunSearchRuns(runRows []KustoMetricRow, metricRows catalogMetricRows, opts expstore.RunSearchOptions) []expstore.RunSearchRun {
	metricsByRun := catalogMetricSummariesByRun(metricRows.listed)
	out := make([]expstore.RunSearchRun, 0, len(runRows))
	seen := map[kustoSearchRunIdentity]bool{}
	for _, row := range runRows {
		key := kustoSearchRunKey(row, true)
		if row.RunID == "" || seen[key] {
			continue
		}
		seen[key] = true
		state := normalizeKustoLifecycle(row.State)
		lifecycle := state
		if lifecycle == "" {
			if row.HasLifecycle {
				lifecycle = "pending"
			} else if row.HasMetrics {
				lifecycle = "running"
			} else {
				lifecycle = "incomplete"
			}
		}
		reasons := catalogCompactStrings([]string{row.Reason, row.Message})
		successful := lifecycle == "succeeded"
		if len(reasons) == 0 && successful {
			reasons = []string{"run catalog state succeeded"}
		}
		run := expstore.RunSearchRun{
			RunRecord: expstore.RunRecord{
				RunID: row.RunID, Project: row.Project, ExperimentID: row.ExperimentID,
				RunGroupID: row.RunGroupID, State: firstNonEmptyString(state, lifecycle),
				CreatedAt: firstNonEmptyString(row.CreatedTime, row.SubmitTime, row.FirstActivityAt, row.LatestActivityAt),
				StartedAt: row.PodStartTime, CompletedAt: firstNonEmptyString(row.CompletionTime, row.TerminalAt),
				ConfigHash: row.ConfigHash, CodeSHA: row.CodeSHA, ImageDigest: row.ImageDigest,
				ResultURI: row.ResultScope,
			},
			LifecycleState: lifecycle,
			Successful:     successful,
			SuccessReasons: reasons,
			Tags:           kustoRowTags(row),
			MetricNames:    metricSummaryNames(metricsByRun[key]),
			Metrics:        metricsByRun[key],
		}
		if lifecycle == "succeeded" {
			successMetrics := run.Metrics
			if retained, ok := metricRows.retained[key]; ok {
				successMetrics = retained
			}
			classification := expstore.ClassifyRun(run.RunRecord, run.Tags, successMetrics, expstore.SuccessOptions{
				Tags: run.Tags, MinStep: opts.MinStep,
			})
			run.LifecycleState = classification.LifecycleState
			run.Successful = classification.Successful
			run.SuccessReasons = classification.Reasons
		}
		if kustoRunSearchMatches(run, opts) {
			out = append(out, run)
		}
	}
	return out
}

func catalogMetricSummariesByRun(rows []KustoMetricRow) map[kustoSearchRunIdentity][]expstore.MetricSummaryRecord {
	out := map[kustoSearchRunIdentity][]expstore.MetricSummaryRecord{}
	for _, row := range rows {
		if row.RunID == "" || row.MetricName == "" {
			continue
		}
		latestStep := row.LatestStep
		if latestStep == nil && row.SampleCount == 0 {
			step := row.Step
			latestStep = &step
		}
		summary := expstore.MetricSummaryRecord{
			FileID:         firstNonEmptyString(row.MetricFileID, "kusto:"+row.RunID),
			RunID:          row.RunID,
			Project:        row.Project,
			RunGroupID:     row.RunGroupID,
			MetricName:     row.MetricName,
			Count:          row.SampleCount,
			FiniteCount:    row.FiniteCount,
			NonFiniteCount: row.SampleCount - row.FiniteCount,
			MinStep:        row.MinStep,
			MaxStep:        row.MaxStep,
			LatestStep:     latestStep,
			UpdatedAt:      firstNonEmptyString(row.LatestActivityAt, row.WallTime),
			LatestFileID:   row.MetricFileID,
		}
		if row.LatestValue != nil {
			summary.LatestValue = *row.LatestValue
		} else {
			summary.LatestValue = row.Value
		}
		if row.MaxValue != nil {
			summary.MaxValue = *row.MaxValue
		}
		key := kustoSearchRunKey(row, true)
		out[key] = append(out[key], summary)
	}
	for key := range out {
		sort.Slice(out[key], func(i, j int) bool { return out[key][i].MetricName < out[key][j].MetricName })
	}
	return out
}

func catalogExperimentKey(project, experimentID string) string {
	return strings.TrimSpace(project) + "\x00" + strings.TrimSpace(experimentID)
}

func catalogTargetType(opts expstore.RunSearchOptions) string {
	if strings.TrimSpace(opts.ExactExperimentID) != "" {
		return "experiment"
	}
	return "auto"
}

func catalogCursorParts(cursorID string) (string, string) {
	project, id, _ := strings.Cut(cursorID, "\x00")
	return strings.TrimSpace(project), strings.TrimSpace(id)
}

type catalogPageCursor struct {
	At      string
	Project string
	ID      string
	Group   string
}

func catalogRunPageCursor(rows []KustoMetricRow) catalogPageCursor {
	cursors := make([]catalogPageCursor, 0, len(rows))
	for _, row := range rows {
		cursors = append(cursors, catalogPageCursor{
			At:      firstNonEmptyString(row.CreatedTime, row.SubmitTime, row.FirstActivityAt, row.LatestActivityAt),
			Project: strings.TrimSpace(row.Project), ID: strings.TrimSpace(row.RunID), Group: strings.TrimSpace(row.RunGroupID),
		})
	}
	sort.Slice(cursors, func(i, j int) bool {
		left, right := catalogTime(cursors[i].At), catalogTime(cursors[j].At)
		if !left.Equal(right) {
			return left.After(right)
		}
		if cursors[i].Project != cursors[j].Project {
			return cursors[i].Project < cursors[j].Project
		}
		if cursors[i].ID != cursors[j].ID {
			return cursors[i].ID < cursors[j].ID
		}
		return cursors[i].Group < cursors[j].Group
	})
	return cursors[len(cursors)-1]
}

func catalogExperimentCursors(rows []KustoMetricRow) []catalogPageCursor {
	byExperiment := map[string]catalogPageCursor{}
	for _, row := range rows {
		key := strings.TrimSpace(row.Project) + "\x00" + strings.TrimSpace(row.ExperimentID)
		cursor, exists := byExperiment[key]
		if !exists || catalogTime(row.LatestActivityAt).After(catalogTime(cursor.At)) {
			cursor = catalogPageCursor{
				At: row.LatestActivityAt, Project: strings.TrimSpace(row.Project), ID: strings.TrimSpace(row.ExperimentID),
			}
			byExperiment[key] = cursor
		}
	}
	cursors := make([]catalogPageCursor, 0, len(byExperiment))
	for _, cursor := range byExperiment {
		cursors = append(cursors, cursor)
	}
	sort.Slice(cursors, func(i, j int) bool {
		left, right := catalogTime(cursors[i].At), catalogTime(cursors[j].At)
		if !left.Equal(right) {
			return left.After(right)
		}
		if cursors[i].Project != cursors[j].Project {
			return cursors[i].Project < cursors[j].Project
		}
		return cursors[i].ID < cursors[j].ID
	})
	return cursors
}

func catalogCompactStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}

func catalogUniqueSortedStrings(values []string) []string {
	seen := map[string]bool{}
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			seen[value] = true
		}
	}
	out := make([]string, 0, len(seen))
	for value := range seen {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func LoadKustoMetricRows(path string) ([]KustoMetricRow, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseKustoMetricRows(raw)
}

func ParseKustoMetricRows(raw []byte) ([]KustoMetricRow, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, nil
	}
	if raw[0] == '[' {
		if rows, ok, err := parseKustoFrameArray(raw); ok || err != nil {
			return rows, err
		}
		var rows []KustoMetricRow
		if err := json.Unmarshal(raw, &rows); err != nil {
			return nil, err
		}
		return rows, nil
	}
	if raw[0] == '{' && json.Valid(raw) {
		rows, err := parseKustoMetricRowsObject(raw)
		if err != nil {
			return nil, err
		}
		return rows, nil
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	rows := []KustoMetricRow{}
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var row KustoMetricRow
		if err := json.Unmarshal(line, &row); err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, scanner.Err()
}

func parseKustoMetricRowsObject(raw []byte) ([]KustoMetricRow, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	for _, pair := range []struct {
		rowsKey    string
		columnsKey string
	}{
		{rowsKey: "Rows", columnsKey: "Columns"},
		{rowsKey: "rows", columnsKey: "columns"},
	} {
		if value, ok := obj[pair.rowsKey]; ok {
			if columnRaw, hasColumns := obj[pair.columnsKey]; hasColumns {
				columns, err := parseKustoColumns(columnRaw)
				if err != nil {
					return nil, err
				}
				var rawRows []json.RawMessage
				if err := json.Unmarshal(value, &rawRows); err != nil {
					return nil, err
				}
				return parseKustoTableRows(columns, rawRows)
			}
			rows, err := parseKustoObjectRows(value)
			if err != nil {
				return nil, err
			}
			return rows, nil
		}
	}
	for _, key := range []string{"Tables", "tables"} {
		if value, ok := obj[key]; ok {
			rows, err := parseKustoTables(value)
			if err != nil {
				return nil, err
			}
			return rows, nil
		}
	}
	var row KustoMetricRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, err
	}
	if row.RunID == "" && row.MetricName == "" {
		return nil, fmt.Errorf("Kusto JSON object did not contain rows, Tables, or a metric row")
	}
	return []KustoMetricRow{row}, nil
}

func parseKustoObjectRows(raw json.RawMessage) ([]KustoMetricRow, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var rows []KustoMetricRow
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	return rows, nil
}

func parseKustoTables(raw json.RawMessage) ([]KustoMetricRow, error) {
	var tables []struct {
		TableName string            `json:"TableName"`
		Name      string            `json:"name"`
		Columns   []kustoColumnSpec `json:"Columns"`
		Rows      []json.RawMessage `json:"Rows"`
	}
	if err := json.Unmarshal(raw, &tables); err != nil {
		return nil, err
	}
	for _, table := range tables {
		if table.TableName != "" && table.TableName != "PrimaryResult" {
			continue
		}
		return parseKustoTableRows(table.Columns, table.Rows)
	}
	if len(tables) == 0 {
		return nil, nil
	}
	return parseKustoTableRows(tables[0].Columns, tables[0].Rows)
}

type kustoResponseFrame struct {
	FrameType string            `json:"FrameType"`
	TableKind string            `json:"TableKind"`
	TableName string            `json:"TableName"`
	TableId   *int              `json:"TableId"`
	Columns   []kustoColumnSpec `json:"Columns"`
	Rows      []json.RawMessage `json:"Rows"`
	HasErrors bool              `json:"HasErrors"`
	Cancelled bool              `json:"Cancelled"`
}

func parseKustoFrameArray(raw []byte) ([]KustoMetricRow, bool, error) {
	var frames []kustoResponseFrame
	if err := json.Unmarshal(raw, &frames); err != nil {
		return nil, false, nil
	}
	if len(frames) == 0 || frames[0].FrameType == "" {
		return nil, false, nil
	}
	if err := kustoFrameCompletionError(frames); err != nil {
		return nil, true, err
	}
	for _, frame := range frames {
		if frame.FrameType != "DataTable" {
			continue
		}
		if frame.TableKind != "" && frame.TableKind != "PrimaryResult" {
			continue
		}
		if frame.TableName != "" && frame.TableName != "PrimaryResult" && frame.TableKind == "" {
			continue
		}
		rows, err := parseKustoTableRows(frame.Columns, frame.Rows)
		return rows, true, err
	}
	for i, frame := range frames {
		if frame.FrameType != "TableHeader" {
			continue
		}
		if frame.TableKind != "" && frame.TableKind != "PrimaryResult" {
			continue
		}
		var rawRows []json.RawMessage
		for _, next := range frames[i+1:] {
			if next.FrameType == "TableFragment" && sameKustoTableID(next.TableId, frame.TableId) {
				rawRows = append(rawRows, next.Rows...)
				continue
			}
			if next.FrameType == "TableCompletion" && sameKustoTableID(next.TableId, frame.TableId) {
				break
			}
		}
		rows, err := parseKustoTableRows(frame.Columns, rawRows)
		return rows, true, err
	}
	return nil, true, fmt.Errorf("Kusto query response did not contain a PrimaryResult table")
}

func kustoFrameCompletionError(frames []kustoResponseFrame) error {
	for _, frame := range frames {
		if frame.FrameType != "DataSetCompletion" {
			continue
		}
		if frame.Cancelled {
			return fmt.Errorf("Kusto query was cancelled")
		}
		if frame.HasErrors {
			return fmt.Errorf("Kusto query response reported errors")
		}
	}
	return nil
}

func sameKustoTableID(a, b *int) bool {
	if a == nil || b == nil {
		return true
	}
	return *a == *b
}

type kustoColumnSpec struct {
	ColumnName string `json:"ColumnName"`
	Name       string `json:"name"`
}

func parseKustoColumns(raw json.RawMessage) ([]kustoColumnSpec, error) {
	var specs []kustoColumnSpec
	if err := json.Unmarshal(raw, &specs); err == nil && len(specs) > 0 {
		return specs, nil
	}
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return nil, err
	}
	specs = make([]kustoColumnSpec, 0, len(names))
	for _, name := range names {
		specs = append(specs, kustoColumnSpec{ColumnName: name})
	}
	return specs, nil
}

func (c kustoColumnSpec) name() string {
	if c.ColumnName != "" {
		return c.ColumnName
	}
	return c.Name
}

func parseKustoTableRows(columns []kustoColumnSpec, rawRows []json.RawMessage) ([]KustoMetricRow, error) {
	rows := make([]KustoMetricRow, 0, len(rawRows))
	names := make([]string, 0, len(columns))
	for _, column := range columns {
		name := column.name()
		if strings.EqualFold(name, "OneApiErrors") {
			return nil, fmt.Errorf("Kusto query returned a partial failure")
		}
		names = append(names, name)
	}
	for _, raw := range rawRows {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			continue
		}
		if raw[0] == '{' {
			var row KustoMetricRow
			if err := json.Unmarshal(raw, &row); err != nil {
				return nil, err
			}
			rows = append(rows, row)
			continue
		}
		var values []any
		if err := json.Unmarshal(raw, &values); err != nil {
			return nil, err
		}
		if len(values) > len(names) {
			return nil, fmt.Errorf("Kusto row has %d values but only %d columns", len(values), len(names))
		}
		rowMap := map[string]any{}
		for i, value := range values {
			if i >= len(names) || names[i] == "" {
				continue
			}
			rowMap[names[i]] = value
		}
		row, err := decodeKustoMetricRowMap(rowMap)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func decodeKustoMetricRowMap(rowMap map[string]any) (KustoMetricRow, error) {
	raw, err := json.Marshal(rowMap)
	if err != nil {
		return KustoMetricRow{}, err
	}
	var row KustoMetricRow
	if err := json.Unmarshal(raw, &row); err != nil {
		return KustoMetricRow{}, err
	}
	return row, nil
}

func (s KustoSource) loadRows(ctx context.Context, opts Options) ([]KustoMetricRow, error) {
	if len(s.Metrics) > 0 {
		return s.Metrics, nil
	}
	if s.hasRemoteQuery() {
		return s.runKustoQueryCommand(ctx, opts)
	}
	if strings.TrimSpace(s.MetricsFile) != "" {
		return LoadKustoMetricRows(s.MetricsFile)
	}
	return nil, nil
}

func (s KustoSource) loadSnapshotRows(ctx context.Context, opts Options) ([]KustoMetricRow, error) {
	if opts.Mode == SnapshotModeSummary && s.shouldQueryMetricCatalog(opts) {
		return s.runKustoMetricOptionsCommand(ctx, opts)
	}
	return s.loadRows(ctx, opts)
}

func (s KustoSource) loadRowsForMetricOptions(ctx context.Context, opts Options) ([]KustoMetricRow, error) {
	if len(s.Metrics) > 0 || !s.hasRemoteQuery() {
		return nil, nil
	}
	if strings.TrimSpace(opts.Metric) == "" {
		return nil, nil
	}
	return s.runKustoMetricOptionsCommand(ctx, opts)
}

func (s KustoSource) loadRowsForExperimentSearch(ctx context.Context, opts expstore.ExperimentSearchOptions) ([]KustoMetricRow, []string, error) {
	if len(s.Metrics) > 0 {
		return s.Metrics, nil, nil
	}
	if s.hasRemoteQuery() {
		rows, err := s.runKustoExperimentSearchCommand(ctx, opts)
		return rows, nil, err
	}
	if strings.TrimSpace(s.MetricsFile) != "" {
		rows, err := LoadKustoMetricRows(s.MetricsFile)
		return rows, nil, err
	}
	return nil, []string{"source=kusto has no --kusto-metrics-file, --kusto-endpoint, or --kusto-query-command configured"}, nil
}

func (s KustoSource) shouldQueryMetricCatalog(opts Options) bool {
	return strings.TrimSpace(opts.Metric) != "" &&
		len(s.Metrics) == 0 &&
		s.hasRemoteQuery()
}

func (s KustoSource) loadRowsForRunSearch(ctx context.Context, opts expstore.RunSearchOptions) ([]KustoMetricRow, []string, error) {
	if len(s.Metrics) > 0 {
		return s.Metrics, nil, nil
	}
	if s.hasRemoteQuery() {
		searchOpts := expstore.ExperimentSearchOptions{
			Target:      opts.Target,
			Project:     opts.Project,
			MetricNames: opts.MetricNames,
			Since:       opts.Since,
			Start:       opts.Start,
			End:         opts.End,
			Limit:       opts.Limit,
		}
		rows, err := s.runKustoExperimentSearchCommand(ctx, searchOpts)
		return rows, nil, err
	}
	if strings.TrimSpace(s.MetricsFile) != "" {
		rows, err := LoadKustoMetricRows(s.MetricsFile)
		return rows, nil, err
	}
	return nil, []string{"source=kusto has no --kusto-metrics-file, --kusto-endpoint, or --kusto-query-command configured"}, nil
}

func (s KustoSource) runKustoQueryCommand(ctx context.Context, opts Options) ([]KustoMetricRow, error) {
	projects, err := s.rawProjectScope(ctx, opts.Project)
	if err != nil {
		return nil, err
	}
	targetPoints := s.TargetPoints
	if targetPoints == 0 {
		targetPoints = expkusto.DefaultTargetPoints
	}
	query, err := expkusto.BuildMetricsQuery(expkusto.MetricsQueryOptions{
		WorkspaceID:  s.WorkspaceID,
		Projects:     projects,
		Target:       opts.Target,
		TargetType:   "auto",
		MetricNames:  metricNamesWithKustoRunStatus(metricNameFilter(opts.Metric)),
		Since:        s.effectiveTargetSince(),
		Ingestion:    s.Ingestion,
		TargetPoints: targetPoints,
	})
	if err != nil {
		return nil, err
	}
	return s.executeKustoQueryCommand(ctx, query)
}

func (s KustoSource) runKustoSeriesCommandForSource(ctx context.Context, opts SeriesOptions, typed bool) ([]KustoMetricRow, error) {
	query, err := s.buildKustoSeriesQueryForSource(ctx, opts, false, typed)
	if err != nil {
		return nil, err
	}
	return s.executeKustoQueryCommand(ctx, query)
}

func (s KustoSource) buildKustoSeriesQuery(ctx context.Context, opts SeriesOptions, raw bool) (string, error) {
	return s.buildKustoSeriesQueryForSource(ctx, opts, raw, false)
}

func (s KustoSource) buildKustoSeriesQueryForSource(ctx context.Context, opts SeriesOptions, raw, typed bool) (string, error) {
	projects, err := s.rawProjectScope(ctx, opts.Project)
	if err != nil {
		return "", err
	}
	runIDs := []string{}
	if opts.RunID != "" {
		runIDs = append(runIDs, opts.RunID)
	}
	targetPoints := max(opts.MaxPoints, expkusto.MinTargetPoints)
	queryOptions := expkusto.MetricsQueryOptions{
		WorkspaceID:                 s.WorkspaceID,
		Projects:                    projects,
		Target:                      opts.Target,
		TargetType:                  "auto",
		RunIDs:                      runIDs,
		MetricNames:                 []string{opts.Metric},
		StartStep:                   opts.StartStep,
		EndStep:                     opts.EndStep,
		Since:                       s.effectiveTargetSince(),
		Ingestion:                   s.Ingestion,
		TargetPoints:                targetPoints,
		Raw:                         raw,
		IncludeValidationMilestones: !raw,
	}
	if opts.ExactRun {
		// The run identity was resolved under the authorized scope, so read
		// it by that identity rather than the request's target alias and
		// without the relative discovery lookback.
		queryOptions.Since = ""
		queryOptions.ExactRun = true
		queryOptions.ExactRunGroupID = opts.ExactRunGroupID
		queryOptions.ExactExperimentID = opts.ExperimentID
	}
	var query string
	if typed {
		query, err = expkusto.BuildTypedMetricsQuery(queryOptions)
	} else {
		query, err = expkusto.BuildMetricsQuery(queryOptions)
	}
	if err != nil {
		return "", err
	}
	return query, nil
}

func (s KustoSource) runKustoMetricOptionsCommand(ctx context.Context, opts Options) ([]KustoMetricRow, error) {
	projects, err := s.rawProjectScope(ctx, opts.Project)
	if err != nil {
		return nil, err
	}
	targetPoints := s.TargetPoints
	if targetPoints == 0 {
		targetPoints = expkusto.DefaultTargetPoints
	}
	query, err := expkusto.BuildExperimentSearchQuery(expkusto.MetricsQueryOptions{
		WorkspaceID:  s.WorkspaceID,
		Projects:     projects,
		Target:       opts.Target,
		TargetType:   "auto",
		Since:        s.effectiveTargetSince(),
		Ingestion:    s.Ingestion,
		TargetPoints: targetPoints,
	})
	if err != nil {
		return nil, err
	}
	rows, err := s.executeKustoQueryCommand(ctx, query)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (s KustoSource) runKustoExperimentSearchCommand(ctx context.Context, opts expstore.ExperimentSearchOptions) ([]KustoMetricRow, error) {
	projects, err := s.rawProjectScope(ctx, opts.Project)
	if err != nil {
		return nil, err
	}
	targetPoints := s.TargetPoints
	if targetPoints == 0 {
		targetPoints = expkusto.DefaultTargetPoints
	}
	since := opts.Since
	if strings.TrimSpace(since) == "" && opts.Start.IsZero() {
		since = s.effectiveDiscoverySince()
	}
	query, err := expkusto.BuildExperimentSearchQuery(expkusto.MetricsQueryOptions{
		WorkspaceID:  s.WorkspaceID,
		Projects:     projects,
		Target:       opts.Target,
		MetricNames:  metricNamesWithKustoRunStatus(opts.MetricNames),
		Since:        since,
		Start:        opts.Start,
		End:          opts.End,
		Ingestion:    s.Ingestion,
		TargetPoints: targetPoints,
		Limit:        opts.Limit,
	})
	if err != nil {
		return nil, err
	}
	return s.executeKustoQueryCommand(ctx, query)
}

func (s KustoSource) executeKustoQueryCommand(ctx context.Context, query string) ([]KustoMetricRow, error) {
	if strings.TrimSpace(s.QueryCommand) == "" && s.NativeQuery != nil {
		raw, err := s.NativeQuery(ctx, query)
		if err != nil {
			return nil, fmt.Errorf("execute Kusto query: %w", err)
		}

		rows, err := ParseKustoMetricRows([]byte(raw))
		if err != nil {
			return nil, fmt.Errorf("parse Kusto query output: %w", err)
		}
		return rows, nil
	}
	endpoint := firstNonEmptyString(s.Endpoint, expkusto.DefaultEndpoint)
	database := firstNonEmptyString(s.Database, expkusto.DefaultDatabase)
	args, queryInArgs := expandKustoCommandArgs(s.QueryArgs, endpoint, database, query)
	var stdin io.Reader
	if !queryInArgs {
		stdin = strings.NewReader(query)
	}
	out, stderr, err := kustoquery.RunCommand(ctx, s.QueryCommand, args, stdin)
	if err != nil {
		if stderr != "" {
			return nil, fmt.Errorf("execute Kusto query command: %w: %s", err, stderr)
		}
		return nil, fmt.Errorf("execute Kusto query command: %w", err)
	}
	rows, err := ParseKustoMetricRows(out)
	if err != nil {
		return nil, fmt.Errorf("parse Kusto query command output: %w", err)
	}
	return rows, nil
}

func expandKustoCommandArgs(args []string, endpoint, database, query string) ([]string, bool) {
	out := make([]string, 0, len(args))
	queryInArgs := false
	for _, arg := range args {
		replaced := strings.ReplaceAll(arg, "{endpoint}", endpoint)
		replaced = strings.ReplaceAll(replaced, "{database}", database)
		if strings.Contains(replaced, "{query}") {
			queryInArgs = true
			replaced = strings.ReplaceAll(replaced, "{query}", query)
		}
		out = append(out, replaced)
	}
	return out, queryInArgs
}

func metricNameFilter(metric string) []string {
	metric = strings.TrimSpace(metric)
	if metric == "" {
		return nil
	}
	return []string{metric}
}

func metricNamesWithKustoRunStatus(metricNames []string) []string {
	if len(metricNames) == 0 {
		return nil
	}
	out := make([]string, 0, len(metricNames)+1)
	seen := map[string]bool{}
	for _, metricName := range metricNames {
		metricName = strings.TrimSpace(metricName)
		if metricName == "" || seen[metricName] {
			continue
		}
		seen[metricName] = true
		out = append(out, metricName)
	}
	if !seen[expkusto.RunStatusMetricName] {
		out = append(out, expkusto.RunStatusMetricName)
	}
	return out
}

func (s KustoSource) effectiveProjectScope(requestProject string) []string {
	requestProject = strings.TrimSpace(requestProject)
	allowed := normalizeProjectList(s.AllowedProjects)
	if len(allowed) == 0 {
		if requestProject == "" {
			return nil
		}
		return []string{requestProject}
	}
	if requestProject == "" {
		return allowed
	}
	for _, project := range allowed {
		if project == requestProject {
			return []string{requestProject}
		}
	}
	return []string{noAllowedKustoProjectMatch}
}

func (s KustoSource) rawProjectScope(_ context.Context, requestProject string) ([]string, error) {
	requestProject = strings.TrimSpace(requestProject)
	allowed := normalizeProjectList(s.AllowedProjects)
	if requestProject == "" {
		if len(allowed) > 0 {
			return allowed, nil
		}
		return nil, nil
	}
	if !kustoProjectAllowed(requestProject, allowed) {
		return []string{noAllowedKustoProjectMatch}, nil
	}
	return []string{requestProject}, nil
}

func kustoProjectAllowed(project string, allowed []string) bool {
	project = strings.TrimSpace(project)
	if project == "" {
		return false
	}
	if len(allowed) == 0 {
		return true
	}
	for _, candidate := range allowed {
		if candidate == project {
			return true
		}
	}
	return false
}

func normalizeProjectList(values []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func filterKustoRowsByProjects(rows []KustoMetricRow, projects []string) []KustoMetricRow {
	projects = normalizeProjectList(projects)
	if len(projects) == 0 {
		return rows
	}
	allowed := map[string]bool{}
	for _, project := range projects {
		allowed[project] = true
	}
	out := make([]KustoMetricRow, 0, len(rows))
	for _, row := range rows {
		if allowed[strings.TrimSpace(row.Project)] {
			out = append(out, row)
		}
	}
	return out
}

func filterKustoRowsByWorkspace(rows []KustoMetricRow, workspaceID string) []KustoMetricRow {
	workspaceID = strings.TrimSpace(workspaceID)
	if workspaceID == "" {
		return rows
	}
	out := make([]KustoMetricRow, 0, len(rows))
	for _, row := range rows {
		if row.WorkspaceID = kustoRowWorkspace(row); row.WorkspaceID == workspaceID {
			out = append(out, row)
		}
	}
	return out
}

func kustoRowWorkspace(row KustoMetricRow) string {
	if workspace := strings.TrimSpace(row.WorkspaceID); workspace != "" {
		return workspace
	}
	var tags map[string]string
	if json.Unmarshal([]byte(row.Tags), &tags) != nil {
		return ""
	}
	return strings.TrimSpace(tags[exptelemetry.TauWorkspaceTag])
}

func (s KustoSource) scopedToWorkspace(workspace string) (KustoSource, error) {
	workspace = strings.TrimSpace(workspace)
	configured := strings.TrimSpace(s.WorkspaceID)
	if configured != "" && workspace != "" && configured != workspace {
		return KustoSource{}, fmt.Errorf("workspace %q conflicts with configured Kusto workspace %q", workspace, configured)
	}
	if configured == "" && workspace != "" {
		s.WorkspaceID = workspace
	}
	return s, nil
}

func (s KustoSource) effectiveDiscoverySince() string {
	return firstNonEmptyString(strings.TrimSpace(s.DiscoverySince), strings.TrimSpace(s.Since), defaultKustoDiscoverySince)
}

func (s KustoSource) effectiveMaxDiscoverySince() string {
	return firstNonEmptyString(strings.TrimSpace(s.MaxDiscoverySince), defaultKustoMaxDiscoverySince)
}

func (s KustoSource) effectiveTargetSince() string {
	return firstNonEmptyString(strings.TrimSpace(s.TargetSince), strings.TrimSpace(s.Since), defaultKustoTargetSince)
}

func (s KustoSource) validateDiscoveryRange(opts expstore.ExperimentSearchOptions) error {
	if opts.Project != "" || len(normalizeProjectList(s.AllowedProjects)) > 0 {
		return nil
	}
	now := s.effectiveNow()
	duration := opts.End.Sub(opts.Start)
	if opts.Start.IsZero() {
		var err error
		duration, err = parseKustoLookbackDuration(opts.Since, now)
		if err != nil {
			return fmt.Errorf("%w: %v", expstore.ErrInvalidArgument, err)
		}
	}
	maxSince := s.effectiveMaxDiscoverySince()
	maxDuration, err := parseKustoLookbackDuration(maxSince, now)
	if err != nil {
		return fmt.Errorf("max discovery since: %w", err)
	}
	if duration > maxDuration {
		return fmt.Errorf("%w: unscoped Kusto discovery range %s exceeds max discovery since %q", expstore.ErrInvalidArgument, duration, maxSince)
	}
	return nil
}

func parseKustoLookbackDuration(value string, now time.Time) (time.Duration, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	if strings.HasSuffix(value, "d") || strings.HasSuffix(value, "w") {
		unit := value[len(value)-1:]
		amount, err := strconv.ParseFloat(strings.TrimSuffix(value, unit), 64)
		if err != nil {
			return 0, fmt.Errorf("since must be a Go duration, Nd, or Nw")
		}
		if unit == "w" {
			amount *= 7
		}
		return time.Duration(amount * float64(24*time.Hour)), nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		parsed, parseErr := time.Parse(time.RFC3339, value)
		if parseErr != nil {
			return 0, fmt.Errorf("since must be RFC3339, Go duration, Nd, or Nw")
		}
		duration = now.UTC().Sub(parsed.UTC())
		if duration < 0 {
			duration = 0
		}
	}
	return duration, nil
}

func (s KustoSource) effectiveNow() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s KustoSource) effectiveStaleAfter() time.Duration {
	if s.StaleAfter > 0 {
		return s.StaleAfter
	}
	return defaultKustoRunStaleAfter
}

func normalizeKustoLifecycle(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "success", "successful", "completed", "complete", "done":
		return "succeeded"
	case "cancel", "canceled":
		return "cancelled"
	default:
		return value
	}
}

func kustoExperimentSummaries(rows []KustoMetricRow, evidence kustoLifecycleEvidence, successRows map[kustoSearchRunIdentity][]KustoMetricRow, opts expstore.ExperimentSearchOptions, sourcePath string, now time.Time, staleAfter time.Duration) []expstore.ExperimentSummary {
	byExperiment := map[string][]KustoMetricRow{}
	for _, row := range rows {
		experimentID := firstNonEmptyString(strings.TrimSpace(row.ExperimentID), strings.TrimSpace(row.RunGroupID))
		if experimentID == "" {
			continue
		}
		key := strings.TrimSpace(row.Project) + "\x00" + experimentID
		byExperiment[key] = append(byExperiment[key], row)
	}
	ids := make([]string, 0, len(byExperiment))
	for id := range byExperiment {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]expstore.ExperimentSummary, 0, len(ids))
	for _, id := range ids {
		experimentRows := byExperiment[id]
		if successRows != nil {
			matchOpts := expstore.RunSearchOptions{
				Project: opts.Project, Query: opts.Query, Lifecycle: opts.Lifecycle,
				Tags: opts.Tags, MetricNames: opts.MetricNames, MetricFilters: opts.MetricFilters,
			}
			if len(kustoRunSearchRuns(experimentRows, evidence, successRows, matchOpts, true, sourcePath, now, staleAfter)) == 0 {
				continue
			}
		} else if !kustoExperimentMatches(experimentRows, opts, sourcePath) {
			continue
		}
		out = append(out, kustoExperimentSummary(firstKustoExperimentID(experimentRows), experimentRows, evidence, successRows, !opts.Start.IsZero(), sourcePath, now, staleAfter))
	}
	return out
}

func firstKustoExperimentID(rows []KustoMetricRow) string {
	for _, row := range rows {
		if value := strings.TrimSpace(row.ExperimentID); value != "" {
			return value
		}
	}
	for _, row := range rows {
		if value := strings.TrimSpace(row.RunGroupID); value != "" {
			return value
		}
	}
	return ""
}

func kustoExperimentMatches(rows []KustoMetricRow, opts expstore.ExperimentSearchOptions, sourcePath string) bool {
	if len(rows) == 0 {
		return false
	}
	if opts.Project != "" && !kustoRowsContain(rows, func(row KustoMetricRow) bool { return row.Project == opts.Project }) {
		return false
	}
	query := strings.ToLower(strings.TrimSpace(opts.Query))
	if query != "" && !kustoRowsContain(rows, func(row KustoMetricRow) bool { return kustoRowMatchesQuery(row, query) }) {
		return false
	}
	for _, metricName := range opts.MetricNames {
		metricName = strings.TrimSpace(metricName)
		if metricName == "" {
			continue
		}
		if !kustoRowsContain(rows, func(row KustoMetricRow) bool { return row.MetricName == metricName }) {
			return false
		}
	}
	for _, key := range sortedKustoTagKeys(opts.Tags) {
		expected := opts.Tags[key]
		if !kustoRowsContain(rows, func(row KustoMetricRow) bool { return kustoRowTags(row)[key] == expected }) {
			return false
		}
	}
	if len(opts.MetricFilters) > 0 && !kustoExperimentMatchesMetricFilters(rows, opts.MetricFilters, sourcePath, !opts.Start.IsZero()) {
		return false
	}
	return true
}

func kustoRowsContain(rows []KustoMetricRow, fn func(KustoMetricRow) bool) bool {
	for _, row := range rows {
		if fn(row) {
			return true
		}
	}
	return false
}

func kustoRowMatchesQuery(row KustoMetricRow, query string) bool {
	for _, value := range []string{row.Project, row.ExperimentID, row.RunGroupID, row.RunID, row.MetricName} {
		if strings.Contains(strings.ToLower(value), query) {
			return true
		}
	}
	for key, value := range kustoRowTags(row) {
		if strings.Contains(strings.ToLower(key), query) || strings.Contains(strings.ToLower(value), query) {
			return true
		}
	}
	return false
}

func kustoExperimentSummary(experimentID string, rows []KustoMetricRow, evidence kustoLifecycleEvidence, successRows map[kustoSearchRunIdentity][]KustoMetricRow, ranged bool, sourcePath string, now time.Time, staleAfter time.Duration) expstore.ExperimentSummary {
	groupIDs := map[string]bool{}
	metricNames := map[string]bool{}
	stateCounts := map[string]int{}
	lifecycleCounts := map[string]int{}
	latest := ""
	project := ""
	var runCount int
	if successRows != nil {
		runs := kustoRunSearchRuns(rows, evidence, successRows, expstore.RunSearchOptions{}, true, sourcePath, now, staleAfter)
		runCount = len(runs)
		for _, run := range runs {
			stateCounts[run.State]++
			lifecycleCounts[run.LifecycleState]++
		}
	} else {
		runViews := kustoRunViewsWithEvidence(rows, evidence, ranged, now, staleAfter)
		runCount = len(runViews)
		for _, run := range runViews {
			stateCounts[run.State]++
			lifecycleCounts[firstNonEmptyString(run.LifecycleState, run.State)]++
		}
	}
	for _, row := range rows {
		if project == "" {
			project = row.Project
		}
		if row.RunGroupID != "" {
			groupIDs[row.RunGroupID] = true
		}
		if row.MetricName != "" && !isKustoRunStatusMetric(row) {
			metricNames[row.MetricName] = true
		}
		if row.WallTime > latest {
			latest = row.WallTime
		}
	}
	if latest == "" {
		latest = time.Now().UTC().Format(time.RFC3339)
	}
	return expstore.ExperimentSummary{
		ExperimentRecord: expstore.ExperimentRecord{
			ExperimentID: experimentID,
			Project:      project,
			Name:         experimentID,
			Source:       "kusto",
			CreatedAt:    firstKustoTime(rows),
			UpdatedAt:    latest,
		},
		RunCount:        runCount,
		RunGroupCount:   len(groupIDs),
		StateCounts:     stateCounts,
		LifecycleCounts: lifecycleCounts,
		LatestRunAt:     latest,
		MetricNames:     sortedKustoBoolKeys(metricNames),
	}
}

func kustoExperimentMatchesMetricFilters(rows []KustoMetricRow, filters []expstore.MetricFilter, sourcePath string, ranged bool) bool {
	byRun := groupKustoSearchRuns(rows, ranged)
	summariesByRun := make([][]expstore.MetricSummaryRecord, 0, len(byRun))
	for key, runRows := range byRun {
		summariesByRun = append(summariesByRun, summarizeKustoRunMetrics(key.runID, sourcePath, runRows))
	}
	for _, filter := range filters {
		matchedFilter := false
		for _, summaries := range summariesByRun {
			if kustoMetricFilterMatches(summaries, filter) {
				matchedFilter = true
				break
			}
		}
		if !matchedFilter {
			return false
		}
	}
	return true
}

func summarizeKustoRunMetrics(runID, sourcePath string, rows []KustoMetricRow) []expstore.MetricSummaryRecord {
	metricRows := make([]expstore.MetricRow, 0, len(rows))
	for _, row := range rows {
		if strings.TrimSpace(row.MetricName) == "" || isKustoRunStatusMetric(row) {
			continue
		}
		metricRows = append(metricRows, kustoMetricRow(row))
	}
	if len(metricRows) == 0 {
		return nil
	}
	file := expstore.MetricFileRecord{
		FileID:        "kusto:" + runID,
		Path:          firstNonEmptyString(sourcePath, KustoStorePathForIngestion("")),
		Format:        "kusto",
		SchemaVersion: expstore.MetricSchemaVersion,
		RunID:         runID,
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	return expstore.SummarizeMetricRows(file, metricRows)
}

type kustoSearchRunIdentity struct {
	workspaceID, project, experimentID, runGroupID, runID string
}

func kustoSearchRunKey(row KustoMetricRow, ranged bool) kustoSearchRunIdentity {
	key := kustoSearchRunIdentity{
		project:      strings.TrimSpace(row.Project),
		experimentID: firstNonEmptyString(strings.TrimSpace(row.ExperimentID), strings.TrimSpace(row.RunGroupID)),
		runID:        strings.TrimSpace(row.RunID),
	}
	if ranged {
		key.workspaceID = kustoRowWorkspace(row)
		key.runGroupID = strings.TrimSpace(row.RunGroupID)
	}
	return key
}

func groupKustoSearchRuns(rows []KustoMetricRow, ranged bool) map[kustoSearchRunIdentity][]KustoMetricRow {
	byID := map[kustoSearchRunIdentity][]KustoMetricRow{}
	for _, row := range rows {
		key := kustoSearchRunKey(row, ranged)
		if key.runID != "" {
			byID[key] = append(byID[key], row)
		}
	}
	return byID
}

// File-backed catalog reads already have the retained rows in memory. Keep
// their success evidence separate from the selected rows used for presentation.
func fileCatalogSuccessRows(members, retained []KustoMetricRow) map[kustoSearchRunIdentity][]KustoMetricRow {
	selected := make(map[kustoSearchRunIdentity][]KustoMetricRow)
	for _, row := range members {
		key := kustoSearchRunKey(row, true)
		if key.runID != "" {
			selected[key] = nil
		}
	}
	for _, row := range retained {
		key := kustoSearchRunKey(row, true)
		if _, ok := selected[key]; ok {
			selected[key] = append(selected[key], row)
		}
	}
	return selected
}

func kustoMetricRow(row KustoMetricRow) expstore.MetricRow {
	step := row.Step
	unit := row.Unit
	split := row.Split
	metricRow := expstore.MetricRow{
		Project:    row.Project,
		RunGroupID: row.RunGroupID,
		RunID:      row.RunID,
		MetricName: row.MetricName,
		Step:       &step,
		Value:      row.Value,
		Unit:       &unit,
		Source:     "kusto",
		Split:      &split,
		Tags:       row.Tags,
	}
	if wallTime := kustoWallTimeMicros(row.WallTime); wallTime != nil {
		metricRow.WallTime = wallTime
	}
	return metricRow
}

// kustoRankedRun keeps the ordering key derived from in-range rows so retained
// lifecycle evidence cannot reorder or repaginate a ranged search.
type kustoRankedRun struct {
	expstore.RunSearchRun
	orderAt string
}

func kustoRunSearchRuns(rows []KustoMetricRow, evidence kustoLifecycleEvidence, successRows map[kustoSearchRunIdentity][]KustoMetricRow, opts expstore.RunSearchOptions, groupAware bool, sourcePath string, now time.Time, staleAfter time.Duration) []kustoRankedRun {
	byID := groupKustoSearchRuns(rows, groupAware)
	ids := make([]kustoSearchRunIdentity, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	slices.SortFunc(ids, func(a, b kustoSearchRunIdentity) int {
		return cmp.Or(cmp.Compare(a.project, b.project), cmp.Compare(a.experimentID, b.experimentID),
			cmp.Compare(a.runID, b.runID), cmp.Compare(a.runGroupID, b.runGroupID), cmp.Compare(a.workspaceID, b.workspaceID))
	})
	out := make([]kustoRankedRun, 0, len(ids))
	for _, id := range ids {
		runRows := byID[id]
		view := kustoRunView(runRows[0].RunID, runRows, now, staleAfter)
		orderAt := firstNonEmptyString(view.CompletedAt, view.StartedAt, view.CreatedAt)
		if lifecycleRows := evidence.rowsFor(id, runRows); len(lifecycleRows) != len(runRows) {
			view = kustoRunViewWithLifecycle(runRows[0].RunID, runRows, lifecycleRows, now, staleAfter)
		}
		tags := view.Tags
		summaries := summarizeKustoRunMetrics(id.runID, sourcePath, runRows)
		run := expstore.RunRecord{
			RunID:        view.RunID,
			Project:      view.Project,
			ExperimentID: firstKustoExperimentID(runRows),
			RunGroupID:   view.RunGroupID,
			State:        view.State,
			CreatedAt:    view.CreatedAt,
			StartedAt:    view.StartedAt,
			CompletedAt:  view.CompletedAt,
			ResultURI:    view.ResultURI,
		}
		lifecycleState := view.LifecycleState
		successful := view.Successful
		reasons := view.SuccessReasons
		if lifecycleState == "succeeded" {
			successTags, successMetrics := tags, summaries
			successFilters := opts.MetricFilters
			if retained, ok := successRows[id]; ok {
				successTags = kustoMergedTags(retained)
				if len(retained) != len(runRows) {
					successMetrics = summarizeKustoRunMetrics(id.runID, sourcePath, retained)
				}
				successFilters = nil // Explicit filters still use the selected metrics below.
			}
			classification := expstore.ClassifyRun(run, successTags, successMetrics, expstore.SuccessOptions{
				Tags:          successTags,
				MetricFilters: successFilters,
				MinStep:       opts.MinStep,
			})
			lifecycleState = classification.LifecycleState
			successful = classification.Successful
			reasons = classification.Reasons
		}
		item := expstore.RunSearchRun{
			RunRecord:      run,
			WorkspaceID:    kustoRowWorkspace(runRows[0]),
			LifecycleState: lifecycleState,
			Successful:     successful,
			SuccessReasons: reasons,
			Tags:           tags,
			MetricNames:    view.MetricNames,
			Metrics:        summaries,
		}
		if !kustoRunSearchMatches(item, opts) {
			continue
		}
		out = append(out, kustoRankedRun{RunSearchRun: item, orderAt: orderAt})
	}
	return out
}

func kustoRunSearchMatches(run expstore.RunSearchRun, opts expstore.RunSearchOptions) bool {
	if opts.ExactRunID != "" && run.RunID != opts.ExactRunID {
		return false
	}
	if opts.ExactExperimentID != "" && run.ExperimentID != opts.ExactExperimentID {
		return false
	}
	if target := strings.TrimSpace(opts.Target); target != "" && run.RunID != target && run.RunGroupID != target && run.ExperimentID != target {
		return false
	}
	if opts.Project != "" && run.Project != opts.Project {
		return false
	}
	if opts.RunGroupID != "" && run.RunGroupID != opts.RunGroupID {
		return false
	}
	if opts.ExactRunGroupID != nil && strings.TrimSpace(run.RunGroupID) != *opts.ExactRunGroupID {
		return false
	}
	if opts.State != "" && normalizeKustoLifecycle(run.State) != opts.State {
		return false
	}
	if opts.Lifecycle != "" && normalizeKustoLifecycle(run.LifecycleState) != opts.Lifecycle {
		return false
	}
	query := strings.ToLower(strings.TrimSpace(opts.Query))
	if query != "" && !kustoRunSearchMatchesQuery(run, query) {
		return false
	}
	for _, key := range sortedKustoTagKeys(opts.Tags) {
		if run.Tags[key] != opts.Tags[key] {
			return false
		}
	}
	for _, metricName := range opts.MetricNames {
		if !kustoStringSliceContains(run.MetricNames, strings.TrimSpace(metricName)) {
			return false
		}
	}
	for _, filter := range opts.MetricFilters {
		if !kustoMetricFilterMatches(run.Metrics, filter) {
			return false
		}
	}
	return true
}

func kustoRunSearchMatchesQuery(run expstore.RunSearchRun, query string) bool {
	values := []string{run.RunID, run.Project, run.ExperimentID, run.RunGroupID, run.State, run.LifecycleState, run.Owner, run.ResultURI}
	values = append(values, run.MetricNames...)
	for _, value := range values {
		if strings.Contains(strings.ToLower(value), query) {
			return true
		}
	}
	for key, value := range run.Tags {
		if strings.Contains(strings.ToLower(key), query) || strings.Contains(strings.ToLower(value), query) {
			return true
		}
	}
	return false
}

func filterKustoExperimentSummariesByLifecycle(summaries []expstore.ExperimentSummary, lifecycle string) []expstore.ExperimentSummary {
	lifecycle = normalizeKustoLifecycle(lifecycle)
	if lifecycle == "" {
		return summaries
	}
	out := make([]expstore.ExperimentSummary, 0, len(summaries))
	for _, summary := range summaries {
		if summary.LifecycleCounts[lifecycle] > 0 {
			out = append(out, summary)
		}
	}
	return out
}

func isKustoRunStatusMetric(row KustoMetricRow) bool {
	return strings.TrimSpace(row.MetricName) == expkusto.RunStatusMetricName
}

func firstKustoDataRow(rows []KustoMetricRow) KustoMetricRow {
	for _, row := range rows {
		if !isKustoRunStatusMetric(row) {
			return row
		}
	}
	return KustoMetricRow{}
}

func latestKustoStatusRow(rows []KustoMetricRow) (KustoMetricRow, bool) {
	var latest KustoMetricRow
	var latestAt time.Time
	for _, row := range rows {
		if !isKustoRunStatusMetric(row) {
			continue
		}
		if at := parseLifecycleTime(row.WallTime); at.After(latestAt) {
			latest = row
			latestAt = at
		}
	}
	return latest, !latestAt.IsZero()
}

func kustoRunStatusState(value float64, tags map[string]string) string {
	if state := normalizeKustoLifecycle(tags[expkusto.RunStatusStateTag]); state != "" {
		switch state {
		case "succeeded", "failed", "cancelled":
			return state
		}
	}
	switch {
	case value > 0:
		return "succeeded"
	case value < -1:
		return "cancelled"
	case value < 0:
		return "failed"
	default:
		return "running"
	}
}

func kustoRunStatusReasons(tags map[string]string) []string {
	reasons := []string{"run emitted terminal status marker"}
	if reason := strings.TrimSpace(tags[expkusto.RunStatusReasonTag]); reason != "" {
		reasons = append(reasons, reason)
	}
	if message := strings.TrimSpace(tags[expkusto.RunStatusMessageTag]); message != "" {
		reasons = append(reasons, message)
	}
	return reasons
}

func kustoMergedTags(rows []KustoMetricRow) map[string]string {
	tags := map[string]string{}
	for _, row := range rows {
		for key, value := range kustoRowTags(row) {
			tags[key] = value
		}
	}
	if len(tags) == 0 {
		return nil
	}
	return tags
}

func kustoMetricNames(rows []KustoMetricRow) []string {
	names := map[string]bool{}
	for _, row := range rows {
		metricName := strings.TrimSpace(row.MetricName)
		if metricName == "" || isKustoRunStatusMetric(row) {
			continue
		}
		names[metricName] = true
	}
	return sortedKustoBoolKeys(names)
}

func firstKustoMetricTime(rows []KustoMetricRow) string {
	return boundKustoMetricTime(rows, true)
}

func lastKustoMetricTime(rows []KustoMetricRow) string {
	return boundKustoMetricTime(rows, false)
}

func boundKustoMetricTime(rows []KustoMetricRow, min bool) string {
	out := ""
	var bound time.Time
	for _, row := range rows {
		if isKustoRunStatusMetric(row) || row.WallTime == "" {
			continue
		}
		at := parseLifecycleTime(row.WallTime)
		if !at.IsZero() && (bound.IsZero() || (min && at.Before(bound)) || (!min && at.After(bound))) {
			out = row.WallTime
			bound = at
		}
	}
	return out
}

func kustoStringSliceContains(values []string, needle string) bool {
	for _, value := range values {
		if value == needle {
			return true
		}
	}
	return false
}

func kustoMetricFilterMatches(summaries []expstore.MetricSummaryRecord, filter expstore.MetricFilter) bool {
	for _, summary := range summaries {
		if summary.MetricName != filter.MetricName {
			continue
		}
		value, ok := kustoMetricFilterSummaryValue(summary, filter.Field)
		if !ok {
			continue
		}
		return compareKustoMetricFilterValue(value, filter.Op, filter.Value)
	}
	return false
}

func validateKustoCatalogMetricFilters(filters []expstore.MetricFilter) error {
	for _, filter := range filters {
		switch normalizedKustoMetricFilterField(filter.Field) {
		case "latest", "latest_step", "min_step", "max_step":
		default:
			return fmt.Errorf("%w: Kusto catalog metric filter field %q is unsupported", expstore.ErrInvalidArgument, filter.Field)
		}
	}
	return nil
}

func compactExactRunID(runID string) []string {
	if runID = strings.TrimSpace(runID); runID != "" {
		return []string{runID}
	}
	return nil
}

func kustoMetricFilterSummaryValue(summary expstore.MetricSummaryRecord, field string) (float64, bool) {
	switch normalizedKustoMetricFilterField(field) {
	case "latest":
		if summary.Count > 0 {
			return summary.LatestValue, summary.FiniteCount > 0
		}
		return summary.LatestValue, summary.LatestStep != nil || summary.UpdatedAt != ""
	case "min":
		return summary.MinValue, summary.FiniteCount > 0
	case "max":
		return summary.MaxValue, summary.FiniteCount > 0
	case "count":
		return float64(summary.Count), true
	case "finite_count":
		return float64(summary.FiniteCount), true
	case "non_finite_count":
		return float64(summary.NonFiniteCount), true
	case "latest_step":
		if summary.LatestStep == nil {
			return 0, false
		}
		return float64(*summary.LatestStep), true
	case "min_step":
		if summary.MinStep == nil {
			return 0, false
		}
		return float64(*summary.MinStep), true
	case "max_step":
		if summary.MaxStep == nil {
			return 0, false
		}
		return float64(*summary.MaxStep), true
	default:
		return 0, false
	}
}

func catalogTime(value string) time.Time {
	parsed, _ := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	return parsed
}

func normalizedKustoMetricFilterField(field string) string {
	field = strings.ToLower(strings.TrimSpace(field))
	switch field {
	case "", "latest_value":
		return "latest"
	case "min_value":
		return "min"
	case "max_value":
		return "max"
	default:
		return field
	}
}

func compareKustoMetricFilterValue(left float64, op string, right float64) bool {
	switch op {
	case ">=":
		return left >= right
	case "<=":
		return left <= right
	case ">":
		return left > right
	case "<":
		return left < right
	case "=", "==":
		return left == right
	case "!=":
		return left != right
	default:
		return false
	}
}

func filterKustoRowsSince(rows []KustoMetricRow, since string) ([]KustoMetricRow, []string, error) {
	cutoff, err := parseKustoSince(since, time.Now())
	if err != nil {
		return nil, nil, err
	}
	if cutoff.IsZero() {
		return rows, nil, nil
	}
	out := make([]KustoMetricRow, 0, len(rows))
	skippedInvalidTime := 0
	for _, row := range rows {
		t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(row.WallTime))
		if err != nil {
			skippedInvalidTime++
			continue
		}
		if !t.Before(cutoff) {
			out = append(out, row)
		}
	}
	warnings := []string{}
	if skippedInvalidTime > 0 {
		warnings = append(warnings, fmt.Sprintf("source=kusto skipped %d rows with unparsable wall_time while applying since", skippedInvalidTime))
	}
	return out, warnings, nil
}

// kustoLifecycleEvidence holds retained lifecycle evidence for the runs a time
// range selected. Only the latest valid marker and post-range freshness are
// retained; neither can change membership, ordering, or metric values.
type kustoLifecycleEvidence map[kustoSearchRunIdentity]kustoRetainedRunEvidence

type kustoRetainedRunEvidence struct {
	status, activity     *KustoMetricRow
	statusAt, activityAt time.Time
}

func splitKustoLifecycleEvidenceRows(rows []KustoMetricRow) (data, retained []KustoMetricRow) {
	if !slices.ContainsFunc(rows, func(row KustoMetricRow) bool { return row.LifecycleEvidence }) {
		return rows, nil
	}
	data = make([]KustoMetricRow, 0, len(rows))
	for _, row := range rows {
		if row.LifecycleEvidence {
			retained = append(retained, row)
		} else {
			data = append(data, row)
		}
	}
	return data, retained
}

// collectKustoLifecycleEvidence selects evidence for the identities present in
// members from candidate rows in one pass, without per-run reads.
func collectKustoLifecycleEvidence(end time.Time, metricNames []string, members []KustoMetricRow, candidates ...[]KustoMetricRow) kustoLifecycleEvidence {
	if len(members) == 0 {
		return nil
	}
	evidence := kustoLifecycleEvidence{}
	selectedRuns := map[string]bool{}
	for _, row := range members {
		key := kustoSearchRunKey(row, true)
		if key.runID != "" {
			evidence[key] = kustoRetainedRunEvidence{}
			selectedRuns[key.runID] = true
		}
	}
	for _, rows := range candidates {
		for i := range rows {
			row := &rows[i]
			if !selectedRuns[strings.TrimSpace(row.RunID)] {
				continue
			}
			key := kustoSearchRunKey(*row, true)
			current, selected := evidence[key]
			if !selected {
				continue
			}
			at := parseLifecycleTime(row.WallTime)
			if at.IsZero() {
				continue
			}
			if isKustoRunStatusMetric(*row) {
				if at.After(current.statusAt) {
					current.status, current.statusAt = row, at
					evidence[key] = current
				}
				continue
			}
			name := strings.TrimSpace(row.MetricName)
			if !at.Before(end) && at.After(current.activityAt) && name != "" &&
				(len(metricNames) == 0 || slices.Contains(metricNames, name)) {
				current.activity, current.activityAt = row, at
				evidence[key] = current
			}
		}
	}
	return evidence
}

func (e kustoLifecycleEvidence) rowsFor(key kustoSearchRunIdentity, rows []KustoMetricRow) []KustoMetricRow {
	retained := e[key]
	if retained.status == nil && retained.activity == nil {
		return rows
	}
	out := make([]KustoMetricRow, 0, len(rows)+2)
	out = append(out, rows...)
	if retained.status != nil {
		out = append(out, *retained.status)
	}
	if retained.activity != nil {
		out = append(out, KustoMetricRow{MetricName: retained.activity.MetricName, WallTime: retained.activity.WallTime})
	}
	return out
}

func kustoRunViewsWithEvidence(rows []KustoMetricRow, evidence kustoLifecycleEvidence, ranged bool, now time.Time, staleAfter time.Duration) []RunView {
	if !ranged {
		views, _ := kustoRuns(rows, 0, now, staleAfter)
		return views
	}
	byID := groupKustoSearchRuns(rows, true)
	out := make([]RunView, 0, len(byID))
	for id, runRows := range byID {
		out = append(out, kustoRunViewWithLifecycle(runRows[0].RunID, runRows, evidence.rowsFor(id, runRows), now, staleAfter))
	}
	return out
}

func filterKustoRowsTimeRange(rows []KustoMetricRow, start, end time.Time) ([]KustoMetricRow, []string) {
	out := make([]KustoMetricRow, 0, len(rows))
	skippedWithoutTime := 0
	for _, row := range rows {
		values := []string{
			row.WallTime, row.FirstActivityAt, row.LatestActivityAt,
			row.FirstMetricAt, row.LatestMetricAt, row.LatestObservationAt,
			row.SubmitTime, row.CreatedTime, row.PodStartTime,
			row.TerminalAt, row.CompletionTime,
		}
		first, firstErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(row.FirstActivityAt))
		latest, latestErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(row.LatestActivityAt))
		if firstErr == nil && latestErr == nil && first.Before(end) && !latest.Before(start) {
			out = append(out, row)
			continue
		}
		hasTimestamp := false
		matches := false
		for _, value := range values {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			observedAt, err := time.Parse(time.RFC3339Nano, value)
			if err != nil {
				continue
			}
			hasTimestamp = true
			if !observedAt.Before(start) && observedAt.Before(end) {
				matches = true
				break
			}
		}
		if matches {
			out = append(out, row)
		} else if !hasTimestamp {
			skippedWithoutTime++
		}
	}
	warnings := []string{}
	if skippedWithoutTime > 0 {
		warnings = append(warnings, fmt.Sprintf("source=kusto skipped %d rows without a parseable timestamp while applying start/end", skippedWithoutTime))
	}
	return out, warnings
}

func parseKustoSince(value string, now time.Time) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, nil
	}
	if strings.HasSuffix(value, "d") {
		days, err := strconv.ParseFloat(strings.TrimSuffix(value, "d"), 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("since must be RFC3339, Go duration, or Nd")
		}
		return now.UTC().Add(-time.Duration(days * float64(24*time.Hour))), nil
	}
	if duration, err := time.ParseDuration(value); err == nil {
		return now.UTC().Add(-duration), nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("since must be RFC3339, Go duration, or Nd")
	}
	return parsed.UTC(), nil
}

func kustoWallTimeMicros(value string) *int64 {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	if err != nil {
		return nil
	}
	micros := t.UnixMicro()
	return &micros
}

func kustoRowTags(row KustoMetricRow) map[string]string {
	raw := strings.TrimSpace(row.Tags)
	if raw == "" || raw == "{}" {
		return nil
	}
	values := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil
	}
	out := map[string]string{}
	for key, value := range values {
		out[key] = fmt.Sprint(value)
	}
	return out
}

func sortedKustoTagKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedKustoBoolKeys(values map[string]bool) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func (s KustoSource) sourcePath() string {
	if strings.TrimSpace(s.StorePath) != "" {
		return s.StorePath
	}
	if strings.TrimSpace(s.MetricsFile) != "" {
		return s.MetricsFile
	}
	return KustoStorePathForIngestion(s.Ingestion)
}

func filterKustoRows(rows []KustoMetricRow, target string) ([]KustoMetricRow, string) {
	for _, match := range []struct {
		typ string
		fn  func(KustoMetricRow) bool
	}{
		{typ: "run", fn: func(row KustoMetricRow) bool { return row.RunID == target }},
		{typ: "run_group", fn: func(row KustoMetricRow) bool { return row.RunGroupID == target }},
		{typ: "experiment", fn: func(row KustoMetricRow) bool { return row.ExperimentID == target }},
	} {
		out := []KustoMetricRow{}
		for _, row := range rows {
			if match.fn(row) {
				out = append(out, row)
			}
		}
		if len(out) > 0 {
			return out, match.typ
		}
	}
	return nil, ""
}

func kustoRowsProjects(rows []KustoMetricRow) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, row := range rows {
		project := strings.TrimSpace(row.Project)
		if project == "" || seen[project] {
			continue
		}
		seen[project] = true
		out = append(out, project)
	}
	sort.Strings(out)
	return out
}

func kustoExperiment(rows []KustoMetricRow, target, targetType string) *expstore.ExperimentRecord {
	if len(rows) == 0 {
		return nil
	}
	experimentID := firstNonEmptyString(rows[0].ExperimentID, rows[0].RunGroupID)
	if experimentID == "" && targetType == "experiment" {
		experimentID = target
	}
	if experimentID == "" {
		return nil
	}
	return &expstore.ExperimentRecord{
		ExperimentID: experimentID,
		Project:      rows[0].Project,
		Name:         experimentID,
		CreatedAt:    firstKustoTime(rows),
		UpdatedAt:    lastKustoTime(rows),
	}
}

func kustoRunGroups(rows []KustoMetricRow) []RunGroupView {
	byID := map[string]KustoMetricRow{}
	for _, row := range rows {
		if row.RunGroupID == "" {
			continue
		}
		if _, ok := byID[row.RunGroupID]; !ok {
			byID[row.RunGroupID] = row
		}
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]RunGroupView, 0, len(ids))
	for _, id := range ids {
		row := byID[id]
		out = append(out, RunGroupView{
			RunGroupID: id,
			Project:    row.Project,
			Name:       id,
			GroupClass: cssClass("group", id),
			CreatedAt:  firstKustoTime(rows),
			UpdatedAt:  lastKustoTime(rows),
		})
	}
	return out
}

func kustoRuns(rows []KustoMetricRow, maxRuns int, now time.Time, staleAfter time.Duration) ([]RunView, bool) {
	byID := map[string][]KustoMetricRow{}
	for _, row := range rows {
		if row.RunID == "" {
			continue
		}
		byID[row.RunID] = append(byID[row.RunID], row)
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	truncated := false
	if maxRuns > 0 && len(ids) > maxRuns {
		ids = ids[:maxRuns]
		truncated = true
	}
	out := make([]RunView, 0, len(ids))
	for _, id := range ids {
		out = append(out, kustoRunView(id, byID[id], now, staleAfter))
	}
	return out, truncated
}

func kustoRunView(runID string, rows []KustoMetricRow, now time.Time, staleAfter time.Duration) RunView {
	return kustoRunViewWithLifecycle(runID, rows, rows, now, staleAfter)
}

// kustoRunViewWithLifecycle builds the run view from rows but classifies its
// lifecycle from lifecycleRows, which may add retained evidence outside the
// requested range.
func kustoRunViewWithLifecycle(runID string, rows, lifecycleRows []KustoMetricRow, now time.Time, staleAfter time.Duration) RunView {
	row := firstKustoDataRow(rows)
	if row.RunID == "" {
		row = rows[0]
	}
	for _, candidate := range rows {
		row.SourceStoreID = firstNonEmptyString(row.SourceStoreID, candidate.SourceStoreID)
		row.WorkspaceID = firstNonEmptyString(row.WorkspaceID, candidate.WorkspaceID)
		row.Cluster = firstNonEmptyString(row.Cluster, candidate.Cluster)
		row.Project = firstNonEmptyString(row.Project, candidate.Project)
		row.RunGroupID = firstNonEmptyString(row.RunGroupID, candidate.RunGroupID)
	}
	classification := classifyKustoRun(lifecycleRows, now, staleAfter)
	tags := kustoMergedTags(rows)
	resultURI := firstNonEmptyString(tags[expkusto.RunStatusArtifactURITag], tags[expkusto.RunStatusCheckpointURITag])
	if classification.HasStatus {
		resultURI = ""
		statusTags := classification.StatusTags
		if classification.Truth.OutcomeState != "" {
			resultURI = firstNonEmptyString(statusTags[expkusto.RunStatusArtifactURITag], statusTags[expkusto.RunStatusCheckpointURITag])
		} else {
			delete(statusTags, expkusto.RunStatusArtifactURITag)
			delete(statusTags, expkusto.RunStatusCheckpointURITag)
		}
		for _, key := range [...]string{
			expkusto.RunStatusStateTag, expkusto.RunStatusReasonTag, expkusto.RunStatusMessageTag,
			expkusto.RunStatusArtifactURITag, expkusto.RunStatusCheckpointURITag,
		} {
			delete(tags, key)
			if value := statusTags[key]; value != "" {
				if tags == nil {
					tags = map[string]string{}
				}
				tags[key] = value
			}
		}
	}
	launch := experiment.ParseLaunch(tags[experiment.LaunchTag])
	if launch != nil {
		tags[experiment.LaunchTag] = launch.Tag()
	} else {
		delete(tags, experiment.LaunchTag)
	}
	view := RunView{
		RunID:          runID,
		Source:         "kusto",
		SourceStoreID:  row.SourceStoreID,
		WorkspaceID:    row.WorkspaceID,
		Cluster:        row.Cluster,
		Project:        row.Project,
		RunGroupID:     row.RunGroupID,
		State:          classification.Truth.legacyState(),
		Successful:     classification.Successful,
		SuccessReasons: classification.Reasons,
		CreatedAt:      firstKustoTime(rows),
		UpdatedAt:      firstNonEmptyString(lastKustoMetricTime(rows), classification.CompletedAt, lastKustoTime(rows)),
		StartedAt:      classification.StartedAt,
		CompletedAt:    classification.CompletedAt,
		ResultURI:      resultURI,
		Tags:           tags,
		Launch:         launch,
		MetricNames:    kustoMetricNames(rows),
		ObserveCLI:     "",
	}
	applyLifecycleTruth(&view, classification.Truth)
	return view
}

type kustoRunClassification struct {
	Truth       LifecycleTruth
	Successful  bool
	Reasons     []string
	StartedAt   string
	CompletedAt string
	HasStatus   bool
	StatusTags  map[string]string
}

func classifyKustoRun(rows []KustoMetricRow, now time.Time, staleAfter time.Duration) kustoRunClassification {
	statusRow, hasStatus := latestKustoStatusRow(rows)
	firstMetricAt := firstKustoMetricTime(rows)
	latestMetricAt := lastKustoMetricTime(rows)
	outcome := ""
	explicitReason := ""
	explicitSource := ""
	terminalAt := time.Time{}
	controlPlaneAt := time.Time{}
	reasons := []string{}
	var statusTags map[string]string
	if hasStatus {
		statusTags = kustoRowTags(statusRow)
		statusState := kustoRunStatusState(statusRow.Value, statusTags)
		if terminalOutcome(statusState) != "" {
			outcome = statusState
			reasons = kustoRunStatusReasons(statusTags)
			explicitReason = strings.Join(reasons, ": ")
			explicitSource = "tau_terminal_marker"
			terminalAt = parseLifecycleTime(statusRow.WallTime)
		} else {
			controlPlaneAt = parseLifecycleTime(statusRow.WallTime)
		}
	}
	truth := ResolveLifecycle(LifecycleEvidence{
		ExplicitOutcome:      outcome,
		ExplicitReason:       explicitReason,
		ExplicitSource:       explicitSource,
		TerminalAt:           terminalAt,
		LatestMetricAt:       parseLifecycleTime(latestMetricAt),
		LatestControlPlaneAt: controlPlaneAt,
		Now:                  now,
		NotRespondingAfter:   staleAfter,
	})
	if len(reasons) == 0 {
		reasons = []string{truth.Reason}
	}
	return kustoRunClassification{
		Truth:      truth,
		Successful: truth.OutcomeState == "succeeded",
		Reasons:    reasons,
		StartedAt:  firstNonEmptyString(firstMetricAt, firstKustoTime(rows)),
		HasStatus:  hasStatus,
		StatusTags: statusTags,
		CompletedAt: func() string {
			if truth.OutcomeState == "" {
				return ""
			}
			return firstNonEmptyString(statusRow.WallTime, lastKustoTime(rows))
		}(),
	}
}

func kustoMetricPoints(rows []KustoMetricRow, allowedRuns map[string]bool) []metricPoint {
	out := make([]metricPoint, 0, len(rows))
	for _, row := range rows {
		if row.RunID == "" || row.MetricName == "" || !allowedRuns[row.RunID] {
			continue
		}
		if isKustoRunStatusMetric(row) {
			continue
		}
		out = append(out, metricPoint{
			RunID:            row.RunID,
			RunGroupID:       row.RunGroupID,
			MetricName:       row.MetricName,
			Card:             metricCard(expstore.MetricRow{MetricName: row.MetricName}),
			Step:             row.Step,
			Value:            row.Value,
			Unit:             row.Unit,
			Source:           "kusto",
			SourcePointCount: row.SourcePointCount,
			Milestone:        row.ValidationMilestone,
		})
	}
	return out
}

func kustoStatus(sourcePath, target, targetType string, experiment *expstore.ExperimentRecord, groups []RunGroupView, runs []RunView, rows []KustoMetricRow) expstore.Status {
	stateCounts := map[string]int{}
	lifecycleCounts := map[string]int{}
	for _, run := range runs {
		stateCounts[run.State]++
		lifecycle := run.LifecycleState
		if lifecycle == "" {
			lifecycle = run.State
		}
		lifecycleCounts[lifecycle]++
	}
	status := expstore.Status{
		StorePath:       sourcePath,
		Target:          target,
		TargetType:      targetType,
		Runs:            len(runs),
		RunGroups:       len(groups),
		StateCounts:     stateCounts,
		LifecycleCounts: lifecycleCounts,
		MetricFiles:     1,
		LatestEventAt:   lastKustoTime(rows),
	}
	if experiment != nil {
		status.Experiment = experiment
	}
	if targetType == "run_group" {
		for _, group := range groups {
			if group.RunGroupID == target {
				status.RunGroup = &expstore.RunGroup{
					RunGroupID: group.RunGroupID,
					Project:    group.Project,
					Name:       group.Name,
					CreatedAt:  group.CreatedAt,
					UpdatedAt:  group.UpdatedAt,
				}
				break
			}
		}
	}
	if targetType == "run" {
		for _, run := range runs {
			if run.RunID == target {
				status.Run = map[string]any{
					"run_id":       run.RunID,
					"project":      run.Project,
					"run_group_id": run.RunGroupID,
					"state":        run.State,
					"created_at":   run.CreatedAt,
				}
				break
			}
		}
	}
	return status
}

func kustoManifest(experiment *expstore.ExperimentRecord, rows []KustoMetricRow) expstore.Manifest {
	project := ""
	if experiment != nil {
		project = experiment.Project
	} else if len(rows) > 0 {
		project = rows[0].Project
	}
	now := time.Now().UTC().Format(time.RFC3339)
	return expstore.Manifest{
		SchemaVersion: expstore.SchemaVersion,
		Kind:          "tau.exp.kusto",
		Project:       project,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
}

func kustoActions(sourcePath, target, targetType string, experiment *expstore.ExperimentRecord, metric string) ActionView {
	queryTarget := target
	queryFlag := "--experiment"
	if targetType == "run_group" {
		queryFlag = "--group"
	} else if targetType == "run" {
		queryFlag = "--run"
	} else if experiment != nil {
		queryTarget = experiment.ExperimentID
	}
	next := portalbin.ExperimentCmd + " kusto metrics-query " + queryFlag + " " + shellQuote(queryTarget)
	if metric != "" {
		next += " --metric " + shellQuote(metric)
	}
	return ActionView{
		CopyCLI:     next,
		CopySQL:     next,
		ObserveCLI:  "",
		NextCommand: next,
		StorePath:   sourcePath,
	}
}

func firstKustoTime(rows []KustoMetricRow) string {
	return boundKustoTime(rows, true)
}

func lastKustoTime(rows []KustoMetricRow) string {
	return boundKustoTime(rows, false)
}

func boundKustoTime(rows []KustoMetricRow, first bool) string {
	var best time.Time
	for _, row := range rows {
		t, err := time.Parse(time.RFC3339Nano, row.WallTime)
		if err != nil {
			continue
		}
		if best.IsZero() || (first && t.Before(best)) || (!first && t.After(best)) {
			best = t
		}
	}
	if best.IsZero() {
		return time.Now().UTC().Format(time.RFC3339)
	}
	return best.UTC().Format(time.RFC3339)
}
