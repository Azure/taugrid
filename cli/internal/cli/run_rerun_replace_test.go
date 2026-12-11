// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/Azure/taugrid/cli/internal/jobrender"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/runconfig"
)

var uniqueRunNameSuffixRE = regexp.MustCompile(`^-[0-9]{12}-[0-9a-f]{4}$`)

func TestUniqueRunNameFormatAndDistinctness(t *testing.T) {
	first, err := uniqueRunName("puffer5-breakout-sweep", directRunEngineJob, 1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := uniqueRunName("puffer5-breakout-sweep", directRunEngineJob, 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range []string{first, second} {
		suffix, ok := strings.CutPrefix(got, "puffer5-breakout-sweep")
		if !ok || !uniqueRunNameSuffixRE.MatchString(suffix) {
			t.Fatalf("uniqueRunName = %q, want prefix puffer5-breakout-sweep + %s", got, uniqueRunNameSuffixRE)
		}
	}
	if first == second {
		t.Fatalf("repeated uniqueRunName calls collided on %q", first)
	}
}

func TestUniqueRunNameRespectsLimitsAndDNS1123(t *testing.T) {
	tests := []struct {
		name       string
		base       string
		engine     directRunEngine
		nodes      int
		maxLen     int
		wantPrefix string
	}{
		{
			name:       "short job name",
			base:       "puffer5-breakout-sweep",
			engine:     directRunEngineJob,
			nodes:      1,
			maxLen:     runconfig.MaxJobRunNameLength,
			wantPrefix: "puffer5-breakout-sweep",
		},
		{
			name:       "long single-node job truncated to 63",
			base:       strings.Repeat("a", 70),
			engine:     directRunEngineJob,
			nodes:      1,
			maxLen:     runconfig.MaxJobRunNameLength,
			wantPrefix: strings.Repeat("a", 45),
		},
		{
			name:       "single-node job trims trailing hyphen after truncation",
			base:       strings.Repeat("a", 44) + "-tail-more-chars",
			engine:     directRunEngineJob,
			nodes:      1,
			maxLen:     runconfig.MaxJobRunNameLength,
			wantPrefix: strings.Repeat("a", 44),
		},
		{
			name:       "single-node job trims trailing dot after truncation",
			base:       strings.Repeat("a", 44) + ".tail",
			engine:     directRunEngineJob,
			nodes:      1,
			maxLen:     runconfig.MaxJobRunNameLength,
			wantPrefix: strings.Repeat("a", 44),
		},
		{
			name:       "single-node job keeps valid subdomain dot",
			base:       "team.sweep",
			engine:     directRunEngineJob,
			nodes:      1,
			maxLen:     runconfig.MaxJobRunNameLength,
			wantPrefix: "team.sweep",
		},
		{
			name:       "long multi-node job truncated to 54",
			base:       strings.Repeat("m", 63),
			engine:     directRunEngineJob,
			nodes:      4,
			maxLen:     runconfig.MaxMultiNodeJobRunNameLength,
			wantPrefix: strings.Repeat("m", 36),
		},
		{
			name:       "multi-node job trims multiple hyphens at cut boundary",
			base:       strings.Repeat("m", 34) + "--extra-suffix-words",
			engine:     directRunEngineJob,
			nodes:      2,
			maxLen:     runconfig.MaxMultiNodeJobRunNameLength,
			wantPrefix: strings.Repeat("m", 34),
		},
		{
			name:       "long rayjob truncated to 47",
			base:       strings.Repeat("r", 63),
			engine:     directRunEngineRayJob,
			nodes:      1,
			maxLen:     runconfig.MaxRayJobRunNameLength,
			wantPrefix: strings.Repeat("r", 29),
		},
		{
			name:       "rayjob trims trailing hyphen after truncation",
			base:       "puffer5-breakout-rl-sweep-v1-long-name-here",
			engine:     directRunEngineRayJob,
			nodes:      1,
			maxLen:     runconfig.MaxRayJobRunNameLength,
			wantPrefix: "puffer5-breakout-rl-sweep-v1",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := uniqueRunName(tc.base, tc.engine, tc.nodes)
			if err != nil {
				t.Fatalf("uniqueRunName(%q): %v", tc.base, err)
			}
			suffix, ok := strings.CutPrefix(got, tc.wantPrefix)
			if !ok || !uniqueRunNameSuffixRE.MatchString(suffix) {
				t.Fatalf("got = %q, want prefix %q + %s", got, tc.wantPrefix, uniqueRunNameSuffixRE)
			}
			if len(got) > tc.maxLen {
				t.Fatalf("len(%q) = %d > %d", got, len(got), tc.maxLen)
			}
			if strings.HasSuffix(got, "-") {
				t.Fatalf("name %q ends with hyphen", got)
			}
			if err := runconfig.ValidateRunName(got, string(tc.engine), tc.nodes); err != nil {
				t.Fatalf("ValidateRunName(%q): %v", got, err)
			}
			if tc.engine == directRunEngineJob && tc.nodes > 1 {
				svcName := got + jobrender.HeadlessSuffix
				if problems := validation.IsDNS1123Label(svcName); len(problems) > 0 {
					t.Fatalf("headless service name %q invalid: %v", svcName, problems)
				}
			}
		})
	}
}

func TestUniqueRunNameRejectsInvalidOrEmptyBase(t *testing.T) {
	if _, err := uniqueRunName("", directRunEngineJob, 1); err == nil {
		t.Fatal("expected error for empty base name")
	}
	if _, err := uniqueRunName("---", directRunEngineJob, 1); err == nil {
		t.Fatal("expected error for punctuation-only base name")
	}
	if _, err := uniqueRunName("Bad_Name", directRunEngineJob, 1); err == nil {
		t.Fatal("expected error for invalid DNS-1123 characters")
	}
	if _, err := uniqueRunName("dot.name", directRunEngineRayJob, 1); err == nil {
		t.Fatal("expected error for dotted RayJob name")
	}
	if _, err := uniqueRunName("dot.name", directRunEngineJob, 2); err == nil {
		t.Fatal("expected error for dotted multi-node Job name")
	}
}

func TestRunCommandRejectsReplaceAndUniqueNameTogetherBeforeCluster(t *testing.T) {
	ensurer := &fakeRunConnectionEnsurer{}
	cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer { return ensurer })
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--replace", "--unique-name"})

	err := cmd.Execute()
	if err == nil || !stringsContainAll(err.Error(), "--replace", "--unique-name", "mutually exclusive") {
		t.Fatalf("error = %v, want mutual exclusion error", err)
	}
	if ensurer.calls != 0 {
		t.Fatalf("connection ensurer called %d times, want 0", ensurer.calls)
	}
}

func TestRunCommandUniqueNameRejectsManagedWorkflowBeforeCluster(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "job.yaml")
	if err := os.WriteFile(manifestPath, []byte("apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: managed-run\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "tau.yaml")
	if err := os.WriteFile(configPath, []byte("workflow:\n  file: job.yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ensurer := &fakeRunConnectionEnsurer{}
	cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer { return ensurer })
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--config", configPath, "--unique-name"})

	err := cmd.Execute()
	if err == nil || !stringsContainAll(err.Error(), "--unique-name", "workflow.file") {
		t.Fatalf("error = %v, want managed workflow rejection", err)
	}
	if ensurer.calls != 0 {
		t.Fatalf("connection ensurer called %d times, want 0", ensurer.calls)
	}
}

func TestRunCommandUniqueNameDryRunClientJobMultiNodeAndRayJob(t *testing.T) {
	cases := []struct {
		name       string
		engine     string
		baseName   string
		workers    int32
		launcher   string
		wantKind   string
		maxNameLen int
	}{
		{
			name:       "single-node job",
			engine:     "job",
			baseName:   strings.Repeat("j", 60),
			workers:    1,
			wantKind:   "Job",
			maxNameLen: runconfig.MaxJobRunNameLength,
		},
		{
			name:       "multi-node job from profile workers",
			engine:     "job",
			baseName:   strings.Repeat("m", 52),
			workers:    2,
			launcher:   "torchrun",
			wantKind:   "Job",
			maxNameLen: runconfig.MaxMultiNodeJobRunNameLength,
		},
		{
			name:       "rayjob",
			engine:     "rayjob",
			baseName:   strings.Repeat("r", 47),
			workers:    1,
			wantKind:   "RayJob",
			maxNameLen: runconfig.MaxRayJobRunNameLength,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			scriptName := "train.py"
			if err := os.WriteFile(filepath.Join(dir, scriptName), []byte("print('ok')\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			resolved := testRunResolvedProfile(profile.ExecutionTargetSingleCluster, 1, tc.workers, 11)
			snapshot, err := profile.NewProfileSetSnapshot(11, []profile.ResolvedWorkloadProfile{resolved})
			if err != nil {
				t.Fatal(err)
			}
			snapshotBytes, err := yaml.Marshal(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "profiles.yaml"), snapshotBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			computeBlock := "  gpus: 1\n"
			if tc.engine == "rayjob" {
				computeBlock = fmt.Sprintf("  workers: %d\n  gpus_per_worker: 1\n", tc.workers)
			}
			executionBlock := ""
			if tc.launcher != "" {
				executionBlock = fmt.Sprintf("execution:\n  launcher: %s\n", tc.launcher)
			}
			config := fmt.Sprintf(`name: %s
engine: %s
entrypoint: %s
runtime:
  image: busybox:1.36
compute:
%s%spolicy:
  profile: research-profile
  namespace: alpha
  team: research
  lane: training
  workload_profile_snapshot: profiles.yaml
`, tc.baseName, tc.engine, scriptName, computeBlock, executionBlock)
			configPath := filepath.Join(dir, "tau.yaml")
			if err := os.WriteFile(configPath, []byte(config), 0o644); err != nil {
				t.Fatal(err)
			}

			renderOnce := func() string {
				cmd := newRunCmdWithConnectionFactory(func(*cobra.Command) runConnectionEnsurer { return &fakeRunConnectionEnsurer{} })
				var stdout, stderr bytes.Buffer
				cmd.SetOut(&stdout)
				cmd.SetErr(&stderr)
				cmd.SetArgs([]string{"--config", configPath, "--dry-run=client", "--unique-name"})
				if err := cmd.Execute(); err != nil {
					t.Fatalf("tau run --unique-name --dry-run=client failed: %v\nstderr:\n%s", err, stderr.String())
				}
				return extractRenderedWorkloadName(t, stdout.Bytes(), tc.wantKind)
			}

			first := renderOnce()
			second := renderOnce()
			if first == second {
				t.Fatalf("two --unique-name dry-runs produced identical name %q", first)
			}
			for _, renderedName := range []string{first, second} {
				if len(renderedName) > tc.maxNameLen {
					t.Fatalf("rendered name %q length %d > %d", renderedName, len(renderedName), tc.maxNameLen)
				}
				if err := runconfig.ValidateRunName(renderedName, tc.engine, int(tc.workers)); err != nil {
					t.Fatalf("rendered name %q failed ValidateRunName: %v", renderedName, err)
				}
				if strings.HasSuffix(renderedName, "-") {
					t.Fatalf("rendered name %q ends with hyphen", renderedName)
				}
			}
		})
	}
}

func extractRenderedWorkloadName(t *testing.T, rendered []byte, wantKind string) string {
	t.Helper()
	decoder := yaml.NewDecoder(bytes.NewReader(rendered))
	for {
		var doc map[string]any
		err := decoder.Decode(&doc)
		if err != nil {
			t.Fatalf("could not find kind %q in rendered manifest:\n%s", wantKind, string(rendered))
		}
		if kind, _ := doc["kind"].(string); kind == wantKind {
			metadata, _ := doc["metadata"].(map[string]any)
			name, _ := metadata["name"].(string)
			if name == "" {
				t.Fatalf("%s document missing metadata.name:\n%s", wantKind, string(rendered))
			}
			return name
		}
	}
}

func TestSubmitRunWorkloadReplaceDeletesTerminalJobAndCreatesNew(t *testing.T) {
	terminalStatuses := map[string]string{
		"Complete": `{"metadata":{"name":"puffer-sweep"},"status":{"conditions":[{"type":"Complete","status":"True"}]}}`,
		"Failed":   `{"metadata":{"name":"puffer-sweep"},"status":{"conditions":[{"type":"Failed","status":"True"}]}}`,
	}

	for label, existingJSON := range terminalStatuses {
		t.Run(label, func(t *testing.T) {
			var calls [][]string
			runner := submissionRunnerFunc(func(_ context.Context, args []string, manifest []byte) (string, error) {
				calls = append(calls, append([]string{}, args...))
				switch args[0] {
				case "get":
					return existingJSON, nil
				case "delete":
					return "job.batch \"puffer-sweep\" deleted\n", nil
				case "create":
					if string(manifest) != "new-job-manifest" {
						t.Fatalf("manifest = %q, want new-job-manifest", manifest)
					}
					return "job.batch/puffer-sweep created\n", nil
				default:
					return "", fmt.Errorf("unexpected args: %v", args)
				}
			})

			submission := runSubmission{
				Resource:     "job",
				Name:         "puffer-sweep",
				Namespace:    "development",
				SubmissionID: "sub-new",
				Manifest:     []byte("new-job-manifest"),
				Replace:      true,
			}
			result, err := submitRunWorkload(context.Background(), runner, submission)
			if err != nil {
				t.Fatalf("submitRunWorkload: %v", err)
			}
			if !result.Replaced {
				t.Fatalf("result.Replaced = false, want true")
			}
			if len(calls) != 3 {
				t.Fatalf("calls = %v, want 3 calls (get, delete, create)", calls)
			}
			if got, want := fmt.Sprint(calls[0]), "[get job -n development -o json -- puffer-sweep]"; got != want {
				t.Fatalf("get call = %s, want %s", got, want)
			}
			if got, want := fmt.Sprint(calls[1]), "[delete job -n development --cascade=foreground --wait=true --ignore-not-found -- puffer-sweep]"; got != want {
				t.Fatalf("delete call = %s, want %s", got, want)
			}
			if got, want := fmt.Sprint(calls[2]), "[create -n development -f -]"; got != want {
				t.Fatalf("create call = %s, want %s", got, want)
			}
			wantOut := "replaced terminal job development/puffer-sweep\njob.batch/puffer-sweep created\n"
			if result.Output != wantOut {
				t.Fatalf("output = %q, want %q", result.Output, wantOut)
			}
		})
	}
}

func TestSubmitRunWorkloadReplaceDeletesTerminalRayJobAndCreatesNew(t *testing.T) {
	terminalStatuses := map[string]string{
		"jobStatus SUCCEEDED":          `{"metadata":{"name":"ray-sweep"},"status":{"jobStatus":"SUCCEEDED","jobDeploymentStatus":"Complete"}}`,
		"jobStatus FAILED":             `{"metadata":{"name":"ray-sweep"},"status":{"jobStatus":"FAILED","jobDeploymentStatus":"Failed"}}`,
		"jobStatus STOPPED":            `{"metadata":{"name":"ray-sweep"},"status":{"jobStatus":"STOPPED","jobDeploymentStatus":"Complete"}}`,
		"jobDeploymentStatus Complete": `{"metadata":{"name":"ray-sweep"},"status":{"jobDeploymentStatus":"Complete"}}`,
		"jobDeploymentStatus Failed":   `{"metadata":{"name":"ray-sweep"},"status":{"jobDeploymentStatus":"Failed"}}`,
	}

	for label, existingJSON := range terminalStatuses {
		t.Run(label, func(t *testing.T) {
			var calls [][]string
			runner := submissionRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
				calls = append(calls, append([]string{}, args...))
				switch args[0] {
				case "get":
					return existingJSON, nil
				case "delete":
					return "rayjob.ray.io \"ray-sweep\" deleted\n", nil
				case "create":
					return "rayjob.ray.io/ray-sweep created\n", nil
				default:
					return "", fmt.Errorf("unexpected args: %v", args)
				}
			})

			submission := runSubmission{
				Resource:     "rayjob.ray.io",
				Name:         "ray-sweep",
				Namespace:    "development",
				SubmissionID: "sub-ray-new",
				Manifest:     []byte("new-ray-manifest"),
				Replace:      true,
			}
			result, err := submitRunWorkload(context.Background(), runner, submission)
			if err != nil {
				t.Fatalf("submitRunWorkload: %v", err)
			}
			if !result.Replaced {
				t.Fatalf("result.Replaced = false, want true")
			}
			if len(calls) != 3 || calls[1][0] != "delete" || calls[2][0] != "create" {
				t.Fatalf("calls = %v, want get -> delete -> create", calls)
			}
			if !strings.Contains(result.Output, "replaced terminal rayjob.ray.io development/ray-sweep\n") {
				t.Fatalf("output = %q", result.Output)
			}
		})
	}
}

func TestSubmitRunWorkloadReplaceRefusesActiveJobAndRayJob(t *testing.T) {
	cases := []struct {
		name         string
		resource     string
		existingJSON string
	}{
		{
			name:         "running job with active pod",
			resource:     "job",
			existingJSON: `{"metadata":{"name":"live-run"},"status":{"active":1}}`,
		},
		{
			name:         "pending job without terminal condition",
			resource:     "job",
			existingJSON: `{"metadata":{"name":"live-run"},"status":{}}`,
		},
		{
			name:         "suspended job",
			resource:     "job",
			existingJSON: `{"metadata":{"name":"live-run"},"status":{"conditions":[{"type":"Suspended","status":"True"}]}}`,
		},
		{
			name:         "job with Complete=False",
			resource:     "job",
			existingJSON: `{"metadata":{"name":"live-run"},"status":{"conditions":[{"type":"Complete","status":"False"}]}}`,
		},
		{
			name:         "running rayjob",
			resource:     "rayjob.ray.io",
			existingJSON: `{"metadata":{"name":"live-run"},"status":{"jobStatus":"RUNNING","jobDeploymentStatus":"Running"}}`,
		},
		{
			name:         "pending rayjob",
			resource:     "rayjob.ray.io",
			existingJSON: `{"metadata":{"name":"live-run"},"status":{"jobStatus":"PENDING","jobDeploymentStatus":"Initializing"}}`,
		},
		{
			name:         "suspended rayjob",
			resource:     "rayjob.ray.io",
			existingJSON: `{"metadata":{"name":"live-run"},"status":{"jobDeploymentStatus":"Suspended"}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls [][]string
			runner := submissionRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
				calls = append(calls, append([]string{}, args...))
				if args[0] == "get" {
					return tc.existingJSON, nil
				}
				t.Fatalf("unexpected mutating kubectl call %v for active workload", args)
				return "", nil
			})

			_, err := submitRunWorkload(context.Background(), runner, runSubmission{
				Resource:     tc.resource,
				Name:         "live-run",
				Namespace:    "development",
				SubmissionID: "sub-new",
				Manifest:     []byte("manifest"),
				Replace:      true,
			})
			if err == nil {
				t.Fatal("expected error refusing to replace active workload")
			}
			if !stringsContainAll(err.Error(), "still active", "tau run cancel live-run -n development", "--unique-name") {
				t.Fatalf("error = %q, want actionable cancel/--unique-name guidance", err.Error())
			}
			if len(calls) != 1 || calls[0][0] != "get" {
				t.Fatalf("calls = %v, want only get", calls)
			}
		})
	}
}

func TestSubmitRunWorkloadReplaceCreatesDirectlyWhenNotFound(t *testing.T) {
	var calls [][]string
	runner := submissionRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		calls = append(calls, append([]string{}, args...))
		switch args[0] {
		case "get":
			return "", errors.New(`Error from server (NotFound): jobs.batch "fresh-run" not found`)
		case "create":
			return "job.batch/fresh-run created\n", nil
		default:
			return "", fmt.Errorf("unexpected args: %v", args)
		}
	})

	result, err := submitRunWorkload(context.Background(), runner, runSubmission{
		Resource:     "job",
		Name:         "fresh-run",
		Namespace:    "development",
		SubmissionID: "sub-fresh",
		Manifest:     []byte("manifest"),
		Replace:      true,
	})
	if err != nil {
		t.Fatalf("submitRunWorkload: %v", err)
	}
	if result.Replaced {
		t.Fatal("result.Replaced = true for non-existent workload")
	}
	if len(calls) != 2 || calls[0][0] != "get" || calls[1][0] != "create" {
		t.Fatalf("calls = %v, want get -> create", calls)
	}
	if strings.Contains(result.Output, "replaced terminal") {
		t.Fatalf("unexpected replace note in output: %q", result.Output)
	}
}

func TestSubmitRunWorkloadReplaceSkipsClusterMutationOnServerDryRun(t *testing.T) {
	var calls [][]string
	runner := submissionRunnerFunc(func(_ context.Context, args []string, _ []byte) (string, error) {
		calls = append(calls, append([]string{}, args...))
		return "job.batch/puffer-sweep created (server dry run)\n", nil
	})

	result, err := submitRunWorkload(context.Background(), runner, runSubmission{
		Resource:  "job",
		Name:      "puffer-sweep",
		Namespace: "development",
		Manifest:  []byte("manifest"),
		DryRun:    "server",
		Replace:   true,
	})
	if err != nil {
		t.Fatalf("submitRunWorkload: %v", err)
	}
	if result.Replaced {
		t.Fatal("dry-run should not mark result as replaced")
	}
	if len(calls) != 1 || fmt.Sprint(calls[0]) != "[create -n development -f - --dry-run=server]" {
		t.Fatalf("calls = %v, want single server dry-run create", calls)
	}
}

func TestCreateMultiNodeRunJobManifestReplacesTerminalJob(t *testing.T) {
	var calls [][]string
	runner := cleanupSubmissionRunner{
		submissionRunnerFunc: func(_ context.Context, args []string, _ []byte) (string, error) {
			calls = append(calls, append([]string{}, args...))
			switch args[0] {
			case "get":
				if len(args) > 5 && args[5] == "json" {
					return `{"metadata":{"name":"dist-sweep"},"status":{"conditions":[{"type":"Complete","status":"True"}]}}`, nil
				}
				return "uid-job-123", nil
			case "delete":
				return "job.batch \"dist-sweep\" deleted\n", nil
			case "create":
				return "created\n", nil
			case "patch":
				return "service/dist-sweep-headless patched\n", nil
			default:
				return "", fmt.Errorf("unexpected args: %v", args)
			}
		},
		deleteWithUID: func(context.Context, runSubmission, types.UID) error {
			return nil
		},
	}

	manifest := []byte("kind: Service\n---\nkind: Job\n")
	var stdout bytes.Buffer
	if err := createMultiNodeRunJobManifest(context.Background(), runner, manifest, "development", "dist-sweep", "sub-1", true, &stdout); err != nil {
		t.Fatalf("createMultiNodeRunJobManifest: %v", err)
	}
	if !strings.Contains(stdout.String(), "replaced terminal job development/dist-sweep\n") {
		t.Fatalf("stdout = %q, want replaced terminal note", stdout.String())
	}
	if len(calls) != 6 || calls[0][0] != "get" || calls[1][0] != "delete" || calls[2][0] != "create" || calls[3][0] != "create" || calls[4][0] != "get" || calls[5][0] != "patch" {
		t.Fatalf("unexpected call sequence: %v", calls)
	}
}

func TestRunNameCollisionErrorMentionsReplaceAndUniqueName(t *testing.T) {
	err := (&runNameCollisionError{
		Resource:  "job",
		Name:      "puffer5-breakout-sweep",
		Namespace: "development",
	}).Error()
	if !stringsContainAll(err, "--replace", "--unique-name", "tau run cancel puffer5-breakout-sweep -n development", "tau run resume puffer5-breakout-sweep") {
		t.Fatalf("collision error = %q", err)
	}
}
