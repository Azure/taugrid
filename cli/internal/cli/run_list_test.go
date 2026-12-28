// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Azure/taugrid/core/runs"
	"github.com/Azure/taugrid/core/workloadmeta"
)

type listRawRunner struct {
	args [][]string
	jobs string
	ray  string
}

func (r *listRawRunner) Raw(_ context.Context, args []string, _ []byte) (string, error) {
	r.args = append(r.args, append([]string(nil), args...))
	for _, arg := range args {
		if arg == "jobs.batch" && r.jobs != "" {
			return r.jobs, nil
		}
		if arg == "rayjobs.ray.io" && r.ray != "" {
			return r.ray, nil
		}
	}
	return `{"items":[]}`, nil
}

func TestRunListReaderScopesKubernetesListsToNamespace(t *testing.T) {
	raw := &listRawRunner{}
	reader := runListReader{raw: raw}
	if _, err := reader.ListJobs(context.Background(), "team-alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.ListRayJobs(context.Background(), "team-beta"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(raw.args[0], " "); !strings.Contains(got, "-n team-alpha") {
		t.Fatalf("Job args = %q", got)
	}
	if got := strings.Join(raw.args[1], " "); !strings.Contains(got, "-n team-beta") {
		t.Fatalf("RayJob args = %q", got)
	}
}

func TestWriteRunListExposesHistoryStateInTableAndJSON(t *testing.T) {
	snapshot := runs.Snapshot{
		Namespace:         "team-alpha",
		HistoryState:      "history-unavailable",
		HistoryDiagnostic: "durable run history query failed",
		Total:             1,
		Runs:              []runs.Run{{Name: "live", Kind: "Job", Status: "Running", Age: "1m"}},
	}
	var table, warnings bytes.Buffer
	if err := writeRunList(&table, &warnings, "team-alpha", "table", "", snapshot); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(table.String(), "History: history-unavailable") || !strings.Contains(table.String(), "live") {
		t.Fatalf("table output = %q", table.String())
	}
	if !strings.Contains(warnings.String(), "durable run history query failed") {
		t.Fatalf("warning output = %q", warnings.String())
	}

	var raw bytes.Buffer
	if err := writeRunList(&raw, &warnings, "team-alpha", "json", "", snapshot); err != nil {
		t.Fatal(err)
	}
	var got struct {
		HistoryState string `json:"historyState"`
		Namespace    string `json:"namespace"`
	}
	if err := json.Unmarshal(raw.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.HistoryState != "history-unavailable" || got.Namespace != "team-alpha" {
		t.Fatalf("JSON snapshot = %+v", got)
	}
}

func TestRunListRegistersDurableHistoryFlags(t *testing.T) {
	cmd := newRunListCmd()
	for _, name := range []string{
		"status", "kusto-endpoint", "kusto-database", "kusto-query-command", "kusto-query-arg",
		"kusto-table", "kusto-cluster", "kusto-workspace-id", "history-limit", "output", "include-external",
	} {
		if cmd.Flags().Lookup(name) == nil {
			t.Fatalf("missing --%s", name)
		}
	}
}

func TestWriteRunListShowsSourceOnlyForExternalListing(t *testing.T) {
	snapshot := runs.Snapshot{
		HistoryState: "live-only",
		Total:        2,
		Runs: []runs.Run{
			{Name: "managed", Kind: "Job", Status: "Running", Age: "1m", Source: "tau"},
			{Name: "raw", Kind: "Job", Status: "Pending", Age: "2m", Source: "external"},
		},
	}
	var table, warnings bytes.Buffer
	if err := writeRunList(&table, &warnings, "tau-default", "table", "", snapshot); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"SOURCE", "tau", "external"} {
		if !strings.Contains(table.String(), want) {
			t.Fatalf("table %q missing %q", table.String(), want)
		}
	}
}

func TestRunListRejectsInvalidStatusBeforeKubernetesCalls(t *testing.T) {
	t.Setenv("KUBECONFIG", "/nonexistent/kubeconfig-should-not-be-read")
	for _, badStatus := range []string{"bogus", "running,nope", "   ", "running,"} {
		t.Run(badStatus, func(t *testing.T) {
			cmd := newRunListCmd()
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetArgs([]string{"--context", "missing-context", "--namespace", "ray", "--status", badStatus})
			err := cmd.Execute()
			if err == nil {
				t.Fatalf("Execute(--status %q) error = nil, want validation error", badStatus)
			}
			for _, want := range []string{"--status", "valid values", "active", "running", "pending", "complete", "failed"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q missing %q", err.Error(), want)
				}
			}
		})
	}
}

func TestExecuteRunListStatusFilteringTableAndJSON(t *testing.T) {
	raw := &listRawRunner{
		jobs: `{"items":[
			{"metadata":{"name":"train-running","creationTimestamp":"2026-07-02T10:05:00Z","labels":{"` + workloadmeta.LabelJob + `":"train-running"}},"status":{"active":1}},
			{"metadata":{"name":"train-pending","creationTimestamp":"2026-07-02T10:04:00Z","labels":{"` + workloadmeta.LabelJob + `":"train-pending"}},"status":{}},
			{"metadata":{"name":"train-suspended","creationTimestamp":"2026-07-02T10:03:00Z","labels":{"` + workloadmeta.LabelJob + `":"train-suspended"}},"status":{"conditions":[{"type":"Suspended","status":"True"}]}},
			{"metadata":{"name":"train-complete","creationTimestamp":"2026-07-02T10:02:00Z","labels":{"` + workloadmeta.LabelJob + `":"train-complete"}},"status":{"conditions":[{"type":"Complete","status":"True"}],"succeeded":1}},
			{"metadata":{"name":"train-failed","creationTimestamp":"2026-07-02T10:01:00Z","labels":{"` + workloadmeta.LabelJob + `":"train-failed"}},"status":{"conditions":[{"type":"Failed","status":"True"}],"failed":1}}
		]}`,
		ray: `{"items":[
			{"metadata":{"name":"ray-init","creationTimestamp":"2026-07-02T10:00:30Z","labels":{"` + workloadmeta.LabelRunID + `":"ray-init"}},"status":{"jobDeploymentStatus":"Initializing"}},
			{"metadata":{"name":"ray-done","creationTimestamp":"2026-07-02T10:00:00Z","labels":{"` + workloadmeta.LabelRunID + `":"ray-done"}},"status":{"jobDeploymentStatus":"Complete"}}
		]}`,
	}
	reader := runListReader{raw: raw}

	tests := []struct {
		name      string
		statusArg string
		wantNames []string
		omitNames []string
		emptyMsg  string
	}{
		{
			name:      "exact status match",
			statusArg: "failed",
			wantNames: []string{"train-failed"},
			omitNames: []string{"train-running", "train-complete"},
		},
		{
			name:      "case insensitive status match",
			statusArg: "COMPLETE",
			wantNames: []string{"train-complete", "ray-done"},
			omitNames: []string{"train-running", "train-failed"},
		},
		{
			name:      "comma separated statuses",
			statusArg: "Pending, Running",
			wantNames: []string{"train-running", "train-pending"},
			omitNames: []string{"train-complete", "train-failed", "train-suspended"},
		},
		{
			name:      "active aggregate alias",
			statusArg: "active",
			wantNames: []string{"train-running", "train-pending", "train-suspended", "ray-init"},
			omitNames: []string{"train-complete", "train-failed", "ray-done"},
		},
		{
			name:      "empty filtered result",
			statusArg: "stopped",
			wantNames: []string{},
			omitNames: []string{"train-running", "train-complete"},
			emptyMsg:  `No jobs found in namespace "team-alpha" matching status "stopped"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			statuses, err := runs.ParseStatusFilter(tt.statusArg)
			if err != nil {
				t.Fatalf("ParseStatusFilter(%q): %v", tt.statusArg, err)
			}
			opts := runs.Options{Namespace: "team-alpha", Statuses: statuses}

			var tableOut, tableErr bytes.Buffer
			if err := executeRunList(context.Background(), &tableOut, &tableErr, reader, opts, "table"); err != nil {
				t.Fatalf("executeRunList(table): %v", err)
			}
			for _, name := range tt.wantNames {
				if !strings.Contains(tableOut.String(), name) {
					t.Fatalf("table output missing %q:\n%s", name, tableOut.String())
				}
			}
			for _, name := range tt.omitNames {
				if strings.Contains(tableOut.String(), name) {
					t.Fatalf("table output unexpectedly contained %q:\n%s", name, tableOut.String())
				}
			}
			if tt.emptyMsg != "" && !strings.Contains(tableOut.String(), tt.emptyMsg) {
				t.Fatalf("table output %q missing %q", tableOut.String(), tt.emptyMsg)
			}

			var jsonOut, jsonErr bytes.Buffer
			if err := executeRunList(context.Background(), &jsonOut, &jsonErr, reader, opts, "json"); err != nil {
				t.Fatalf("executeRunList(json): %v", err)
			}
			var got runs.Snapshot
			if err := json.Unmarshal(jsonOut.Bytes(), &got); err != nil {
				t.Fatalf("unmarshal json: %v\n%s", err, jsonOut.String())
			}
			if got.Total != len(tt.wantNames) || len(got.Runs) != len(tt.wantNames) {
				t.Fatalf("json snapshot Total=%d len=%d (%+v), want %d (%v)", got.Total, len(got.Runs), got.Runs, len(tt.wantNames), tt.wantNames)
			}
			for i, wantName := range tt.wantNames {
				if got.Runs[i].Name != wantName {
					t.Fatalf("json Runs[%d].Name = %q, want %q", i, got.Runs[i].Name, wantName)
				}
			}
		})
	}
}

func TestWriteRunListEmptyMessages(t *testing.T) {
	empty := runs.Snapshot{Namespace: "ray", HistoryState: "live-only", Total: 0, Runs: []runs.Run{}}

	var unfiltered, errOut bytes.Buffer
	if err := writeRunList(&unfiltered, &errOut, "ray", "table", "", empty); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(unfiltered.String(), `No jobs found in namespace "ray"`) || strings.Contains(unfiltered.String(), "matching status") {
		t.Fatalf("unfiltered empty output = %q", unfiltered.String())
	}

	var filtered bytes.Buffer
	if err := writeRunList(&filtered, &errOut, "ray", "table", "pending,running", empty); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(filtered.String(), `No jobs found in namespace "ray" matching status "pending,running"`) {
		t.Fatalf("filtered empty output = %q", filtered.String())
	}
}
