// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package runs

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Azure/taugrid/core/expkusto"
	"github.com/Azure/taugrid/core/kustoquery"
)

const (
	historyStateAvailable   = "available"
	historyStateLiveOnly    = "live-only"
	historyStateUnavailable = "history-unavailable"
)

type HistoryScope struct {
	Table       string
	Cluster     string
	Namespace   string
	LocalQueue  string
	WorkspaceID string
	Kind        string
	Start       time.Time
	End         time.Time
	Limit       int
	After       *expkusto.RunHistoryCursor
	FetchExtra  bool
}

type HistoryReader interface {
	ListHistory(ctx context.Context, scope HistoryScope) ([]Run, error)
}

type HistoryPage struct {
	Runs []Run
	Next *expkusto.RunHistoryCursor
}

type PagedHistoryReader interface {
	ListHistoryPage(ctx context.Context, scope HistoryScope) (HistoryPage, error)
}

type HistoryDetailReader interface {
	GetHistoryTimeline(ctx context.Context, scope HistoryScope, resourceUID string) ([]LifecycleEvent, error)
}

type LifecycleEvent struct {
	ObservedAt     string `json:"observedAt"`
	State          string `json:"state"`
	Reason         string `json:"reason,omitempty"`
	Message        string `json:"message,omitempty"`
	CompletionTime string `json:"completionTime,omitempty"`
	SubmitTime     string `json:"submitTime,omitempty"`
	AdmittedTime   string `json:"admittedTime,omitempty"`
	PodStartTime   string `json:"podStartTime,omitempty"`
	RunID          string `json:"runId,omitempty"`
	DurableID      string `json:"durableId,omitempty"`
	ResourceUID    string `json:"resourceUid,omitempty"`
	Name           string `json:"name,omitempty"`
	Namespace      string `json:"namespace,omitempty"`
	Cluster        string `json:"cluster,omitempty"`
	Queue          string `json:"queue,omitempty"`
	Image          string `json:"image,omitempty"`
	Command        string `json:"command,omitempty"`
	ResultPath     string `json:"resultPath,omitempty"`
	ResultPVC      string `json:"resultPvc,omitempty"`
	ArtifactURI    string `json:"artifactUri,omitempty"`
	CheckpointURI  string `json:"checkpointUri,omitempty"`
	Kind           string `json:"kind,omitempty"`
}

type HistoryQueryBuilder func(HistoryScope) (string, error)

type KustoHistoryReader struct {
	Querier      kustoquery.Querier
	QueryBuilder HistoryQueryBuilder
}

func NewKustoHistoryReader(querier kustoquery.Querier) KustoHistoryReader {
	return KustoHistoryReader{
		Querier: querier,
		QueryBuilder: func(scope HistoryScope) (string, error) {
			return expkusto.BuildRunHistoryQuery(expkusto.RunHistoryQueryOptions{
				Table:       scope.Table,
				Cluster:     scope.Cluster,
				Namespace:   scope.Namespace,
				LocalQueue:  scope.LocalQueue,
				WorkspaceID: scope.WorkspaceID,
				Kind:        scope.Kind,
				Start:       scope.Start,
				End:         scope.End,
				Limit:       scope.Limit,
				After:       scope.After,
				FetchExtra:  scope.FetchExtra,
			})
		},
	}
}

func (r KustoHistoryReader) ListHistoryPage(ctx context.Context, scope HistoryScope) (HistoryPage, error) {
	if scope.Limit < 0 {
		return HistoryPage{}, fmt.Errorf("history page limit must be non-negative")
	}
	if scope.Limit == 0 {
		scope.Limit = 200
	}
	if scope.Limit > 1000 {
		scope.Limit = 1000
	}
	scope.FetchExtra = true
	rows, err := r.queryHistory(ctx, scope)
	if err != nil {
		return HistoryPage{}, err
	}
	if len(rows) > scope.Limit+1 {
		return HistoryPage{}, fmt.Errorf("durable history query exceeded its page limit")
	}
	runs := make([]Run, 0, len(rows))
	for _, row := range rows {
		run := runFromHistoryRow(row)
		if run.historyObservedAt.IsZero() || strings.TrimSpace(run.DurableID) == "" {
			return HistoryPage{}, fmt.Errorf("durable history row is missing its cursor identity")
		}
		if row.Str("cluster") != run.Cluster || row.Str("namespace") != run.Namespace || row.Str("durable_id") != run.DurableID {
			return HistoryPage{}, fmt.Errorf("durable history row has a noncanonical cursor identity")
		}
		if (scope.Cluster != "" && run.Cluster != scope.Cluster) ||
			(scope.Namespace != "" && run.Namespace != scope.Namespace) ||
			(scope.LocalQueue != "" && run.Queue != scope.LocalQueue) ||
			(scope.WorkspaceID != "" && rowValue(row, "workspace_id") != scope.WorkspaceID) ||
			(scope.Kind != "" && !strings.EqualFold(run.Kind, scope.Kind)) {
			return HistoryPage{}, fmt.Errorf("durable history row is outside the requested scope")
		}
		if len(runs) > 0 && compareHistoryRuns(runs[len(runs)-1], run) >= 0 {
			return HistoryPage{}, fmt.Errorf("durable history rows are not in cursor order")
		}
		if scope.After != nil {
			boundary := Run{
				historyObservedAt: scope.After.ObservedAt, Cluster: scope.After.Cluster,
				Namespace: scope.After.Namespace, DurableID: scope.After.DurableID,
			}
			if compareHistoryRuns(boundary, run) >= 0 {
				return HistoryPage{}, fmt.Errorf("durable history row did not advance past the cursor")
			}
		}
		runs = append(runs, run)
	}
	page := HistoryPage{Runs: runs}
	if len(runs) > scope.Limit {
		page.Runs = runs[:scope.Limit]
		last := page.Runs[len(page.Runs)-1]
		page.Next = &expkusto.RunHistoryCursor{
			ObservedAt: last.historyObservedAt, Cluster: last.Cluster, Namespace: last.Namespace, DurableID: last.DurableID,
		}
	}
	return page, nil
}

func compareHistoryRuns(left, right Run) int {
	if order := right.historyObservedAt.Compare(left.historyObservedAt); order != 0 {
		return order
	}
	if order := cmp.Compare(left.Cluster, right.Cluster); order != 0 {
		return order
	}
	if order := cmp.Compare(left.Namespace, right.Namespace); order != 0 {
		return order
	}
	return cmp.Compare(left.DurableID, right.DurableID)
}

func (r KustoHistoryReader) ListHistory(ctx context.Context, scope HistoryScope) ([]Run, error) {
	rows, err := r.queryHistory(ctx, scope)
	if err != nil {
		return nil, err
	}
	out := make([]Run, 0, len(rows))
	for _, row := range rows {
		run := runFromHistoryRow(row)
		if run.Name == "" && run.RunID == "" && run.DurableID == "" {
			continue
		}
		out = append(out, run)
	}
	return out, nil
}

func (r KustoHistoryReader) queryHistory(ctx context.Context, scope HistoryScope) ([]kustoquery.Row, error) {
	if r.Querier == nil {
		return nil, fmt.Errorf("durable history querier is not configured")
	}
	if r.QueryBuilder == nil {
		return nil, fmt.Errorf("durable history query builder is not configured")
	}
	kql, err := r.QueryBuilder(scope)
	if err != nil {
		return nil, fmt.Errorf("build durable history query: %w", err)
	}
	rows, err := r.Querier.Query(ctx, kql)
	if err != nil {
		return nil, fmt.Errorf("query durable history: %w", err)
	}
	return rows, nil
}

func (r KustoHistoryReader) GetHistoryTimeline(ctx context.Context, scope HistoryScope, resourceUID string) ([]LifecycleEvent, error) {
	if r.Querier == nil {
		return nil, fmt.Errorf("durable history querier is not configured")
	}
	kql, err := expkusto.BuildRunHistoryTimelineQuery(expkusto.RunHistoryQueryOptions{
		Table: scope.Table, Cluster: scope.Cluster, Namespace: scope.Namespace,
		LocalQueue: scope.LocalQueue, WorkspaceID: scope.WorkspaceID, Kind: scope.Kind,
		Start: scope.Start, End: scope.End, Limit: scope.Limit,
	}, resourceUID)
	if err != nil {
		return nil, fmt.Errorf("build durable history timeline query: %w", err)
	}
	rows, err := r.Querier.Query(ctx, kql)
	if err != nil {
		return nil, fmt.Errorf("query durable history timeline: %w", err)
	}
	out := make([]LifecycleEvent, 0, len(rows))
	for _, row := range rows {
		out = append(out, LifecycleEvent{
			ObservedAt: row.Str("observed_at"), State: row.Str("state"), Reason: row.Str("reason"), Message: row.Str("message"),
			CompletionTime: row.Str("completion_time"), SubmitTime: row.Str("submit_time"), AdmittedTime: row.Str("kueue_admitted_time"), PodStartTime: row.Str("pod_start_time"),
			RunID: row.Str("run_id"), DurableID: row.Str("durable_id"), ResourceUID: row.Str("resource_uid"), Name: row.Str("owning_resource_name"),
			Namespace: row.Str("namespace"), Cluster: row.Str("cluster"), Queue: row.Str("local_queue"), Image: row.Str("image"),
			Command: row.Str("tau_command"), ResultPath: row.Str("result_path"), ResultPVC: row.Str("result_pvc"), ArtifactURI: row.Str("artifact_uri"), CheckpointURI: row.Str("checkpoint_uri"),
			Kind: row.Str("owning_resource_kind"),
		})
	}
	return out, nil
}

func runFromHistoryRow(row kustoquery.Row) Run {
	created := firstHistoryTime(row, "created_time", "submit_time", "completion_time", "observed_at")
	return Run{
		Name:               rowValue(row, "owning_resource_name"),
		Kind:               rowValue(row, "owning_resource_kind"),
		Status:             normalizeHistoryStatus(rowValue(row, "state")),
		Created:            created,
		Age:                FormatAge(time.Now(), created),
		RunID:              rowValue(row, "run_id"),
		Queue:              rowValue(row, "local_queue"),
		Namespace:          rowValue(row, "namespace"),
		Cluster:            rowValue(row, "cluster"),
		ResourceUID:        rowValue(row, "resource_uid"),
		DurableID:          rowValue(row, "durable_id"),
		ExperimentTracking: firstNonEmpty(rowValue(row, "experiment_tracking"), experimentTrackingUntracked),
		historyObservedAt:  firstHistoryTime(row, "observed_at"),
	}
}

func normalizeHistoryStatus(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "submitted", "queued", "admitted", "pending":
		return "Pending"
	case "running":
		return "Running"
	case "succeeded", "complete", "completed":
		return "Succeeded"
	case "failed":
		return "Failed"
	case "cancelled", "canceled":
		return "Cancelled"
	case "stale":
		return "Stale"
	default:
		return state
	}
}

func rowValue(row kustoquery.Row, column string) string {
	return strings.TrimSpace(row.Str(column))
}

func firstHistoryTime(row kustoquery.Row, columns ...string) time.Time {
	for _, column := range columns {
		value := strings.TrimSpace(row.Str(column))
		if value == "" {
			continue
		}
		if parsed, err := time.Parse(time.RFC3339, value); err == nil {
			return parsed
		}
	}
	return time.Time{}
}

func mergeHistory(live, durable []Run) []Run {
	index := make(map[string]int, len(live)*3)
	for i := range live {
		for _, key := range mergeKeys(live[i]) {
			index[key] = i
		}
	}
	merged := append([]Run(nil), live...)
	for _, historical := range durable {
		matched := -1
		matchedKey := ""
		for _, key := range mergeKeys(historical) {
			if i, ok := index[key]; ok {
				matched = i
				matchedKey = key
				break
			}
		}
		if matched >= 0 {
			if merged[matched].DurableID == "" {
				merged[matched].DurableID = historical.DurableID
			}
			if historical.ExperimentTracking == experimentTrackingTracked && !strings.HasPrefix(matchedKey, "run:") {
				merged[matched].ExperimentTracking = experimentTrackingTracked
			}
			continue
		}
		historical.Age = FormatAge(time.Now(), historical.Created)
		merged = append(merged, historical)
	}
	sortRuns(merged)
	return merged
}

func excludeLiveHistory(durable, live []Run) []Run {
	liveKeys := make(map[string]bool, len(live)*3)
	for _, run := range live {
		for _, key := range mergeKeys(run) {
			liveKeys[key] = true
		}
	}
	filtered := make([]Run, 0, len(durable))
	for _, run := range durable {
		matched := false
		for _, key := range mergeKeys(run) {
			if liveKeys[key] {
				matched = true
				break
			}
		}
		if !matched {
			filtered = append(filtered, run)
		}
	}
	sortRuns(filtered)
	return filtered
}

func mergeKeys(run Run) []string {
	keys := make([]string, 0, 3)
	if run.DurableID != "" {
		keys = append(keys, "durable:"+run.DurableID)
	}
	if run.Cluster != "" && run.Namespace != "" && run.ResourceUID != "" {
		keys = append(keys, "resource:"+run.Cluster+"/"+run.Namespace+"/"+run.ResourceUID)
	}
	if run.Cluster != "" && run.Namespace != "" && run.RunID != "" {
		keys = append(keys, "run:"+run.Cluster+"/"+run.Namespace+"/"+run.RunID)
	}
	return keys
}
