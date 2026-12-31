// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/taugrid/portal/internal/expstore"
)

const (
	v2DefaultLimit              = 50
	v2MaxLimit                  = 200
	v2ScanLimit                 = 1000
	v2LocalScanBudget           = 256
	v2ExperimentResultLimit     = 1000
	v2KustoExperimentScanBudget = 2000
)

type v2Metadata struct {
	GeneratedAt        string         `json:"generated_at"`
	Provenance         v2Provenance   `json:"provenance"`
	Freshness          v2Freshness    `json:"freshness"`
	Availability       v2Availability `json:"availability"`
	Partial            bool           `json:"partial"`
	Warnings           []string       `json:"warnings,omitempty"`
	ContinuationReason string         `json:"continuation_reason,omitempty"`
	TerminationReason  string         `json:"termination_reason,omitempty"`
}

type v2Provenance struct {
	RequestedSource string   `json:"requested_source"`
	ServedSources   []string `json:"served_sources"`
}

type v2Freshness struct {
	State string `json:"state"`
	AsOf  string `json:"as_of"`
}

type v2Availability struct {
	State   string   `json:"state"`
	Reasons []string `json:"reasons,omitempty"`
}

type v2Experiment struct {
	ExperimentID   string         `json:"experiment_id"`
	Project        string         `json:"project"`
	Name           string         `json:"name"`
	Description    string         `json:"description,omitempty"`
	CreatedAt      string         `json:"created_at"`
	UpdatedAt      string         `json:"updated_at"`
	RunCount       int            `json:"run_count"`
	RunGroupCount  int            `json:"run_group_count"`
	StateCounts    map[string]int `json:"state_counts,omitempty"`
	LifecycleCount map[string]int `json:"lifecycle_counts,omitempty"`
	LatestRunAt    string         `json:"latest_run_at,omitempty"`
	MetricNames    []string       `json:"metric_names"`
}

type v2ExperimentSearchResponse struct {
	Metadata    v2Metadata     `json:"metadata"`
	Experiments []v2Experiment `json:"experiments"`
	NextCursor  string         `json:"next_cursor,omitempty"`
}

type v2Run struct {
	RunID          string            `json:"run_id"`
	ExperimentID   string            `json:"experiment_id,omitempty"`
	Project        string            `json:"project"`
	RunGroupID     string            `json:"run_group_id"`
	ParentRunID    string            `json:"parent_run_id,omitempty"`
	State          string            `json:"state"`
	LifecycleState string            `json:"lifecycle_state"`
	Successful     bool              `json:"successful"`
	SuccessReasons []string          `json:"success_reasons,omitempty"`
	Owner          string            `json:"owner,omitempty"`
	CreatedAt      string            `json:"created_at"`
	StartedAt      string            `json:"started_at,omitempty"`
	CompletedAt    string            `json:"completed_at,omitempty"`
	ConfigHash     string            `json:"config_hash,omitempty"`
	CodeSHA        string            `json:"code_sha,omitempty"`
	ImageDigest    string            `json:"image_digest,omitempty"`
	ResultURI      string            `json:"result_uri,omitempty"`
	Tags           map[string]string `json:"tags"`
	MetricNames    []string          `json:"metric_names"`
	Source         string            `json:"source"`
}

type v2RunListResponse struct {
	Metadata   v2Metadata `json:"metadata"`
	Target     string     `json:"target"`
	Runs       []v2Run    `json:"runs"`
	NextCursor string     `json:"next_cursor,omitempty"`
}

type v2RunDetailResponse struct {
	Metadata v2Metadata `json:"metadata"`
	Run      v2Run      `json:"run"`
}

type v2Metric struct {
	Name        string   `json:"name"`
	MinStep     *int64   `json:"min_step,omitempty"`
	MaxStep     *int64   `json:"max_step,omitempty"`
	LatestStep  *int64   `json:"latest_step,omitempty"`
	LatestValue *float64 `json:"latest_value,omitempty"`
	UpdatedAt   string   `json:"updated_at,omitempty"`
}

type v2MetricCatalogResponse struct {
	Metadata v2Metadata `json:"metadata"`
	RunID    string     `json:"run_id"`
	Metrics  []v2Metric `json:"metrics"`
}

type v2SeriesPoint struct {
	Step  int64   `json:"step"`
	Value float64 `json:"value"`
}

type v2SeriesResponse struct {
	Metadata       v2Metadata      `json:"metadata"`
	Target         string          `json:"target"`
	RunID          string          `json:"run_id"`
	Metric         string          `json:"metric"`
	StartStep      *int64          `json:"start_step,omitempty"`
	EndStep        *int64          `json:"end_step,omitempty"`
	StepInterval   int             `json:"step_interval,omitempty"`
	MaxPoints      int             `json:"max_points"`
	SourcePoints   int             `json:"source_points"`
	ReturnedPoints int             `json:"returned_points"`
	Points         []v2SeriesPoint `json:"points"`
}

type v2CursorPayload struct {
	Version      int     `json:"v"`
	FilterHash   string  `json:"f"`
	SortAt       string  `json:"t"`
	Project      string  `json:"p"`
	ItemID       string  `json:"i"`
	WindowEnd    string  `json:"e,omitempty"`
	RunGroupID   *string `json:"g,omitempty"`
	Seen         int     `json:"n,omitempty"`
	CatalogOrder bool    `json:"d,omitempty"`
}

type v2ErrorEnvelope struct {
	Error v2Error `json:"error"`
}

type v2Error struct {
	Code           string `json:"code"`
	Message        string `json:"message"`
	Classification string `json:"classification"`
	Retryable      bool   `json:"retryable"`
}

type v2CatalogSource interface {
	searchExperiments(context.Context, string, expstore.ExperimentSearchOptions) (v2ExperimentCatalogResult, error)
	searchRuns(context.Context, string, expstore.RunSearchOptions) (runSearchResponse, error)
}

type v2ExperimentCatalogResult struct {
	Result        expstore.ExperimentSearchResult
	ServedSources []string
}

type stableFunctionCatalogSource struct {
	server *Server
}

func (a stableFunctionCatalogSource) searchExperiments(ctx context.Context, source string, opts expstore.ExperimentSearchOptions) (v2ExperimentCatalogResult, error) {
	localSearch := func() (expstore.ExperimentSearchResult, error) {
		return a.server.searchLocalExperiments(ctx, opts)
	}
	kustoSearch := func() (expstore.ExperimentSearchResult, error) {
		return a.server.baseKustoSource().SearchCatalogExperiments(ctx, opts)
	}
	switch source {
	case "local":
		result, err := localSearch()
		return v2ExperimentCatalogResult{Result: result, ServedSources: []string{"local"}}, err
	case "kusto":
		result, err := kustoSearch()
		return v2ExperimentCatalogResult{Result: result, ServedSources: []string{"kusto"}}, err
	default:
		return v2ExperimentCatalogResult{}, fmt.Errorf("unsupported Stellar source %q", source)
	}
}

func (a stableFunctionCatalogSource) searchRuns(ctx context.Context, source string, opts expstore.RunSearchOptions) (runSearchResponse, error) {
	localSearch := func() (runSearchResponse, error) {
		return a.server.searchRuns(ctx, "local", opts)
	}
	kustoSearch := func() (runSearchResponse, error) {
		result, err := a.server.baseKustoSource().SearchCatalogRuns(ctx, opts)
		return withRunSource(result, "kusto"), err
	}
	switch source {
	case "local":
		return localSearch()
	case "kusto":
		return kustoSearch()
	default:
		return runSearchResponse{}, fmt.Errorf("unsupported Stellar source %q", source)
	}
}

func (s *Server) v2CatalogSource() v2CatalogSource {
	if s.v2Catalog != nil {
		return s.v2Catalog
	}
	return stableFunctionCatalogSource{server: s}
}

func (s *Server) handleV2ExperimentSearch(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != stellarAPIV2Base+"/experiments/search" {
		s.writeV2Error(w, http.StatusNotFound, "NOT_FOUND", "route was not found")
		return
	}
	if r.Method != http.MethodGet {
		s.writeV2Error(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}
	source, workspace, ok := s.v2SourceAndWorkspace(w, r)
	if !ok {
		return
	}
	opts, err := experimentSearchOptionsFromRequest(r, workspace)
	if err != nil {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	limit, err := v2Limit(r)
	if err != nil {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	filterHash := v2ExperimentFilterHash(source, workspace, opts)
	cursor, err := s.decodeV2Cursor(r.URL.Query().Get("cursor"), filterHash)
	if err != nil {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_CURSOR", err.Error())
		return
	}
	seen := 0
	if cursor != nil {
		if cursor.Version != 4 {
			s.writeV2Error(w, http.StatusBadRequest, "INVALID_CURSOR", "experiment search cursor has expired; start a new search")
			return
		}
		seen = cursor.Seen
	}
	limit = min(limit, v2ExperimentResultLimit-seen)
	opts.Limit, opts.ScanBudget = limit+1, v2KustoExperimentScanBudget
	opts.ScanBatchSize = min(v2ScanLimit, max(128, seen+limit+2))
	if source == "local" {
		opts.Limit, opts.ScanBudget = limit, v2LocalScanBudget
		opts.ScanBatchSize = 0
	}
	opts.Start, opts.End, err = v2CursorBounds(cursor, opts.Window, opts.Start, opts.End)
	if err != nil {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_CURSOR", err.Error())
		return
	}
	if source == "kusto" && !opts.Start.IsZero() {
		opts.ScanBatchSize = min(v2ScanLimit, max(64, limit+1))
	}
	ctx, cancel := s.requestContext(r)
	defer cancel()
	if cursor != nil {
		opts.CursorAt = cursor.SortAt
		opts.CursorID = cursor.Project + "\x00" + cursor.ItemID
	}
	catalogResult, err := s.v2CatalogSource().searchExperiments(ctx, source, opts)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			s.writeV2Error(w, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", "experiment search exceeded its time budget; narrow the time range or project")
			return
		}
		s.writeV2ClassifiedError(w, err)
		return
	}
	result := catalogResult.Result
	if cursor != nil && cursor.CatalogOrder != result.CatalogOrder {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_CURSOR", "experiment search source order has changed; start a new search")
		return
	}
	experiments := append([]expstore.ExperimentSummary(nil), result.Experiments...)
	if result.CatalogOrder {
		for _, experiment := range experiments {
			if _, err := time.Parse(time.RFC3339Nano, experiment.CatalogCursorAt); err != nil {
				s.writeV2ClassifiedError(w, fmt.Errorf("catalog experiment %q has an invalid ordering timestamp", experiment.ExperimentID))
				return
			}
		}
	}
	sort.SliceStable(experiments, func(i, j int) bool {
		left, right := v2ExperimentSortTime(experiments[i]), v2ExperimentSortTime(experiments[j])
		if !left.Equal(right) {
			return left.After(right)
		}
		return v2ExperimentCursorID(experiments[i]) < v2ExperimentCursorID(experiments[j])
	})
	filtered := experiments[:0]
	for _, item := range experiments {
		if opts.Project != "" && item.Project != opts.Project {
			continue
		}
		if cursor != nil && !v2ExperimentAfterCursor(item, *cursor) {
			continue
		}
		filtered = append(filtered, item)
	}
	hasExtra := len(filtered) > limit
	hasMore := hasExtra || ((source == "local" || result.CatalogOrder) && result.Truncated)
	if hasExtra {
		filtered = filtered[:limit]
	}
	seen += len(filtered)
	nextCursor := ""
	continuationReason := ""
	terminationReason := ""
	if seen >= v2ExperimentResultLimit && hasMore {
		terminationReason = "result_limit"
		result.Warnings = append(result.Warnings, "Experiment search reached the 1,000-result limit; additional matches may exist. Narrow the time range or project.")
	} else if result.ScanLimited && !hasExtra && (source == "local" || result.CatalogOrder) {
		payload, cursorErr := v2ScannedCursor(result.ContinuationAt, result.ContinuationID, filterHash, opts.Window, opts.End)
		if cursorErr != nil {
			s.writeV2ClassifiedError(w, cursorErr)
			return
		}
		payload.Version, payload.Seen, payload.CatalogOrder = 4, seen, result.CatalogOrder
		nextCursor, err = s.encodeV2Cursor(payload)
		continuationReason = "scan_budget"
	} else if source != "local" && result.ScanLimited && !result.CatalogOrder {
		terminationReason = "scan_budget"
	} else if hasMore && len(filtered) > 0 {
		last := filtered[len(filtered)-1]
		nextCursor, err = s.encodeV2Cursor(v2CursorPayload{
			Version: 4, FilterHash: filterHash, SortAt: v2ExperimentSortAt(last), Seen: seen, CatalogOrder: result.CatalogOrder,
			Project: strings.TrimSpace(last.Project), ItemID: strings.TrimSpace(last.ExperimentID),
			WindowEnd: v2WindowEnd(opts.Window, opts.End),
		})
		continuationReason = "page"
	}
	if err != nil {
		s.writeV2ClassifiedError(w, err)
		return
	}
	items := make([]v2Experiment, 0, len(filtered))
	for _, item := range filtered {
		items = append(items, v2Experiment{
			ExperimentID: item.ExperimentID, Project: item.Project, Name: item.Name,
			Description: item.Description, CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt,
			RunCount: item.RunCount, RunGroupCount: item.RunGroupCount, StateCounts: item.StateCounts,
			LifecycleCount: item.LifecycleCounts, LatestRunAt: item.LatestRunAt,
			MetricNames: nonNilStrings(item.MetricNames),
		})
	}
	partial := result.MeasurementIndexIncomplete || result.WindowCoverageIncomplete ||
		(source == "local" && len(result.Warnings) > 0) || result.ScanLimited || (source != "local" && result.Truncated && !hasMore) || terminationReason != ""
	metadata := s.v2Metadata(source, catalogResult.ServedSources, partial, result.Warnings)
	metadata.ContinuationReason = continuationReason
	metadata.TerminationReason = terminationReason
	writeJSON(w, http.StatusOK, v2ExperimentSearchResponse{
		Metadata:    metadata,
		Experiments: items,
		NextCursor:  nextCursor,
	})
}

func (s *Server) handleV2ExperimentRoutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, stellarAPIV2Base+"/experiments/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[1] != "runs" {
		s.writeV2Error(w, http.StatusNotFound, "NOT_FOUND", "route was not found")
		return
	}
	if r.Method != http.MethodGet {
		s.writeV2Error(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}
	target, err := decodeV2PathID(parts[0])
	if err != nil {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_PATH", err.Error())
		return
	}
	s.handleV2RunList(w, r, target)
}

func (s *Server) handleV2RunRoutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, stellarAPIV2Base+"/runs/")
	parts := strings.Split(rest, "/")
	if len(parts) < 1 || len(parts) > 2 {
		s.writeV2Error(w, http.StatusNotFound, "NOT_FOUND", "route was not found")
		return
	}
	runID, err := decodeV2PathID(parts[0])
	if err != nil {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_PATH", err.Error())
		return
	}
	if r.Method != http.MethodGet {
		s.writeV2Error(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}
	if len(parts) == 1 {
		s.handleV2RunDetail(w, r, runID)
		return
	}
	switch parts[1] {
	case "metrics":
		s.handleV2MetricCatalog(w, r, runID)
	case "series":
		s.handleV2Series(w, r, runID)
	default:
		s.writeV2Error(w, http.StatusNotFound, "NOT_FOUND", "route was not found")
	}
}

func (s *Server) handleV2RunList(w http.ResponseWriter, r *http.Request, target string) {
	source, workspace, ok := s.v2SourceAndWorkspace(w, r)
	if !ok {
		return
	}
	opts, err := runSearchOptionsFromRequest(r, workspace)
	if err != nil {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	if queryTarget := strings.TrimSpace(opts.Target); queryTarget != "" && queryTarget != target {
		s.writeV2Error(w, http.StatusBadRequest, "TARGET_MISMATCH", "target query parameter must match the experiment path")
		return
	}
	opts.Target = target
	opts.ExactExperimentID = target
	limit, err := v2Limit(r)
	if err != nil {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	opts.Limit = v2ScanLimit
	if source == "local" {
		opts.Limit, opts.ScanBudget = limit, v2LocalScanBudget
	}
	filterHash := v2RunFilterHash(source, workspace, opts)
	cursor, err := s.decodeV2Cursor(r.URL.Query().Get("cursor"), filterHash)
	if err != nil {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_CURSOR", err.Error())
		return
	}
	opts.Start, opts.End, err = v2CursorBounds(cursor, opts.Window, opts.Start, opts.End)
	if err != nil {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_CURSOR", err.Error())
		return
	}
	ctx, cancel := s.requestContext(r)
	defer cancel()
	groupCursor := source == "kusto"
	if cursor != nil {
		opts.CursorAt = cursor.SortAt
		opts.CursorID = cursor.Project + "\x00" + cursor.ItemID
		if groupCursor {
			opts.CursorRunGroupID = cursor.RunGroupID
		} else {
			cursor.RunGroupID = nil
		}
	}
	result, err := s.v2CatalogSource().searchRuns(ctx, source, opts)
	if err != nil {
		s.writeV2ClassifiedError(w, err)
		return
	}
	runs := append([]sourcedRun(nil), result.Runs...)
	sort.SliceStable(runs, func(i, j int) bool {
		left, right := v2RunSortTime(runs[i]), v2RunSortTime(runs[j])
		if !left.Equal(right) {
			return left.After(right)
		}
		if runs[i].Project != runs[j].Project {
			return runs[i].Project < runs[j].Project
		}
		if groupCursor && runs[i].RunID == runs[j].RunID {
			return strings.TrimSpace(runs[i].RunGroupID) < strings.TrimSpace(runs[j].RunGroupID)
		}
		return runs[i].RunID < runs[j].RunID
	})
	filtered := runs[:0]
	for _, run := range runs {
		if run.ExperimentID != target {
			continue
		}
		if opts.Project != "" && run.Project != opts.Project {
			continue
		}
		if cursor != nil && !v2RunAfterCursor(run, *cursor) {
			continue
		}
		filtered = append(filtered, run)
	}
	hasMore := len(filtered) > limit || (source == "local" && result.Truncated)
	if len(filtered) > limit {
		filtered = filtered[:limit]
	}
	nextCursor := ""
	continuationReason := ""
	if source == "local" && result.ScanLimited {
		payload, cursorErr := v2ScannedCursor(result.ContinuationAt, result.ContinuationID, filterHash, opts.Window, opts.End)
		if cursorErr != nil {
			s.writeV2ClassifiedError(w, cursorErr)
			return
		}
		nextCursor, err = s.encodeV2Cursor(payload)
		continuationReason = "scan_budget"
	} else if hasMore && len(filtered) > 0 {
		last := filtered[len(filtered)-1]
		var runGroupID *string
		if groupCursor {
			group := strings.TrimSpace(last.RunGroupID)
			runGroupID = &group
		}
		nextCursor, err = s.encodeV2Cursor(v2CursorPayload{
			Version: 2, FilterHash: filterHash, SortAt: v2RunSortAt(last),
			Project: strings.TrimSpace(last.Project), ItemID: strings.TrimSpace(last.RunID),
			WindowEnd: v2WindowEnd(opts.Window, opts.End), RunGroupID: runGroupID,
		})
		continuationReason = "page"
	}
	if err != nil {
		s.writeV2ClassifiedError(w, err)
		return
	}
	items := make([]v2Run, 0, len(filtered))
	for _, run := range filtered {
		items = append(items, v2RunFromSearch(run))
	}
	partial := result.MeasurementIndexIncomplete || result.WindowCoverageIncomplete ||
		(source == "local" && len(result.Warnings) > 0) || (source != "local" && result.Truncated && nextCursor == "")
	metadata := s.v2Metadata(source, sourceListForRuns(source, filtered), partial, result.Warnings)
	metadata.ContinuationReason = continuationReason
	writeJSON(w, http.StatusOK, v2RunListResponse{
		Metadata: metadata,
		Target:   target, Runs: items, NextCursor: nextCursor,
	})
}

func (s *Server) handleV2RunDetail(w http.ResponseWriter, r *http.Request, runID string) {
	source, workspace, ok := s.v2SourceAndWorkspace(w, r)
	if !ok {
		return
	}
	run, warnings, err := s.v2ExactRun(r, source, workspace, runID)
	if err != nil {
		s.writeV2ClassifiedError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v2RunDetailResponse{
		Metadata: s.v2Metadata(source, []string{run.Source}, false, warnings),
		Run:      v2RunFromSearch(run),
	})
}

func (s *Server) handleV2MetricCatalog(w http.ResponseWriter, r *http.Request, runID string) {
	source, workspace, ok := s.v2SourceAndWorkspace(w, r)
	if !ok {
		return
	}
	run, warnings, err := s.v2ExactRun(r, source, workspace, runID)
	if err != nil {
		s.writeV2ClassifiedError(w, err)
		return
	}
	metrics := make([]v2Metric, 0, len(run.Metrics))
	for _, metric := range run.Metrics {
		item := v2Metric{
			Name: metric.MetricName, MinStep: metric.MinStep, MaxStep: metric.MaxStep,
			LatestStep: metric.LatestStep, UpdatedAt: metric.UpdatedAt,
		}
		if run.Source == "kusto" || metric.FiniteCount > 0 {
			item.LatestValue = float64Pointer(metric.LatestValue)
		}
		metrics = append(metrics, item)
	}
	sort.Slice(metrics, func(i, j int) bool { return metrics[i].Name < metrics[j].Name })
	meta := s.v2Metadata(source, []string{run.Source}, false, warnings)
	if len(metrics) == 0 {
		meta.Availability = v2Availability{State: "unavailable", Reasons: []string{"no indexed scalar metrics are available for this run"}}
	}
	writeJSON(w, http.StatusOK, v2MetricCatalogResponse{Metadata: meta, RunID: runID, Metrics: metrics})
}

func (s *Server) handleV2Series(w http.ResponseWriter, r *http.Request, runID string) {
	source, workspace, ok := s.v2SourceAndWorkspace(w, r)
	if !ok {
		return
	}
	target := strings.TrimSpace(r.URL.Query().Get("target"))
	metric := strings.TrimSpace(r.URL.Query().Get("metric"))
	if target == "" || metric == "" {
		s.writeV2Error(w, http.StatusBadRequest, "EXACT_SERIES_REQUIRED", "target and metric query parameters are required")
		return
	}
	if queryRun := strings.TrimSpace(r.URL.Query().Get("run_id")); queryRun != "" && queryRun != runID {
		s.writeV2Error(w, http.StatusBadRequest, "RUN_MISMATCH", "run_id query parameter must match the run path")
		return
	}
	run, runWarnings, err := s.v2ExactRun(r, source, workspace, runID)
	if err != nil {
		s.writeV2ClassifiedError(w, err)
		return
	}
	if target != runID && target != run.ExperimentID && target != run.RunGroupID {
		s.writeV2Error(w, http.StatusNotFound, "TARGET_RUN_NOT_FOUND", "run was not found for target")
		return
	}
	opts, err := seriesOptionsFromRequest(r, workspace, target, metric, 1, s.maxMetricRows)
	if err != nil {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
		return
	}
	opts.RunID = runID
	opts.Project, opts.ExperimentID, opts.ExactRun = run.Project, run.ExperimentID, true
	group := strings.TrimSpace(run.RunGroupID)
	opts.ExactRunGroupID = &group
	ctx, cancel := s.requestContext(r)
	defer cancel()
	series, err := s.buildV2Series(ctx, r, opts)
	if err != nil {
		s.writeV2ClassifiedError(w, err)
		return
	}
	points := []v2SeriesPoint{}
	sourcePoints := 0
	decimated := false
	for _, chartSeries := range series.Chart.Series {
		if chartSeries.RunID != runID {
			continue
		}
		sourcePoints += chartSeries.PointCount
		decimated = decimated || chartSeries.Decimated
		for _, point := range chartSeries.Values {
			points = append(points, v2SeriesPoint{Step: point.Step, Value: point.Value})
		}
	}
	warnings := append(runWarnings, series.Warnings...)
	writeJSON(w, http.StatusOK, v2SeriesResponse{
		Metadata: s.v2Metadata(source, []string{run.Source}, decimated, warnings),
		Target:   target, RunID: runID, Metric: metric, StartStep: opts.StartStep, EndStep: opts.EndStep,
		StepInterval: opts.StepInterval, MaxPoints: opts.MaxPoints, SourcePoints: sourcePoints,
		ReturnedPoints: len(points), Points: points,
	})
}

func (s *Server) v2ExactRun(r *http.Request, source, workspace, runID string) (sourcedRun, []string, error) {
	query := r.URL.Query()
	project := strings.TrimSpace(query.Get("project"))
	target := strings.TrimSpace(query.Get("target"))
	var group *string
	if groups, present := query["group"]; present {
		if len(groups) != 1 || (groups[0] != "" && !validV2CursorComponent(groups[0])) {
			return sourcedRun{}, nil, fmt.Errorf("%w: group must be specified once as a valid run group ID", expstore.ErrInvalidArgument)
		}
		group = &groups[0]
	}
	opts := expstore.RunSearchOptions{
		Target: target, ExactRunID: runID, ExactRunGroupID: group, ExactRead: true, Workspace: workspace, Project: project, Limit: 2,
	}
	if group != nil {
		opts.ExactExperimentID = target
	}
	ctx, cancel := s.requestContext(r)
	defer cancel()
	result, err := s.v2CatalogSource().searchRuns(ctx, source, opts)
	if err != nil {
		return sourcedRun{}, nil, err
	}
	matches := make([]sourcedRun, 0, len(result.Runs))
	for _, run := range result.Runs {
		if run.RunID != runID || (project != "" && run.Project != project) {
			continue
		}
		if group != nil && strings.TrimSpace(run.RunGroupID) != *group {
			continue
		}
		if opts.ExactExperimentID != "" && run.ExperimentID != opts.ExactExperimentID {
			continue
		}
		if target != "" && target != run.RunID && target != run.ExperimentID && target != run.RunGroupID {
			continue
		}
		matches = append(matches, run)
	}
	if len(matches) > 1 {
		return sourcedRun{}, result.Warnings, fmt.Errorf("%w: run ID %q matches multiple runs; specify the project, experiment (target), and run group as needed", expstore.ErrConflict, runID)
	}
	if len(matches) == 1 {
		return matches[0], result.Warnings, nil
	}
	return sourcedRun{}, result.Warnings, expstore.ErrNotFound
}

func (s *Server) v2SourceAndWorkspace(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	source, err := normalizeStellarSource(r.URL.Query().Get("source"))
	if err != nil {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_SOURCE", err.Error())
		return "", "", false
	}
	if source == "" {
		source = s.source
	}
	if source == "auto" {
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_SOURCE", "canonical v2 reads require source=local or source=kusto")
		return "", "", false
	}
	workspace, err := s.resolveWorkspace(r)
	if err != nil {
		s.writeV2Error(w, http.StatusForbidden, "WORKSPACE_FORBIDDEN", err.Error())
		return "", "", false
	}
	return source, workspace, true
}

func (s *Server) v2Metadata(requestedSource string, servedSources []string, partial bool, warnings []string) v2Metadata {
	now := time.Now().UTC().Format(time.RFC3339)
	servedSources = uniqueSortedStrings(servedSources)
	if len(servedSources) == 0 {
		servedSources = []string{requestedSource}
	}
	availability := v2Availability{State: "available"}
	if partial || len(warnings) > 0 {
		availability.State = "degraded"
		availability.Reasons = append([]string(nil), warnings...)
	}
	freshness := "unknown"
	if len(servedSources) == 1 && servedSources[0] == "local" {
		freshness = "immediate"
	}
	return v2Metadata{
		GeneratedAt:  now,
		Provenance:   v2Provenance{RequestedSource: requestedSource, ServedSources: servedSources},
		Freshness:    v2Freshness{State: freshness, AsOf: now},
		Availability: availability,
		Partial:      partial,
		Warnings:     append([]string(nil), warnings...),
	}
}

func v2RunFromSearch(run sourcedRun) v2Run {
	return v2Run{
		RunID: run.RunID, ExperimentID: run.ExperimentID, Project: run.Project,
		RunGroupID: run.RunGroupID, ParentRunID: run.ParentRunID, State: run.State,
		LifecycleState: run.LifecycleState, Successful: run.Successful,
		SuccessReasons: nonNilStrings(run.SuccessReasons), Owner: run.Owner,
		CreatedAt: run.CreatedAt, StartedAt: run.StartedAt, CompletedAt: run.CompletedAt,
		ConfigHash: run.ConfigHash, CodeSHA: run.CodeSHA, ImageDigest: run.ImageDigest,
		ResultURI: run.ResultURI, Tags: nonNilMap(run.Tags),
		MetricNames: nonNilStrings(run.MetricNames), Source: run.Source,
	}
}

func v2Limit(r *http.Request) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return v2DefaultLimit, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > v2MaxLimit {
		return 0, fmt.Errorf("limit must be an integer between 1 and %d", v2MaxLimit)
	}
	return limit, nil
}

func decodeV2PathID(raw string) (string, error) {
	value, err := url.PathUnescape(raw)
	if err != nil {
		return "", fmt.Errorf("path identifier is invalid")
	}
	value = strings.TrimSpace(value)
	if value == "" || value == "." || value == ".." || strings.ContainsAny(value, "/\\\x00") || len(value) > 512 {
		return "", fmt.Errorf("path identifier is invalid")
	}
	return value, nil
}

func v2RunFilterHash(source, workspace string, opts expstore.RunSearchOptions) string {
	start, end := v2RangeIdentity(opts.Window, opts.Start, opts.End)
	payload, _ := json.Marshal(struct {
		Source, Workspace, Target, ExactExperimentID, Query, Project, Group, State, Lifecycle, Since string
		Tags                                                                                         map[string]string
		Metrics                                                                                      []string
		Filters                                                                                      []expstore.MetricFilter
		MinStep                                                                                      *int64
		Start, End                                                                                   string        `json:",omitempty"`
		Window                                                                                       time.Duration `json:",omitempty"`
	}{
		source, workspace, opts.Target, opts.ExactExperimentID, opts.Query, opts.Project, opts.RunGroupID,
		opts.State, opts.Lifecycle, opts.Since, opts.Tags, opts.MetricNames, opts.MetricFilters, opts.MinStep,
		start, end, opts.Window,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func v2ExperimentFilterHash(source, workspace string, opts expstore.ExperimentSearchOptions) string {
	start, end := v2RangeIdentity(opts.Window, opts.Start, opts.End)
	payload, _ := json.Marshal(struct {
		Source, Workspace, Target, Query, Project, Lifecycle, Since string
		Tags                                                        map[string]string
		Metrics                                                     []string
		Filters                                                     []expstore.MetricFilter
		Start, End                                                  string        `json:",omitempty"`
		Window                                                      time.Duration `json:",omitempty"`
	}{
		source, workspace, opts.Target, opts.Query, opts.Project, opts.Lifecycle, opts.Since,
		opts.Tags, opts.MetricNames, opts.MetricFilters, start, end, opts.Window,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func v2RangeIdentity(window time.Duration, start, end time.Time) (string, string) {
	if window > 0 {
		return "", ""
	}
	return v2RangeTimestamp(start), v2RangeTimestamp(end)
}

func v2WindowEnd(window time.Duration, end time.Time) string {
	if window == 0 {
		return ""
	}
	return v2RangeTimestamp(end)
}

func v2ScannedCursor(at, id, filterHash string, window time.Duration, end time.Time) (v2CursorPayload, error) {
	project, item, ok := strings.Cut(id, "\x00")
	canonicalAt, err := canonicalV2Timestamp(at)
	if !ok || !validV2CursorProject(project) || !validV2CursorComponent(item) || err != nil {
		return v2CursorPayload{}, fmt.Errorf("local scan returned an invalid continuation identity")
	}
	return v2CursorPayload{
		Version: 2, FilterHash: filterHash, SortAt: canonicalAt, Project: project, ItemID: item,
		WindowEnd: v2WindowEnd(window, end),
	}, nil
}

func v2CursorBounds(cursor *v2CursorPayload, window time.Duration, start, end time.Time) (time.Time, time.Time, error) {
	if cursor == nil || window == 0 {
		return start, end, nil
	}
	anchor, err := time.Parse(time.RFC3339Nano, cursor.WindowEnd)
	if err != nil || anchor.IsZero() {
		return time.Time{}, time.Time{}, fmt.Errorf("cursor window end is invalid")
	}
	return anchor.Add(-window), anchor, nil
}

func v2RangeTimestamp(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}

func (s *Server) encodeV2Cursor(payload v2CursorPayload) (string, error) {
	if err := validateV2CursorPayload(&payload, payload.FilterHash); err != nil {
		return "", err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return s.EncodeScopedCursor("", body), nil
}

func (s *Server) EncodeScopedCursor(scope string, body []byte) string {
	mac := hmac.New(sha256.New, s.cursorKey)
	if scope != "" {
		_, _ = mac.Write([]byte(scope + "\x00"))
	}
	_, _ = mac.Write(body)
	token := append(bytes.Clone(body), mac.Sum(nil)...)
	return base64.RawURLEncoding.EncodeToString(token)
}

func (s *Server) DecodeScopedCursor(scope, raw string) ([]byte, error) {
	token, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(token) <= sha256.Size {
		return nil, fmt.Errorf("cursor is malformed")
	}
	body, signature := token[:len(token)-sha256.Size], token[len(token)-sha256.Size:]
	mac := hmac.New(sha256.New, s.cursorKey)
	if scope != "" {
		_, _ = mac.Write([]byte(scope + "\x00"))
	}
	_, _ = mac.Write(body)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return nil, fmt.Errorf("cursor signature is invalid")
	}
	return body, nil
}

func (s *Server) decodeV2Cursor(raw, filterHash string) (*v2CursorPayload, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	body, err := s.DecodeScopedCursor("", raw)
	if err != nil {
		return nil, err
	}
	var payload v2CursorPayload
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&payload); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return nil, fmt.Errorf("cursor is malformed")
	}
	if err := validateV2CursorPayload(&payload, filterHash); err != nil {
		return nil, fmt.Errorf("cursor does not match this query")
	}
	return &payload, nil
}

func validateV2CursorPayload(payload *v2CursorPayload, filterHash string) error {
	if (payload.Version != 2 && payload.Version != 3 && payload.Version != 4) || payload.FilterHash != filterHash ||
		payload.Seen < 0 || payload.Seen >= v2ExperimentResultLimit || (payload.Version == 2 && payload.Seen != 0) ||
		(payload.Version != 4 && payload.CatalogOrder) ||
		len(payload.FilterHash) != sha256.Size*2 {
		return fmt.Errorf("cursor metadata is invalid")
	}
	if _, err := hex.DecodeString(payload.FilterHash); err != nil {
		return fmt.Errorf("cursor filter hash is invalid")
	}
	canonicalAt, err := canonicalV2Timestamp(payload.SortAt)
	if err != nil || canonicalAt != payload.SortAt {
		return fmt.Errorf("cursor timestamp is invalid")
	}
	if !validV2CursorProject(payload.Project) || !validV2CursorComponent(payload.ItemID) {
		return fmt.Errorf("cursor identity is invalid")
	}
	if payload.RunGroupID != nil && *payload.RunGroupID != "" && !validV2CursorComponent(*payload.RunGroupID) {
		return fmt.Errorf("cursor run group is invalid")
	}
	return nil
}

func canonicalV2Timestamp(value string) (string, error) {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return "", err
	}
	return parsed.UTC().Format(time.RFC3339Nano), nil
}

func validV2CursorComponent(value string) bool {
	return value != "" && value == strings.TrimSpace(value) && len(value) <= 512 &&
		!strings.ContainsAny(value, "\x00\r\n\t")
}

func validV2CursorProject(value string) bool {
	return value == strings.TrimSpace(value) && len(value) <= 512 &&
		!strings.ContainsAny(value, "\x00\r\n\t")
}

func v2RunAfterCursor(run sourcedRun, cursor v2CursorPayload) bool {
	sortAt := v2RunSortTime(run)
	cursorAt, _ := time.Parse(time.RFC3339Nano, cursor.SortAt)
	project := strings.TrimSpace(run.Project)
	runID := strings.TrimSpace(run.RunID)
	groupAfter := cursor.RunGroupID != nil && strings.TrimSpace(run.RunGroupID) > *cursor.RunGroupID
	return sortAt.Before(cursorAt) ||
		(sortAt.Equal(cursorAt) && (project > cursor.Project ||
			(project == cursor.Project && (runID > cursor.ItemID || (runID == cursor.ItemID && groupAfter)))))
}

func v2ExperimentAfterCursor(experiment expstore.ExperimentSummary, cursor v2CursorPayload) bool {
	sortAt := v2ExperimentSortTime(experiment)
	cursorAt, _ := time.Parse(time.RFC3339Nano, cursor.SortAt)
	project := strings.TrimSpace(experiment.Project)
	experimentID := strings.TrimSpace(experiment.ExperimentID)
	return sortAt.Before(cursorAt) ||
		(sortAt.Equal(cursorAt) && (project > cursor.Project ||
			(project == cursor.Project && experimentID > cursor.ItemID)))
}

func v2ExperimentCursorID(experiment expstore.ExperimentSummary) string {
	return strings.TrimSpace(experiment.Project) + "\x00" + strings.TrimSpace(experiment.ExperimentID)
}

func v2ExperimentSortAt(experiment expstore.ExperimentSummary) string {
	return v2ExperimentSortTime(experiment).UTC().Format(time.RFC3339Nano)
}

func v2ExperimentSortTime(experiment expstore.ExperimentSummary) time.Time {
	for _, value := range []string{experiment.CatalogCursorAt, experiment.LatestRunAt, experiment.UpdatedAt, experiment.CreatedAt} {
		if strings.TrimSpace(value) != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
				return parsed
			}
		}
	}
	return time.Time{}
}

func v2RunSortAt(run sourcedRun) string {
	return v2RunSortTime(run).UTC().Format(time.RFC3339Nano)
}

func v2RunSortTime(run sourcedRun) time.Time {
	if parsed, err := time.Parse(time.RFC3339Nano, run.CreatedAt); err == nil {
		return parsed
	}
	return time.Time{}
}

func sourceListForRuns(requested string, runs []sourcedRun) []string {
	sources := make([]string, 0, len(runs))
	for _, run := range runs {
		sources = append(sources, run.Source)
	}
	if len(sources) == 0 && requested != "auto" {
		sources = append(sources, requested)
	}
	return sources
}

func uniqueSortedStrings(values []string) []string {
	seen := map[string]bool{}
	for _, value := range values {
		if value != "" {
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

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func nonNilMap(values map[string]string) map[string]string {
	if values == nil {
		return map[string]string{}
	}
	return values
}

func float64Pointer(value float64) *float64 {
	return &value
}

func (s *Server) writeV2ClassifiedError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, expstore.ErrNotFound):
		s.writeV2Error(w, http.StatusNotFound, "NOT_FOUND", "requested experiment data was not found")
	case errors.Is(err, expstore.ErrConflict):
		s.writeV2Error(w, http.StatusConflict, "CONFLICT", err.Error())
	case errors.Is(err, expstore.ErrInvalidArgument):
		s.writeV2Error(w, http.StatusBadRequest, "INVALID_ARGUMENT", err.Error())
	case errors.Is(err, ErrWorkspaceForbidden):
		s.writeV2Error(w, http.StatusForbidden, "WORKSPACE_FORBIDDEN", err.Error())
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		s.writeV2Error(w, http.StatusGatewayTimeout, "UPSTREAM_TIMEOUT", "experiment data request timed out")
	default:
		message := strings.ToLower(err.Error())
		switch {
		case strings.Contains(message, "no --kusto"),
			strings.Contains(message, "no metrics file"),
			strings.Contains(message, "not configured"):
			s.writeV2Error(w, http.StatusServiceUnavailable, "SOURCE_UNAVAILABLE", err.Error())
		case strings.Contains(message, "kusto"),
			strings.Contains(message, "upstream"),
			strings.Contains(message, "proxy"),
			strings.Contains(message, "query response"):
			s.writeV2Error(w, http.StatusBadGateway, "UPSTREAM_FAILURE", err.Error())
		default:
			s.writeV2Error(w, http.StatusInternalServerError, "INTERNAL", "experiment data request failed")
		}
	}
}

func (s *Server) writeV2Error(w http.ResponseWriter, status int, code, message string) {
	WriteV2Error(w, status, code, message)
}

func IsCanonicalV2Read(path string) bool {
	return workspaceScopedV2Route(path)
}

func WriteV2Error(w http.ResponseWriter, status int, code, message string) {
	classification := "client"
	retryable := false
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		classification = "authorization"
	case http.StatusNotFound:
		classification = "not_found"
	case http.StatusGatewayTimeout, http.StatusBadGateway, http.StatusServiceUnavailable:
		classification = "dependency"
		retryable = true
	default:
		if status >= 500 {
			classification = "internal"
			retryable = true
		}
	}
	writeJSON(w, status, v2ErrorEnvelope{Error: v2Error{
		Code: code, Message: message, Classification: classification, Retryable: retryable,
	}})
}
