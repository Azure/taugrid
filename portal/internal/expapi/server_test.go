// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package expapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"

	"github.com/Azure/taugrid/core/expkusto"
	"github.com/Azure/taugrid/core/exptelemetry"
	"github.com/Azure/taugrid/core/fileutil"
	"github.com/Azure/taugrid/portal/internal/blobstore"
	"github.com/Azure/taugrid/portal/internal/expcockpit"
	"github.com/Azure/taugrid/portal/internal/expstore"
)

func TestSnapshotEndpointReturnsBoundedJSON(t *testing.T) {
	root := seedExpAPIStore(t, 3)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 2, MaxMetricRows: 100})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/snapshot?target=experiment-alpha", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var snapshot expcockpit.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("parse snapshot: %v\n%s", err, rec.Body.String())
	}
	if len(snapshot.Runs) != 2 {
		t.Fatalf("runs = %d, want 2: %+v", len(snapshot.Runs), snapshot.Runs)
	}
	if snapshot.Runs[0].RunID != "seed-1" || snapshot.Runs[1].RunID != "seed-2" {
		t.Fatalf("runs were not stable ordered: %+v", snapshot.Runs)
	}
	if !containsWarning(snapshot.Warnings, "runs truncated to 2 of 3 matching runs") {
		t.Fatalf("missing truncation warning: %+v", snapshot.Warnings)
	}
}

func TestRunSearchEndpointUsesIndexedMetricSummaries(t *testing.T) {
	root := seedMetricRichExpAPIStore(t)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 100})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/runs?target=experiment-alpha&q=ablation-seed-2&metric_filter=train/return%3E60&lifecycle=succeeded", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var result expstore.RunSearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("parse run search: %v\n%s", err, rec.Body.String())
	}
	if len(result.Runs) != 1 || result.Runs[0].RunID != "ablation-seed-2" || !result.Runs[0].Successful {
		t.Fatalf("unexpected run search result: %+v", result)
	}
	if len(result.Runs[0].MetricNames) == 0 {
		t.Fatalf("run search should include metric names after summary backfill: %+v", result.Runs[0])
	}
}

func TestV2ExperimentSearchReturnsNarrowContract(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedMetricRichExpAPIStore(t)})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v2/stellar/experiments/search?q=experiment-alpha&limit=10", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var response v2ExperimentSearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Experiments) != 1 || response.Experiments[0].ExperimentID != "experiment-alpha" {
		t.Fatalf("unexpected experiments: %+v", response.Experiments)
	}
	if response.Metadata.Provenance.RequestedSource != "local" ||
		response.Metadata.Freshness.State != "immediate" ||
		response.Metadata.Availability.State != "available" {
		t.Fatalf("unexpected metadata: %+v", response.Metadata)
	}
	for _, presentationField := range []string{`"store_path"`, `"cards"`, `"chart"`, `"sweep"`, `"actions"`} {
		if strings.Contains(rec.Body.String(), presentationField) {
			t.Fatalf("v2 narrow response exposed %s: %s", presentationField, rec.Body.String())
		}
	}
}

func TestV2ExperimentSearchRejectsAutoSource(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedMetricRichExpAPIStore(t)})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		"/api/v2/stellar/experiments/search?source=auto",
		nil,
	))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var response v2ErrorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Error.Code != "INVALID_SOURCE" ||
		!strings.Contains(response.Error.Message, "source=local or source=kusto") {
		t.Fatalf("unexpected error: %+v", response.Error)
	}
}

func TestDashboardShapedAndAliasRoutesAdvertiseDeprecation(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1)})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/api/stellar/runs?target=experiment-alpha",
		"/api/v1/stellar/experiments",
		"/api/v2/stellar/snapshot?target=experiment-alpha&mode=summary",
	} {
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Header().Get("Deprecation") != "true" ||
			!strings.Contains(rec.Header().Get("Link"), "/api/v2/stellar/capabilities") {
			t.Fatalf("%s did not advertise deprecation: headers=%v", path, rec.Header())
		}
	}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v2/stellar/experiments/search", nil))
	if rec.Header().Get("Deprecation") != "" {
		t.Fatalf("canonical narrow read was marked deprecated: headers=%v", rec.Header())
	}
}

type stubV2CatalogSource struct {
	experimentCalls    int
	experiments        []expstore.ExperimentSummary
	experimentResult   *v2ExperimentCatalogResult
	experimentErr      error
	lastExperimentOpts expstore.ExperimentSearchOptions
	runs               runSearchResponse
	runErr             error
	lastRunOpts        expstore.RunSearchOptions
}

func (s *stubV2CatalogSource) searchExperiments(_ context.Context, source string, opts expstore.ExperimentSearchOptions) (v2ExperimentCatalogResult, error) {
	s.experimentCalls++
	s.lastExperimentOpts = opts
	if s.experimentErr != nil {
		return v2ExperimentCatalogResult{}, s.experimentErr
	}
	if s.experimentResult != nil {
		return *s.experimentResult, nil
	}
	if s.experiments != nil {
		return v2ExperimentCatalogResult{
			Result: expstore.ExperimentSearchResult{Experiments: s.experiments}, ServedSources: []string{source},
		}, nil
	}
	return v2ExperimentCatalogResult{
		Result: expstore.ExperimentSearchResult{
			Experiments: []expstore.ExperimentSummary{{
				ExperimentRecord: expstore.ExperimentRecord{
					ExperimentID: "adapter-experiment",
					Project:      opts.Project,
					Name:         "Adapter experiment",
					Source:       source,
				},
			}},
		},
		ServedSources: []string{source},
	}, nil
}

func TestV2LocalScanContinuationPreservesCoverageWarnings(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 0)})
	if err != nil {
		t.Fatal(err)
	}
	catalog := &stubV2CatalogSource{
		experimentResult: &v2ExperimentCatalogResult{
			ServedSources: []string{"local"},
			Result: expstore.ExperimentSearchResult{
				Truncated: true, ScanLimited: true, ContinuationAt: "2026-09-10T18:05:00Z",
				ContinuationID: "project-alpha\x00exp-1", Warnings: []string{"index unavailable"},
			},
		},
		runs: runSearchResponse{
			RunSearchResult: expstore.RunSearchResult{
				Truncated: true, ScanLimited: true, ContinuationAt: "2026-09-10T18:05:00Z",
				ContinuationID: "project-alpha\x00run-1", Warnings: []string{"index unavailable"},
			},
			Runs: []sourcedRun{},
		},
	}
	server.v2Catalog = catalog
	for _, path := range []string{
		"/api/v2/stellar/experiments/search?project=project-alpha",
		"/api/v2/stellar/experiments/exp-1/runs?project=project-alpha",
	} {
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var page struct {
			Metadata   v2Metadata `json:"metadata"`
			NextCursor string     `json:"next_cursor"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if page.NextCursor == "" || !page.Metadata.Partial || page.Metadata.ContinuationReason != "scan_budget" || len(page.Metadata.Warnings) == 0 {
			t.Fatalf("%s: unexpected continuation metadata: %+v", path, page)
		}
	}
}

func (s *stubV2CatalogSource) searchRuns(_ context.Context, _ string, opts expstore.RunSearchOptions) (runSearchResponse, error) {
	s.lastRunOpts = opts
	if s.runErr != nil {
		return runSearchResponse{}, s.runErr
	}
	if s.runs.Runs == nil {
		return runSearchResponse{}, nil
	}
	filtered := s.runs
	filtered.Runs = nil
	for _, run := range s.runs.Runs {
		if opts.Project != "" && run.Project != opts.Project {
			continue
		}
		filtered.Runs = append(filtered.Runs, run)
	}
	return filtered, nil
}

func TestV2KustoRunPaginationPartialMetadata(t *testing.T) {
	server, err := NewServer(Options{Source: "kusto", Workspace: "workspace-a"})
	if err != nil {
		t.Fatal(err)
	}
	runs := make([]sourcedRun, 1000)
	for i := range runs {
		runs[i] = sourcedRun{RunSearchRun: expstore.RunSearchRun{RunRecord: expstore.RunRecord{
			Project: "project-a", ExperimentID: "experiment-a", RunID: fmt.Sprintf("run-%04d", i),
			CreatedAt: "2026-09-18T12:00:00Z",
		}}, Source: "kusto"}
	}
	source := &stubV2CatalogSource{runs: runSearchResponse{
		RunSearchResult: expstore.RunSearchResult{Truncated: true}, Runs: runs,
	}}
	server.v2Catalog = source
	request := func() v2RunListResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
			"/api/v2/stellar/experiments/experiment-a/runs?limit=50", nil))
		var page v2RunListResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		return page
	}
	page := request()
	if len(page.Runs) != 50 || page.NextCursor == "" || page.Metadata.Partial || page.Metadata.ContinuationReason != "page" {
		t.Fatalf("normal continuation marked partial: %+v", page)
	}
	source.runs.WindowCoverageIncomplete = true
	page = request()
	if page.NextCursor == "" || !page.Metadata.Partial {
		t.Fatalf("incomplete coverage not marked partial: %+v", page)
	}
	source.runs.WindowCoverageIncomplete = false
	source.runs.Runs = runs[:1]
	page = request()
	if page.NextCursor != "" || !page.Metadata.Partial {
		t.Fatalf("unrecoverable truncation not marked partial: %+v", page)
	}
}

func TestV2PaginationOrdersFractionalSecondsChronologically(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1)})
	if err != nil {
		t.Fatal(err)
	}
	server.v2Catalog = &stubV2CatalogSource{
		experiments: []expstore.ExperimentSummary{
			{ExperimentRecord: expstore.ExperimentRecord{ExperimentID: "whole", UpdatedAt: "2026-09-18T12:00:00Z"}},
			{ExperimentRecord: expstore.ExperimentRecord{ExperimentID: "fractional", UpdatedAt: "2026-09-18T12:00:00.5Z"}},
		},
		runs: runSearchResponse{Runs: []sourcedRun{
			{RunSearchRun: expstore.RunSearchRun{RunRecord: expstore.RunRecord{
				RunID: "whole", ExperimentID: "experiment-a", CreatedAt: "2026-09-18T12:00:00Z",
			}}, Source: "local"},
			{RunSearchRun: expstore.RunSearchRun{RunRecord: expstore.RunRecord{
				RunID: "fractional", ExperimentID: "experiment-a", CreatedAt: "2026-09-18T12:00:00.5Z",
			}}, Source: "local"},
		}},
	}

	experiments := httptest.NewRecorder()
	server.Handler().ServeHTTP(experiments, httptest.NewRequest(
		http.MethodGet, "/api/v2/stellar/experiments/search?limit=1", nil))
	var experimentPage v2ExperimentSearchResponse
	if experiments.Code != http.StatusOK || json.Unmarshal(experiments.Body.Bytes(), &experimentPage) != nil {
		t.Fatalf("experiment status=%d body=%s", experiments.Code, experiments.Body.String())
	}
	if len(experimentPage.Experiments) != 1 || experimentPage.Experiments[0].ExperimentID != "fractional" {
		t.Fatalf("experiment ordering was not chronological: %+v", experimentPage.Experiments)
	}

	runs := httptest.NewRecorder()
	server.Handler().ServeHTTP(runs, httptest.NewRequest(
		http.MethodGet, "/api/v2/stellar/experiments/experiment-a/runs?limit=1", nil))
	var runPage v2RunListResponse
	if runs.Code != http.StatusOK || json.Unmarshal(runs.Body.Bytes(), &runPage) != nil {
		t.Fatalf("run status=%d body=%s", runs.Code, runs.Body.String())
	}
	if len(runPage.Runs) != 1 || runPage.Runs[0].RunID != "fractional" {
		t.Fatalf("run ordering was not chronological: %+v", runPage.Runs)
	}
}

func TestV2ExperimentSearchPaginatesWithValidatedOpaqueCursor(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1)})
	if err != nil {
		t.Fatal(err)
	}
	catalog := &stubV2CatalogSource{experiments: []expstore.ExperimentSummary{
		{ExperimentRecord: expstore.ExperimentRecord{ExperimentID: "experiment-a", UpdatedAt: "2026-09-18T12:00:00Z"}},
		{ExperimentRecord: expstore.ExperimentRecord{ExperimentID: "experiment-b", UpdatedAt: "2026-09-18T11:00:00Z"}},
		{ExperimentRecord: expstore.ExperimentRecord{ExperimentID: "experiment-c", UpdatedAt: "2026-09-18T10:00:00Z"}},
	}}
	server.v2Catalog = catalog

	first := httptest.NewRecorder()
	server.Handler().ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/api/v2/stellar/experiments/search?limit=1", nil))
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, body=%s", first.Code, first.Body.String())
	}
	var firstPage v2ExperimentSearchResponse
	if err := json.Unmarshal(first.Body.Bytes(), &firstPage); err != nil {
		t.Fatal(err)
	}
	if len(firstPage.Experiments) != 1 || firstPage.Experiments[0].ExperimentID != "experiment-a" ||
		firstPage.NextCursor == "" || firstPage.Metadata.Partial {
		t.Fatalf("unexpected first page: %+v", firstPage)
	}

	second := httptest.NewRecorder()
	path := "/api/v2/stellar/experiments/search?limit=1&cursor=" + url.QueryEscape(firstPage.NextCursor)
	server.Handler().ServeHTTP(second, httptest.NewRequest(http.MethodGet, path, nil))
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d, body=%s", second.Code, second.Body.String())
	}
	var secondPage v2ExperimentSearchResponse
	if err := json.Unmarshal(second.Body.Bytes(), &secondPage); err != nil {
		t.Fatal(err)
	}
	if len(secondPage.Experiments) != 1 || secondPage.Experiments[0].ExperimentID != "experiment-b" {
		t.Fatalf("cursor did not advance: %+v", secondPage)
	}

	tampered := httptest.NewRecorder()
	server.Handler().ServeHTTP(tampered, httptest.NewRequest(http.MethodGet, path+"x", nil))
	if tampered.Code != http.StatusBadRequest {
		t.Fatalf("tampered cursor status = %d, body=%s", tampered.Code, tampered.Body.String())
	}
}

func TestV2CursorsBindAbsoluteRangesAndPreserveNoRangeCompatibility(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1)})
	if err != nil {
		t.Fatal(err)
	}
	base := "/api/v2/stellar/experiments/search"
	runPath := "/api/v2/stellar/experiments/experiment-alpha/runs"
	absolute := "?start=2026-09-18T10:00:00Z&end=2026-09-18T11:00:00Z"
	other := "?start=2026-09-18T11:00:00Z&end=2026-09-18T12:00:00Z"
	for _, path := range []string{base, runPath} {
		t.Run(path, func(t *testing.T) {
			first := httptest.NewRequest(http.MethodGet, path+absolute, nil)
			otherRequest := httptest.NewRequest(http.MethodGet, path+other, nil)
			none := httptest.NewRequest(http.MethodGet, path, nil)
			since := httptest.NewRequest(http.MethodGet, path+"?since=1d", nil)
			var hashes []string
			for _, request := range []*http.Request{first, otherRequest, none, since} {
				if path == base {
					opts, err := experimentSearchOptionsFromRequest(request, DefaultWorkspace)
					if err != nil {
						t.Fatal(err)
					}
					hashes = append(hashes, v2ExperimentFilterHash("local", DefaultWorkspace, opts))
				} else {
					opts, err := runSearchOptionsFromRequest(request, DefaultWorkspace)
					if err != nil {
						t.Fatal(err)
					}
					hashes = append(hashes, v2RunFilterHash("local", DefaultWorkspace, opts))
				}
			}
			for i := 1; i < len(hashes); i++ {
				if hashes[0] == hashes[i] {
					t.Fatalf("absolute range shared cursor identity with request %d: %s", i, hashes[0])
				}
			}
			token, err := server.encodeV2Cursor(v2CursorPayload{
				Version: 2, FilterHash: hashes[0], SortAt: "2026-09-18T12:00:00Z", ItemID: "item",
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := server.decodeV2Cursor(token, hashes[0]); err != nil {
				t.Fatalf("same range cursor rejected: %v", err)
			}
			if _, err := server.decodeV2Cursor(token, hashes[1]); err == nil {
				t.Fatal("a cursor was reused across different absolute ranges")
			}
			emptyToken, err := server.encodeV2Cursor(v2CursorPayload{
				Version: 2, FilterHash: hashes[2], SortAt: "2026-09-18T12:00:00Z", ItemID: "item",
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := server.decodeV2Cursor(emptyToken, hashes[2]); err != nil {
				t.Fatalf("no-range cursor rejected: %v", err)
			}
		})
	}
}

func TestV2RangeCursorMismatchReturnsInvalidCursor(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1)})
	if err != nil {
		t.Fatal(err)
	}
	catalog := &stubV2CatalogSource{
		experiments: []expstore.ExperimentSummary{
			{ExperimentRecord: expstore.ExperimentRecord{ExperimentID: "a", UpdatedAt: "2026-09-18T12:00:00Z"}},
			{ExperimentRecord: expstore.ExperimentRecord{ExperimentID: "b", UpdatedAt: "2026-09-18T11:00:00Z"}},
		},
		runs: runSearchResponse{
			RunSearchResult: expstore.RunSearchResult{Total: 2},
			Runs: []sourcedRun{
				{RunSearchRun: expstore.RunSearchRun{RunRecord: expstore.RunRecord{RunID: "a", ExperimentID: "experiment-alpha", CreatedAt: "2026-09-18T12:00:00Z"}}, Source: "local"},
				{RunSearchRun: expstore.RunSearchRun{RunRecord: expstore.RunRecord{RunID: "b", ExperimentID: "experiment-alpha", CreatedAt: "2026-09-18T11:00:00Z"}}, Source: "local"},
			},
		},
	}
	server.v2Catalog = catalog
	for _, path := range []string{"/api/v2/stellar/experiments/search", "/api/v2/stellar/experiments/experiment-alpha/runs"} {
		t.Run(path, func(t *testing.T) {
			request := func(query string) *httptest.ResponseRecorder {
				recorder := httptest.NewRecorder()
				server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path+"?"+query, nil))
				return recorder
			}
			bounds := "start=2026-09-18T10:00:00Z&end=2026-09-18T11:00:00Z"
			first := request(bounds + "&limit=1")
			var page struct {
				NextCursor string `json:"next_cursor"`
			}
			if first.Code != http.StatusOK || json.Unmarshal(first.Body.Bytes(), &page) != nil || page.NextCursor == "" {
				t.Fatalf("initial page: %d %s", first.Code, first.Body.String())
			}
			same := request(bounds + "&limit=1&cursor=" + url.QueryEscape(page.NextCursor))
			if same.Code != http.StatusOK {
				t.Fatalf("same-range cursor: %d %s", same.Code, same.Body.String())
			}
			for _, changed := range []string{
				"start=2026-09-18T11:00:00Z&end=2026-09-18T12:00:00Z",
				"start=2026-09-18T10:00:00Z&end=2026-09-18T12:00:00Z",
				"since=1d",
				"",
			} {
				result := request(changed + "&limit=1&cursor=" + url.QueryEscape(page.NextCursor))
				var envelope v2ErrorEnvelope
				if result.Code != http.StatusBadRequest || json.Unmarshal(result.Body.Bytes(), &envelope) != nil || envelope.Error.Code != "INVALID_CURSOR" {
					t.Fatalf("changed range %q: %d %s", changed, result.Code, result.Body.String())
				}
			}
			t.Run("relative window", func(t *testing.T) {
				getBounds := func() (time.Time, time.Time) {
					if strings.HasSuffix(path, "/runs") {
						return catalog.lastRunOpts.Start, catalog.lastRunOpts.End
					}
					return catalog.lastExperimentOpts.Start, catalog.lastExperimentOpts.End
				}
				first := request("window=168h&limit=1")
				var page struct {
					NextCursor string `json:"next_cursor"`
				}
				if first.Code != http.StatusOK || json.Unmarshal(first.Body.Bytes(), &page) != nil || page.NextCursor == "" {
					t.Fatalf("first window page: %d %s", first.Code, first.Body.String())
				}
				start, end := getBounds()
				if end.Sub(start) != 168*time.Hour {
					t.Fatalf("window duration = %v", end.Sub(start))
				}
				cursor := "&limit=1&cursor=" + url.QueryEscape(page.NextCursor)
				next := request("window=168h0m" + cursor)
				if next.Code != http.StatusOK {
					t.Fatalf("next window page: %d %s", next.Code, next.Body.String())
				}
				nextStart, nextEnd := getBounds()
				if !start.Equal(nextStart) || !end.Equal(nextEnd) {
					t.Fatalf("window advanced during paging: (%v, %v) -> (%v, %v)", start, end, nextStart, nextEnd)
				}
				for _, changed := range []string{"window=24h", bounds, "since=1d", ""} {
					result := request(changed + cursor)
					var envelope v2ErrorEnvelope
					if result.Code != http.StatusBadRequest || json.Unmarshal(result.Body.Bytes(), &envelope) != nil || envelope.Error.Code != "INVALID_CURSOR" {
						t.Fatalf("changed window %q: %d %s", changed, result.Code, result.Body.String())
					}
				}
			})
		})
	}
}

func TestV2CursorRejectsPublicDerivedAndMalformedTokens(t *testing.T) {
	privateKey := []byte("0123456789abcdef0123456789abcdef")
	server, err := NewServer(Options{
		StorePath: seedExpAPIStore(t, 1), CursorSigningKey: privateKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog := &stubV2CatalogSource{}
	server.v2Catalog = catalog
	request := httptest.NewRequest(http.MethodGet, "/api/v2/stellar/experiments/search", nil)
	opts, err := experimentSearchOptionsFromRequest(request, DefaultWorkspace)
	if err != nil {
		t.Fatal(err)
	}
	filterHash := v2ExperimentFilterHash("local", DefaultWorkspace, opts)
	payload := v2CursorPayload{
		Version: 2, FilterHash: filterHash, SortAt: "2026-09-18T12:00:00Z",
		Project: "project-a", ItemID: "experiment-a",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	publicKey := sha256.Sum256([]byte("tau.stellar.v2.cursor\x00" + DefaultWorkspace + "\x00local"))
	publicMAC := hmac.New(sha256.New, publicKey[:])
	_, _ = publicMAC.Write(body)
	forged := base64.RawURLEncoding.EncodeToString(append(body, publicMAC.Sum(nil)...))

	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet, "/api/v2/stellar/experiments/search?cursor="+url.QueryEscape(forged), nil))
	if rec.Code != http.StatusBadRequest || catalog.experimentCalls != 0 {
		t.Fatalf("public-derived cursor was accepted: status=%d calls=%d body=%s",
			rec.Code, catalog.experimentCalls, rec.Body.String())
	}

	payload.SortAt = "not-a-time"
	body, err = json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	privateMAC := hmac.New(sha256.New, privateKey)
	_, _ = privateMAC.Write(body)
	malformed := base64.RawURLEncoding.EncodeToString(append(body, privateMAC.Sum(nil)...))
	rec = httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet, "/api/v2/stellar/experiments/search?cursor="+url.QueryEscape(malformed), nil))
	if rec.Code != http.StatusBadRequest || catalog.experimentCalls != 0 {
		t.Fatalf("malformed cursor reached catalog: status=%d calls=%d body=%s",
			rec.Code, catalog.experimentCalls, rec.Body.String())
	}

	payload.Version = 1
	payload.SortAt = "2026-09-18T12:00:00Z"
	body, err = json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	privateMAC = hmac.New(sha256.New, privateKey)
	_, _ = privateMAC.Write(body)
	legacy := base64.RawURLEncoding.EncodeToString(append(body, privateMAC.Sum(nil)...))
	rec = httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet, "/api/v2/stellar/experiments/search?cursor="+url.QueryEscape(legacy), nil))
	if rec.Code != http.StatusBadRequest || catalog.experimentCalls != 0 {
		t.Fatalf("legacy cursor was accepted: status=%d calls=%d body=%s",
			rec.Code, catalog.experimentCalls, rec.Body.String())
	}
	payload.Version = 3
	previous, err := server.encodeV2Cursor(payload)
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet, "/api/v2/stellar/experiments/search?cursor="+url.QueryEscape(previous), nil))
	if rec.Code != http.StatusBadRequest || catalog.experimentCalls != 0 {
		t.Fatalf("previous ordering cursor was accepted: status=%d calls=%d body=%s",
			rec.Code, catalog.experimentCalls, rec.Body.String())
	}
}

func TestNewServerRejectsShortCursorSigningKey(t *testing.T) {
	if _, err := NewServer(Options{
		StorePath: seedExpAPIStore(t, 1), CursorSigningKey: []byte("too-short"),
	}); err == nil || !strings.Contains(err.Error(), "at least 32 bytes") {
		t.Fatalf("short cursor signing key error = %v", err)
	}
}

func TestV2CursorRemainsCompatibleWithExistingSignature(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1), CursorSigningKey: key})
	if err != nil {
		t.Fatal(err)
	}
	payload := v2CursorPayload{
		Version: 2, FilterHash: strings.Repeat("a", sha256.Size*2), SortAt: "2026-09-18T12:00:00Z",
		Project: "project-a", ItemID: "run-a",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(body)
	existing := base64.RawURLEncoding.EncodeToString(append(body, mac.Sum(nil)...))
	decoded, err := server.decodeV2Cursor(existing, payload.FilterHash)
	if err != nil || decoded == nil || decoded.ItemID != payload.ItemID {
		t.Fatalf("existing v2 cursor = %+v, %v", decoded, err)
	}
	if _, err := server.DecodeScopedCursor("tau.portal.history.v2", existing); err == nil {
		t.Fatal("v2 cursor accepted in history domain")
	}
}

func TestV2ExperimentCursorKeepsSameIDAcrossProjectsReachable(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1)})
	if err != nil {
		t.Fatal(err)
	}
	server.v2Catalog = &stubV2CatalogSource{experiments: []expstore.ExperimentSummary{
		{ExperimentRecord: expstore.ExperimentRecord{Project: "project-a", ExperimentID: "shared", UpdatedAt: "2026-09-18T12:00:00Z"}},
		{ExperimentRecord: expstore.ExperimentRecord{Project: "project-b", ExperimentID: "shared", UpdatedAt: "2026-09-18T12:00:00Z"}},
	}}

	first := httptest.NewRecorder()
	server.Handler().ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/api/v2/stellar/experiments/search?limit=1", nil))
	var firstPage v2ExperimentSearchResponse
	if first.Code != http.StatusOK || json.Unmarshal(first.Body.Bytes(), &firstPage) != nil || firstPage.NextCursor == "" {
		t.Fatalf("unexpected first page: status=%d body=%s", first.Code, first.Body.String())
	}
	second := httptest.NewRecorder()
	server.Handler().ServeHTTP(second, httptest.NewRequest(
		http.MethodGet,
		"/api/v2/stellar/experiments/search?limit=1&cursor="+url.QueryEscape(firstPage.NextCursor),
		nil,
	))
	var secondPage v2ExperimentSearchResponse
	if second.Code != http.StatusOK {
		t.Fatalf("second status=%d body=%s", second.Code, second.Body.String())
	}
	if err := json.Unmarshal(second.Body.Bytes(), &secondPage); err != nil {
		t.Fatal(err)
	}
	if len(secondPage.Experiments) != 1 ||
		secondPage.Experiments[0].Project == firstPage.Experiments[0].Project {
		t.Fatalf("project-scoped duplicate experiment was unreachable: first=%+v second=%+v", firstPage, secondPage)
	}
}

func TestV2ExperimentSearchCapsResultsAcrossPages(t *testing.T) {
	testV2ExperimentResultLimit(t, 1001, "result_limit")
}

func TestV2ExperimentSearchDoesNotClaimMoreAtExactResultLimit(t *testing.T) {
	testV2ExperimentResultLimit(t, 1000, "")
}

func testV2ExperimentResultLimit(t *testing.T, count int, expectedTermination string) {
	t.Helper()
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 0)})
	if err != nil {
		t.Fatal(err)
	}
	experiments := make([]expstore.ExperimentSummary, count)
	for i := range experiments {
		experiments[i].ExperimentRecord = expstore.ExperimentRecord{
			Project: "project-a", ExperimentID: fmt.Sprintf("exp-%04d", i), UpdatedAt: "2026-09-18T12:00:00Z",
		}
	}
	server.v2Catalog = &stubV2CatalogSource{experiments: experiments}
	cursor := ""
	total := 0
	for page := 0; page < 20; page++ {
		path := "/api/v2/stellar/experiments/search?limit=50"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		var result v2ExperimentSearchResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("page %d: status=%d body=%s", page, rec.Code, rec.Body.String())
		}
		total += len(result.Experiments)
		cursor = result.NextCursor
		if page < 19 && (cursor == "" || result.Metadata.TerminationReason != "") {
			t.Fatalf("page %d ended early: %+v", page, result.Metadata)
		}
		if page == 19 && (cursor != "" || result.Metadata.TerminationReason != expectedTermination ||
			result.Metadata.Partial != (expectedTermination != "")) {
			t.Fatalf("unexpected final page metadata: %+v", result.Metadata)
		}
	}
	if total != 1000 {
		t.Fatalf("returned %d experiments, want 1000", total)
	}
}

func TestV2KustoExperimentScanBudgetIsExplicit(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 0)})
	if err != nil {
		t.Fatal(err)
	}
	catalog := &stubV2CatalogSource{experimentResult: &v2ExperimentCatalogResult{
		ServedSources: []string{"kusto"},
		Result: expstore.ExperimentSearchResult{
			Truncated: true, ScanLimited: true, Warnings: []string{"narrow the search"},
		},
	}}
	server.v2Catalog = catalog
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v2/stellar/experiments/search?source=kusto", nil))
	var result v2ExperimentSearchResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil ||
		result.Metadata.TerminationReason != "scan_budget" || !result.Metadata.Partial || result.NextCursor != "" {
		t.Fatalf("unexpected budget response: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if catalog.lastExperimentOpts.Limit != 51 || catalog.lastExperimentOpts.ScanBudget != 2000 ||
		catalog.lastExperimentOpts.ScanBatchSize != 128 {
		t.Fatalf("unexpected source limits: %+v", catalog.lastExperimentOpts)
	}
}

func TestV2KustoCatalogOrderAndResumableBudget(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 0)})
	if err != nil {
		t.Fatal(err)
	}
	catalog := &stubV2CatalogSource{experimentResult: &v2ExperimentCatalogResult{
		ServedSources: []string{"kusto"},
		Result: expstore.ExperimentSearchResult{
			CatalogOrder: true, Truncated: true, ScanLimited: true,
			ContinuationAt: "2026-09-28T09:00:00Z", ContinuationID: "p\x00scanned",
			Experiments: []expstore.ExperimentSummary{
				{ExperimentRecord: expstore.ExperimentRecord{Project: "p", ExperimentID: "b"}, LatestRunAt: "2026-09-28T10:40:00Z", CatalogCursorAt: "2026-09-28T10:40:00Z"},
				{ExperimentRecord: expstore.ExperimentRecord{Project: "p", ExperimentID: "a"}, LatestRunAt: "2026-09-28T10:10:00Z", CatalogCursorAt: "2026-09-28T12:00:00Z"},
			},
		},
	}}
	server.v2Catalog = catalog
	request := func(cursor string) v2ExperimentSearchResponse {
		t.Helper()
		path := "/api/v2/stellar/experiments/search?source=kusto&window=24h&limit=1"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		var result v2ExperimentSearchResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		return result
	}
	first := request("")
	if len(first.Experiments) != 1 || first.Experiments[0].ExperimentID != "a" ||
		first.Experiments[0].LatestRunAt != "2026-09-28T10:10:00Z" || first.NextCursor == "" ||
		catalog.lastExperimentOpts.ScanBatchSize != 64 {
		t.Fatalf("catalog ordering was not preserved: %+v", first)
	}
	catalog.experimentResult.Result = expstore.ExperimentSearchResult{
		CatalogOrder: true, Truncated: true, ScanLimited: true,
		ContinuationAt: "2026-09-28T11:00:00Z", ContinuationID: "p\x00scanned",
	}
	empty := request(first.NextCursor)
	if catalog.lastExperimentOpts.CursorAt != "2026-09-28T12:00:00Z" ||
		catalog.lastExperimentOpts.CursorID != "p\x00a" || len(empty.Experiments) != 0 ||
		empty.NextCursor == "" || empty.Metadata.ContinuationReason != "scan_budget" || !empty.Metadata.Partial {
		t.Fatalf("unsafe empty-page continuation: %+v", empty)
	}
	catalog.experimentResult.Result = expstore.ExperimentSearchResult{
		CatalogOrder: true, Experiments: []expstore.ExperimentSummary{{
			ExperimentRecord: expstore.ExperimentRecord{Project: "p", ExperimentID: "b"},
			LatestRunAt:      "2026-09-28T10:40:00Z", CatalogCursorAt: "2026-09-28T10:40:00Z",
		}},
	}
	last := request(empty.NextCursor)
	if catalog.lastExperimentOpts.CursorAt != "2026-09-28T11:00:00Z" ||
		catalog.lastExperimentOpts.CursorID != "p\x00scanned" ||
		len(last.Experiments) != 1 || last.Experiments[0].ExperimentID != "b" || last.NextCursor != "" {
		t.Fatalf("match after empty page was skipped: %+v", last)
	}
}

func TestV2ExperimentRejectsChangedSourceOrder(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 0)})
	if err != nil {
		t.Fatal(err)
	}
	catalog := &stubV2CatalogSource{experimentResult: &v2ExperimentCatalogResult{
		Result: expstore.ExperimentSearchResult{
			CatalogOrder: true, Truncated: true,
			Experiments: []expstore.ExperimentSummary{{
				ExperimentRecord: expstore.ExperimentRecord{Project: "p", ExperimentID: "a"},
				CatalogCursorAt:  "2026-09-28T12:00:00Z",
			}},
		},
	}}
	server.v2Catalog = catalog
	path := "/api/v2/stellar/experiments/search?source=kusto&window=24h&limit=1"
	first := httptest.NewRecorder()
	server.Handler().ServeHTTP(first, httptest.NewRequest(http.MethodGet, path, nil))
	var page v2ExperimentSearchResponse
	if first.Code != http.StatusOK || json.Unmarshal(first.Body.Bytes(), &page) != nil || page.NextCursor == "" {
		t.Fatalf("first page: %d %s", first.Code, first.Body.String())
	}
	catalog.experimentResult.Result.CatalogOrder = false
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"&cursor="+url.QueryEscape(page.NextCursor), nil))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "INVALID_CURSOR") {
		t.Fatalf("changed source order must invalidate cursor: %d %s", rec.Code, rec.Body.String())
	}
}

func TestV2KustoSparseSearchResumesAfterCandidateBudget(t *testing.T) {
	catalogCalls := 0
	source := func(_ context.Context, query string) (string, error) {
		if strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"(") ||
			strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()") {
			return `[]`, nil
		}
		catalogCalls++
		start, count := 0, 0
		switch catalogCalls {
		case 1:
			start, count = 0, 64
		case 2:
			start, count = 64, 1000
		case 3:
			start, count = 1064, 936
		case 4:
			if !strings.Contains(query, "'exp-1999'") {
				t.Fatalf("next request did not resume after last scanned candidate: %s", query)
			}
			return `[{"workspace_id":"default","project":"fixture","experiment_id":"needle","run_id":"needle","created_time":"2026-09-28T10:00:00Z","latest_activity_at":"2026-09-28T10:00:00Z"}]`, nil
		default:
			t.Fatalf("unexpected catalog query %d", catalogCalls)
		}
		var rows []string
		for i := start; i < start+count; i++ {
			rows = append(rows, fmt.Sprintf(`{"workspace_id":"default","project":"fixture","experiment_id":"exp-%04d","run_id":"run-%04d","created_time":"2026-09-28T10:00:00Z","latest_activity_at":"2026-09-28T10:00:00Z"}`, i, i))
		}
		return "[" + strings.Join(rows, ",") + "]", nil
	}
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 0), KustoNativeQuery: source})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v2/stellar/experiments/search?source=kusto&project=fixture&q=needle&start=2026-09-28T09:00:00Z&end=2026-09-28T11:00:00Z&limit=1"
	request := func(path string) v2ExperimentSearchResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		var page v2ExperimentSearchResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		return page
	}
	first := request(path)
	if len(first.Experiments) != 0 || first.NextCursor == "" || first.Metadata.ContinuationReason != "scan_budget" || catalogCalls != 3 {
		t.Fatalf("budget-limited first page: %+v calls=%d", first, catalogCalls)
	}
	next := request(path + "&cursor=" + url.QueryEscape(first.NextCursor))
	if len(next.Experiments) != 1 || next.Experiments[0].ExperimentID != "needle" || next.NextCursor != "" || catalogCalls != 4 {
		t.Fatalf("resumed matching page: %+v calls=%d", next, catalogCalls)
	}
}

func TestV2ErrorsDistinguishClientDependencyConflictAndInternalFailures(t *testing.T) {
	tests := []struct {
		name           string
		path           string
		err            error
		wantStatus     int
		wantCode       string
		classification string
	}{
		{name: "client", path: "/api/v2/stellar/experiments/search?limit=0", wantStatus: http.StatusBadRequest, wantCode: "INVALID_ARGUMENT", classification: "client"},
		{name: "conflict", err: expstore.ErrConflict, wantStatus: http.StatusConflict, wantCode: "CONFLICT", classification: "client"},
		{name: "unavailable", err: errors.New("Kusto endpoint is not configured"), wantStatus: http.StatusServiceUnavailable, wantCode: "SOURCE_UNAVAILABLE", classification: "dependency"},
		{name: "upstream", err: errors.New("Kusto query response reported errors"), wantStatus: http.StatusBadGateway, wantCode: "UPSTREAM_FAILURE", classification: "dependency"},
		{name: "timeout", path: "/api/v2/stellar/experiments/search?window=24h", err: context.DeadlineExceeded, wantStatus: http.StatusGatewayTimeout, wantCode: "UPSTREAM_TIMEOUT", classification: "dependency"},
		{name: "internal", err: errors.New("sqlite scan failed"), wantStatus: http.StatusInternalServerError, wantCode: "INTERNAL", classification: "internal"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1)})
			if err != nil {
				t.Fatal(err)
			}
			if test.err != nil {
				server.v2Catalog = &stubV2CatalogSource{experimentErr: test.err}
			}
			path := test.path
			if path == "" {
				path = "/api/v2/stellar/experiments/search"
			}
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, test.wantStatus, rec.Body.String())
			}
			var envelope v2ErrorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			if envelope.Error.Code != test.wantCode || envelope.Error.Classification != test.classification {
				t.Fatalf("unexpected error: %+v", envelope.Error)
			}
			if test.name == "timeout" && !strings.Contains(envelope.Error.Message, "narrow the time range or project") {
				t.Fatalf("timeout must explain how to narrow the search: %+v", envelope.Error)
			}
		})
	}
}

func TestV2CatalogSourceSeamIsModeIndependent(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1)})
	if err != nil {
		t.Fatal(err)
	}
	catalog := &stubV2CatalogSource{}
	server.v2Catalog = catalog

	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v2/stellar/experiments/search?project=adapter-project", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var response v2ExperimentSearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if catalog.experimentCalls != 1 || len(response.Experiments) != 1 ||
		response.Experiments[0].ExperimentID != "adapter-experiment" ||
		response.Experiments[0].Project != "adapter-project" {
		t.Fatalf("canonical search did not use catalog seam: calls=%d response=%+v", catalog.experimentCalls, response)
	}
}

func TestV2CatalogFunctionsSurfaceFailure(t *testing.T) {
	var query string
	server, err := NewServer(Options{
		Source:               "kusto",
		Workspace:            "workspace-a",
		KustoAllowedProjects: []string{"project-a"},
		KustoNativeQuery: func(_ context.Context, generated string) (string, error) {
			query = generated
			return "", errors.New("Kusto query response reported errors: catalog function unavailable")
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		"/api/v2/stellar/experiments/search?project=project-a&limit=10",
		nil,
	))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()") {
		t.Fatalf("function-backed discovery did not query the stable run catalog:\n%s", query)
	}
}

func TestV2LocalMeasurementCoverageIsPartial(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "local-history")
	store, _, err := expstore.Init(ctx, root, expstore.InitOptions{Name: "initial", Project: "research", Group: "initial"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.RecordRunData(ctx, expstore.RecordRunDataOptions{
		Run: expstore.RunRecord{
			RunID: "run-a", ExperimentID: "experiment-a", Project: "research", RunGroupID: "batch",
			CreatedAt: "2025-07-17T15:00:00Z", State: "succeeded",
		},
		MetricFiles: []expstore.MetricFileRecord{{
			FileID: "needs-index", RunID: "run-a", Format: "parquet", SchemaVersion: expstore.MetricSchemaVersion,
			Path: "unused.parquet", CreatedAt: "2025-07-17T15:00:00Z", RowCount: 1,
		}},
	})
	closeErr := store.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("prepare old packet: %v, %v", err, closeErr)
	}
	server, err := NewServer(Options{Source: "local", StorePath: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/api/v2/stellar/experiments/search",
		"/api/v2/stellar/experiments/experiment-a/runs",
	} {
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"?start=2025-07-17T18:00:00Z&end=2025-07-17T19:00:00Z", nil))
		var envelope struct {
			Metadata v2Metadata `json:"metadata"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &envelope) != nil ||
			!envelope.Metadata.Partial || !strings.Contains(rec.Body.String(), "index-measurements") {
			t.Fatalf("expected incomplete coverage for %s, got %d %s", path, rec.Code, rec.Body.String())
		}
	}
}

func TestV2ADXWindowCoverageIsIndependentOfPagination(t *testing.T) {
	const complete = `{"workspace_id":"workspace-a","project":"project-a","experiment_id":"exp-a","run_id":"complete","has_lifecycle":true,"created_time":"2026-09-28T10:30:00Z","latest_activity_at":"2026-09-28T10:30:00Z"}`
	const missing = `{"workspace_id":"workspace-a","project":"project-a","experiment_id":"exp-a","run_id":"missing","has_metrics":true,"first_metric_at":"2026-09-28T10:10:00Z","latest_activity_at":"2026-09-28T10:10:00Z"}`
	const ambiguous = `{"workspace_id":"workspace-a","project":"project-a","experiment_id":"exp-a","run_id":"ambiguous","cluster":"a","ambiguous_cluster":true,"created_time":"2026-09-28T10:40:00Z","latest_activity_at":"2026-09-28T10:40:00Z"}`
	for _, test := range []struct {
		name, extra, warning string
		wantRuns             int
	}{
		{name: "complete", wantRuns: 1},
		{name: "missing samples", extra: missing, warning: "window metric coverage is incomplete", wantRuns: 2},
		{name: "ambiguous cluster", extra: ambiguous, warning: "omitted ambiguous run identities", wantRuns: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			candidates := complete
			if test.extra != "" {
				candidates += "," + test.extra
			}
			server, err := NewServer(Options{
				Source: "kusto", Workspace: "workspace-a",
				KustoNativeQuery: func(_ context.Context, query string) (string, error) {
					switch {
					case strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()"):
						return "[" + candidates + "]", nil
					case strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"("),
						strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()"):
						return `[]`, nil
					default:
						return "", fmt.Errorf("unexpected catalog query: %s", query)
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{
				"/api/v2/stellar/experiments/search",
				"/api/v2/stellar/experiments/exp-a/runs",
			} {
				rec := httptest.NewRecorder()
				server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
					path+"?project=project-a&start=2026-09-28T10:00:00Z&end=2026-09-28T11:00:00Z", nil))
				var result struct {
					Metadata    v2Metadata     `json:"metadata"`
					NextCursor  string         `json:"next_cursor"`
					Runs        []v2Run        `json:"runs"`
					Experiments []v2Experiment `json:"experiments"`
				}
				if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil ||
					result.Metadata.Partial != (test.warning != "") || result.NextCursor != "" ||
					(test.warning == "" && len(result.Metadata.Warnings) != 0) ||
					(test.warning != "" && !strings.Contains(strings.Join(result.Metadata.Warnings, " "), test.warning)) {
					t.Fatalf("%s: unexpected response %d %s", path, rec.Code, rec.Body.String())
				}
				if strings.HasSuffix(path, "/runs") {
					if len(result.Runs) != test.wantRuns {
						t.Fatalf("%s changed run membership: %s", path, rec.Body.String())
					}
				} else if len(result.Experiments) != 1 || result.Experiments[0].RunCount != test.wantRuns {
					t.Fatalf("%s changed experiment membership: %s", path, rec.Body.String())
				}
			}
		})
	}
}

func TestV2ADXRunPaginationBeyondFormerScanBudget(t *testing.T) {
	const candidate = `{"workspace_id":"workspace-a","project":"project-a","experiment_id":"exp-a","run_id":"candidate-%05d","run_group_id":"g0","created_time":"2026-09-28T12:00:00Z","first_activity_at":"2026-09-28T09:00:00Z","latest_activity_at":"2026-09-28T12:00:00Z","has_metrics":true}`
	const groupA = `{"workspace_id":"workspace-a","project":"project-a","experiment_id":"exp-a","run_id":"shared","run_group_id":"g1","created_time":"2026-09-28T10:30:00Z","latest_activity_at":"2026-09-28T10:30:00Z"}`
	const groupB = `{"workspace_id":"workspace-a","project":"project-a","experiment_id":"exp-a","run_id":"shared","run_group_id":"g2","created_time":"2026-09-28T10:30:00Z","latest_activity_at":"2026-09-28T10:30:00Z"}`
	const older = `{"workspace_id":"workspace-a","project":"project-a","experiment_id":"exp-a","run_id":"older","run_group_id":"g3","created_time":"2026-09-28T10:20:00Z","latest_activity_at":"2026-09-28T10:20:00Z"}`
	sourcePages := make([]string, 10)
	for page := range sourcePages {
		batch := make([]string, 1000)
		for i := range batch {
			batch[i] = fmt.Sprintf(candidate, page*len(batch)+i)
		}
		sourcePages[page] = "[" + strings.Join(batch, ",") + "]"
	}
	lastPage := "[" + groupA + "," + groupB + "," + older + "]"

	for _, test := range []struct {
		name       string
		timeoutAt  int
		wantGroups []string
	}{
		{name: "all pages", wantGroups: []string{"g1", "g2", "g3"}},
		{name: "timeout after sparse batches", timeoutAt: 9},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			previousGroup := ""
			server, err := NewServer(Options{
				Source: "kusto", Workspace: "workspace-a",
				KustoNativeQuery: func(_ context.Context, query string) (string, error) {
					switch {
					case strings.Contains(query, exptelemetry.WindowMetricEventRowsFunction+"("),
						strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()"):
						return `[]`, nil
					case !strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()"):
						return "", fmt.Errorf("unexpected catalog query: %s", query)
					}
					calls++
					if previousGroup != "" {
						if calls != 1 || !strings.Contains(query, "cursor_sort_at < todatetime('2026-09-28T10:30:00Z')") ||
							!strings.Contains(query, "run_id == 'shared'") || !strings.Contains(query, "'"+previousGroup+"'") {
							t.Fatalf("next public page lost its group boundary: %s", query)
						}
						if previousGroup == "g1" {
							return "[" + groupB + "," + older + "]", nil
						}
						return "[" + older + "]", nil
					}
					if calls > 1 && (!strings.Contains(query, "cursor_sort_at < todatetime('2026-09-28T12:00:00Z')") ||
						!strings.Contains(query, fmt.Sprintf("'candidate-%05d'", (calls-1)*1000-1)) || !strings.Contains(query, "'g0'")) {
						t.Fatalf("batch %d did not advance past the last raw candidate: %s", calls, query)
					}
					if calls == test.timeoutAt {
						return "", context.DeadlineExceeded
					}
					if calls <= len(sourcePages) {
						return sourcePages[calls-1], nil
					}
					if calls != len(sourcePages)+1 {
						t.Fatal("queried past exhaustion")
					}
					return lastPage, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			const path = "/api/v2/stellar/experiments/exp-a/runs?project=project-a&start=2026-09-28T10:00:00Z&end=2026-09-28T11:00:00Z&limit=1"
			get := func(cursor string) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"&cursor="+url.QueryEscape(cursor), nil))
				return rec
			}
			if test.timeoutAt != 0 {
				rec := get("")
				var result v2ErrorEnvelope
				if calls != test.timeoutAt || rec.Code != http.StatusGatewayTimeout ||
					json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Error.Code != "UPSTREAM_TIMEOUT" {
					t.Fatalf("want a timeout, got %d %s after %d source batches", rec.Code, rec.Body.String(), calls)
				}
				return
			}
			cursor := ""
			for i, wantGroup := range test.wantGroups {
				calls = 0
				rec := get(cursor)
				var result v2RunListResponse
				if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil ||
					len(result.Runs) != 1 || result.Runs[0].RunGroupID != wantGroup || result.Metadata.Partial ||
					(result.NextCursor != "") != (i < len(test.wantGroups)-1) {
					t.Fatalf("page %d: want group %q, got %d %s after %d source batches", i+1, wantGroup, rec.Code, rec.Body.String(), calls)
				}
				cursor = result.NextCursor
				previousGroup = wantGroup
			}
		})
	}
}

func TestV2DiscoveryRangeLimitReturnsClientError(t *testing.T) {
	calls := 0
	server, err := NewServer(Options{
		Source: "kusto", Workspace: "workspace-a", KustoMaxDiscoverySince: "1h",
		KustoNativeQuery: func(context.Context, string) (string, error) {
			calls++
			return "[]", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"since=2h", "window=2h", "start=2026-09-18T10:00:00Z&end=2026-09-18T12:00:00Z",
	} {
		t.Run(query, func(t *testing.T) {
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v2/stellar/experiments/search?"+query, nil))
			var body v2ErrorEnvelope
			if rec.Code != http.StatusBadRequest || json.Unmarshal(rec.Body.Bytes(), &body) != nil ||
				body.Error.Code != "INVALID_ARGUMENT" || body.Error.Retryable || calls != 0 {
				t.Fatalf("expected a non-retryable error before querying ADX: %d %s (%d calls)", rec.Code, rec.Body.String(), calls)
			}
		})
	}
}

func TestKustoFileSearchSeparatesExperimentRunIdentities(t *testing.T) {
	metricsFile := filepath.Join(t.TempDir(), "shared-run.jsonl")
	if err := os.WriteFile(metricsFile, []byte(
		`{"workspace_id":"workspace-a","project":"project-a","experiment_id":"exp-a","run_group_id":"g","run_id":"shared","metric_name":"loss","step":10,"wall_time":"2026-09-18T12:00:00Z","value":0.25}`+"\n"+
			`{"workspace_id":"workspace-a","project":"project-a","experiment_id":"exp-a","run_group_id":"g","run_id":"shared","metric_name":"tau/run_status","step":10,"wall_time":"2026-09-18T12:00:01Z","value":1,"tags":"{\"tau.status.state\":\"succeeded\"}"}`+"\n"+
			`{"workspace_id":"workspace-a","project":"project-a","experiment_id":"exp-b","run_group_id":"g","run_id":"shared","metric_name":"accuracy","step":20,"wall_time":"2026-09-18T12:00:00Z","value":0.75}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{Source: "kusto", Workspace: "workspace-a", KustoMetricsFile: metricsFile})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	const bounds = "?start=2026-09-18T11:00:00Z&end=2026-09-18T13:00:00Z"
	for _, test := range []struct{ experiment, metric string }{{"exp-a", "loss"}, {"exp-b", "accuracy"}} {
		t.Run(test.experiment, func(t *testing.T) {
			rec := get("/api/v2/stellar/experiments/" + test.experiment + "/runs" + bounds)
			var page v2RunListResponse
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil ||
				len(page.Runs) != 1 || page.Runs[0].RunID != "shared" ||
				len(page.Runs[0].MetricNames) != 1 || page.Runs[0].MetricNames[0] != test.metric ||
				(page.Runs[0].LifecycleState == "succeeded") != (test.experiment == "exp-a") {
				t.Fatalf("unexpected scoped run list: %d %s", rec.Code, rec.Body.String())
			}
			detail := get("/api/v2/stellar/runs/shared?target=" + test.experiment + "&project=project-a")
			var result v2RunDetailResponse
			if detail.Code != http.StatusOK || json.Unmarshal(detail.Body.Bytes(), &result) != nil || result.Run.ExperimentID != test.experiment {
				t.Fatalf("unexpected run detail: %d %s", detail.Code, detail.Body.String())
			}
		})
	}
	ambiguous := get("/api/v2/stellar/runs/shared?project=project-a")
	if ambiguous.Code != http.StatusConflict || !strings.Contains(ambiguous.Body.String(), "experiment") {
		t.Errorf("expected an experiment-specific conflict: %d %s", ambiguous.Code, ambiguous.Body.String())
	}
	broad := get("/api/stellar/runs" + bounds)
	var result runSearchResponse
	if broad.Code != http.StatusOK || json.Unmarshal(broad.Body.Bytes(), &result) != nil ||
		len(result.Runs) != 2 || result.Runs[0].ExperimentID == result.Runs[1].ExperimentID {
		t.Fatalf("unexpected broad run list: %d %s", broad.Code, broad.Body.String())
	}
	wantValues := map[string]float64{"exp-a": 0.25, "exp-b": 0.75}
	for _, run := range result.Runs {
		if len(run.Metrics) != 1 || run.Metrics[0].LatestValue != wantValues[run.ExperimentID] {
			t.Fatalf("incorrect metric summary for %q: %+v", run.ExperimentID, run.Metrics)
		}
	}
}

func TestAutoSearchDeduplicatesOnlyTheSameExperimentRun(t *testing.T) {
	run := func(experiment, source string) sourcedRun {
		return sourcedRun{RunSearchRun: expstore.RunSearchRun{RunRecord: expstore.RunRecord{
			Project: "project-a", ExperimentID: experiment, RunID: "shared",
		}}, Source: source}
	}
	result := mergeRunSearchResults(
		runSearchResponse{Runs: []sourcedRun{run("exp-a", "local")}},
		runSearchResponse{Runs: []sourcedRun{run("exp-a", "kusto"), run("exp-b", "kusto")}}, "", 10)
	if len(result.Runs) != 2 || result.Runs[0].Source != "local" || result.Runs[1].ExperimentID != "exp-b" {
		t.Fatalf("lost distinct experiment or local precedence: %+v", result.Runs)
	}
}

func TestAutoRangedRunSearchDeduplicatesOnlyFullIdentity(t *testing.T) {
	ctx := t.Context()
	store, _, err := expstore.Init(ctx, filepath.Join(t.TempDir(), "store"), expstore.InitOptions{Name: "local", Project: "project-a"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	metricsFile := filepath.Join(t.TempDir(), "auto-ranged.jsonl")
	if err := os.WriteFile(metricsFile, []byte(
		`{"project":"project-a","experiment_id":"exp-a","run_group_id":"g1","run_id":"shared","metric_name":"one","step":1,"wall_time":"2026-09-18T12:00:00Z","value":1,"tags":"{\"tau_workspace\":\"workspace-a\"}"}`+"\n"+
			`{"workspace_id":"workspace-a","project":"project-a","experiment_id":"exp-a","run_group_id":"g2","run_id":"shared","metric_name":"two","step":1,"wall_time":"2026-09-18T12:00:00Z","value":2,"tags":"{\"tau_workspace\":\"workspace-b\"}"}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{Source: "auto", StorePath: store.Root, KustoMetricsFile: metricsFile, Workspace: "workspace-a"})
	if err != nil {
		t.Fatal(err)
	}
	const bounds = "&start=2026-09-18T11:00:00Z&end=2026-09-18T13:00:00Z"
	assertRuns := func(t *testing.T, dateQuery string, want map[string]int) {
		t.Helper()
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
			"/api/stellar/runs?project=project-a"+dateQuery, nil))
		var result runSearchResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("run search returned %d: %s", rec.Code, rec.Body.String())
		}
		got := make(map[string]int)
		for _, run := range result.Runs {
			got[run.Source+"/"+run.RunGroupID+"/"+strings.Join(run.MetricNames, ",")]++
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("run search returned %v, want %v", got, want)
		}
	}
	t.Run("empty local store", func(t *testing.T) {
		want := map[string]int{"kusto/g1/one": 1, "kusto/g2/two": 1}
		assertRuns(t, bounds, want)
		assertRuns(t, "", want)
	})
	t.Run("prefer local only for a complete duplicate", func(t *testing.T) {
		_, err := store.RecordRunData(ctx, expstore.RecordRunDataOptions{
			Run: expstore.RunRecord{
				RunID: "shared", Project: "project-a", ExperimentID: "exp-a", RunGroupID: "g1",
				CreatedAt: "2026-09-18T12:00:00Z",
			},
			Tags: []expstore.TagRecord{{ScopeType: "run", ScopeID: "shared", Key: exptelemetry.TauWorkspaceTag, Value: "workspace-a"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]int{"local/g1/": 1, "kusto/g2/two": 1}
		assertRuns(t, bounds, want)
		assertRuns(t, "", want)
	})
	t.Run("workspace is part of the key", func(t *testing.T) {
		run := func(workspace, source string) sourcedRun {
			return sourcedRun{RunSearchRun: expstore.RunSearchRun{
				RunRecord: expstore.RunRecord{Project: "project-a", ExperimentID: "exp-a", RunGroupID: "g1", RunID: "shared"},
				Tags:      map[string]string{exptelemetry.TauWorkspaceTag: workspace},
			}, Source: source}
		}
		local, remote := run("workspace-a", "local"), run("workspace-b", "kusto")
		result := mergeRunSearchResults(runSearchResponse{Runs: []sourcedRun{local}}, runSearchResponse{Runs: []sourcedRun{remote}}, "workspace-a", 10)
		if len(result.Runs) != 2 {
			t.Fatalf("merge retained %d runs across distinct workspaces, want 2", len(result.Runs))
		}
	})
}

func TestAutoSearchKeepsVisibleTaglessLocalRecord(t *testing.T) {
	ctx := t.Context()
	store, _, err := expstore.Init(ctx, filepath.Join(t.TempDir(), "store"), expstore.InitOptions{Name: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.RecordRunData(ctx, expstore.RecordRunDataOptions{Run: expstore.RunRecord{
		RunID: "shared", Project: "fixture", ExperimentID: "exp-a", RunGroupID: "group-a",
		CreatedAt: "2026-09-18T12:00:00Z",
	}}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "adx.jsonl")
	if err := os.WriteFile(file, []byte(
		`{"workspace_id":"workspace-a","project":"fixture","experiment_id":"exp-a","run_group_id":"group-a","run_id":"shared","metric_name":"loss","step":1,"wall_time":"2026-09-18T12:00:00Z","value":1}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{Source: "auto", StorePath: store.Root, KustoMetricsFile: file, Workspace: "workspace-a"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, query string
	}{
		{"no range", ""},
		{"date window", "&start=2026-09-18T11:00:00Z&end=2026-09-18T13:00:00Z"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/stellar/runs?project=fixture"+tt.query, nil))
			var out runSearchResponse
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
				t.Fatalf("unexpected run search: %d %s", rec.Code, rec.Body.String())
			}
			got := make(map[string]int)
			for _, run := range out.Runs {
				got[run.Source+"/"+run.RunGroupID]++
			}
			if len(out.Runs) != 1 || got["local/group-a"] != 1 {
				t.Fatalf("run identities = %v, want only local/group-a", got)
			}
		})
	}
}

func TestLegacyRemoteWindowMetricFiltersFailBeforeAutoFallback(t *testing.T) {
	calls := 0
	server, err := NewServer(Options{
		StorePath: seedExpAPIStore(t, 1), Workspace: "workspace-a",
		KustoNativeQuery: func(context.Context, string) (string, error) {
			calls++
			return "[]", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, resource := range []string{"runs", "experiments"} {
		for _, source := range []string{"kusto", "auto"} {
			t.Run(resource+"/"+source, func(t *testing.T) {
				rec := httptest.NewRecorder()
				server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/stellar/"+resource+
					"?source="+source+"&start=2026-09-18T11:00:00Z&end=2026-09-18T13:00:00Z&metric_filter=loss%3C1", nil))
				if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "does not support exact window metric") || calls != 0 {
					t.Fatalf("expected a capability error before querying remote or falling back, got %d %s (%d calls)", rec.Code, rec.Body.String(), calls)
				}
			})
		}
	}
}

func TestV2CanonicalKustoReadsFromMetricsFileWithoutLiveTransport(t *testing.T) {
	metricsFile := filepath.Join(t.TempDir(), "typed-compatible-metrics.jsonl")
	if err := os.WriteFile(metricsFile, []byte(
		`{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_group_id":"group-a","run_id":"run-a","metric_name":"loss","step":10,"wall_time":"2026-09-18T12:00:00Z","value":0.25}`+"\n"+
			`{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_group_id":"group-a","run_id":"run-a","metric_name":"tau/run_status","step":10,"wall_time":"2026-09-18T12:00:01Z","value":1,"tags":"{\"tau.status.state\":\"succeeded\"}"}`+"\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{
		Source: "kusto", Workspace: "workspace-a", KustoMetricsFile: metricsFile,
		KustoAllowedProjects: []string{"project-a"},
	})
	if err != nil {
		t.Fatal(err)
	}

	experiments := httptest.NewRecorder()
	server.Handler().ServeHTTP(experiments, httptest.NewRequest(
		http.MethodGet, "/api/v2/stellar/experiments/search?project=project-a", nil))
	if experiments.Code != http.StatusOK {
		t.Fatalf("experiment search status=%d body=%s", experiments.Code, experiments.Body.String())
	}
	var experimentResponse v2ExperimentSearchResponse
	if err := json.Unmarshal(experiments.Body.Bytes(), &experimentResponse); err != nil {
		t.Fatal(err)
	}
	if len(experimentResponse.Experiments) != 1 ||
		experimentResponse.Experiments[0].ExperimentID != "experiment-a" {
		t.Fatalf("experiment search response=%+v", experimentResponse)
	}

	detail := httptest.NewRecorder()
	server.Handler().ServeHTTP(detail, httptest.NewRequest(
		http.MethodGet, "/api/v2/stellar/runs/run-a?project=project-a&target=experiment-a", nil))
	if detail.Code != http.StatusOK {
		t.Fatalf("run detail status=%d body=%s", detail.Code, detail.Body.String())
	}
	var detailResponse v2RunDetailResponse
	if err := json.Unmarshal(detail.Body.Bytes(), &detailResponse); err != nil {
		t.Fatal(err)
	}
	if detailResponse.Run.RunID != "run-a" || detailResponse.Run.ExperimentID != "experiment-a" {
		t.Fatalf("run detail response=%+v", detailResponse)
	}

	series := httptest.NewRecorder()
	server.Handler().ServeHTTP(series, httptest.NewRequest(
		http.MethodGet,
		"/api/v2/stellar/runs/run-a/series?project=project-a&target=experiment-a&metric=loss&start_step=10&end_step=10&max_points=10",
		nil,
	))
	if series.Code != http.StatusOK {
		t.Fatalf("series status=%d body=%s", series.Code, series.Body.String())
	}
	var seriesResponse v2SeriesResponse
	if err := json.Unmarshal(series.Body.Bytes(), &seriesResponse); err != nil {
		t.Fatal(err)
	}
	if seriesResponse.RunID != "run-a" || seriesResponse.Metric != "loss" ||
		seriesResponse.SourcePoints != 1 || seriesResponse.ReturnedPoints != 1 ||
		len(seriesResponse.Points) != 1 || seriesResponse.Points[0].Step != 10 ||
		seriesResponse.Points[0].Value != 0.25 {
		t.Fatalf("series response=%+v", seriesResponse)
	}
}

func TestV2RunListPaginatesWithValidatedOpaqueCursor(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 3)})
	if err != nil {
		t.Fatal(err)
	}
	catalog := &stubV2CatalogSource{runs: runSearchResponse{
		RunSearchResult: expstore.RunSearchResult{Total: 3},
		Runs: []sourcedRun{
			{RunSearchRun: expstore.RunSearchRun{RunRecord: expstore.RunRecord{RunID: "run-a", ExperimentID: "experiment-alpha", CreatedAt: "2026-09-18T12:00:00Z"}}, Source: "local"},
			{RunSearchRun: expstore.RunSearchRun{RunRecord: expstore.RunRecord{RunID: "run-b", ExperimentID: "experiment-alpha", CreatedAt: "2026-09-18T11:00:00Z"}}, Source: "local"},
			{RunSearchRun: expstore.RunSearchRun{RunRecord: expstore.RunRecord{RunID: "run-c", ExperimentID: "experiment-alpha", CreatedAt: "2026-09-18T10:00:00Z"}}, Source: "local"},
		},
	}}
	server.v2Catalog = catalog
	first := httptest.NewRecorder()
	server.Handler().ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/api/v2/stellar/experiments/experiment-alpha/runs?limit=1", nil))
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, body=%s", first.Code, first.Body.String())
	}
	var firstPage v2RunListResponse
	if err := json.Unmarshal(first.Body.Bytes(), &firstPage); err != nil {
		t.Fatal(err)
	}
	if len(firstPage.Runs) != 1 || firstPage.NextCursor == "" || firstPage.Metadata.Partial {
		t.Fatalf("unexpected first page: %+v", firstPage)
	}

	second := httptest.NewRecorder()
	secondPath := "/api/v2/stellar/experiments/experiment-alpha/runs?limit=1&cursor=" + url.QueryEscape(firstPage.NextCursor)
	server.Handler().ServeHTTP(second, httptest.NewRequest(http.MethodGet, secondPath, nil))
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d, body=%s", second.Code, second.Body.String())
	}
	var secondPage v2RunListResponse
	if err := json.Unmarshal(second.Body.Bytes(), &secondPage); err != nil {
		t.Fatal(err)
	}
	if len(secondPage.Runs) != 1 || secondPage.Runs[0].RunID == firstPage.Runs[0].RunID {
		t.Fatalf("cursor did not advance: first=%+v second=%+v", firstPage.Runs, secondPage.Runs)
	}
	if catalog.lastRunOpts.CursorAt == "" || catalog.lastRunOpts.CursorID == "" {
		t.Fatalf("validated cursor was not passed to the catalog source: %+v", catalog.lastRunOpts)
	}
	if catalog.lastRunOpts.ExactExperimentID != "experiment-alpha" {
		t.Fatalf("experiment path was not passed as an exact source predicate: %+v", catalog.lastRunOpts)
	}

	tampered := httptest.NewRecorder()
	tamperedPath := "/api/v2/stellar/experiments/experiment-alpha/runs?limit=1&cursor=" + url.QueryEscape(firstPage.NextCursor+"x")
	server.Handler().ServeHTTP(tampered, httptest.NewRequest(http.MethodGet, tamperedPath, nil))
	if tampered.Code != http.StatusBadRequest {
		t.Fatalf("tampered cursor status = %d, body=%s", tampered.Code, tampered.Body.String())
	}
	var envelope v2ErrorEnvelope
	if err := json.Unmarshal(tampered.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Error.Code != "INVALID_CURSOR" || envelope.Error.Classification != "client" || envelope.Error.Retryable {
		t.Fatalf("unexpected cursor error: %+v", envelope.Error)
	}
}

func TestV2LocalRunSearchContinuesAfterEmptyBudgetPage(t *testing.T) {
	ctx := t.Context()
	root := seedExpAPIStore(t, 0)
	store, err := expstore.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i <= v2LocalScanBudget; i++ {
		state := "failed"
		if i == v2LocalScanBudget {
			state = "succeeded"
		}
		_, err := store.RecordRunData(ctx, expstore.RecordRunDataOptions{Run: expstore.RunRecord{
			RunID: fmt.Sprintf("budget-%03d", i), Project: "project-alpha", RunGroupID: "reference-group",
			State: state, CreatedAt: "2026-09-10T18:05:00Z",
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{StorePath: root})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v2/stellar/experiments/experiment-alpha/runs?project=project-alpha&lifecycle=succeeded&limit=1"
	request := func(path string) v2RunListResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
		}
		var result v2RunListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	first := request(path)
	if len(first.Runs) != 0 || first.NextCursor == "" || first.Metadata.Partial || first.Metadata.ContinuationReason != "scan_budget" {
		t.Fatalf("unexpected first page: %+v", first)
	}
	second := request(path + "&cursor=" + url.QueryEscape(first.NextCursor))
	if len(second.Runs) != 1 || second.Runs[0].RunID != fmt.Sprintf("budget-%03d", v2LocalScanBudget) || second.NextCursor != "" {
		t.Fatalf("unexpected second page: %+v", second)
	}
}

func TestV2RangedFileRunPaginationDistinguishesGroups(t *testing.T) {
	file := filepath.Join(t.TempDir(), "metrics.jsonl")
	if err := os.WriteFile(file, []byte(
		`{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_group_id":"group-b","run_id":"shared","metric_name":"loss","step":1,"wall_time":"2026-09-18T12:00:00Z","value":2}`+"\n"+
			`{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_id":"shared","metric_name":"loss","step":1,"wall_time":"2026-09-18T12:00:00Z","value":1}`+"\n"+
			`{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-b","run_group_id":"experiment-a","run_id":"shared","metric_name":"loss","step":1,"wall_time":"2026-09-18T12:00:00Z","value":9}`+"\n"+
			`{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_group_id":"group-c","run_id":"older","metric_name":"loss","step":1,"wall_time":"2026-09-18T11:00:00Z","value":3}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{Source: "kusto", Workspace: "workspace-a", KustoMetricsFile: file})
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/v2/stellar/experiments/experiment-a/runs?project=project-a&start=2026-09-18T00:00:00Z&end=2026-09-19T00:00:00Z&limit=1"
	get := func(cursor string) v2RunListResponse {
		t.Helper()
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"&cursor="+url.QueryEscape(cursor), nil))
		var page v2RunListResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Runs) != 1 {
			t.Fatalf("unexpected page: status=%d body=%s", rec.Code, rec.Body.String())
		}
		return page
	}
	cursor := ""
	for i, group := range []string{"", "group-b", "group-c"} {
		page := get(cursor)
		if page.Runs[0].RunGroupID != group || (page.NextCursor == "") != (i == 2) {
			t.Fatalf("page %d: want group %q, got %+v", i+1, group, page)
		}
		cursor = page.NextCursor
	}
	opts, err := runSearchOptionsFromRequest(httptest.NewRequest(http.MethodGet, path, nil), "workspace-a")
	if err != nil {
		t.Fatal(err)
	}
	opts.Target, opts.ExactExperimentID = "experiment-a", "experiment-a"
	legacy, err := server.encodeV2Cursor(v2CursorPayload{
		Version: 2, Project: "project-a", ItemID: "shared", SortAt: "2026-09-18T12:00:00Z",
		FilterHash: v2RunFilterHash("kusto", "workspace-a", opts),
	})
	if err != nil {
		t.Fatal(err)
	}
	if page := get(legacy); page.Runs[0].RunID != "older" || page.NextCursor != "" {
		t.Fatalf("legacy cursor did not resume at its original boundary: %+v", page)
	}

	getRun := func(suffix string, groups ...string) *httptest.ResponseRecorder {
		t.Helper()
		query := url.Values{"project": {"project-a"}, "target": {"experiment-a"}, "metric": {"loss"}}
		for _, group := range groups {
			query.Add("group", group)
		}
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
			"/api/v2/stellar/runs/shared"+suffix+"?"+query.Encode(), nil))
		return rec
	}
	for _, read := range []struct {
		suffix string
		check  func(*testing.T, []byte, string, float64)
	}{
		{"", func(t *testing.T, data []byte, group string, _ float64) {
			var body v2RunDetailResponse
			if err := json.Unmarshal(data, &body); err != nil || body.Run.RunGroupID != group {
				t.Fatalf("detail group %q: %s (%v)", group, data, err)
			}
		}},
		{"/metrics", func(t *testing.T, data []byte, _ string, value float64) {
			var body v2MetricCatalogResponse
			if err := json.Unmarshal(data, &body); err != nil || len(body.Metrics) != 1 ||
				body.Metrics[0].LatestValue == nil || *body.Metrics[0].LatestValue != value {
				t.Fatalf("catalog value %g: %s (%v)", value, data, err)
			}
		}},
		{"/series", func(t *testing.T, data []byte, _ string, value float64) {
			var body v2SeriesResponse
			if err := json.Unmarshal(data, &body); err != nil || len(body.Points) != 1 || body.Points[0].Value != value {
				t.Fatalf("series value %g: %s (%v)", value, data, err)
			}
		}},
	} {
		name := strings.TrimPrefix(read.suffix, "/")
		if name == "" {
			name = "detail"
		}
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				groups []string
				status int
				value  float64
			}{{nil, 409, 0}, {[]string{"missing"}, 404, 0}, {[]string{"experiment-a"}, 404, 0},
				{[]string{"group-b", ""}, 400, 0}, {[]string{""}, 200, 1}, {[]string{"group-b"}, 200, 2}} {
				rec := getRun(read.suffix, tc.groups...)
				if rec.Code != tc.status {
					t.Errorf("groups %q: status=%d want %d: %s", tc.groups, rec.Code, tc.status, rec.Body.String())
				} else if rec.Code == http.StatusOK {
					read.check(t, rec.Body.Bytes(), tc.groups[0], tc.value)
				}
			}
		})
	}
}

func TestV2LocalRunPaginationPreservesNanosecondOrdering(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "nanosecond-pagination-store")
	store, _, err := expstore.Init(ctx, root, expstore.InitOptions{
		Name: "experiment-a", Project: "project-a", Group: "group-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range []expstore.RunRecord{
		{
			RunID: "a-older", Project: "project-a", ExperimentID: "experiment-a",
			RunGroupID: "group-a", State: "succeeded", CreatedAt: "2026-09-18T12:00:00.1231Z",
		},
		{
			RunID: "z-newer", Project: "project-a", ExperimentID: "experiment-a",
			RunGroupID: "group-a", State: "succeeded", CreatedAt: "2026-09-18T12:00:00.1232Z",
		},
	} {
		if _, err := store.RecordRunData(ctx, expstore.RecordRunDataOptions{Run: run}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{StorePath: root, Source: "local"})
	if err != nil {
		t.Fatal(err)
	}

	first := httptest.NewRecorder()
	server.Handler().ServeHTTP(first, httptest.NewRequest(
		http.MethodGet, "/api/v2/stellar/experiments/experiment-a/runs?project=project-a&limit=1", nil))
	var firstPage v2RunListResponse
	if first.Code != http.StatusOK || json.Unmarshal(first.Body.Bytes(), &firstPage) != nil {
		t.Fatalf("first status=%d body=%s", first.Code, first.Body.String())
	}
	if len(firstPage.Runs) != 1 || firstPage.Runs[0].RunID != "z-newer" || firstPage.NextCursor == "" {
		t.Fatalf("first page=%+v", firstPage)
	}

	second := httptest.NewRecorder()
	server.Handler().ServeHTTP(second, httptest.NewRequest(
		http.MethodGet,
		"/api/v2/stellar/experiments/experiment-a/runs?project=project-a&limit=1&cursor="+
			url.QueryEscape(firstPage.NextCursor),
		nil,
	))
	var secondPage v2RunListResponse
	if second.Code != http.StatusOK || json.Unmarshal(second.Body.Bytes(), &secondPage) != nil {
		t.Fatalf("second status=%d body=%s", second.Code, second.Body.String())
	}
	if len(secondPage.Runs) != 1 || secondPage.Runs[0].RunID != "a-older" {
		t.Fatalf("second page=%+v", secondPage)
	}
}

func TestV2ExactRunDetailAndMetricCatalogSupportLifecycleOnlyRuns(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1)})
	if err != nil {
		t.Fatal(err)
	}
	detail := httptest.NewRecorder()
	server.Handler().ServeHTTP(detail, httptest.NewRequest(http.MethodGet, "/api/v2/stellar/runs/seed-1", nil))
	if detail.Code != http.StatusOK {
		t.Fatalf("detail status = %d, body=%s", detail.Code, detail.Body.String())
	}
	var runResponse v2RunDetailResponse
	if err := json.Unmarshal(detail.Body.Bytes(), &runResponse); err != nil {
		t.Fatal(err)
	}
	if runResponse.Run.RunID != "seed-1" || runResponse.Run.LifecycleState != "succeeded" ||
		runResponse.Run.Tags == nil || runResponse.Run.MetricNames == nil {
		t.Fatalf("unexpected exact run detail: %+v", runResponse)
	}

	catalog := httptest.NewRecorder()
	server.Handler().ServeHTTP(catalog, httptest.NewRequest(http.MethodGet, "/api/v2/stellar/runs/seed-1/metrics", nil))
	if catalog.Code != http.StatusOK {
		t.Fatalf("catalog status = %d, body=%s", catalog.Code, catalog.Body.String())
	}
	var metricResponse v2MetricCatalogResponse
	if err := json.Unmarshal(catalog.Body.Bytes(), &metricResponse); err != nil {
		t.Fatal(err)
	}
	if metricResponse.RunID != "seed-1" || len(metricResponse.Metrics) != 0 ||
		metricResponse.Metadata.Availability.State != "unavailable" {
		t.Fatalf("unexpected lifecycle-only metric catalog: %+v", metricResponse)
	}

	mismatched := httptest.NewRecorder()
	server.Handler().ServeHTTP(mismatched, httptest.NewRequest(
		http.MethodGet, "/api/v2/stellar/runs/seed-1?target=another-experiment", nil))
	if mismatched.Code != http.StatusNotFound {
		t.Fatalf("mismatched exact target status = %d, body=%s", mismatched.Code, mismatched.Body.String())
	}
}

func TestV2LocalNonFiniteOnlyMetricOmitsLatestValue(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1)})
	if err != nil {
		t.Fatal(err)
	}
	server.v2Catalog = &stubV2CatalogSource{runs: runSearchResponse{Runs: []sourcedRun{{
		RunSearchRun: expstore.RunSearchRun{
			RunRecord: expstore.RunRecord{
				RunID:        "non-finite-run",
				Project:      "project-a",
				ExperimentID: "experiment-a",
			},
			Metrics: []expstore.MetricSummaryRecord{{
				MetricName:     "train/loss",
				Count:          2,
				NonFiniteCount: 2,
				LatestValue:    0,
			}},
		},
		Source: "local",
	}}}}

	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		"/api/v2/stellar/runs/non-finite-run/metrics?project=project-a&target=experiment-a",
		nil,
	))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var response v2MetricCatalogResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Metrics) != 1 || response.Metrics[0].LatestValue != nil {
		t.Fatalf("non-finite-only metric fabricated a latest value: %+v", response.Metrics)
	}
}

func TestV2ExactRunRequiresProjectWhenRunIDsCollide(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1)})
	if err != nil {
		t.Fatal(err)
	}
	server.v2Catalog = &stubV2CatalogSource{runs: runSearchResponse{Runs: []sourcedRun{
		{RunSearchRun: expstore.RunSearchRun{RunRecord: expstore.RunRecord{
			RunID: "shared-run", Project: "project-a", ExperimentID: "experiment-a",
		}}, Source: "kusto"},
		{RunSearchRun: expstore.RunSearchRun{RunRecord: expstore.RunRecord{
			RunID: "shared-run", Project: "project-b", ExperimentID: "experiment-b",
		}}, Source: "kusto"},
	}}}

	ambiguous := httptest.NewRecorder()
	server.Handler().ServeHTTP(ambiguous, httptest.NewRequest(http.MethodGet, "/api/v2/stellar/runs/shared-run", nil))
	if ambiguous.Code != http.StatusConflict {
		t.Fatalf("ambiguous status = %d, body=%s", ambiguous.Code, ambiguous.Body.String())
	}

	exact := httptest.NewRecorder()
	server.Handler().ServeHTTP(exact, httptest.NewRequest(
		http.MethodGet, "/api/v2/stellar/runs/shared-run?project=project-b&target=experiment-b", nil))
	if exact.Code != http.StatusOK {
		t.Fatalf("exact status = %d, body=%s", exact.Code, exact.Body.String())
	}
	var response v2RunDetailResponse
	if err := json.Unmarshal(exact.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Run.Project != "project-b" || response.Run.ExperimentID != "experiment-b" {
		t.Fatalf("wrong exact run: %+v", response.Run)
	}
	if got := server.v2Catalog.(*stubV2CatalogSource).lastRunOpts.Target; got != "experiment-b" {
		t.Fatalf("requested target was not passed to the source before limiting: %q", got)
	}
}

func TestV2ExactRunQueriesRunIDBeforeSourceLimit(t *testing.T) {
	var runQuery string
	server, err := NewServer(Options{
		Source: "kusto", Workspace: "workspace-a", KustoAllowedProjects: []string{"project-a"},
		KustoNativeQuery: func(_ context.Context, query string) (string, error) {
			if strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()") {
				return `[]`, nil
			}
			runQuery = query
			return `[{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_group_id":"group-a","run_id":"needle","created_time":"2026-09-18T12:00:00Z","latest_activity_at":"2026-09-18T12:00:00Z","state":"succeeded","has_lifecycle":true}]`, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet, "/api/v2/stellar/runs/needle?project=project-a&target=experiment-a", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(runQuery, "run_id in ('needle')") ||
		!strings.Contains(runQuery, "experiment_id == 'experiment-a' or run_group_id == 'experiment-a' or run_id == 'experiment-a'") {
		t.Fatalf("exact lookup did not source-filter both run ID and requested target:\n%s", runQuery)
	}
}

func TestV2LocalExactRunWinsRunGroupCollisionBeforeLimit(t *testing.T) {
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "exact-run-store")
	store, _, err := expstore.Init(ctx, root, expstore.InitOptions{
		Name: "experiment-a", Project: "project-a", Group: "needle",
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, runID := range []string{"needle", "newer-a", "newer-b", "newer-c"} {
		at := time.Date(2026, 9, 18, 12+i, 0, 0, 0, time.UTC).Format(time.RFC3339)
		if _, err := store.RecordRunData(ctx, expstore.RecordRunDataOptions{
			Run: expstore.RunRecord{
				RunID: runID, Project: "project-a", ExperimentID: "experiment-a",
				RunGroupID: "needle", State: "succeeded", CreatedAt: at,
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{StorePath: root})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet, "/api/v2/stellar/runs/needle?project=project-a&target=experiment-a", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("exact run hidden by run-group collision: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var response v2RunDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Run.RunID != "needle" {
		t.Fatalf("wrong exact run: %+v", response.Run)
	}
}

func TestV2KustoRejectsUnsupportedMetricStatistics(t *testing.T) {
	queryCalls := 0
	server, err := NewServer(Options{
		Source: "kusto", Workspace: "workspace-a", KustoAllowedProjects: []string{"project-a"},
		KustoNativeQuery: func(_ context.Context, _ string) (string, error) {
			queryCalls++
			return `[]`, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(
		http.MethodGet,
		"/api/v2/stellar/experiments/search?project=project-a&metric_filter=train%2Floss%40count%3E0",
		nil,
	))
	if rec.Code != http.StatusBadRequest || queryCalls != 0 {
		t.Fatalf("unsupported Kusto statistic did not fail before query: status=%d calls=%d body=%s",
			rec.Code, queryCalls, rec.Body.String())
	}
}

func TestV2ExactSeriesRequiresScopeAndHonorsPointBounds(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedMetricRichExpAPIStore(t), Workspace: "sample"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		path string
		code int
	}{
		{"missing target", "/api/v2/stellar/runs/ablation-seed-2/series?metric=train%2Freturn", http.StatusBadRequest},
		{"wrong target", "/api/v2/stellar/runs/ablation-seed-2/series?target=other&metric=train%2Freturn", http.StatusNotFound},
		{"wrong workspace", "/api/v2/stellar/runs/ablation-seed-2/series?workspace=other&target=experiment-alpha&metric=train%2Freturn", http.StatusForbidden},
		{"excessive points", "/api/v2/stellar/runs/ablation-seed-2/series?workspace=sample&target=experiment-alpha&metric=train%2Freturn&max_points=12001", http.StatusBadRequest},
	} {
		t.Run(test.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, test.path, nil))
			if rec.Code != test.code {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, test.code, rec.Body.String())
			}
		})
	}

	rec := httptest.NewRecorder()
	path := "/api/v2/stellar/runs/ablation-seed-2/series?workspace=sample&target=experiment-alpha&metric=train%2Freturn&max_points=1"
	server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var response v2SeriesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.RunID != "ablation-seed-2" || response.Metric != "train/return" ||
		response.ReturnedPoints > 1 || response.MaxPoints != 1 {
		t.Fatalf("series bounds not enforced: %+v", response)
	}
	if strings.Contains(rec.Body.String(), `"color"`) || strings.Contains(rec.Body.String(), `"smoothing"`) {
		t.Fatalf("series exposed presentation metadata: %s", rec.Body.String())
	}
}

func TestWorkspaceRoutePolicyAllowsOnlyConcreteV2NarrowReads(t *testing.T) {
	allowed := []string{
		"/api/v2/stellar/experiments/search",
		"/api/v2/stellar/experiments/experiment-alpha/runs",
		"/api/v2/stellar/runs/run-1",
		"/api/v2/stellar/runs/run-1/metrics",
		"/api/v2/stellar/runs/run-1/series",
	}
	for _, path := range allowed {
		if !WorkspaceRouteAllowed(http.MethodGet, path) {
			t.Fatalf("expected route to be workspace scoped: %s", path)
		}
	}
	for _, path := range []string{
		"/api/v2/stellar/experiments/experiment-alpha",
		"/api/v2/stellar/runs/run-1/delete",
		"/api/v2/stellar/runs/run-1/metrics/extra",
	} {
		if WorkspaceRouteAllowed(http.MethodGet, path) {
			t.Fatalf("unexpected workspace route allowed: %s", path)
		}
	}
}

func TestWorkspaceScopeIsParsedForExperimentAndRunSearch(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1), Workspace: "sample"})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/stellar/experiments?workspace=sample", nil)
	workspace, err := server.resolveWorkspace(req)
	if err != nil {
		t.Fatal(err)
	}
	if workspace != "sample" {
		t.Fatalf("explicit workspace = %q, want sample", workspace)
	}
	experimentOpts, err := experimentSearchOptionsFromRequest(req, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if experimentOpts.Workspace != "sample" {
		t.Fatalf("experiment workspace = %q, want sample", experimentOpts.Workspace)
	}

	bare := httptest.NewRequest(http.MethodGet, "/api/stellar/runs", nil)
	if workspace, err = server.resolveWorkspace(bare); err != nil || workspace != "sample" {
		t.Fatalf("bare request workspace = %q, err = %v; want sample", workspace, err)
	}
	runOpts, err := runSearchOptionsFromRequest(bare, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if runOpts.Workspace != "sample" {
		t.Fatalf("run workspace = %q, want sample", runOpts.Workspace)
	}

	seriesReq := httptest.NewRequest(http.MethodGet, "/api/stellar/series?metric=train/loss", nil)
	seriesOpts, err := seriesOptionsFromRequest(seriesReq, workspace, "experiment", "train/loss", 10, 100)
	if err != nil {
		t.Fatal(err)
	}
	if seriesOpts.Workspace != "sample" {
		t.Fatalf("series workspace = %q, want sample", seriesOpts.Workspace)
	}
}

func TestStellarIsNeverUnscoped(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1)})
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := server.resolveWorkspace(httptest.NewRequest(http.MethodGet, "/api/stellar/runs", nil))
	if err != nil {
		t.Fatal(err)
	}
	if workspace != DefaultWorkspace {
		t.Fatalf("workspace = %q, want %q", workspace, DefaultWorkspace)
	}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/stellar/runs?workspace=other", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("mismatched workspace status = %d, want 400", rec.Code)
	}
}

func TestDeprecatedKustoWorkspaceStillScopes(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1), KustoWorkspace: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := server.resolveWorkspace(httptest.NewRequest(http.MethodGet, "/api/stellar/runs", nil))
	if err != nil {
		t.Fatal(err)
	}
	if workspace != "legacy" {
		t.Fatalf("workspace = %q, want legacy", workspace)
	}
}

func TestStellarPageCarriesWorkspaceScope(t *testing.T) {
	root := seedExpAPIStore(t, 1)
	server, err := NewServer(Options{StorePath: root, Workspace: "sample"})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/stellar", nil)
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `data-workspace="sample"`) {
		t.Fatalf("Stellar page dropped workspace scope:\n%s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/stellar/experiments?source=local", nil)
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("workspace-scoped local source status = %d, body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/stellar/experiments?workspace=other", nil)
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("cross-workspace read status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func TestExperimentsEndpointSearchesAndAssignsRuns(t *testing.T) {
	root := seedMetricRichExpAPIStore(t)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 100})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/experiments?q=project-alpha&lifecycle=succeeded&metric_filter=train/return%3E60", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var result expstore.ExperimentSearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("parse experiment search: %v\n%s", err, rec.Body.String())
	}
	if len(result.Experiments) != 1 || result.Experiments[0].ExperimentID != "experiment-alpha" || result.Experiments[0].RunCount != 4 {
		t.Fatalf("unexpected experiment search result: %+v", result.Experiments)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/stellar/experiments", strings.NewReader(`{"run_id":"ablation-seed-2","experiment_id":"api-comparison","name":"API comparison"}`))
	req.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("tag-run status = %d, body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/stellar/experiments?q=api-comparison", nil)
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("post-search status = %d, body=%s", rec.Code, rec.Body.String())
	}
	result = expstore.ExperimentSearchResult{}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("parse post-search experiment search: %v\n%s", err, rec.Body.String())
	}
	if len(result.Experiments) != 1 || result.Experiments[0].ExperimentID != "api-comparison" || result.Experiments[0].RunCount != 1 {
		t.Fatalf("unexpected tagged experiment search result: %+v", result.Experiments)
	}
}

func TestStellarV1AliasesMatchLegacyRoutes(t *testing.T) {
	root := seedMetricRichExpAPIStore(t)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 10000})
	if err != nil {
		t.Fatal(err)
	}
	handler := server.Handler()
	for _, tc := range []struct {
		name  string
		route string
	}{
		{name: "snapshot", route: "/snapshot?target=experiment-alpha&metric=train/return&include_static=false"},
		{name: "series", route: "/series?target=experiment-alpha&metric=train/loss&max_points=12"},
		{name: "runs", route: "/runs?target=experiment-alpha&q=baseline"},
		{name: "experiments", route: "/experiments?q=project-alpha"},
		{name: "status", route: "/status?target=experiment-alpha"},
		{name: "artifacts", route: "/artifacts?target=experiment-alpha&type=video"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			legacyStatus, legacyBody := responseJSON(t, handler, "/api/stellar"+tc.route)
			v1Status, v1Body := responseJSON(t, handler, "/api/v1/stellar"+tc.route)
			if legacyStatus != v1Status {
				t.Fatalf("status mismatch: legacy=%d v1=%d", legacyStatus, v1Status)
			}
			if !reflect.DeepEqual(normalizeVolatileFields(legacyBody), normalizeVolatileFields(v1Body)) {
				t.Fatalf("v1 payload differed from legacy for %s\nlegacy=%#v\nv1=%#v", tc.route, legacyBody, v1Body)
			}
		})
	}
}

func TestStellarCapabilitiesEndpointReportsLocalAndKustoModes(t *testing.T) {
	localRoot := seedExpAPIStore(t, 1)
	localServer, err := NewServer(Options{StorePath: localRoot})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v2/stellar/capabilities", "/api/v1/stellar/capabilities", "/api/stellar/capabilities"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		localServer.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, body=%s", path, rec.Code, rec.Body.String())
		}
		var caps capabilitiesResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
			t.Fatalf("parse %s capabilities: %v\n%s", path, err, rec.Body.String())
		}
		if caps.APIVersion != "v2" || caps.SchemaVersion != expcockpit.SchemaVersion || caps.Service != "tau.exp.stellar" || caps.SourceMode != "local" {
			t.Fatalf("unexpected local capabilities identity: %+v", caps)
		}
		if caps.Paths.CanonicalBasePath != "/api/v2/stellar" || caps.Paths.LegacyBasePath != "/api/stellar" {
			t.Fatalf("unexpected capabilities paths: %+v", caps.Paths)
		}
		if !caps.DataSources["local"].Available || caps.DataSources["kusto"].Available {
			t.Fatalf("unexpected local data sources: %+v", caps.DataSources)
		}
		if caps.DataSources["local"].StorePath != "" || strings.Contains(rec.Body.String(), localRoot) {
			t.Fatalf("capabilities should redact local store paths by default: %s", rec.Body.String())
		}
		if caps.Capabilities["snapshot"]["local"] != true || caps.Capabilities["series_detail"]["kusto"] != false || caps.Capabilities["artifact_content"]["durable_ref"] != true {
			t.Fatalf("unexpected local capability map: %+v", caps.Capabilities)
		}
	}

	tempDir := t.TempDir()
	metricsFile := filepath.Join(tempDir, "TauExpMetrics.jsonl")
	if err := os.WriteFile(metricsFile, []byte(`{"workspace_id":"sample","project":"project-alpha","experiment_id":"experiment-alpha","run_group_id":"reference-group","run_id":"seed-1","metric_name":"train/return","step":1,"wall_time":"2026-05-21T00:00:00Z","value":44}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	autoServer, err := NewServer(Options{
		StorePath:        localRoot,
		Source:           "auto",
		KustoMetricsFile: metricsFile,
		Workspace:        "sample",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stellar/capabilities", nil)
	autoServer.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("auto capabilities status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var caps capabilitiesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("parse auto capabilities: %v\n%s", err, rec.Body.String())
	}
	if caps.SourceMode != "auto" || !caps.DataSources["local"].Available || !caps.DataSources["kusto"].Available {
		t.Fatalf("unexpected auto data sources: %+v", caps)
	}
	if caps.DataSources["local"].StorePath != "" || strings.Contains(rec.Body.String(), localRoot) || strings.Contains(rec.Body.String(), metricsFile) {
		t.Fatalf("auto capabilities should redact local paths by default: %s", rec.Body.String())
	}
	if caps.Capabilities["snapshot"]["kusto"] != true {
		t.Fatalf("unexpected auto capability map: %+v", caps.Capabilities)
	}
	if _, ok := caps.Capabilities["labels"]; ok {
		t.Fatalf("mutable label capability must not be advertised: %+v", caps.Capabilities)
	}
	if _, ok := caps.Capabilities["dashboards"]; ok {
		t.Fatalf("mutable dashboard capability must not be advertised: %+v", caps.Capabilities)
	}

	kustoProjectionServer, err := NewServer(Options{
		Source:           "kusto",
		KustoMetricsFile: metricsFile,
		Workspace:        "sample",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/stellar/capabilities", nil)
	kustoProjectionServer.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("kusto projection capabilities status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("parse kusto projection capabilities: %v\n%s", err, rec.Body.String())
	}
	if kustoProjectionServer.StoreRoot() != "kusto://TauExpMetrics" || caps.DataSources["kusto"].Ingestion != "projection" {
		t.Fatalf("projection Kusto defaults should report TauExpMetrics/projection, store=%q caps=%+v", kustoProjectionServer.StoreRoot(), caps.DataSources["kusto"])
	}

	debugCommand := filepath.Join(tempDir, "kusto-query-command-with-sensitive-token")
	kustoServer, err := NewServer(Options{
		Source:            "kusto",
		KustoMetricsFile:  metricsFile,
		Workspace:         "sample",
		KustoEndpoint:     "https://example.kusto.windows.net",
		KustoDatabase:     "Metrics",
		KustoIngestion:    "remote-write",
		KustoQueryCommand: debugCommand,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/stellar/capabilities", nil)
	kustoServer.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("kusto capabilities status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("parse kusto capabilities: %v\n%s", err, rec.Body.String())
	}
	if caps.SourceMode != "kusto" || caps.DataSources["local"].Available || !caps.DataSources["kusto"].Available {
		t.Fatalf("unexpected kusto data sources: %+v", caps)
	}
	if kustoServer.StoreRoot() != "kusto://ExperimentMetrics" || caps.DataSources["kusto"].Ingestion != "remote-write" {
		t.Fatalf("remote-write Kusto defaults should report ExperimentMetrics/remote-write, store=%q caps=%+v", kustoServer.StoreRoot(), caps.DataSources["kusto"])
	}
	if caps.DataSources["kusto"].Endpoint != "" || caps.DataSources["kusto"].Database != "" || caps.DataSources["kusto"].QueryCommand != "" ||
		strings.Contains(rec.Body.String(), tempDir) || strings.Contains(rec.Body.String(), debugCommand) || strings.Contains(rec.Body.String(), "sensitive-host") {
		t.Fatalf("kusto capabilities should redact debug metadata by default: %s", rec.Body.String())
	}
	if caps.Capabilities["artifact_index"]["kusto"] != false {
		t.Fatalf("unexpected kusto capability map: %+v", caps.Capabilities)
	}
	if caps.Capabilities["series_detail"]["kusto"] != true {
		t.Fatalf("configured Kusto query command should advertise focused series support: %+v", caps.Capabilities)
	}
	if !hasCapabilityDegradation(caps.Degradations, "KUSTO_ARTIFACT_INDEX_UNAVAILABLE") || hasCapabilityDegradation(caps.Degradations, "KUSTO_SERIES_DETAIL_UNAVAILABLE") {
		t.Fatalf("unexpected kusto degradations: %+v", caps.Degradations)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/stellar/capabilities?debug=1", nil)
	kustoServer.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("kusto debug capabilities status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("parse kusto debug capabilities: %v\n%s", err, rec.Body.String())
	}
	if caps.DataSources["kusto"].Endpoint != "https://example.kusto.windows.net" || caps.DataSources["kusto"].Database != "Metrics" || caps.DataSources["kusto"].QueryCommand != debugCommand {
		t.Fatalf("debug capabilities should include explicit metadata: %+v", caps.DataSources["kusto"])
	}
}

func TestStellarStructuredErrorCodesAndKustoSeriesAliases(t *testing.T) {
	root := seedExpAPIStore(t, 1)
	server, err := NewServer(Options{StorePath: root})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stellar/snapshot", nil)
	server.Handler().ServeHTTP(rec, req)
	assertAPIError(t, rec, http.StatusBadRequest, "INVALID_ARGUMENT", "Bad Request", "target query parameter is required")

	metricsFile := filepath.Join(t.TempDir(), "TauExpMetrics.jsonl")
	if err := os.WriteFile(metricsFile, []byte(
		`{"workspace_id":"sample","project":"project-alpha","experiment_id":"experiment-alpha","run_group_id":"reference-group","run_id":"seed-1","metric_name":"train/return","step":1,"wall_time":"2026-05-21T00:00:00Z","value":44}`+"\n"+
			`{"workspace_id":"sample","project":"project-alpha","experiment_id":"experiment-alpha","run_group_id":"reference-group","run_id":"seed-1","metric_name":"train/return","step":2,"wall_time":"2026-05-21T00:01:00Z","value":45}`+"\n"+
			`{"workspace_id":"sample","project":"project-alpha","experiment_id":"experiment-alpha","run_group_id":"reference-group","run_id":"seed-1","metric_name":"train/return","step":3,"wall_time":"2026-05-21T00:02:00Z","value":46}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	kustoServer, err := NewServer(Options{Source: "kusto", KustoMetricsFile: metricsFile, Workspace: "sample"})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/api/v1/stellar/series", "/api/stellar/series"} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, path+"?source=kusto&target=experiment-alpha&metric=train/return&run_id=seed-1&start_step=2&end_step=3&max_points=600", nil)
		kustoServer.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, body=%s", path, rec.Code, rec.Body.String())
		}
		var detail expcockpit.SeriesDetail
		if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
			t.Fatalf("parse %s Kusto series: %v\n%s", path, err, rec.Body.String())
		}
		if detail.RunID != "seed-1" || detail.MaxPoints != 600 || detail.StartStep == nil || *detail.StartStep != 2 || detail.EndStep == nil || *detail.EndStep != 3 {
			t.Fatalf("%s did not preserve Kusto series scope: %+v", path, detail)
		}
		if len(detail.Chart.Series) != 1 || len(detail.Chart.Series[0].Values) != 2 || detail.Chart.Series[0].Values[0].Step != 2 || detail.Chart.Series[0].Values[1].Step != 3 {
			t.Fatalf("%s returned unexpected Kusto range: %+v", path, detail.Chart)
		}
	}
}

func TestDeprecatedMutableStellarRoutesReportUnsupported(t *testing.T) {
	server, err := NewServer(Options{StorePath: seedExpAPIStore(t, 1)})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/api/v1/stellar/labels",
		"/api/v1/stellar/labels/run-1",
		"/api/v1/stellar/dashboards",
		"/api/v1/stellar/dashboards/view-1",
		"/api/stellar/labels",
		"/api/stellar/dashboards",
		"/api/stellar/workspaces",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		server.Handler().ServeHTTP(rec, req)
		assertAPIError(t, rec, http.StatusNotImplemented, "UNSUPPORTED_CAPABILITY", "Not Implemented", "mutable Stellar UI state is unsupported")
	}
	for _, path := range []string{
		"/api/v2/stellar/labels",
		"/api/v2/stellar/dashboards",
		"/api/v2/stellar/workspaces",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		server.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s status = %d, want 404; body=%s", path, rec.Code, rec.Body.String())
		}
	}
}

func TestStellarV1ArtifactBundleAliasServesReportAssets(t *testing.T) {
	root := seedMetricRichExpAPIStore(t)
	seedLocalReportArtifact(t, root)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 100})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, versionedArtifactBundlePath("experiment-alpha", "artifact-baseline-seed-1-report", "thumb.png"), nil)
	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != "png smoke artifact" {
		t.Fatalf("asset body = %q", got)
	}
}

func TestStellarShellPropagatesSourceParam(t *testing.T) {
	server, err := NewServer(Options{
		StorePath: filepath.Join(t.TempDir(), "empty-store"),
		Source:    "auto",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/stellar?target=experiment-a&source=auto", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `data-source="auto"`) {
		t.Fatalf("shell did not propagate source param:\n%s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "overlay") || strings.Contains(rec.Body.String(), "/api/stellar/dashboards") || strings.Contains(rec.Body.String(), "/api/stellar/labels") {
		t.Fatalf("shell must not advertise mutable Stellar state:\n%s", rec.Body.String())
	}
}

func TestSnapshotEndpointSupportsKustoSource(t *testing.T) {
	metricsFile := filepath.Join(t.TempDir(), "TauExpMetrics.jsonl")
	if err := os.WriteFile(metricsFile, []byte(strings.Join([]string{
		`{"workspace_id":"sample","project":"sample-project","experiment_id":"sample-project-wandb-migration","run_group_id":"reference-group","run_id":"seed-1","metric_name":"train/return","step":1,"wall_time":"2026-05-21T00:00:00Z","value":10,"source":"wandb"}`,
		`{"workspace_id":"sample","project":"sample-project","experiment_id":"sample-project-wandb-migration","run_group_id":"reference-group","run_id":"seed-2","metric_name":"train/return","step":1,"wall_time":"2026-05-21T00:01:00Z","value":20,"source":"wandb"}`,
	}, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{
		Source:           "kusto",
		KustoMetricsFile: metricsFile,
		Workspace:        "sample",
		MaxRuns:          10,
		MaxMetricRows:    100,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/snapshot?target=sample-project-wandb-migration&metric=train/return", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var snapshot expcockpit.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("parse snapshot: %v\n%s", err, rec.Body.String())
	}
	if snapshot.StorePath != "kusto://TauExpMetrics" || snapshot.Status.Runs != 2 || !snapshot.Chart.HasData {
		t.Fatalf("unexpected Kusto snapshot: %+v", snapshot)
	}
	if snapshot.Chart.Series[0].Overlay.Source != "kusto" {
		t.Fatalf("unexpected overlay source: %+v", snapshot.Chart.Series[0].Overlay)
	}
	if containsWarning(snapshot.Warnings, "overlay") {
		t.Fatalf("Kusto snapshot must not advertise overlays: %+v", snapshot.Warnings)
	}
}

func TestRunSearchEndpointSupportsKustoSource(t *testing.T) {
	metricsFile := filepath.Join(t.TempDir(), "TauExpMetrics.jsonl")
	if err := os.WriteFile(metricsFile, []byte(strings.Join([]string{
		`{"workspace_id":"sample","project":"sample-project","experiment_id":"sample-project-wandb-migration","run_group_id":"reference-group","run_id":"seed-1","metric_name":"train/return","step":1,"wall_time":"2026-05-21T00:00:00Z","value":10,"tags":"{\"suite\":\"migration\"}"}`,
		`{"workspace_id":"sample","project":"sample-project","experiment_id":"sample-project-wandb-migration","run_group_id":"reference-group","run_id":"seed-1","metric_name":"` + expkusto.RunStatusMetricName + `","step":0,"wall_time":"2026-05-21T00:01:00Z","value":-1,"tags":"{\"tau.status.state\":\"failed\",\"tau.status.reason\":\"OOMKilled\"}"}`,
		`{"workspace_id":"sample","project":"sample-project","experiment_id":"sample-project-wandb-migration","run_group_id":"reference-group","run_id":"seed-2","metric_name":"train/return","step":1,"wall_time":"2026-05-21T00:02:00Z","value":20}`,
	}, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{
		Source:           "kusto",
		KustoMetricsFile: metricsFile,
		Workspace:        "sample",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/runs?source=kusto&lifecycle=failed&tag=suite%3Dmigration", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var result expstore.RunSearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("parse run search: %v\n%s", err, rec.Body.String())
	}
	if result.StorePath != "kusto://TauExpMetrics" || len(result.Runs) != 1 || result.Runs[0].RunID != "seed-1" || result.Runs[0].LifecycleState != "failed" {
		t.Fatalf("unexpected Kusto run search result: %+v", result)
	}
	if result.Runs[0].Tags[expkusto.RunStatusReasonTag] != "OOMKilled" {
		t.Fatalf("missing status reason tag: %+v", result.Runs[0].Tags)
	}
}

func TestExperimentsEndpointSupportsKustoSource(t *testing.T) {
	metricsFile := filepath.Join(t.TempDir(), "TauExpMetrics.jsonl")
	if err := os.WriteFile(metricsFile, []byte(strings.Join([]string{
		`{"workspace_id":"sample","project":"sample-project","experiment_id":"sample-project-wandb-migration","run_group_id":"reference-group","run_id":"seed-1","metric_name":"train/return","step":1,"wall_time":"2026-05-21T00:00:00Z","value":10,"tags":"{\"suite\":\"migration\"}"}`,
		`{"workspace_id":"sample","project":"sample-project","experiment_id":"sample-project-wandb-migration","run_group_id":"reference-group","run_id":"seed-1","metric_name":"` + expkusto.RunStatusMetricName + `","step":0,"wall_time":"2026-05-21T00:00:30Z","value":1,"tags":"{\"tau.status.state\":\"succeeded\"}"}`,
		`{"workspace_id":"sample","project":"sample-project","experiment_id":"sample-project-wandb-migration","run_group_id":"reference-group","run_id":"seed-2","metric_name":"eval/score","step":1,"wall_time":"2026-05-21T00:01:00Z","value":20,"tags":"{\"suite\":\"migration\"}"}`,
		`{"workspace_id":"sample","project":"sample-project","experiment_id":"older-control","run_group_id":"control","run_id":"seed-3","metric_name":"train/return","step":1,"wall_time":"2026-05-20T00:00:00Z","value":5}`,
	}, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{
		Source:           "kusto",
		KustoMetricsFile: metricsFile,
		Workspace:        "sample",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/experiments?q=wandb&tag=suite%3Dmigration&metric_filter=train%2Freturn%3E5&lifecycle=succeeded", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var result expstore.ExperimentSearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("parse experiment search: %v\n%s", err, rec.Body.String())
	}
	if result.StorePath != "kusto://TauExpMetrics" || len(result.Experiments) != 1 || result.Experiments[0].ExperimentID != "sample-project-wandb-migration" {
		t.Fatalf("unexpected Kusto experiment search result: %+v", result)
	}
	if result.Experiments[0].RunCount != 2 || result.Experiments[0].Source != "kusto" {
		t.Fatalf("unexpected Kusto experiment summary: %+v", result.Experiments[0])
	}
	if !containsWarning(result.Warnings, "source=kusto derives lifecycle") {
		t.Fatalf("missing lifecycle approximation warning: %+v", result.Warnings)
	}
}

func TestExperimentsEndpointKustoDiscoverySpansProjectsByDefault(t *testing.T) {
	metricsFile := filepath.Join(t.TempDir(), "TauExpMetrics.jsonl")
	if err := os.WriteFile(metricsFile, []byte(strings.Join([]string{
		`{"workspace_id":"sample","project":"tau-submit","experiment_id":"tau-submit","run_group_id":"default","run_id":"sample-run-001","metric_name":"pretrain/loss","step":1,"wall_time":"2026-06-16T21:04:00Z","value":1.2}`,
		`{"workspace_id":"sample","project":"vit-enc-vision","experiment_id":"vision-vitenc-public-recipe","run_group_id":"vision-vitenc-paper-param-pilot","run_id":"rad-seed-1","metric_name":"pretrain/loss","step":1,"wall_time":"2026-06-16T17:46:59Z","value":0.8}`,
		`{"workspace_id":"sample","project":"other-project","experiment_id":"older-control","run_group_id":"control","run_id":"control-seed","metric_name":"pretrain/loss","step":1,"wall_time":"2026-06-10T00:00:00Z","value":2.0}`,
	}, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{
		Source:           "kusto",
		KustoProject:     "tau-submit",
		KustoMetricsFile: metricsFile,
		Workspace:        "sample",
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/experiments", nil)
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var result expstore.ExperimentSearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("parse experiment search: %v\n%s", err, rec.Body.String())
	}
	if len(result.Experiments) != 3 {
		t.Fatalf("legacy KustoProject should not filter discovery, got %+v", result.Experiments)
	}
	if !apiExperimentProjects(result.Experiments)["vit-enc-vision"] {
		t.Fatalf("default Kusto discovery omitted ViT-Enc project: %+v", result.Experiments)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/stellar/experiments?project=vit-enc-vision", nil)
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("project-filtered status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("parse filtered experiment search: %v\n%s", err, rec.Body.String())
	}
	if len(result.Experiments) != 1 || result.Experiments[0].Project != "vit-enc-vision" {
		t.Fatalf("request project filter did not isolate ViT-Enc: %+v", result.Experiments)
	}
}

func TestSnapshotEndpointKustoAmbiguousTargetRequiresProject(t *testing.T) {
	metricsFile := filepath.Join(t.TempDir(), "TauExpMetrics.jsonl")
	if err := os.WriteFile(metricsFile, []byte(strings.Join([]string{
		`{"workspace_id":"sample","project":"tau-submit","experiment_id":"shared-target","run_group_id":"default","run_id":"seed-1","metric_name":"pretrain/loss","step":1,"wall_time":"2026-06-16T21:04:00Z","value":1.2}`,
		`{"workspace_id":"sample","project":"vit-enc-vision","experiment_id":"shared-target","run_group_id":"paper-param-pilot","run_id":"seed-2","metric_name":"pretrain/loss","step":1,"wall_time":"2026-06-16T17:46:59Z","value":0.8}`,
	}, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{
		Source:           "kusto",
		KustoMetricsFile: metricsFile,
		Workspace:        "sample",
	})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/snapshot?target=shared-target&metric=pretrain%2Floss", nil)
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "ambiguous Kusto target") || !strings.Contains(rec.Body.String(), "project=") {
		t.Fatalf("expected ambiguous target error, status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/stellar/snapshot?target=shared-target&project=vit-enc-vision&metric=pretrain%2Floss", nil)
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("project-filtered snapshot status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var snapshot expcockpit.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("parse project-filtered snapshot: %v\n%s", err, rec.Body.String())
	}
	if snapshot.Experiment == nil || snapshot.Experiment.Project != "vit-enc-vision" || len(snapshot.Runs) != 1 || snapshot.Runs[0].RunID != "seed-2" {
		t.Fatalf("project-filtered snapshot returned wrong target: %+v", snapshot)
	}
}

func apiExperimentProjects(experiments []expstore.ExperimentSummary) map[string]bool {
	out := map[string]bool{}
	for _, experiment := range experiments {
		out[experiment.Project] = true
	}
	return out
}

func TestAutoExperimentsEndpointMergesKustoOnlyExperiments(t *testing.T) {
	root := seedExpAPIStore(t, 1)
	metricsFile := filepath.Join(t.TempDir(), "TauExpMetrics.jsonl")
	if err := os.WriteFile(metricsFile, []byte(strings.Join([]string{
		`{"workspace_id":"sample","project":"project-alpha","experiment_id":"adx-only-experiment","run_group_id":"adx-group","run_id":"adx-seed-1","metric_name":"train/return","step":1,"wall_time":"2026-05-21T00:00:00Z","value":44}`,
		`{"workspace_id":"sample","project":"project-alpha","experiment_id":"adx-only-experiment","run_group_id":"adx-group","run_id":"adx-seed-2","metric_name":"eval/score","step":1,"wall_time":"2026-05-21T00:01:00Z","value":55}`,
	}, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{
		StorePath:        root,
		Source:           "auto",
		KustoMetricsFile: metricsFile,
		Workspace:        "sample",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/experiments?q=adx-only", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var result expstore.ExperimentSearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("parse experiment search: %v\n%s", err, rec.Body.String())
	}
	if len(result.Experiments) != 1 || result.Experiments[0].ExperimentID != "adx-only-experiment" || result.Experiments[0].Source != "kusto" {
		t.Fatalf("auto source did not include Kusto-only experiment: %+v", result)
	}
	if !containsWarning(result.Warnings, "source=auto merged 1 Kusto-backed experiments") {
		t.Fatalf("missing Kusto experiment merge warning: %+v", result.Warnings)
	}
}

func TestAutoExperimentsEndpointFallsBackToKustoWhenLocalStoreMissing(t *testing.T) {
	metricsFile := filepath.Join(t.TempDir(), "TauExpMetrics.jsonl")
	if err := os.WriteFile(metricsFile, []byte(`{"workspace_id":"sample","project":"project-alpha","experiment_id":"adx-only-experiment","run_group_id":"adx-group","run_id":"adx-seed-1","metric_name":"train/return","step":1,"wall_time":"2026-05-21T00:00:00Z","value":44}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{
		StorePath:        filepath.Join(t.TempDir(), "missing-store"),
		Source:           "auto",
		KustoMetricsFile: metricsFile,
		Workspace:        "sample",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/experiments?q=adx-only", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var result expstore.ExperimentSearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("parse experiment search: %v\n%s", err, rec.Body.String())
	}
	if len(result.Experiments) != 1 || result.Experiments[0].ExperimentID != "adx-only-experiment" {
		t.Fatalf("auto source did not fall back to Kusto experiment search: %+v", result)
	}
	if !containsWarning(result.Warnings, "source=auto fell back to Kusto because local experiment search failed") {
		t.Fatalf("missing local fallback warning: %+v", result.Warnings)
	}
}

func TestAutoExperimentsEndpointKeepsLocalResultsWhenKustoFails(t *testing.T) {
	root := seedExpAPIStore(t, 1)
	server, err := NewServer(Options{
		StorePath:         root,
		Source:            "auto",
		KustoQueryCommand: filepath.Join(t.TempDir(), "missing-kusto-query"),
		KustoProject:      "project-alpha",
		KustoTargetPoints: 100,
		RequestTimeout:    time.Second,
		MaxRuns:           10,
		MaxMetricRows:     100,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/experiments?q=project-alpha", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var result expstore.ExperimentSearchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("parse experiment search: %v\n%s", err, rec.Body.String())
	}
	if len(result.Experiments) == 0 {
		t.Fatalf("auto source discarded local experiments after Kusto failure: %+v", result)
	}
	if !containsWarning(result.Warnings, "source=auto skipped Kusto experiment search because it failed") {
		t.Fatalf("missing Kusto failure warning: %+v", result.Warnings)
	}
}

func TestAutoSourceMergesLocalAndKustoRuns(t *testing.T) {
	root := seedExpAPIStore(t, 1)
	metricsFile := filepath.Join(t.TempDir(), "TauExpMetrics.jsonl")
	if err := os.WriteFile(metricsFile, []byte(`{"workspace_id":"sample","project":"project-alpha","experiment_id":"experiment-alpha","run_group_id":"reference-group","run_id":"offloaded-seed-2","metric_name":"train/return","step":1,"wall_time":"2026-05-21T00:00:00Z","value":44,"source":"wandb"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{
		StorePath:        root,
		Source:           "auto",
		KustoMetricsFile: metricsFile,
		Workspace:        "sample",
		MaxRuns:          10,
		MaxMetricRows:    100,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/snapshot?target=experiment-alpha&metric=train/return", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var snapshot expcockpit.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("parse snapshot: %v\n%s", err, rec.Body.String())
	}
	if snapshot.Status.Runs != 2 || !snapshot.Chart.HasData || snapshot.Chart.Series[0].Overlay.Source != "kusto" {
		t.Fatalf("auto source did not merge Kusto run: %+v", snapshot)
	}
	sourceByRun := map[string]string{}
	for _, run := range snapshot.Runs {
		sourceByRun[run.RunID] = run.Source
	}
	if sourceByRun["seed-1"] != "local" || sourceByRun["offloaded-seed-2"] != "kusto" {
		t.Fatalf("auto source should mark local and Kusto run origins: %+v", sourceByRun)
	}
	if !containsWarning(snapshot.Warnings, "source=auto merged 1 Kusto-backed runs") {
		t.Fatalf("missing auto merge warning: %+v", snapshot.Warnings)
	}
}

func TestAutoSourceKeepsLocalMetricsForDuplicateKustoRuns(t *testing.T) {
	root := seedMetricRichExpAPIStore(t)
	metricsFile := filepath.Join(t.TempDir(), "TauExpMetrics.jsonl")
	if err := os.WriteFile(metricsFile, []byte(strings.Join([]string{
		`{"workspace_id":"sample","project":"project-alpha","experiment_id":"experiment-alpha","run_group_id":"reference-group","run_id":"baseline-seed-1","metric_name":"train/return","step":2,"wall_time":"2026-05-21T00:00:00Z","value":999,"source":"adx"}`,
		`{"workspace_id":"sample","project":"project-alpha","experiment_id":"experiment-alpha","run_group_id":"reference-group","run_id":"adx-only-seed-9","metric_name":"train/return","step":2,"wall_time":"2026-05-21T00:01:00Z","value":44,"source":"adx"}`,
	}, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{
		StorePath:        root,
		Source:           "auto",
		KustoMetricsFile: metricsFile,
		Workspace:        "sample",
		MaxRuns:          10,
		MaxMetricRows:    100,
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/snapshot?target=experiment-alpha&metric=train/return", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var snapshot expcockpit.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("parse snapshot: %v\n%s", err, rec.Body.String())
	}
	if snapshot.Status.Runs != 5 || !containsWarning(snapshot.Warnings, "source=auto merged 1 Kusto-backed runs") ||
		!containsWarning(snapshot.Warnings, "source=auto kept local metrics for 1 duplicate Kusto run IDs") {
		t.Fatalf("auto source did not report expected merge/dedupe behavior: %+v", snapshot)
	}
	var localSeries, adxSeries *expcockpit.ChartSeries
	for i := range snapshot.Chart.Series {
		switch snapshot.Chart.Series[i].RunID {
		case "baseline-seed-1":
			localSeries = &snapshot.Chart.Series[i]
		case "adx-only-seed-9":
			adxSeries = &snapshot.Chart.Series[i]
		}
	}
	if localSeries == nil || adxSeries == nil {
		t.Fatalf("missing local or ADX chart series: %+v", snapshot.Chart.Series)
	}
	if localSeries.Overlay.Source == "kusto" || adxSeries.Overlay.Source != "kusto" {
		t.Fatalf("unexpected overlay sources: local=%+v adx=%+v", localSeries.Overlay, adxSeries.Overlay)
	}
	for _, point := range localSeries.Values {
		if point.Value == 999 {
			t.Fatalf("duplicate ADX value leaked into local-winning series: %+v", localSeries.Values)
		}
	}
}

func TestStellarFrontendShellServed(t *testing.T) {
	root := seedExpAPIStore(t, 1)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 100})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/stellar?target=experiment-alpha", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("content-type = %q", got)
	}
	html := rec.Body.String()
	for _, want := range []string{
		"Stellar sweep",
		`id="stellar-root"`,
		`data-target="experiment-alpha"`,
		`data-snapshot-path="/api/stellar/snapshot"`,
		`/stellar/assets/app.css`,
		`/stellar/assets/app.js`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("frontend shell missing %q\n%s", want, html)
		}
	}
}

func TestStellarLandingShellServedWithoutTarget(t *testing.T) {
	root := seedExpAPIStore(t, 1)
	server, err := NewServer(Options{StorePath: root, DefaultTarget: "experiment-alpha", MaxRuns: 10, MaxMetricRows: 100})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/stellar", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	html := rec.Body.String()
	for _, want := range []string{
		"Stellar sweep",
		`id="stellar-root"`,
		`data-target=""`,
		`data-snapshot-path="/api/stellar/snapshot"`,
		`/stellar/assets/app.css`,
		`/stellar/assets/app.js`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("landing shell missing %q\n%s", want, html)
		}
	}
	if strings.Contains(html, `data-target="experiment-alpha"`) {
		t.Fatalf("/stellar should not apply default target; root redirect keeps that compatibility:\n%s", html)
	}
}

func TestStellarPreviewRoutesAreRemoved(t *testing.T) {
	root := seedExpAPIStore(t, 1)
	server, err := NewServer(Options{StorePath: root})
	if err != nil {
		t.Fatal(err)
	}
	handler := server.Handler()

	for _, path := range []string{
		"/stellar/preview?target=experiment-alpha",
		"/api/stellar/preview?target=experiment-alpha",
	} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, path, nil)

			handler.ServeHTTP(rec, req)

			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
			}
		})
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); strings.Contains(body, "/stellar/preview") || strings.Contains(body, "/api/stellar/preview") {
		t.Fatalf("root endpoint should not advertise preview routes: %s", body)
	}
}

func TestStellarSeriesEndpointReturnsBoundedFocusedPoints(t *testing.T) {
	root := seedDenseSeriesExpAPIStore(t, 100)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 10000})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/series?target=experiment-alpha&metric=train/loss&start_step=10&end_step=49&max_points=12", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var series expcockpit.SeriesDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &series); err != nil {
		t.Fatalf("parse series: %v\n%s", err, rec.Body.String())
	}
	if series.Target != "experiment-alpha" || series.Metric != "train/loss" || series.MaxPoints != 12 {
		t.Fatalf("unexpected series metadata: %+v", series)
	}
	if !series.Chart.HasData || series.Chart.MetricName != "train/loss" || len(series.Chart.Series) != 1 {
		t.Fatalf("unexpected chart: %+v", series.Chart)
	}
	got := series.Chart.Series[0]
	if got.PointCount != 40 || got.RenderedPoints > 12 || !got.Decimated {
		t.Fatalf("series point budget/count = %+v, want raw window 40 and rendered <= 12", got)
	}
	if got.Points != "" {
		t.Fatalf("series endpoint should omit server SVG point string, got %q", got.Points)
	}
	for _, point := range got.Values {
		if point.Step < 10 || point.Step > 49 {
			t.Fatalf("point outside requested window: %+v", point)
		}
	}
}

func TestStellarSeriesEndpointSupportsStepInterval(t *testing.T) {
	root := seedDenseSeriesExpAPIStore(t, 2000)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 10000})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/series?target=experiment-alpha&metric=train/loss&step_interval=20&max_points=8000", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var series expcockpit.SeriesDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &series); err != nil {
		t.Fatalf("parse series: %v\n%s", err, rec.Body.String())
	}
	if series.StepInterval != 20 || series.Chart.StepInterval != 20 {
		t.Fatalf("step interval metadata missing: series=%+v chart=%+v", series, series.Chart)
	}
	if !series.Chart.HasData || len(series.Chart.Series) != 1 {
		t.Fatalf("unexpected chart: %+v", series.Chart)
	}
	got := series.Chart.Series[0]
	if got.PointCount != 2000 || got.RenderedPoints != 101 || len(got.Values) != 101 {
		t.Fatalf("series interval count = %+v values=%d, want raw 2000 and 101 rendered", got, len(got.Values))
	}
	if got.Values[0].Step != 0 || got.Values[len(got.Values)-1].Step != 1999 {
		t.Fatalf("step interval should preserve endpoints: first=%+v last=%+v", got.Values[0], got.Values[len(got.Values)-1])
	}
	for _, point := range got.Values[1 : len(got.Values)-1] {
		if point.Step%20 != 0 {
			t.Fatalf("interior point should be every 20 steps: %+v", point)
		}
	}
}

func TestStellarSeriesEndpointTreatsRunIDAsData(t *testing.T) {
	root := seedDenseSeriesExpAPIStore(t, 10)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 10000})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/series?target=experiment-alpha&metric=train/loss&run_id=vit-enc-run-01%27%20OR%20%271%27%3D%271&max_points=10", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 without treating run_id as SQL: %s", rec.Code, rec.Body.String())
	}
}

func TestStellarSeriesEndpointSkipsOutOfWindowMetricFiles(t *testing.T) {
	root := seedWindowedSeriesExpAPIStore(t)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 10000})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/series?target=experiment-alpha&metric=train/loss&start_step=10&end_step=19&max_points=20", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var series expcockpit.SeriesDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &series); err != nil {
		t.Fatalf("parse series: %v\n%s", err, rec.Body.String())
	}
	if len(series.Warnings) != 0 {
		t.Fatalf("out-of-window unreadable metric files should be skipped without warnings: %+v", series.Warnings)
	}
	if !series.Chart.HasData || len(series.Chart.Series) != 1 {
		t.Fatalf("unexpected chart: %+v", series.Chart)
	}
	got := series.Chart.Series[0]
	if got.PointCount != 10 || got.RenderedPoints != 10 {
		t.Fatalf("series count = %+v, want only the in-window metric file", got)
	}
	for _, point := range got.Values {
		if point.Step < 10 || point.Step > 19 {
			t.Fatalf("point outside requested window: %+v", point)
		}
	}
}

func TestStellarSeriesEndpointRejectsUnboundedPointRequest(t *testing.T) {
	root := seedDenseSeriesExpAPIStore(t, 10)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 10000})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/series?target=experiment-alpha&metric=train/loss&max_points=999999", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "max_points must be at most") {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func TestStellarSeriesEndpointRejectsInvertedStepWindow(t *testing.T) {
	root := seedDenseSeriesExpAPIStore(t, 10)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 10000})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/series?target=experiment-alpha&metric=train/loss&start_step=20&end_step=10", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "start_step must be <= end_step") {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func TestStellarSeriesEndpointRejectsInvalidStepInterval(t *testing.T) {
	root := seedDenseSeriesExpAPIStore(t, 10)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 10000})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/series?target=experiment-alpha&metric=train/loss&step_interval=0", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "step_interval must be at least 1") {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
}

func TestStellarShellDeniesFraming(t *testing.T) {
	root := seedExpAPIStore(t, 1)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 100})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		iframe bool
	}{
		{name: "top-level navigation"},
		{name: "subframe navigation", iframe: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/stellar?target=experiment-alpha", nil)
			if tc.iframe {
				req.Header.Set("Sec-Fetch-Dest", "iframe")
			}

			server.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
				t.Fatalf("X-Frame-Options = %q, want DENY", got)
			}
		})
	}
}

func TestStellarFrontendAssetsServed(t *testing.T) {
	root := seedExpAPIStore(t, 1)
	server, err := NewServer(Options{StorePath: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path        string
		contentType string
		body        string
	}{
		{path: "/stellar/assets/app.css", contentType: "text/css", body: ".stellar-app"},
		{path: "/stellar/assets/app.js", contentType: "text/javascript", body: "fetchSnapshot"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)

			server.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, tc.contentType) {
				t.Fatalf("content-type = %q", got)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
				t.Fatalf("cache-control = %q", got)
			}
			if !strings.Contains(rec.Body.String(), tc.body) {
				t.Fatalf("asset body missing %q", tc.body)
			}
		})
	}

	if _, ok, err := expcockpit.ReadFrontendAsset("../server.go"); err != nil || ok {
		t.Fatalf("traversal asset lookup ok=%v err=%v, want not found without error", ok, err)
	}
}

func TestVersionedStellarFrontendAssetsAreImmutable(t *testing.T) {
	root := seedExpAPIStore(t, 1)
	server, err := NewServer(Options{StorePath: root})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/stellar/assets/app.css?v=test-version", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("cache-control = %q", got)
	}
}

func TestStellarArtifactEndpointServesStoreLocalArtifact(t *testing.T) {
	root := seedMetricRichExpAPIStore(t)
	artifactPath := filepath.Join(root, "artifacts", "baseline-seed-1", "rollout.mp4")
	if err := os.MkdirAll(filepath.Dir(artifactPath), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("mp4 smoke artifact")
	if err := os.WriteFile(artifactPath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 100})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/artifact?target=experiment-alpha&artifact=artifact-baseline-seed-1-rollout", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "video/mp4") {
		t.Fatalf("content-type = %q", got)
	}
	if got := rec.Body.String(); got != string(body) {
		t.Fatalf("body = %q, want %q", got, string(body))
	}
}

func TestStellarArtifactsEndpointListsIndexedArtifacts(t *testing.T) {
	root := seedMetricRichExpAPIStore(t)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 100})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/artifacts?target=experiment-alpha&type=video", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var result struct {
		Source    string `json:"source"`
		Target    string `json:"target"`
		Count     int    `json:"count"`
		Artifacts []struct {
			ArtifactID string `json:"artifact_id"`
			RunID      string `json:"run_id"`
			Type       string `json:"type"`
			FetchURL   string `json:"fetch_url"`
		} `json:"artifacts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("parse artifacts response: %v\n%s", err, rec.Body.String())
	}
	if result.Source != "index" || result.Target != "experiment-alpha" || result.Count == 0 {
		t.Fatalf("unexpected artifacts response: %+v", result)
	}
	for _, artifact := range result.Artifacts {
		if artifact.Type != "video" || artifact.FetchURL == "" || artifact.RunID == "" || artifact.ArtifactID == "" {
			t.Fatalf("artifact response missing indexed fields: %+v", artifact)
		}
	}
}

func TestStellarArtifactEndpointServesDurableArtifactWithoutLocalCopy(t *testing.T) {
	root := seedMetricRichExpAPIStore(t)
	body := []byte("durable mp4 smoke artifact")
	sourcePath := filepath.Join(t.TempDir(), "rollout.mp4")
	if err := os.WriteFile(sourcePath, body, 0o644); err != nil {
		t.Fatal(err)
	}
	objectStore, err := blobstore.NewFileStore(filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	digest, size, err := fileutil.FileSHA256(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	ref := blobstore.NewDurableRef(blobstore.Partition{
		BaseURI:      objectStore.BaseURI,
		Project:      "project-alpha",
		ExperimentID: "experiment-alpha",
		RunGroupID:   "reference-group",
		RunID:        "baseline-seed-1",
		ArtifactType: "video",
		ArtifactName: "rollout.mp4",
		Digest:       digest,
	}, size, "video/mp4", time.Now())
	if _, err := objectStore.UploadFile(context.Background(), ref, sourcePath); err != nil {
		t.Fatal(err)
	}
	refString, err := ref.String()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store, err := expstore.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	artifacts, err := store.ArtifactsForRun(ctx, "baseline-seed-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(artifacts) == 0 {
		t.Fatal("expected seeded rollout artifact")
	}
	artifact := artifacts[0]
	artifact.DurableRef = refString
	artifact.ContentType = "video/mp4"
	artifact.Digest = digest
	artifact.SizeBytes = &size
	if err := store.UpdateArtifactDurableRefs(ctx, []expstore.ArtifactRecord{artifact}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	localPath := filepath.Join(root, "artifacts", "baseline-seed-1", "rollout.mp4")
	if _, err := os.Stat(localPath); !os.IsNotExist(err) {
		t.Fatalf("local artifact copy should be absent for durable-only test, stat err=%v", err)
	}
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 100})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/artifact?target=experiment-alpha&artifact=artifact-baseline-seed-1-rollout", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "video/mp4") {
		t.Fatalf("content-type = %q", got)
	}
	if got := rec.Body.String(); got != string(body) {
		t.Fatalf("body = %q, want %q", got, string(body))
	}
}

func TestStellarArtifactEndpointServesReportBundle(t *testing.T) {
	root := seedMetricRichExpAPIStore(t)
	seedLocalReportArtifact(t, root)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 100})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, artifactBundlePath("experiment-alpha", "artifact-baseline-seed-1-report", ""), nil)
	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("content-type = %q", got)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Fatalf("X-Frame-Options = %q, want SAMEORIGIN", got)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{"sandbox", "frame-ancestors 'self'", "script-src 'none'"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("Content-Security-Policy = %q, missing %q", csp, want)
		}
	}
	if !strings.Contains(rec.Body.String(), `src="thumb.png"`) {
		t.Fatalf("report body did not include relative image reference: %s", rec.Body.String())
	}

	assetRec := httptest.NewRecorder()
	assetReq := httptest.NewRequest(http.MethodGet, artifactBundlePath("experiment-alpha", "artifact-baseline-seed-1-report", "thumb.png"), nil)
	server.Handler().ServeHTTP(assetRec, assetReq)

	if assetRec.Code != http.StatusOK {
		t.Fatalf("asset status = %d, body=%s", assetRec.Code, assetRec.Body.String())
	}
	if got := assetRec.Header().Get("Content-Type"); !strings.HasPrefix(got, "image/png") {
		t.Fatalf("asset content-type = %q", got)
	}
	if got := assetRec.Body.String(); got != "png smoke artifact" {
		t.Fatalf("asset body = %q", got)
	}
}

func TestStellarArtifactEndpointRejectsReportBundleTraversal(t *testing.T) {
	root := seedMetricRichExpAPIStore(t)
	seedLocalReportArtifact(t, root)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 100})
	if err != nil {
		t.Fatal(err)
	}

	for _, assetPath := range []string{
		"..%5crollout.mp4",
		"%2e%2e/rollout.mp4",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, artifactBundlePath("experiment-alpha", "artifact-baseline-seed-1-report", assetPath), nil)
		server.Handler().ServeHTTP(rec, req)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("asset path %q status = %d, want %d, body=%s", assetPath, rec.Code, http.StatusBadRequest, rec.Body.String())
		}
	}
}

func TestStellarArtifactEndpointRejectsNonReportBundleAssets(t *testing.T) {
	root := seedMetricRichExpAPIStore(t)
	artifactPath := filepath.Join(root, "artifacts", "baseline-seed-1", "rollout.mp4")
	if err := os.MkdirAll(filepath.Dir(artifactPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(artifactPath, []byte("mp4 smoke artifact"), 0o644); err != nil {
		t.Fatal(err)
	}
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 100})
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, artifactBundlePath("experiment-alpha", "artifact-baseline-seed-1-rollout", "thumb.png"), nil)
	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d, body=%s", rec.Code, http.StatusBadRequest, rec.Body.String())
	}
}

func TestStellarFrontendExplainsMetricsOnlyStores(t *testing.T) {
	asset, ok, err := expcockpit.ReadFrontendAsset("app.js")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("app.js asset not found")
	}
	body := string(asset.Content)
	for _, want := range []string{
		"Metrics-only store",
		"metrics-only import",
		"Those panels stay hidden until ingestion records that evidence.",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("frontend asset missing metrics-only empty-state text %q", want)
		}
	}
}

func TestStellarFrontendIncludesReportArtifactActions(t *testing.T) {
	asset, ok, err := expcockpit.ReadFrontendAsset("app.js")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("app.js asset not found")
	}
	body := string(asset.Content)
	for _, want := range []string{
		"Open report",
		"renderArtifactReportPreview",
		"artifactScopedSource",
		"base64URLSegment",
		`sandbox: ""`,
		`h("video"`,
		`h("img"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("frontend asset missing report artifact support %q", want)
		}
	}
}

func TestStellarFrontendUsesBoundedChartHover(t *testing.T) {
	asset, ok, err := expcockpit.ReadFrontendAsset("app.js")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("app.js asset not found")
	}
	body := string(asset.Content)
	for _, want := range []string{
		"requestAnimationFrame",
		"nearestPointByX",
		"maxStaticChartPointMarkers",
		"focusedSeriesMaxPoints",
		"/api/stellar/series",
		"loadFocusedSeriesDetail",
		`initialURL.searchParams.get("detail") === "series"`,
		`url.searchParams.set("include_static", "false")`,
		"snapshotWithSummaryDefaults",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("frontend asset missing bounded hover guard %q", want)
		}
	}
	if strings.Contains(body, "for (const point of series.points) {\n      const distance = Math.abs(point.x - x)") {
		t.Fatal("chart hover regressed to scanning every point in every series on each mousemove")
	}
}

func TestHostedStellarLoadsMetricRichStoreOverLocalPort(t *testing.T) {
	root := seedMetricRichExpAPIStore(t)
	server, err := NewServer(Options{
		StorePath:      root,
		DefaultTarget:  "experiment-alpha",
		DefaultMetric:  "train/return",
		MaxRuns:        10,
		MaxMetricRows:  100,
		RequestTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.Serve(ctx, listener)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("serve shutdown: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("serve did not shut down")
		}
	})

	client := &http.Client{Timeout: 5 * time.Second}
	baseURL := "http://" + listener.Addr().String()
	status, body := httpGet(t, client, baseURL+"/healthz")
	if status != http.StatusOK {
		t.Fatalf("health status = %d, body=%s", status, body)
	}

	status, body = httpGet(t, client, baseURL+"/api/stellar/snapshot")
	if status != http.StatusOK {
		t.Fatalf("snapshot status = %d, body=%s", status, body)
	}
	var snapshot expcockpit.Snapshot
	if err := json.Unmarshal(body, &snapshot); err != nil {
		t.Fatalf("parse snapshot: %v\n%s", err, body)
	}
	if snapshot.Target != "experiment-alpha" || snapshot.TargetType != "experiment" {
		t.Fatalf("snapshot target = %s/%s", snapshot.Target, snapshot.TargetType)
	}
	if snapshot.Status.Runs != 4 || snapshot.Status.MetricFiles != 4 {
		t.Fatalf("status did not load all runs/metrics: %+v", snapshot.Status)
	}
	if !snapshot.Chart.HasData || snapshot.Chart.MetricName != "train/return" || len(snapshot.Chart.Series) != 4 {
		t.Fatalf("chart did not load train/return series: %+v", snapshot.Chart)
	}
	if len(snapshot.Chart.Series[0].Values) == 0 {
		t.Fatalf("chart series did not include raw values for frontend charting: %+v", snapshot.Chart.Series[0])
	}
	if !metricOptionSelected(snapshot, "train/return") || !metricOptionExists(snapshot, "eval/score", "Outcome") {
		t.Fatalf("metric options did not include selected chart metric and alternatives: %+v", snapshot.MetricOptions)
	}
	if !snapshot.Sweep.HasData || snapshot.Sweep.MetricName != "train/return" {
		t.Fatalf("sweep did not load train/return data: %+v", snapshot.Sweep)
	}
	if snapshot.Sweep.BestRun == nil || snapshot.Sweep.BestRun.RunID != "ablation-seed-2" {
		t.Fatalf("sweep best run = %+v, want ablation-seed-2", snapshot.Sweep.BestRun)
	}
	if !sweepHasAxis(snapshot, "n_params") || !sweepHasAxis(snapshot, "shape") {
		t.Fatalf("sweep axes missing config params: %+v", snapshot.Sweep.Axes)
	}
	if !sweepHasImportance(snapshot, "shape") {
		t.Fatalf("sweep importance missing shape: %+v", snapshot.Sweep.Importance)
	}
	if snapshot.BestGroupID != "candidate-group" {
		t.Fatalf("best group = %q, want candidate-group", snapshot.BestGroupID)
	}
	for _, tc := range []struct {
		card   string
		metric string
	}{
		{card: "Outcome", metric: "train/return"},
		{card: "Behavior", metric: "policy/entropy"},
		{card: "World model", metric: "world_model/loss"},
		{card: "Systems", metric: "system/gpu_utilization"},
	} {
		if !snapshotHasCardMetric(snapshot, tc.card, tc.metric) {
			t.Fatalf("snapshot missing %s metric %s: %+v", tc.card, tc.metric, snapshot.Cards)
		}
	}
	if !runSystemValue(snapshot, "ablation-seed-1", "GPU class", "a100-80gb") {
		t.Fatalf("run systems did not include GPU class: %+v", snapshot.Runs)
	}
	if len(snapshot.Compare.EventMarkers) == 0 {
		t.Fatalf("expected event markers in compare insights: %+v", snapshot.Compare)
	}
	if snapshot.Summary.NextCommand != "tau run candidate-training-seed-5 --config experiments/candidate-training/candidate-group-seed-5.yaml" {
		t.Fatalf("next command = %q", snapshot.Summary.NextCommand)
	}
	if len(snapshot.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %+v", snapshot.Warnings)
	}

	status, body = httpGet(t, client, baseURL+"/stellar")
	if status != http.StatusOK {
		t.Fatalf("stellar status = %d, body=%s", status, body)
	}
	html := string(body)
	for _, want := range []string{
		"Stellar sweep",
		`id="stellar-root"`,
		`data-target=""`,
		`data-metric="train/return"`,
		`/stellar/assets/app.css`,
		`/stellar/assets/app.js`,
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("stellar frontend HTML missing %q", want)
		}
	}
}

func TestSnapshotEndpointSummaryModeAvoidsHeavyMetricPayload(t *testing.T) {
	root := seedLargeMetricCatalogExpAPIStore(t, 4, 96)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 10000})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/snapshot?target=experiment-alpha&mode=summary", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var summary expcockpit.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatalf("parse summary: %v\n%s", err, rec.Body.String())
	}
	if summary.PayloadMode != "summary" {
		t.Fatalf("payload mode = %q, want summary", summary.PayloadMode)
	}
	if len(summary.MetricOptions) != 96 {
		t.Fatalf("metric options = %d, want 96", len(summary.MetricOptions))
	}
	if summary.Chart.HasData || summary.Sweep.HasData || len(summary.Cards) != 0 || len(summary.Artifacts) != 0 || len(summary.Events) != 0 || len(summary.Observations) != 0 {
		t.Fatalf("summary included heavy payloads: chart=%+v sweep=%+v cards=%d artifacts=%d events=%d observations=%d", summary.Chart, summary.Sweep, len(summary.Cards), len(summary.Artifacts), len(summary.Events), len(summary.Observations))
	}
	if len(summary.Runs) != 4 || summary.Runs[0].Color == "" {
		t.Fatalf("summary runs missing stable colors: %+v", summary.Runs)
	}
	if !metricOptionExists(summary, "eval/metric_096", "Model diagnostics") {
		t.Fatalf("summary catalog omitted late metric: %+v", summary.MetricOptions)
	}
}

func TestSnapshotEndpointMetricModeKeepsRunColorsStable(t *testing.T) {
	root := seedLargeMetricCatalogExpAPIStore(t, 4, 12)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 10000})
	if err != nil {
		t.Fatal(err)
	}
	first := requestSnapshot(t, server, "/api/stellar/snapshot?target=experiment-alpha&metric=eval/metric_001&mode=metric")
	second := requestSnapshot(t, server, "/api/stellar/snapshot?target=experiment-alpha&metric=eval/metric_002&mode=metric")

	if first.PayloadMode != "metric" || second.PayloadMode != "metric" {
		t.Fatalf("payload modes = %q/%q, want metric", first.PayloadMode, second.PayloadMode)
	}
	if !first.Chart.HasData || !second.Chart.HasData || len(first.MetricOptions) != 12 || len(second.MetricOptions) != 12 {
		t.Fatalf("metric snapshots missing chart/catalog: first=%+v second=%+v", first.Chart, second.Chart)
	}
	if len(first.Cards) != 1 || len(second.Cards) != 1 {
		t.Fatalf("metric mode should summarize only focused metric: cards=%d/%d", len(first.Cards), len(second.Cards))
	}
	firstColors := seriesColorsByRun(first.Chart.Series)
	secondColors := seriesColorsByRun(second.Chart.Series)
	if len(firstColors) != 4 || len(secondColors) != 4 {
		t.Fatalf("unexpected chart series colors: first=%+v second=%+v", first.Chart.Series, second.Chart.Series)
	}
	seen := map[string]string{}
	for runID, color := range firstColors {
		if color == "" {
			t.Fatalf("run %s missing color", runID)
		}
		if otherRun, exists := seen[color]; exists {
			t.Fatalf("runs %s and %s share color %s", otherRun, runID, color)
		}
		seen[color] = runID
		if secondColors[runID] != color {
			t.Fatalf("run %s color changed across metrics: %s vs %s", runID, color, secondColors[runID])
		}
	}
}

func TestSnapshotEndpointMetricModeCanOmitRepeatedStaticFields(t *testing.T) {
	root := seedLargeMetricCatalogExpAPIStore(t, 4, 96)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 10000})
	if err != nil {
		t.Fatal(err)
	}
	full := requestSnapshot(t, server, "/api/stellar/snapshot?target=experiment-alpha&metric=eval/metric_001&mode=metric")
	compact := requestSnapshot(t, server, "/api/stellar/snapshot?target=experiment-alpha&metric=eval/metric_001&mode=metric&include_static=false")

	if len(full.MetricOptions) != 96 || len(full.Runs) != 4 || len(full.RunGroups) == 0 || full.Experiment == nil {
		t.Fatalf("default metric snapshot should retain static fields: options=%d runs=%d groups=%d experiment=%v", len(full.MetricOptions), len(full.Runs), len(full.RunGroups), full.Experiment)
	}
	if len(compact.MetricOptions) != 0 || len(compact.Runs) != 0 || len(compact.RunGroups) != 0 || compact.Experiment != nil {
		t.Fatalf("compact metric snapshot retained repeated static fields: options=%d runs=%d groups=%d experiment=%v", len(compact.MetricOptions), len(compact.Runs), len(compact.RunGroups), compact.Experiment)
	}
	if !compact.Chart.HasData || len(compact.Chart.Series) == 0 || len(compact.Chart.Series[0].Values) == 0 || !compact.Sweep.HasData || len(compact.Cards) != 1 {
		t.Fatalf("compact metric snapshot lost metric-specific render data: chart=%+v sweep=%+v cards=%d", compact.Chart, compact.Sweep, len(compact.Cards))
	}
}

func TestSnapshotEndpointOmitsServerSVGPointStrings(t *testing.T) {
	root := seedLargeMetricCatalogExpAPIStore(t, 1, 1)
	server, err := NewServer(Options{StorePath: root, MaxRuns: 10, MaxMetricRows: 10000})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/stellar/snapshot?target=experiment-alpha&metric=eval/metric_001&mode=metric", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var snapshot expcockpit.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("parse snapshot: %v\n%s", err, rec.Body.String())
	}
	if !snapshot.Chart.HasData || len(snapshot.Chart.Series) != 1 || len(snapshot.Chart.Series[0].Values) == 0 {
		t.Fatalf("API snapshot still needs chart values for browser rendering: %+v", snapshot.Chart)
	}
	if snapshot.Chart.Series[0].Points != "" {
		t.Fatalf("API snapshot retained SVG points: %+v", snapshot.Chart.Series[0])
	}
	if len(snapshot.Sweep.Series) > 0 && snapshot.Sweep.Series[0].Points != "" {
		t.Fatalf("API snapshot retained sweep SVG points: %+v", snapshot.Sweep.Series[0])
	}
}

func TestSnapshotEndpointErrors(t *testing.T) {
	root := seedExpAPIStore(t, 1)
	server, err := NewServer(Options{StorePath: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		path string
		code int
	}{
		{name: "missing target", path: "/api/stellar/snapshot", code: http.StatusBadRequest},
		{name: "unknown target", path: "/api/stellar/snapshot?target=missing-target", code: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			server.Handler().ServeHTTP(rec, req)
			if rec.Code != tc.code {
				t.Fatalf("status = %d, want %d, body=%s", rec.Code, tc.code, rec.Body.String())
			}
		})
	}
}

func TestHealthEndpointReportsMissingStore(t *testing.T) {
	server, err := NewServer(Options{StorePath: filepath.Join(t.TempDir(), "missing-store")})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)

	server.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d, body=%s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
	}
}

func TestKustoNativeQueryServesSnapshotWithoutQueryCommand(t *testing.T) {
	server, err := NewServer(Options{
		Source:            "kusto",
		Workspace:         "sample",
		KustoProject:      "crafter",
		KustoTargetPoints: 100,
		RequestTimeout:    time.Second,
		MaxRuns:           10,
		MaxMetricRows:     100,
		KustoNativeQuery: func(context.Context, string) (string, error) {
			return `{"workspace_id":"sample","project":"crafter","question_id":"crafter-dreamerv3","run_group_id":"baseline-a100","run_id":"native-seed","metric_name":"train/return","step":1,"wall_time":"2026-05-21T00:00:00Z","value":44}`, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("native transport should satisfy the Kusto health gate: status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/stellar/snapshot?target=crafter-dreamerv3&metric=train/return", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "native-seed") {
		t.Fatalf("snapshot did not come from the native transport: %s", rec.Body.String())
	}
}

func responseJSON(t *testing.T, handler http.Handler, path string) (int, any) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	handler.ServeHTTP(rec, req)
	var body any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("parse %s JSON: %v\n%s", path, err, rec.Body.String())
	}
	return rec.Code, body
}

func normalizeVolatileFields(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, child := range typed {
			if key == "generated_at" || key == "freshness_seconds" {
				out[key] = ""
				continue
			}
			out[key] = normalizeVolatileFields(child)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, child := range typed {
			out[i] = normalizeVolatileFields(child)
		}
		return out
	default:
		return value
	}
}

func hasCapabilityDegradation(degradations []capabilityDegradation, code string) bool {
	for _, degradation := range degradations {
		if degradation.Code == code {
			return true
		}
	}
	return false
}

func assertAPIError(t *testing.T, rec *httptest.ResponseRecorder, status int, code, errorText, detailSubstring string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d, body=%s", rec.Code, status, rec.Body.String())
	}
	var body struct {
		Error  string `json:"error"`
		Code   string `json:"code"`
		Detail string `json:"detail"`
		Status int    `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("parse error response: %v\n%s", err, rec.Body.String())
	}
	if body.Error != errorText || body.Code != code || body.Status != status || !strings.Contains(body.Detail, detailSubstring) {
		t.Fatalf("unexpected error response: %+v", body)
	}
}

func artifactBundlePath(target, artifactID, assetPath string) string {
	return artifactBundlePathWithBase("/api/stellar", target, artifactID, assetPath)
}

func versionedArtifactBundlePath(target, artifactID, assetPath string) string {
	return artifactBundlePathWithBase("/api/v1/stellar", target, artifactID, assetPath)
}

func artifactBundlePathWithBase(basePath, target, artifactID, assetPath string) string {
	targetKey := base64.RawURLEncoding.EncodeToString([]byte(target))
	artifactKey := base64.RawURLEncoding.EncodeToString([]byte(artifactID))
	base := basePath + "/artifact/bundle/" + targetKey + "/" + artifactKey + "/"
	return base + assetPath
}

func seedLocalReportArtifact(t *testing.T, root string) {
	t.Helper()
	reportDir := filepath.Join(root, "artifacts", "baseline-seed-1", "report")
	if err := os.MkdirAll(reportDir, 0o755); err != nil {
		t.Fatal(err)
	}
	reportBody := []byte(`<!doctype html><html><body><h1>Qualitative gallery</h1><img src="thumb.png" alt="sample"></body></html>`)
	if err := os.WriteFile(filepath.Join(reportDir, "index.html"), reportBody, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reportDir, "thumb.png"), []byte("png smoke artifact"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	store, err := expstore.Open(ctx, root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	size := int64(len(reportBody))
	if _, err := store.RecordRunData(ctx, expstore.RecordRunDataOptions{
		Run: expstore.RunRecord{
			RunID:       "baseline-seed-1",
			Project:     "project-alpha",
			RunGroupID:  "reference-group",
			State:       "succeeded",
			Owner:       "agent",
			CreatedAt:   "2026-05-20T10:00:00Z",
			CompletedAt: "2026-05-20T10:00:00Z",
			ConfigHash:  "config-baseline-seed-1",
			CodeSHA:     "abc123",
			ImageDigest: "sha256:baseline-seed-1",
			TauCommand:  "tau run candidate-training-reference-group --config experiments/candidate-training/reference-group.yaml",
		},
		Artifacts: []expstore.ArtifactRecord{{
			ArtifactID: "artifact-baseline-seed-1-report",
			RunID:      "baseline-seed-1",
			Type:       "report",
			URI:        "artifacts/baseline-seed-1/report/index.html",
			Name:       "Qualitative gallery.html",
			SizeBytes:  &size,
			CreatedAt:  "2026-05-20T10:05:00Z",
		}},
	}); err != nil {
		t.Fatal(err)
	}
}

func seedExpAPIStore(t *testing.T, runs int) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "store")
	store, _, err := expstore.Init(context.Background(), root, expstore.InitOptions{
		Name:        "experiment-alpha",
		Project:     "project-alpha",
		Description: "Can we reproduce candidate model sample benchmark on A100?",
		Group:       "reference-group",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for i := 1; i <= runs; i++ {
		runID := fmt.Sprintf("seed-%d", i)
		if _, err := store.RecordRunData(context.Background(), expstore.RecordRunDataOptions{
			Run: expstore.RunRecord{
				RunID:      runID,
				Project:    "project-alpha",
				RunGroupID: "reference-group",
				State:      "succeeded",
				Owner:      "expapi-test",
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func seedMetricRichExpAPIStore(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "store")
	store, _, err := expstore.Init(ctx, root, expstore.InitOptions{
		Name:        "experiment-alpha",
		Project:     "project-alpha",
		Description: "Can Stellar replace the experiment loop we use W&B for?",
		Group:       "reference-group",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, _, err = expstore.Init(ctx, root, expstore.InitOptions{
		Name:        "experiment-alpha",
		Project:     "project-alpha",
		Description: "Can Stellar replace the experiment loop we use W&B for?",
		Group:       "candidate-group",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	recordMetricRichRun(t, ctx, store, "baseline-seed-1", "reference-group", 42, 39, 1.20, 0.82, "2026-05-20T10:00:00Z")
	recordMetricRichRun(t, ctx, store, "baseline-seed-2", "reference-group", 45, 41, 1.16, 0.79, "2026-05-20T10:10:00Z")
	recordMetricRichRun(t, ctx, store, "ablation-seed-1", "candidate-group", 58, 53, 1.05, 0.86, "2026-05-20T10:20:00Z")
	recordMetricRichRun(t, ctx, store, "ablation-seed-2", "candidate-group", 61, 56, 1.00, 0.88, "2026-05-20T10:30:00Z")

	if _, err := store.EnrichRunData(ctx, expstore.EnrichRunDataOptions{
		Run: expstore.RunRecord{
			RunID:      "ablation-seed-2",
			Project:    "project-alpha",
			RunGroupID: "candidate-group",
			State:      "succeeded",
			Owner:      "agent",
			CreatedAt:  "2026-05-20T10:30:00Z",
		},
		Events: []expstore.EventRecord{{
			EventID:  "event-ablation-seed-2-checkpoint",
			RunID:    "ablation-seed-2",
			Time:     "2026-05-20T10:42:00Z",
			Type:     "checkpoint",
			Source:   "tau",
			Severity: "info",
			Message:  "Best checkpoint promoted after eval/score improved.",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordObservation(ctx, expstore.RecordObservationOptions{
		Observation: expstore.ObservationRecord{
			ObservationID: "obs-ablation-decision",
			Author:        "agent",
			Source:        "test",
			Type:          "decision",
			ScopeType:     "experiment",
			ScopeID:       "experiment-alpha",
			Text:          "Promote the ablation group as the current winner.",
			Evidence:      `{"metric":"train/return","run_group_id":"candidate-group"}`,
			CreatedAt:     "2026-05-20T10:45:00Z",
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordObservation(ctx, expstore.RecordObservationOptions{
		Observation: expstore.ObservationRecord{
			ObservationID: "obs-next-ablation-seed",
			Author:        "agent",
			Source:        "test",
			Type:          "next-experiment",
			ScopeType:     "experiment",
			ScopeID:       "experiment-alpha",
			Text:          "Run one more ablation seed before closing the experiment.",
			Evidence:      `{"command":"tau run candidate-training-seed-5 --config experiments/candidate-training/candidate-group-seed-5.yaml"}`,
			CreatedAt:     "2026-05-20T10:46:00Z",
		},
	}); err != nil {
		t.Fatal(err)
	}
	return root
}

func seedLargeMetricCatalogExpAPIStore(t *testing.T, runs, metrics int) string {
	t.Helper()
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "store")
	store, _, err := expstore.Init(ctx, root, expstore.InitOptions{
		Name:        "experiment-alpha",
		Project:     "project-alpha",
		Description: "Can Stellar keep large metric catalogs responsive?",
		Group:       "vit-enc-sweep",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	for runIndex := 1; runIndex <= runs; runIndex++ {
		runID := fmt.Sprintf("vit-enc-run-%02d", runIndex)
		groupID := "vit-enc-sweep"
		rel := filepath.ToSlash(filepath.Join(expstore.MetricsDir, "project=project-alpha", "group="+groupID, "run="+runID, "large.parquet"))
		rows := make([]expstore.MetricRow, 0, metrics*2)
		for metricIndex := 1; metricIndex <= metrics; metricIndex++ {
			name := fmt.Sprintf("eval/metric_%03d", metricIndex)
			rows = append(rows,
				metricRow(runID, groupID, name, 1, float64(runIndex*metricIndex), nil),
				metricRow(runID, groupID, name, 2, float64(runIndex*metricIndex)+0.5, nil),
			)
		}
		writeMetricParquet(t, store.Root, rel, rows)
		step1 := int64(1)
		step2 := int64(2)
		if _, err := store.RecordRunData(ctx, expstore.RecordRunDataOptions{
			Run: expstore.RunRecord{
				RunID:      runID,
				Project:    "project-alpha",
				RunGroupID: groupID,
				State:      "succeeded",
				Owner:      "expapi-test",
				CreatedAt:  "2026-06-03T12:00:00Z",
			},
			MetricFiles: []expstore.MetricFileRecord{{
				FileID:        "metrics-" + runID,
				Path:          rel,
				Format:        "parquet",
				SchemaVersion: expstore.MetricSchemaVersion,
				Project:       "project-alpha",
				RunGroupID:    groupID,
				RunID:         runID,
				RowCount:      int64(len(rows)),
				MinStep:       &step1,
				MaxStep:       &step2,
				CreatedAt:     "2026-06-03T12:00:00Z",
			}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func seedDenseSeriesExpAPIStore(t *testing.T, steps int) string {
	t.Helper()
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "store")
	store, _, err := expstore.Init(ctx, root, expstore.InitOptions{
		Name:        "experiment-alpha",
		Project:     "project-alpha",
		Description: "Can Stellar keep dense metric series inspectable?",
		Group:       "vit-enc-sweep",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	runID := "vit-enc-run-01"
	groupID := "vit-enc-sweep"
	rel := filepath.ToSlash(filepath.Join(expstore.MetricsDir, "project=project-alpha", "group="+groupID, "run="+runID, "dense.parquet"))
	rows := make([]expstore.MetricRow, 0, steps*2)
	for step := 0; step < steps; step++ {
		rows = append(rows,
			metricRow(runID, groupID, "train/loss", int64(step), 10.0/(float64(step)+1), nil),
			metricRow(runID, groupID, "eval/score", int64(step), float64(step)/float64(steps), nil),
		)
	}
	writeMetricParquet(t, store.Root, rel, rows)
	minStep := int64(0)
	maxStep := int64(steps - 1)
	if _, err := store.RecordRunData(ctx, expstore.RecordRunDataOptions{
		Run: expstore.RunRecord{
			RunID:      runID,
			Project:    "project-alpha",
			RunGroupID: groupID,
			State:      "succeeded",
			Owner:      "expapi-test",
			CreatedAt:  "2026-06-03T12:00:00Z",
		},
		MetricFiles: []expstore.MetricFileRecord{{
			FileID:        "metrics-" + runID,
			Path:          rel,
			Format:        "parquet",
			SchemaVersion: expstore.MetricSchemaVersion,
			Project:       "project-alpha",
			RunGroupID:    groupID,
			RunID:         runID,
			RowCount:      int64(len(rows)),
			MinStep:       &minStep,
			MaxStep:       &maxStep,
			CreatedAt:     "2026-06-03T12:00:00Z",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	return root
}

func seedWindowedSeriesExpAPIStore(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "store")
	store, _, err := expstore.Init(ctx, root, expstore.InitOptions{
		Name:        "experiment-alpha",
		Project:     "project-alpha",
		Description: "Can Stellar skip out-of-window metric files?",
		Group:       "vit-enc-sweep",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	runID := "vit-enc-run-01"
	groupID := "vit-enc-sweep"
	validRel := filepath.ToSlash(filepath.Join(expstore.MetricsDir, "project=project-alpha", "group="+groupID, "run="+runID, "window.parquet"))
	rows := make([]expstore.MetricRow, 0, 10)
	for step := int64(10); step <= 19; step++ {
		rows = append(rows, metricRow(runID, groupID, "train/loss", step, float64(step), nil))
	}
	writeMetricParquet(t, store.Root, validRel, rows)

	beforeMin, beforeMax := int64(0), int64(4)
	windowMin, windowMax := int64(10), int64(19)
	afterMin, afterMax := int64(50), int64(59)
	metricFiles := []expstore.MetricFileRecord{
		{
			FileID:        "metrics-before-window",
			Path:          filepath.ToSlash(filepath.Join(expstore.MetricsDir, "project=project-alpha", "group="+groupID, "run="+runID, "missing-before.parquet")),
			Format:        "parquet",
			SchemaVersion: expstore.MetricSchemaVersion,
			Project:       "project-alpha",
			RunGroupID:    groupID,
			RunID:         runID,
			RowCount:      5,
			MinStep:       &beforeMin,
			MaxStep:       &beforeMax,
			CreatedAt:     "2026-06-03T12:00:00Z",
		},
		{
			FileID:        "metrics-window",
			Path:          validRel,
			Format:        "parquet",
			SchemaVersion: expstore.MetricSchemaVersion,
			Project:       "project-alpha",
			RunGroupID:    groupID,
			RunID:         runID,
			RowCount:      int64(len(rows)),
			MinStep:       &windowMin,
			MaxStep:       &windowMax,
			CreatedAt:     "2026-06-03T12:00:01Z",
		},
		{
			FileID:        "metrics-after-window",
			Path:          filepath.ToSlash(filepath.Join(expstore.MetricsDir, "project=project-alpha", "group="+groupID, "run="+runID, "missing-after.parquet")),
			Format:        "parquet",
			SchemaVersion: expstore.MetricSchemaVersion,
			Project:       "project-alpha",
			RunGroupID:    groupID,
			RunID:         runID,
			RowCount:      10,
			MinStep:       &afterMin,
			MaxStep:       &afterMax,
			CreatedAt:     "2026-06-03T12:00:02Z",
		},
	}
	if _, err := store.RecordRunData(ctx, expstore.RecordRunDataOptions{
		Run: expstore.RunRecord{
			RunID:      runID,
			Project:    "project-alpha",
			RunGroupID: groupID,
			State:      "succeeded",
			Owner:      "expapi-test",
			CreatedAt:  "2026-06-03T12:00:00Z",
		},
		MetricFiles: metricFiles,
	}); err != nil {
		t.Fatal(err)
	}
	return root
}

func recordMetricRichRun(t *testing.T, ctx context.Context, store *expstore.Store, runID, groupID string, trainReturn, evalScore, worldModelLoss, gpuUtil float64, createdAt string) {
	t.Helper()
	step1 := int64(1)
	step2 := int64(2)
	unitPercent := "percent"
	rel := filepath.ToSlash(filepath.Join(expstore.MetricsDir, "project=project-alpha", "group="+groupID, "run="+runID, "part.parquet"))
	rows := []expstore.MetricRow{
		metricRow(runID, groupID, "train/return", step1, trainReturn*0.80, nil),
		metricRow(runID, groupID, "train/return", step2, trainReturn, nil),
		metricRow(runID, groupID, "eval/score", step2, evalScore, nil),
		metricRow(runID, groupID, "world_model/loss", step2, worldModelLoss, nil),
		metricRow(runID, groupID, "policy/entropy", step2, 0.71, nil),
		metricRow(runID, groupID, "system/gpu_utilization", step2, gpuUtil*100, &unitPercent),
	}
	writeMetricParquet(t, store.Root, rel, rows)
	gpuCount := int64(8)
	gpuHours := 2.5
	estimatedCost := 12.75
	queueWait := 90.0
	size := int64(2048)
	if _, err := store.RecordRunData(ctx, expstore.RecordRunDataOptions{
		Run: expstore.RunRecord{
			RunID:       runID,
			Project:     "project-alpha",
			RunGroupID:  groupID,
			State:       "succeeded",
			Owner:       "agent",
			CreatedAt:   createdAt,
			CompletedAt: createdAt,
			ConfigHash:  "config-" + runID,
			CodeSHA:     "abc123",
			ImageDigest: "sha256:" + runID,
			TauCommand:  "tau run candidate-training-" + groupID + " --config experiments/candidate-training/" + groupID + ".yaml",
		},
		RunContext: &expstore.RunContextRecord{
			RunID:            runID,
			Cluster:          "kind-taugrid",
			Namespace:        "ray",
			Team:             "research",
			Profile:          "research-train-gpu",
			Lane:             "training",
			LocalQueue:       "training-queue",
			ClusterQueue:     "gpu-a100",
			KueueWorkload:    runID + "-workload",
			GPUClass:         "a100-80gb",
			GPUCount:         &gpuCount,
			NodeNames:        "node-a",
			QueueWaitSeconds: &queueWait,
			GPUHours:         &gpuHours,
			EstimatedCost:    &estimatedCost,
		},
		Configs: []expstore.ConfigRecord{{
			ConfigHash:     "config-" + runID,
			RunID:          runID,
			Format:         "json",
			URI:            "configs/" + runID + ".json",
			NormalizedJSON: sweepConfigJSON(runID, groupID),
		}},
		Artifacts: []expstore.ArtifactRecord{{
			ArtifactID: "artifact-" + runID + "-rollout",
			RunID:      runID,
			Type:       "video",
			URI:        "artifacts/" + runID + "/rollout.mp4",
			Name:       "rollout.mp4",
			SizeBytes:  &size,
			CreatedAt:  createdAt,
			Preview:    "rollout preview",
		}},
		MetricFiles: []expstore.MetricFileRecord{{
			FileID:        "metrics-" + runID,
			Path:          rel,
			Format:        "parquet",
			SchemaVersion: expstore.MetricSchemaVersion,
			Project:       "project-alpha",
			RunGroupID:    groupID,
			RunID:         runID,
			RowCount:      int64(len(rows)),
			MinStep:       &step1,
			MaxStep:       &step2,
			CreatedAt:     createdAt,
		}},
		Tags: []expstore.TagRecord{{ScopeType: "run", ScopeID: runID, Key: "seed", Value: strings.TrimPrefix(runID, groupID+"-seed-")}},
	}); err != nil {
		t.Fatal(err)
	}
}

func sweepConfigJSON(runID, groupID string) string {
	shape := "narrow"
	activation := "relu"
	batchSize := 64
	nParams := "3m"
	lr := 0.0003
	if groupID == "candidate-group" {
		shape = "wide"
		activation = "gelu"
		batchSize = 128
		nParams = "5m"
		lr = 0.0005
	}
	if strings.HasSuffix(runID, "2") {
		batchSize += 16
	}
	return fmt.Sprintf(`{"n_params":"%s","activation":"%s","batch_size":%d,"shape":"%s","lr":%g}`, nParams, activation, batchSize, shape, lr)
}

func metricRow(runID, groupID, name string, step int64, value float64, unit *string) expstore.MetricRow {
	return expstore.MetricRow{
		Project:    "project-alpha",
		RunGroupID: groupID,
		RunID:      runID,
		MetricName: name,
		Step:       &step,
		Value:      value,
		Unit:       unit,
		Source:     "e2e-fixture",
		Tags:       "{}",
	}
}

func writeMetricParquet(t *testing.T, root, rel string, rows []expstore.MetricRow) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := parquet.WriteFile(path, rows); err != nil {
		t.Fatalf("write metric parquet: %v", err)
	}
}

func httpGet(t *testing.T, client *http.Client, url string) (int, []byte) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return resp.StatusCode, body
}

func requestSnapshot(t *testing.T, server *Server, path string) expcockpit.Snapshot {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var snapshot expcockpit.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snapshot); err != nil {
		t.Fatalf("parse snapshot: %v\n%s", err, rec.Body.String())
	}
	return snapshot
}

func seriesColorsByRun(series []expcockpit.ChartSeries) map[string]string {
	out := map[string]string{}
	for _, item := range series {
		out[item.RunID] = item.Color
	}
	return out
}

func snapshotHasCardMetric(snapshot expcockpit.Snapshot, cardName, metricName string) bool {
	for _, card := range snapshot.Cards {
		if card.Name != cardName {
			continue
		}
		for _, metric := range card.Metrics {
			if metric.Name == metricName && len(metric.Groups) > 0 {
				return true
			}
		}
	}
	return false
}

func metricOptionSelected(snapshot expcockpit.Snapshot, metricName string) bool {
	for _, option := range snapshot.MetricOptions {
		if option.Name == metricName && option.Selected {
			return true
		}
	}
	return false
}

func metricOptionExists(snapshot expcockpit.Snapshot, metricName, cardName string) bool {
	for _, option := range snapshot.MetricOptions {
		if option.Name == metricName && option.Card == cardName {
			return true
		}
	}
	return false
}

func sweepHasAxis(snapshot expcockpit.Snapshot, axisName string) bool {
	for _, axis := range snapshot.Sweep.Axes {
		if axis.Name == axisName {
			return true
		}
	}
	return false
}

func sweepHasImportance(snapshot expcockpit.Snapshot, parameter string) bool {
	for _, item := range snapshot.Sweep.Importance {
		if item.Name == parameter {
			return true
		}
	}
	return false
}

func runSystemValue(snapshot expcockpit.Snapshot, runID, fieldName, fieldValue string) bool {
	for _, run := range snapshot.Runs {
		if run.RunID != runID {
			continue
		}
		for _, field := range run.Systems {
			if field.Name == fieldName && field.Value == fieldValue {
				return true
			}
		}
	}
	return false
}

func containsWarning(warnings []string, want string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, want) {
			return true
		}
	}
	return false
}

// TestV2ExactReadsOpenRunsOlderThanTheDiscoveryLookback follows one run from a
// historical list into detail, metric catalog, and a step-bounded chart. The
// fake transport filters like ADX: any relative lookback excludes the run, so
// each exact read must query by resolved identity without a date predicate.
func TestV2ExactReadsOpenRunsOlderThanTheDiscoveryLookback(t *testing.T) {
	const oldRun = `{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_group_id":"group-a","run_id":"old-run","created_time":"2024-03-01T10:00:00Z","first_activity_at":"2024-03-01T10:00:00Z","latest_activity_at":"2024-03-01T11:00:00Z","state":"succeeded","has_lifecycle":true,"has_metrics":true}`
	var queries []string
	server, err := NewServer(Options{
		Source: "kusto", Workspace: "workspace-a", KustoAllowedProjects: []string{"project-a"}, KustoTargetSince: "90d",
		KustoNativeQuery: func(_ context.Context, query string) (string, error) {
			queries = append(queries, query)
			if strings.Contains(query, "ago(") || !strings.Contains(query, "'project-a'") {
				return `[]`, nil
			}
			switch {
			case strings.Contains(query, exptelemetry.RunCatalogRowsFunction+"()"):
				rows := []string{}
				if strings.Contains(query, "'old-run'") || strings.Contains(query, "todatetime('2024-03-01T00:00:00Z')") {
					rows = append(rows, oldRun)
				}
				if strings.Contains(query, "'dup-run'") {
					rows = append(rows,
						`{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_group_id":"group-a","run_id":"dup-run","created_time":"2024-03-01T10:00:00Z","state":"succeeded","has_lifecycle":true}`,
						`{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-b","run_group_id":"group-b","run_id":"dup-run","created_time":"2024-03-01T10:00:00Z","state":"succeeded","has_lifecycle":true}`)
				}
				return "[" + strings.Join(rows, ",") + "]", nil
			case strings.Contains(query, exptelemetry.MetricEventRowsFunction+"()"):
				return `[
					{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_group_id":"group-a","run_id":"old-run","metric_name":"loss","step":10,"wall_time":"2024-03-01T10:10:00Z","value":0.9},
					{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_group_id":"group-a","run_id":"old-run","metric_name":"loss","step":20,"wall_time":"2024-03-01T10:20:00Z","value":0.7},
					{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-other","run_group_id":"group-a","run_id":"old-run","metric_name":"loss","step":15,"wall_time":"2024-03-01T10:15:00Z","value":99}
				]`, nil
			case strings.Contains(query, exptelemetry.SeriesCatalogRowsFunction+"()") && strings.Contains(query, "'old-run'"):
				return `[{"workspace_id":"workspace-a","project":"project-a","experiment_id":"experiment-a","run_group_id":"group-a","run_id":"old-run","metric_name":"loss","latest_step":30,"latest_value":0.5}]`, nil
			}
			return `[]`, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		queries = nil
		rec := httptest.NewRecorder()
		server.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec
	}
	assertExactQueries := func(name string) {
		t.Helper()
		if len(queries) == 0 {
			t.Fatalf("%s issued no source query", name)
		}
		for _, query := range queries {
			if strings.Contains(query, "ago(") {
				t.Fatalf("%s kept an implicit lookback:\n%s", name, query)
			}
			for _, want := range []string{"run_id in ('old-run')", "'project-a'", "workspace_id == 'workspace-a'"} {
				if !strings.Contains(query, want) {
					t.Fatalf("%s query missing exact identity predicate %q:\n%s", name, want, query)
				}
			}
		}
	}

	list := get("/api/v2/stellar/experiments/experiment-a/runs?project=project-a&start=2024-03-01T00:00:00Z&end=2024-03-02T00:00:00Z")
	var listed v2RunListResponse
	if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &listed) != nil || len(listed.Runs) != 1 || listed.Runs[0].RunID != "old-run" {
		t.Fatalf("historical list status=%d body=%s", list.Code, list.Body.String())
	}

	detail := get("/api/v2/stellar/runs/old-run?project=project-a&target=experiment-a")
	var detailed v2RunDetailResponse
	if detail.Code != http.StatusOK || json.Unmarshal(detail.Body.Bytes(), &detailed) != nil || detailed.Run.ExperimentID != "experiment-a" {
		t.Fatalf("detail status=%d body=%s", detail.Code, detail.Body.String())
	}
	assertExactQueries("detail")

	catalog := get("/api/v2/stellar/runs/old-run/metrics?project=project-a&target=experiment-a")
	var metrics v2MetricCatalogResponse
	if catalog.Code != http.StatusOK || json.Unmarshal(catalog.Body.Bytes(), &metrics) != nil || len(metrics.Metrics) != 1 || metrics.Metrics[0].Name != "loss" {
		t.Fatalf("metric catalog status=%d body=%s", catalog.Code, catalog.Body.String())
	}
	assertExactQueries("metric catalog")

	chart := get("/api/v2/stellar/runs/old-run/series?project=project-a&target=group-a&metric=loss&start_step=10&end_step=20")
	var series v2SeriesResponse
	if chart.Code != http.StatusOK || json.Unmarshal(chart.Body.Bytes(), &series) != nil {
		t.Fatalf("series status=%d body=%s", chart.Code, chart.Body.String())
	}
	assertExactQueries("series")
	if got := fmt.Sprint(series.Points); got != "[{10 0.9} {20 0.7}]" {
		t.Fatalf("series points = %s; want only the resolved identity within the step bounds", got)
	}
	seriesQuery := queries[len(queries)-1]
	for _, want := range []string{"== 'experiment-a'", "step >= 10", "step <= 20"} {
		if !strings.Contains(seriesQuery, want) {
			t.Fatalf("series query missing %q (looser target alias must not widen the read):\n%s", want, seriesQuery)
		}
	}

	for name, test := range map[string]struct {
		path string
		code int
	}{
		"missing":            {"/api/v2/stellar/runs/ghost?project=project-a", http.StatusNotFound},
		"ambiguous":          {"/api/v2/stellar/runs/dup-run?project=project-a", http.StatusConflict},
		"mismatched project": {"/api/v2/stellar/runs/old-run?project=project-b&target=experiment-a", http.StatusNotFound},
		"foreign workspace":  {"/api/v2/stellar/runs/old-run?workspace=workspace-b&project=project-a", http.StatusForbidden},
	} {
		if rec := get(test.path); rec.Code != test.code {
			t.Fatalf("%s: status=%d want %d body=%s", name, rec.Code, test.code, rec.Body.String())
		}
	}

	if broad := get("/api/v2/stellar/experiments/experiment-a/runs?project=project-a"); broad.Code != http.StatusOK {
		t.Fatalf("broad list status=%d body=%s", broad.Code, broad.Body.String())
	}
	if len(queries) == 0 || !strings.Contains(queries[0], "ago(90d)") {
		t.Fatalf("broad discovery lost its configured lookback: %q", queries)
	}
}
