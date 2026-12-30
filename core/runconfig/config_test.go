// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package runconfig

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/core/envspec"
	"github.com/Azure/taugrid/core/topology"
)

func parse(raw []byte, source string) (Config, error) {
	cfg, _, err := parseWithDiagnostics(raw, source)
	return cfg, err
}

func TestParseRejectsUnknownDirectRunField(t *testing.T) {
	_, err := parse([]byte(`name: typo
engine: rayjob
entrypoint: train.py
runtime:
  pip:
    - torch==2.4.0
compute:
  gpus_per_pod: 1
`), "tau.yaml")
	if err == nil || !strings.Contains(err.Error(), "field gpus_per_pod not found") {
		t.Fatalf("expected unknown field error for compute.gpus_per_pod, got %v", err)
	}
}

func TestRunConfigRejectsCheckpointEvery(t *testing.T) {
	_, err := parse([]byte(`name: elastic-run
engine: job
entrypoint: train.py
policy:
  mode: elastic
  checkpoint_every: 15m
`), "tau.yaml")
	if err == nil || !strings.Contains(err.Error(), "field checkpoint_every not found") {
		t.Fatalf("expected policy.checkpoint_every to be rejected as an unknown field, got %v", err)
	}
}

func TestPodPreemptionPolicy(t *testing.T) {
	for _, engine := range []string{EngineJob, EngineRayJob} {
		for _, value := range []string{"", "Never", "PreemptLowerPriority", "never", "Always", " Never "} {
			t.Run(engine+"/"+value, func(t *testing.T) {
				raw := fmt.Sprintf("engine: %s\npolicy:\n  pod_preemption_policy: %q\n", engine, value)
				cfg, err := parse([]byte(raw), "tau.yaml")
				valid := value == "" || value == "Never" || value == "PreemptLowerPriority"
				if !valid {
					if err == nil || !strings.Contains(err.Error(), "policy.pod_preemption_policy") {
						t.Fatalf("expected policy rejection, got %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if cfg.Policy.PodPreemptionPolicy != value {
					t.Fatalf("policy = %q, want %q", cfg.Policy.PodPreemptionPolicy, value)
				}
				if err := cfg.ValidateExecution(engine); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
	cfg := Config{Policy: Policy{PodPreemptionPolicy: "Never"}, Workflow: Workflow{File: "workflow.yaml"}}
	if err := cfg.ValidateExecution(EngineJob); err == nil || !strings.Contains(err.Error(), "requires direct Job or RayJob dispatch") {
		t.Fatalf("expected managed workflow rejection, got %v", err)
	}
}

func TestValidateDirectRejectsNegativeJobGPUCount(t *testing.T) {
	negative := -1
	cfg := Config{Compute: Compute{GPUs: &negative}}
	if err := cfg.ValidateDirect(); err == nil || !strings.Contains(err.Error(), "compute.gpus must be >= 0") {
		t.Fatalf("expected negative compute.gpus rejection, got %v", err)
	}
}

func TestValidateRunName(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		engine  string
		nodes   int
		wantErr bool
	}{
		{name: "omitted", engine: EngineJob},
		{name: "job minimum", value: "a", engine: EngineJob},
		{name: "job DNS label maximum", value: strings.Repeat("a", 63), engine: EngineJob},
		{name: "job dotted DNS subdomain maximum", value: strings.Repeat("a", 31) + "." + strings.Repeat("b", 31), engine: EngineJob},
		{name: "job over maximum", value: strings.Repeat("a", 64), engine: EngineJob, wantErr: true},
		{name: "job double dot", value: "train..v1", engine: EngineJob, wantErr: true},
		{name: "job uppercase", value: "Train-v1", engine: EngineJob, wantErr: true},
		{name: "job leading hyphen", value: "-train-v1", engine: EngineJob, wantErr: true},
		{name: "job trailing hyphen", value: "train-v1-", engine: EngineJob, wantErr: true},
		{name: "multi-node maximum", value: strings.Repeat("a", 54), engine: EngineJob, nodes: 2},
		{name: "multi-node over maximum", value: strings.Repeat("a", 55), engine: EngineJob, nodes: 2, wantErr: true},
		{name: "multi-node dotted", value: "train.v1", engine: EngineJob, nodes: 2, wantErr: true},
		{name: "RayJob maximum", value: strings.Repeat("a", 47), engine: EngineRayJob},
		{name: "RayJob over maximum", value: strings.Repeat("a", 48), engine: EngineRayJob, wantErr: true},
		{name: "RayJob dotted", value: "train.v1", engine: EngineRayJob, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRunName(tt.value, tt.engine, tt.nodes)
			if tt.wantErr && err == nil {
				t.Fatalf("ValidateRunName(%q, %q, %d) succeeded, want error", tt.value, tt.engine, tt.nodes)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("ValidateRunName(%q, %q, %d): %v", tt.value, tt.engine, tt.nodes, err)
			}
		})
	}
}

func TestValidateDirectResourceQuantities(t *testing.T) {
	valid := Config{Compute: Compute{
		CPURequest:     "500m",
		MemoryRequest:  "128Mi",
		CPULimit:       "1.5",
		MemoryLimit:    "1Gi",
		HeadCPURequest: "0",
		HeadMemRequest: "0",
		HeadCPULimit:   "500m",
		HeadMemLimit:   "128Mi",
		WorkerCPUReq:   "1.5",
		WorkerMemReq:   "1Gi",
		WorkerCPULimit: "0",
		WorkerMemLimit: "0",
	}}
	if err := valid.ValidateDirect(); err != nil {
		t.Fatalf("valid Kubernetes quantities rejected: %v", err)
	}

	tests := []struct {
		name  string
		field string
		set   func(*Compute)
	}{
		{name: "cpu request negative", field: "compute.cpu_request", set: func(c *Compute) { c.CPURequest = "-1" }},
		{name: "memory request malformed", field: "compute.memory_request", set: func(c *Compute) { c.MemoryRequest = "banana" }},
		{name: "cpu limit malformed", field: "compute.cpu_limit", set: func(c *Compute) { c.CPULimit = "1 core" }},
		{name: "memory limit negative", field: "compute.memory_limit", set: func(c *Compute) { c.MemoryLimit = "-1Gi" }},
		{name: "head cpu request negative", field: "compute.head_cpu_request", set: func(c *Compute) { c.HeadCPURequest = "-1m" }},
		{name: "head memory request malformed", field: "compute.head_memory_request", set: func(c *Compute) { c.HeadMemRequest = "128Mii" }},
		{name: "head cpu limit negative", field: "compute.head_cpu_limit", set: func(c *Compute) { c.HeadCPULimit = "-0.5" }},
		{name: "head memory limit malformed", field: "compute.head_memory_limit", set: func(c *Compute) { c.HeadMemLimit = "1GBB" }},
		{name: "worker cpu request negative", field: "compute.worker_cpu_request", set: func(c *Compute) { c.WorkerCPUReq = "-2" }},
		{name: "worker memory request malformed", field: "compute.worker_memory_request", set: func(c *Compute) { c.WorkerMemReq = "lots" }},
		{name: "worker cpu limit negative", field: "compute.worker_cpu_limit", set: func(c *Compute) { c.WorkerCPULimit = "-500m" }},
		{name: "worker memory limit malformed", field: "compute.worker_memory_limit", set: func(c *Compute) { c.WorkerMemLimit = "1 Mi" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var compute Compute
			tt.set(&compute)
			err := (Config{Compute: compute}).ValidateDirect()
			if err == nil || !strings.Contains(err.Error(), tt.field) {
				t.Fatalf("ValidateDirect error = %v, want exact field %s", err, tt.field)
			}
		})
	}
}

func TestValidateDirectResilience(t *testing.T) {
	tests := []struct {
		name    string
		value   Resilience
		wantErr string
	}{
		{name: "defaults"},
		{name: "zero retries", value: Resilience{MaxRetries: 0}},
		{name: "positive retries with default reasons", value: Resilience{MaxRetries: 1}},
		{name: "supported reasons", value: Resilience{MaxRetries: 1, RetryOn: []string{"Preempted", "Evicted", "OOMKilled"}}},
		{name: "case insensitive reason", value: Resilience{MaxRetries: 1, RetryOn: []string{"preempted"}}},
		{name: "negative retries", value: Resilience{MaxRetries: -1}, wantErr: "resilience.max_retries must be >= 0"},
		{name: "unsupported reason", value: Resilience{MaxRetries: 1, RetryOn: []string{"NetworkLost"}}, wantErr: `resilience.retry_on contains unsupported reason "NetworkLost"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (Config{Resilience: tt.value}).ValidateDirect()
			if tt.wantErr == "" && err != nil {
				t.Fatalf("ValidateDirect() unexpected error: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("ValidateDirect() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestRunTTLSecondsAfterFinished(t *testing.T) {
	cfg, err := parse([]byte(`name: short-retention
engine: job
entrypoint: train.py
run:
  ttl_seconds_after_finished: 3600
`), "tau.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Run.TTLSecondsAfterFinished == nil || *cfg.Run.TTLSecondsAfterFinished != 3600 {
		t.Fatalf("ttl = %v, want 3600", cfg.Run.TTLSecondsAfterFinished)
	}
	if err := cfg.ValidateExecution("job"); err != nil {
		t.Fatalf("validate Job TTL: %v", err)
	}

	tests := []struct {
		name    string
		value   int64
		wantErr string
	}{
		{name: "minimum", value: 1},
		{name: "maximum", value: MaxTTLSecondsAfterFinished},
		{name: "zero", value: 0, wantErr: "must be > 0"},
		{name: "negative", value: -1, wantErr: "must be > 0"},
		{name: "above Kubernetes maximum", value: MaxTTLSecondsAfterFinished + 1, wantErr: "must be <= 2147483647"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := (Config{Run: Run{TTLSecondsAfterFinished: &tt.value}}).ValidateExecution("job")
			if tt.wantErr == "" && err != nil {
				t.Fatalf("ValidateExecution(%d): %v", tt.value, err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("ValidateExecution(%d) error = %v, want %q", tt.value, err, tt.wantErr)
			}
		})
	}
	if err := (Config{Run: Run{TTLSecondsAfterFinished: cfg.Run.TTLSecondsAfterFinished}}).ValidateExecution(EngineRayJob); err != nil {
		t.Fatalf("validate RayJob TTL: %v", err)
	}
}

func TestRuntimeWorkingDirForDirectJob(t *testing.T) {
	cfg, err := parse([]byte(`name: container-cwd
engine: job
entrypoint: train.py
runtime:
  working_dir: /workspace/slime
`), "tau.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runtime.WorkingDir != "/workspace/slime" {
		t.Fatalf("runtime.working_dir = %q", cfg.Runtime.WorkingDir)
	}
	if err := cfg.ValidateExecution("job"); err != nil {
		t.Fatalf("validate Job working directory: %v", err)
	}

	for _, tt := range []struct {
		name string
		path string
	}{
		{name: "relative", path: "workspace/slime"},
		{name: "unclean", path: "/workspace/../slime"},
		{name: "surrounding whitespace", path: " /workspace/slime"},
		{name: "backslash", path: `/workspace\slime`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := (Config{Runtime: Runtime{WorkingDir: tt.path}}).ValidateDirect()
			if err == nil || !strings.Contains(err.Error(), "clean absolute container path") {
				t.Fatalf("ValidateDirect(%q) error = %v", tt.path, err)
			}
		})
	}

	managed, err := parse([]byte(`schema_version: 1
name: managed-container-cwd
run:
  workload_kind: job
runtime:
  working_dir: /workspace/slime
`), "managed.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if managed.Runtime.WorkingDir != "/workspace/slime" {
		t.Fatalf("managed projection dropped runtime.working_dir: %+v", managed.Runtime)
	}
	if err := managed.ValidateExecution("job"); err == nil || !strings.Contains(err.Error(), "direct Job dispatch") {
		t.Fatalf("managed workflow error = %v", err)
	}

	tests := []struct {
		name   string
		cfg    Config
		engine string
		want   string
	}{
		{
			name:   "rayjob engine",
			cfg:    Config{Runtime: Runtime{WorkingDir: "/workspace/slime"}},
			engine: EngineRayJob,
			want:   "requires engine: job",
		},
		{
			name: "managed workflow",
			cfg: Config{
				Runtime:  Runtime{WorkingDir: "/workspace/slime"},
				Workflow: Workflow{File: "workflow.yaml"},
			},
			engine: "job",
			want:   "direct Job dispatch",
		},
		{
			name: "source conflict",
			cfg: Config{
				Runtime: Runtime{WorkingDir: "/workspace/slime"},
				Run:     Run{Source: &Source{}},
			},
			engine: "job",
			want:   "run.source cannot be used together",
		},
		{
			name: "Ray project shipping conflict",
			cfg: Config{
				Runtime: Runtime{WorkingDir: "/workspace/slime"},
				Run:     Run{WorkingDir: "."},
			},
			engine: "job",
			want:   "run.working_dir cannot be used together",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.ValidateExecution(tt.engine)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ValidateExecution error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestValidateLiteralEnvPayloadsRejectsContentTransport(t *testing.T) {
	tooLarge := strings.Repeat("x", MaxLiteralEnvValueBytes+1)
	if err := ValidateLiteralEnvPayloads(map[string]string{"KG_SOURCE_PATCH_B64": tooLarge}); err == nil || !strings.Contains(err.Error(), "run.source") {
		t.Fatalf("expected oversized value rejection, got %v", err)
	}

	part := strings.Repeat("x", MaxLiteralEnvValueBytes)
	if err := ValidateLiteralEnvPayloads(map[string]string{"PART_A": part, "PART_B": part}); err == nil || !strings.Contains(err.Error(), "payload") {
		t.Fatalf("expected aggregate payload rejection, got %v", err)
	}
}

func TestParseAcceptsDigestPinnedImageAssetForDirectJob(t *testing.T) {
	digest := strings.Repeat("a", 64)
	cfg, err := parse([]byte(`name: asset-staging
engine: job
entrypoint: generate.py
storage:
  image_assets:
    - name: pinned-reference-assets
      image: example.azurecr.io/reference-assets@sha256:`+digest+`
      source_path: /opt/source-assets
      mount_path: /opt/reference
`), "tau.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Storage.ImageAssets) != 1 || cfg.Storage.ImageAssets[0].Name != "pinned-reference-assets" {
		t.Fatalf("image assets = %+v", cfg.Storage.ImageAssets)
	}
	if err := cfg.ValidateExecution("job"); err != nil {
		t.Fatalf("validate job execution: %v", err)
	}
}

func TestParseAcceptsDigestPinnedSourceForDirectJob(t *testing.T) {
	digest := strings.Repeat("d", 64)
	cfg, err := parse([]byte(`name: source-backed
engine: job
entrypoint: experiments/train.py
run:
  source:
    image: example.azurecr.io/research-source@sha256:`+digest+`
    path: /workspace
`), "tau.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Run.Source == nil {
		t.Fatal("run.source was not parsed")
	}
	if cfg.Run.Source.Image != "example.azurecr.io/research-source@sha256:"+digest || cfg.Run.Source.Path != "/workspace" {
		t.Fatalf("source = %+v", cfg.Run.Source)
	}
	if err := cfg.ValidateExecution("job"); err != nil {
		t.Fatalf("validate job execution: %v", err)
	}
}

func TestParseAcceptsSourceDirForDirectJob(t *testing.T) {
	cfg, err := parse([]byte(`name: source-dir-default
engine: job
entrypoint: train.py
run:
  source:
    dir: ./src
    image: example.azurecr.io/rl-src:dev
`), "tau.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Run.Source == nil || cfg.Run.Source.Dir != "./src" || cfg.Run.Source.Image != "example.azurecr.io/rl-src:dev" || cfg.Run.Source.Path != DefaultSourcePath {
		t.Fatalf("source = %+v", cfg.Run.Source)
	}
	if err := cfg.ValidateExecution("job"); err != nil {
		t.Fatalf("validate job execution: %v", err)
	}
	pinned, err := cfg.Run.Source.PinDigest("sha256:" + strings.Repeat("a", 64))
	if err != nil {
		t.Fatalf("PinDigest: %v", err)
	}
	if pinned != "example.azurecr.io/rl-src@sha256:"+strings.Repeat("a", 64) {
		t.Fatalf("pinned = %q", pinned)
	}
	if _, err := cfg.Run.Source.PinDigest("sha256:short"); err == nil {
		t.Fatal("expected invalid digest rejection")
	}

	explicit, err := parse([]byte(`name: source-dir-explicit
engine: job
entrypoint: train.py
run:
  source:
    dir: src
    image: example.azurecr.io/rl-src
    path: /opt/rl
`), "tau.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if explicit.Run.Source.Path != "/opt/rl" {
		t.Fatalf("explicit path = %q, want /opt/rl", explicit.Run.Source.Path)
	}
}

func TestSourceDirFailsClosed(t *testing.T) {
	digest := strings.Repeat("f", 64)
	tests := []struct {
		name string
		src  Source
		want string
	}{
		{
			name: "digest pinned image with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src@sha256:" + digest},
			want: "must not include an @sha256 digest",
		},
		{
			name: "tagged and digested image with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev@sha256:" + digest},
			want: "must not include an @sha256 digest",
		},
		{
			name: "missing image with dir",
			src:  Source{Dir: "./src"},
			want: "valid OCI image reference without an @sha256 digest",
		},
		{
			name: "implicit registry with dir",
			src:  Source{Dir: "./src", Image: "rl-src:dev"},
			want: "valid OCI image reference without an @sha256 digest",
		},
		{
			name: "whitespace only dir",
			src:  Source{Dir: "   ", Image: "example.azurecr.io/rl-src:dev"},
			want: "run.source.dir",
		},
		{
			name: "surrounding whitespace dir",
			src:  Source{Dir: " ./src ", Image: "example.azurecr.io/rl-src:dev"},
			want: "run.source.dir",
		},
		{
			name: "relative source path with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: "workspace"},
			want: "clean absolute path",
		},
		{
			name: "hidden staging path with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: "/tau-source/app"},
			want: "hidden by Tau's staging volume",
		},
		{
			name: "whitespace in source path with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: "/workspace\nRUN id"},
			want: "whitespace",
		},
		{
			name: "space in source path with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: "/opt/my project"},
			want: "whitespace",
		},
		{
			name: "variable expansion in source path with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: "/opt/$PROJECT/src"},
			want: "variable expansion",
		},
		{
			name: "braced variable expansion in source path with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: "/opt/${PROJECT}/src"},
			want: "variable expansion",
		},
		{
			name: "double quote in source path with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: `/opt/"proj"/src`},
			want: "quotes",
		},
		{
			name: "single quote in source path with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: "/opt/'proj'/src"},
			want: "quotes",
		},
		{
			name: "bin system path with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: "/bin"},
			want: "system path /bin",
		},
		{
			name: "bin subdirectory with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: "/bin/app"},
			want: "system path /bin",
		},
		{
			name: "usr subdirectory with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: "/usr/local/src"},
			want: "system path /usr",
		},
		{
			name: "etc subdirectory with dir",
			src:  Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: "/etc/app"},
			want: "system path /etc",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Entrypoint: "train.py", Run: Run{Source: &tt.src}}
			err := cfg.ValidateDirect()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ValidateDirect error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestPrebuiltSourcePreservesLiteralPathWithSpaces(t *testing.T) {
	digest := strings.Repeat("d", 64)
	for _, literalPath := range []string{"/opt/my project", "/opt/$PROJECT/src"} {
		t.Run(literalPath, func(t *testing.T) {
			cfg, err := parse([]byte(fmt.Sprintf(`name: prebuilt-literal-path
engine: job
entrypoint: train.py
run:
  source:
    image: example.azurecr.io/research-source@sha256:%s
    path: %q
`, digest, literalPath)), "tau.yaml")
			if err != nil {
				t.Fatalf("prebuilt source with literal path %q should remain valid: %v", literalPath, err)
			}
			if cfg.Run.Source == nil || cfg.Run.Source.Path != literalPath {
				t.Fatalf("source = %+v, want path %q", cfg.Run.Source, literalPath)
			}
			if err := cfg.ValidateExecution("job"); err != nil {
				t.Fatalf("ValidateExecution(job): %v", err)
			}
		})
	}
}

func TestSourceDirRejectsWorkingDirExcludes(t *testing.T) {
	_, err := parse([]byte(`name: source-dir-excludes
engine: job
entrypoint: train.py
run:
  source:
    dir: ./src
    image: example.azurecr.io/rl-src:dev
  working_dir_excludes:
    - ".venv"
    - "data/**"
`), "tau.yaml")
	if err == nil || !strings.Contains(err.Error(), ".dockerignore") {
		t.Fatalf("parse error = %v, want .dockerignore guidance", err)
	}

	cfg := Config{
		Entrypoint: "train.py",
		Run: Run{
			Source:             &Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: DefaultSourcePath},
			WorkingDirExcludes: []string{"checkpoints"},
		},
	}
	if err := cfg.ValidateExecution("job"); err == nil || !strings.Contains(err.Error(), ".dockerignore") {
		t.Fatalf("ValidateExecution error = %v, want .dockerignore guidance", err)
	}
}

func TestSourceDirRejectsRuntimeImageCollision(t *testing.T) {
	digest := strings.Repeat("a", 64)
	tests := []struct {
		name         string
		sourceImage  string
		runtimeImage string
		wantErr      bool
	}{
		{
			name:         "exact tag match",
			sourceImage:  "example.azurecr.io/rl-app:dev",
			runtimeImage: "example.azurecr.io/rl-app:dev",
			wantErr:      true,
		},
		{
			name:         "implicit latest on source matches explicit latest on runtime",
			sourceImage:  "example.azurecr.io/rl-app",
			runtimeImage: "example.azurecr.io/rl-app:latest",
			wantErr:      true,
		},
		{
			name:         "explicit latest on source matches implicit latest on runtime",
			sourceImage:  "example.azurecr.io/rl-app:latest",
			runtimeImage: "example.azurecr.io/rl-app",
			wantErr:      true,
		},
		{
			name:         "implicit latest on both",
			sourceImage:  "example.azurecr.io/rl-app",
			runtimeImage: "example.azurecr.io/rl-app",
			wantErr:      true,
		},
		{
			name:         "docker hub canonical library match",
			sourceImage:  "docker.io/library/python:latest",
			runtimeImage: "python",
			wantErr:      true,
		},
		{
			name:         "tagged and digested runtime shares mutable tag",
			sourceImage:  "example.azurecr.io/rl-app:dev",
			runtimeImage: "example.azurecr.io/rl-app:dev@sha256:" + digest,
			wantErr:      true,
		},
		{
			name:         "explicit 443 on source matches omitted port on runtime",
			sourceImage:  "example.azurecr.io:443/rl-app:dev",
			runtimeImage: "example.azurecr.io/rl-app:dev",
			wantErr:      true,
		},
		{
			name:         "omitted port on source matches explicit 443 on runtime",
			sourceImage:  "example.azurecr.io/rl-app:dev",
			runtimeImage: "example.azurecr.io:443/rl-app:dev",
			wantErr:      true,
		},
		{
			name:         "explicit 443 implicit latest matches omitted port explicit latest",
			sourceImage:  "example.azurecr.io:443/rl-app",
			runtimeImage: "example.azurecr.io/rl-app:latest",
			wantErr:      true,
		},
		{
			name:         "ipv6 explicit 443 matches omitted port",
			sourceImage:  "[2001:db8::1]:443/rl-app:dev",
			runtimeImage: "[2001:db8::1]/rl-app:dev",
			wantErr:      true,
		},
		{
			name:         "ipv6 explicit 443 matches expanded ipv6 omitted port",
			sourceImage:  "[2001:db8::1]:443/rl-app:dev",
			runtimeImage: "[2001:db8:0:0:0:0:0:1]/rl-app:dev",
			wantErr:      true,
		},
		{
			name:         "ipv6 expanded matches compressed on same non-default port",
			sourceImage:  "[2001:db8:0:0:0:0:0:1]:5000/rl-app:dev",
			runtimeImage: "[2001:db8::1]:5000/rl-app:dev",
			wantErr:      true,
		},
		{
			name:         "ipv6 non-default port stays distinct from expanded ipv6 omitted port",
			sourceImage:  "[2001:db8::1]:5000/rl-app:dev",
			runtimeImage: "[2001:db8:0:0:0:0:0:1]/rl-app:dev",
			wantErr:      false,
		},
		{
			name:         "ipv6 distinct addresses stay distinct",
			sourceImage:  "[2001:db8::1]/rl-app:dev",
			runtimeImage: "[2001:db8::2]/rl-app:dev",
			wantErr:      false,
		},
		{
			name:         "ipv4-mapped ipv6 explicit 443 matches ipv4 omitted port",
			sourceImage:  "[::ffff:c000:0201]:443/rl-app:dev",
			runtimeImage: "192.0.2.1/rl-app:dev",
			wantErr:      true,
		},
		{
			name:         "ipv4-mapped ipv6 expanded form matches ipv4 explicit 443",
			sourceImage:  "[0:0:0:0:0:ffff:c000:0201]/rl-app:dev",
			runtimeImage: "192.0.2.1:443/rl-app:dev",
			wantErr:      true,
		},
		{
			name:         "non-default port stays distinct from omitted port",
			sourceImage:  "example.azurecr.io:5000/rl-app:dev",
			runtimeImage: "example.azurecr.io/rl-app:dev",
			wantErr:      false,
		},
		{
			name:         "non-default port stays distinct from explicit 443",
			sourceImage:  "example.azurecr.io:5000/rl-app:dev",
			runtimeImage: "example.azurecr.io:443/rl-app:dev",
			wantErr:      false,
		},
		{
			name:         "explicit 443 with distinct repository allowed",
			sourceImage:  "example.azurecr.io:443/rl-src:dev",
			runtimeImage: "example.azurecr.io/rl-app:dev",
			wantErr:      false,
		},
		{
			name:         "explicit 443 with distinct tag allowed",
			sourceImage:  "example.azurecr.io:443/rl-app:source",
			runtimeImage: "example.azurecr.io/rl-app:dev",
			wantErr:      false,
		},
		{
			name:         "distinct tags in same repository allowed",
			sourceImage:  "example.azurecr.io/rl-app:source",
			runtimeImage: "example.azurecr.io/rl-app:train",
			wantErr:      false,
		},
		{
			name:         "digest-only runtime image in same repository allowed",
			sourceImage:  "example.azurecr.io/rl-app:source",
			runtimeImage: "example.azurecr.io/rl-app@sha256:" + digest,
			wantErr:      false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Entrypoint: "train.py",
				Runtime:    Runtime{Image: tt.runtimeImage},
				Run: Run{
					Source: &Source{Dir: "./src", Image: tt.sourceImage, Path: DefaultSourcePath},
				},
			}
			err := cfg.ValidateDirect()
			if tt.wantErr && (err == nil || !strings.Contains(err.Error(), "same image tag")) {
				t.Fatalf("ValidateDirect error = %v, want image tag collision error", err)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("ValidateDirect unexpected error: %v", err)
			}
		})
	}
}

func TestSourceDirRejectsMetricsCollectorImageCollision(t *testing.T) {
	digest := strings.Repeat("b", 64)
	tests := []struct {
		name           string
		enabled        bool
		sourceImage    string
		collectorImage string
		wantErr        bool
	}{
		{
			name:           "exact tag match when enabled",
			enabled:        true,
			sourceImage:    "example.azurecr.io/collector:v1",
			collectorImage: "example.azurecr.io/collector:v1",
			wantErr:        true,
		},
		{
			name:           "implicit latest matches explicit latest when enabled",
			enabled:        true,
			sourceImage:    "example.azurecr.io/collector",
			collectorImage: "example.azurecr.io/collector:latest",
			wantErr:        true,
		},
		{
			name:           "explicit 443 on source matches omitted port on collector",
			enabled:        true,
			sourceImage:    "example.azurecr.io:443/collector:v1",
			collectorImage: "example.azurecr.io/collector:v1",
			wantErr:        true,
		},
		{
			name:           "omitted port on source matches explicit 443 on collector",
			enabled:        true,
			sourceImage:    "example.azurecr.io/collector:v1",
			collectorImage: "example.azurecr.io:443/collector:v1",
			wantErr:        true,
		},
		{
			name:           "ipv6 explicit 443 on source matches expanded ipv6 on collector",
			enabled:        true,
			sourceImage:    "[2001:db8::1]:443/collector:v1",
			collectorImage: "[2001:db8:0:0:0:0:0:1]/collector:v1",
			wantErr:        true,
		},
		{
			name:           "non-default port on source stays distinct from collector",
			enabled:        true,
			sourceImage:    "example.azurecr.io:5000/collector:v1",
			collectorImage: "example.azurecr.io/collector:v1",
			wantErr:        false,
		},
		{
			name:           "same tag allowed when metrics offload disabled",
			enabled:        false,
			sourceImage:    "example.azurecr.io/collector:v1",
			collectorImage: "example.azurecr.io/collector:v1",
			wantErr:        false,
		},
		{
			name:           "distinct tag allowed",
			enabled:        true,
			sourceImage:    "example.azurecr.io/collector:source",
			collectorImage: "example.azurecr.io/collector:v1",
			wantErr:        false,
		},
		{
			name:           "digest-only collector image allowed",
			enabled:        true,
			sourceImage:    "example.azurecr.io/collector:source",
			collectorImage: "example.azurecr.io/collector@sha256:" + digest,
			wantErr:        false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Entrypoint: "train.py",
				Experiment: Experiment{Project: "pretraining", Name: "rl-exp"},
				Runtime:    Runtime{Image: "example.azurecr.io/trainer:v1"},
				Metrics: Metrics{
					History: []string{"metrics.jsonl"},
					Offload: MetricsOffload{
						Enabled: tt.enabled,
						Image:   tt.collectorImage,
					},
				},
				Run: Run{
					Source: &Source{Dir: "./src", Image: tt.sourceImage, Path: DefaultSourcePath},
				},
			}
			err := cfg.ValidateDirect()
			if tt.wantErr && (err == nil || !strings.Contains(err.Error(), "metrics collector image")) {
				t.Fatalf("ValidateDirect error = %v, want metrics collector image collision error", err)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("ValidateDirect unexpected error: %v", err)
			}
		})
	}
}

func TestSourceFailsClosed(t *testing.T) {
	digest := strings.Repeat("e", 64)
	validSource := &Source{
		Image: "example.azurecr.io/research-source@sha256:" + digest,
		Path:  "/workspace",
	}
	tests := []struct {
		name   string
		cfg    Config
		engine string
		want   string
	}{
		{
			name: "mutable image",
			cfg: Config{Run: Run{Source: &Source{
				Image: "example.azurecr.io/research-source:latest",
				Path:  "/workspace",
			}}},
			want: "pinned",
		},
		{
			name:   "rayjob engine",
			cfg:    Config{Entrypoint: "train.py", Run: Run{Source: validSource}},
			engine: EngineRayJob,
			want:   "requires engine: job",
		},
		{
			name:   "working dir conflict",
			cfg:    Config{Entrypoint: "train.py", Run: Run{Source: validSource, WorkingDir: "."}},
			engine: "job",
			want:   "cannot be used together",
		},
		{
			name:   "absolute entrypoint",
			cfg:    Config{Entrypoint: "/workspace/train.py", Run: Run{Source: validSource}},
			engine: "job",
			want:   "clean relative path",
		},
		{
			name:   "parent entrypoint",
			cfg:    Config{Entrypoint: "../train.py", Run: Run{Source: validSource}},
			engine: "job",
			want:   "clean relative path",
		},
		{
			name:   "parent directory entrypoint",
			cfg:    Config{Entrypoint: "..", Run: Run{Source: validSource}},
			engine: "job",
			want:   "clean relative path",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.cfg.ValidateDirect(); err != nil {
				if !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("ValidateDirect error = %v, want %q", err, tt.want)
				}
				return
			}
			err := tt.cfg.ValidateExecution(tt.engine)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ValidateExecution error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestImageAssetsAcceptIPv6Registry(t *testing.T) {
	cfg := Config{Storage: Storage{ImageAssets: []ImageAsset{{
		Name:       "reference",
		Image:      "[2001:db8::1]:5000/reference-assets@sha256:" + strings.Repeat("a", 64),
		SourcePath: "/opt/source-assets",
		MountPath:  "/opt/reference",
	}}}}
	if err := cfg.ValidateDirect(); err != nil {
		t.Fatalf("validate IPv6 registry image: %v", err)
	}
}

func TestImageAssetsFailClosed(t *testing.T) {
	digest := strings.Repeat("b", 64)
	tests := []struct {
		name string
		cfg  Config
		want string
	}{
		{
			name: "mutable image",
			cfg: Config{Storage: Storage{ImageAssets: []ImageAsset{{
				Name: "reference", Image: "example.azurecr.io/reference-assets:latest",
				SourcePath: "/opt/reference", MountPath: "/opt/reference",
			}}}},
			want: "pinned",
		},
		{
			name: "missing image name",
			cfg: Config{Storage: Storage{ImageAssets: []ImageAsset{{
				Name: "reference", Image: "@sha256:" + digest,
				SourcePath: "/opt/reference", MountPath: "/opt/reference",
			}}}},
			want: "complete lowercase OCI image reference",
		},
		{
			name: "implicit default registry",
			cfg: Config{Storage: Storage{ImageAssets: []ImageAsset{{
				Name: "reference", Image: "reference-assets@sha256:" + digest,
				SourcePath: "/opt/reference", MountPath: "/opt/reference",
			}}}},
			want: "complete lowercase OCI image reference",
		},
		{
			name: "invalid image name",
			cfg: Config{Storage: Storage{ImageAssets: []ImageAsset{{
				Name: "reference", Image: "https://example.azurecr.io/reference-assets@sha256:" + digest,
				SourcePath: "/opt/reference", MountPath: "/opt/reference",
			}}}},
			want: "complete lowercase OCI image reference",
		},
		{
			name: "reserved mount",
			cfg: Config{Storage: Storage{ImageAssets: []ImageAsset{{
				Name: "reference", Image: "example.azurecr.io/reference-assets@sha256:" + digest,
				SourcePath: "/opt/reference", MountPath: "/data/reference",
			}}}},
			want: "Tau-reserved",
		},
		{
			name: "parent of reserved mount",
			cfg: Config{Storage: Storage{ImageAssets: []ImageAsset{{
				Name: "reference", Image: "example.azurecr.io/reference-assets@sha256:" + digest,
				SourcePath: "/opt/reference", MountPath: "/var",
			}}}},
			want: "Tau-reserved",
		},
		{
			name: "launcher tmp mount",
			cfg: Config{Storage: Storage{ImageAssets: []ImageAsset{{
				Name: "reference", Image: "example.azurecr.io/reference-assets@sha256:" + digest,
				SourcePath: "/opt/reference", MountPath: "/tmp",
			}}}},
			want: "Tau-reserved",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.cfg.ValidateDirect(); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want %q", err, tt.want)
			}
		})
	}

	cfg := Config{Storage: Storage{ImageAssets: []ImageAsset{{
		Name: "reference", Image: "example.azurecr.io/reference-assets@sha256:" + digest,
		SourcePath: "/opt/reference", MountPath: "/opt/reference",
	}}}}
	if err := cfg.ValidateExecution(EngineRayJob); err == nil || !strings.Contains(err.Error(), "engine: job") {
		t.Fatalf("rayjob error = %v", err)
	}
	cfg.Engine = "job"
	cfg.Workflow.File = "workflow.yaml"
	if err := cfg.ValidateExecution("job"); err == nil || !strings.Contains(err.Error(), "workflow.file") {
		t.Fatalf("workflow error = %v", err)
	}

	managed, err := parse([]byte(`schema_version: 1
name: managed
run:
  workload_kind: job
storage:
  image_assets:
    - name: reference
      image: example.azurecr.io/reference-assets@sha256:`+digest+`
      source_path: /opt/reference
      mount_path: /opt/reference
`), "managed.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := managed.ValidateExecution("job"); err == nil || !strings.Contains(err.Error(), "direct Job dispatch") {
		t.Fatalf("managed workflow error = %v", err)
	}

	hidden := Config{Storage: Storage{ImageAssets: []ImageAsset{{
		Name: "reference", Image: "example.azurecr.io/reference-assets@sha256:" + digest,
		SourcePath: "/tau-asset/reference", MountPath: "/opt/reference",
	}}}}
	if err := hidden.ValidateDirect(); err == nil || !strings.Contains(err.Error(), "hidden") {
		t.Fatalf("hidden source error = %v", err)
	}
}

func TestValidateDirectAcceptsRDMA(t *testing.T) {
	cfg := Config{Runtime: Runtime{RDMA: RDMA{Enabled: true}}}
	if err := cfg.ValidateDirect(); err != nil {
		t.Fatalf("ValidateDirect() unexpected error: %v", err)
	}
}

func TestValidateExecutionAcceptsRDMAForJobAndRayJob(t *testing.T) {
	cfg := Config{Runtime: Runtime{RDMA: RDMA{Enabled: true}}}
	if err := cfg.ValidateExecution(EngineRayJob); err != nil {
		t.Fatalf("ValidateExecution(rayjob) unexpected error: %v", err)
	}
	if err := cfg.ValidateExecution(EngineJob); err != nil {
		t.Fatalf("ValidateExecution(job) unexpected error: %v", err)
	}

	managed := Config{
		SchemaVersion: 1,
		Run:           Run{WorkloadKind: EngineRayJob},
		Runtime:       Runtime{RDMA: RDMA{Enabled: true}},
	}
	if err := managed.ValidateExecution(""); err != nil {
		t.Fatalf("ValidateExecution(managed rayjob) unexpected error: %v", err)
	}

	wrapper := Config{
		Workflow: Workflow{File: "managed.yaml"},
		Runtime:  Runtime{RDMA: RDMA{Enabled: true}},
	}
	if err := wrapper.ValidateExecution(""); err == nil || !strings.Contains(err.Error(), "configure runtime.rdma in the referenced managed manifest") {
		t.Fatalf("ValidateExecution(workflow wrapper) error = %v, want runtime.rdma placement guidance", err)
	}
}

func TestParseKeepsManagedManifestPassThrough(t *testing.T) {
	cfg, err := parse([]byte(`schema_version: 1
name: managed
run:
  entrypoint: train.py
  workload_kind: rayjob
compute:
  gpus: 1
  workers: 2
runtime:
  image: example.com/tau:exported
  env:
    - name: MODE
      value: train
  pip:
    - torch==2.4.0
storage:
  data_pvc: durable-data
  mounts:
    - name: cache
      pvc: model-cache
      mountPath: /models
policy:
  namespace: research
workflow:
  upstream_checkpoint: /data/checkpoint
research:
  experiment: demo
`), "manifest.yaml")
	if err != nil {
		t.Fatalf("managed manifest should keep permissive parse: %v", err)
	}
	if !cfg.LooksLikeManagedWorkflow() {
		t.Fatal("expected managed workflow detection")
	}
	if cfg.Run.WorkloadKind != "rayjob" || cfg.Runtime.Image != "example.com/tau:exported" {
		t.Fatalf("managed projection lost execution fields: %+v", cfg)
	}
	if cfg.Compute.Workers == nil || *cfg.Compute.Workers != 2 {
		t.Fatalf("managed projection workers = %v, want 2", cfg.Compute.Workers)
	}
	if cfg.Policy.Namespace != "research" || cfg.Storage.DataPVC != "durable-data" {
		t.Fatalf("managed projection lost policy/storage fields: %+v", cfg)
	}
	if cfg.Workflow.UpstreamCheckpoint != "/data/checkpoint" {
		t.Fatalf("managed projection upstream = %q", cfg.Workflow.UpstreamCheckpoint)
	}
}

func TestParseAcceptsEnvSecretRefs(t *testing.T) {
	cfg, err := parse([]byte(`name: secret-config
engine: rayjob
entrypoint: train.py
runtime:
  env_secret:
    HF_TOKEN: hf-token:token
`), "tau.yaml")
	if err != nil {
		t.Fatalf("parse should accept runtime.env_secret: %v", err)
	}
	vars, err := cfg.Runtime.EnvSecretVars()
	if err != nil {
		t.Fatalf("EnvSecretVars: %v", err)
	}
	if len(vars) != 1 {
		t.Fatalf("env secret vars = %+v", vars)
	}
	ref := vars[0].ValueFrom.SecretKeyRef
	if vars[0].Name != "HF_TOKEN" || ref.Name != "hf-token" || ref.Key != "token" {
		t.Fatalf("unexpected env secret var: %+v", vars[0])
	}
}

func TestParseRejectsInvalidEnvSecretRefs(t *testing.T) {
	_, err := parse([]byte(`name: secret-config
engine: rayjob
entrypoint: train.py
runtime:
  env:
    HF_TOKEN: literal
  env_secret:
    HF_TOKEN: hf-token
`), "tau.yaml")
	if err == nil || !strings.Contains(err.Error(), "runtime.env_secret.HF_TOKEN conflicts with runtime.env.HF_TOKEN") {
		t.Fatalf("expected env_secret conflict error, got %v", err)
	}
}

func TestParseAcceptsDirectJobMetricsOffload(t *testing.T) {
	cfg, err := parse([]byte(`name: tracked-job
engine: job
entrypoint: train.sh
metrics:
  history:
    - metrics-history-attempt-*/*.jsonl
    - /data/shared/eval-*.jsonl
  offload:
    enabled: true
    image: mcr.microsoft.com/aks/ai-runtime/taugrid-metrics-collector:0.1.0
    out: /var/run/tau/metrics-offload
    adx_cluster_uri: https://example.kusto.windows.net
    adx_database: TauGrid
    adx_client_id: 00000000-0000-0000-0000-000000000001
experiment:
  project: pretraining.v1
  name: modernbert-fineweb
  group: modernbert_fine-web
`), "tau.yaml")
	if err != nil {
		t.Fatalf("parse should accept direct Job metrics offload: %v", err)
	}

	if !cfg.Metrics.Offload.Enabled ||
		cfg.Metrics.Offload.Runtime != "" ||
		cfg.Metrics.Offload.Image != "mcr.microsoft.com/aks/ai-runtime/taugrid-metrics-collector:0.1.0" ||
		cfg.Metrics.Offload.Out != "/var/run/tau/metrics-offload" ||
		len(cfg.Metrics.History) != 2 {
		t.Fatalf("unexpected metrics config: %+v", cfg.Metrics)
	}
}

func TestMetricsOffloadRuntimeDefaultsAndValidates(t *testing.T) {
	if got, err := ResolveMetricsOffloadRuntime(""); err != nil || got != MetricsOffloadRuntimeCollectorV1 {
		t.Fatalf("default runtime = %q, %v; want %q", got, err, MetricsOffloadRuntimeCollectorV1)
	}
	if got, err := ResolveMetricsOffloadRuntime(MetricsOffloadRuntimeCollectorV1); err != nil || got != MetricsOffloadRuntimeCollectorV1 {
		t.Fatalf("collector runtime = %q, %v", got, err)
	}
	if _, err := parse([]byte(`metrics:
  offload:
    runtime: future-v2
`), "tau.yaml"); err == nil || !strings.Contains(err.Error(), "metrics.offload.runtime") {
		t.Fatalf("unknown runtime error = %v", err)
	}
}

func TestParseAcceptsTypedADXRequiredDelivery(t *testing.T) {
	cfg, err := parse([]byte(`name: tracked-job
engine: job
entrypoint: train.sh
metrics:
  history: [metrics.jsonl]
  offload:
    enabled: true
    runtime: collector-v1
    image: mcr.microsoft.com/aks/ai-runtime/taugrid-metrics-collector:0.1.0
    delivery_mode: adx-required
    adx_cluster_uri: https://example.kusto.windows.net
    adx_database: TauGrid
    adx_table: TauExpMetricEventsV1
    adx_mapping: TauExpMetricEventsV1Json
    adx_client_id: 00000000-0000-0000-0000-000000000001
    adx_max_attempts: 4
    adx_retry_backoff: 2s
    adx_final_status_timeout: 5m
experiment:
  project: pretraining
  name: modernbert
`), "tau.yaml")
	if err != nil {
		t.Fatalf("parse typed ADX delivery: %v", err)
	}
	if got := cfg.Metrics.Offload; got.DeliveryMode != MetricsOffloadDeliveryADXRequired ||
		got.ADXDatabase != "TauGrid" || got.ADXMaxAttempts != 4 {
		t.Fatalf("unexpected typed ADX config: %+v", got)
	}
}

func TestTypedADXRequiredDeliveryRejectsLegacyRuntime(t *testing.T) {
	for name, body := range map[string]string{
		"portal runtime": `enabled: true
    runtime: portal-v1
    delivery_mode: adx-required
    adx_cluster_uri: https://example.kusto.windows.net
    adx_database: TauGrid
    adx_client_id: id`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parse([]byte("metrics:\n  history: [metrics.jsonl]\n  offload:\n    "+body+"\nexperiment:\n  project: project\n  name: experiment\n"), "tau.yaml")
			if err == nil {
				t.Fatalf("parse unexpectedly accepted invalid typed ADX config")
			}
		})
	}
}

func TestTypedADXRequiredDeliveryBoundsAttempts(t *testing.T) {
	_, err := parse([]byte(`metrics:
  history: [metrics.jsonl]
  offload:
    enabled: true
    runtime: collector-v1
    delivery_mode: adx-required
    adx_cluster_uri: https://example.kusto.windows.net
    adx_database: Metrics
    adx_client_id: id
    adx_max_attempts: 11
experiment:
  project: project
  name: experiment
`), "tau.yaml")
	if err == nil || !strings.Contains(err.Error(), "adx_max_attempts") {
		t.Fatalf("unbounded attempts error = %v", err)
	}
}

func TestMetricsOffloadTerminalDrainTimeoutCoversDelayedSuccessAndExhaustion(t *testing.T) {
	got, err := MetricsOffloadTerminalDrainTimeout(4, 2*time.Second, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	want := 20*time.Minute + 44*time.Second
	if got != want {
		t.Fatalf("terminal drain timeout = %s, want %s", got, want)
	}
	if got <= 2*time.Minute {
		t.Fatalf("terminal drain timeout = %s, must cover delayed ADX success beyond 120s", got)
	}

	got, err = MetricsOffloadTerminalDrainTimeout(
		MetricsOffloadMaxADXAttempts,
		0,
		0,
	)
	if err != nil {
		t.Fatal(err)
	}
	want = 109*time.Minute + time.Second
	if got != want {
		t.Fatalf("exhausted default delivery timeout = %s, want %s", got, want)
	}
}

func TestMetricsOffloadTerminalDrainTimeoutRejectsUnboundedDelivery(t *testing.T) {
	_, err := MetricsOffloadTerminalDrainTimeout(
		MetricsOffloadMaxADXAttempts,
		time.Minute,
		12*time.Minute,
	)
	if err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
		t.Fatalf("terminal drain timeout error = %v, want maximum bound", err)
	}

	_, err = parse([]byte(`metrics:
  history: [metrics.jsonl]
  offload:
    enabled: true
    runtime: collector-v1
    delivery_mode: adx-required
    adx_cluster_uri: https://example.kusto.windows.net
    adx_database: Metrics
    adx_client_id: id
    adx_max_attempts: 10
    adx_final_status_timeout: 12m
experiment:
  project: project
  name: experiment
`), "tau.yaml")
	if err == nil || !strings.Contains(err.Error(), "exceeds maximum") {
		t.Fatalf("unbounded config error = %v, want maximum bound", err)
	}
}

func TestParseAcceptsRayMetricsAndStagedOutput(t *testing.T) {
	cfg, err := parse([]byte(`name: tracked-ray
engine: rayjob
entrypoint: train.py
storage:
  data_pvc: research-workspace
  output: /data/research-workspace/runs/tracked-ray
  publish: staged
metrics:
  history: [metrics-history-attempt-*/*.jsonl]
  offload:
    enabled: true
    adx_cluster_uri: https://example.kusto.windows.net
    adx_database: TauGrid
    adx_client_id: 00000000-0000-0000-0000-000000000001
experiment:
  project: pretraining
  name: modernbert-ray
`), "tau.yaml")
	if err != nil {
		t.Fatalf("parse should accept Ray metrics and staged output: %v", err)
	}
	if cfg.Storage.Publish != "staged" || !cfg.Metrics.Offload.Enabled {
		t.Fatalf("unexpected RayJob config: storage=%+v metrics=%+v", cfg.Storage, cfg.Metrics)
	}
}

func TestParseRejectsNonCanonicalPublicationMode(t *testing.T) {
	_, err := parse([]byte(`name: tracked-ray
engine: rayjob
entrypoint: train.py
storage:
  data_pvc: research-workspace
  output: /data/research-workspace/runs/tracked-ray
  publish: STAGED
`), "tau.yaml")
	if err == nil || !strings.Contains(err.Error(), "storage.publish") {
		t.Fatalf("non-canonical publication mode error = %v", err)
	}
}

func TestParseAcceptsLegacyHumanReadableExperimentTitle(t *testing.T) {
	cfg, err := parse([]byte(`name: tracked-job
engine: job
entrypoint: train.sh
metrics:
  history: [metrics-history-attempt-*/*.jsonl]
  offload:
    enabled: true
    adx_cluster_uri: https://example.kusto.windows.net
    adx_database: TauGrid
    adx_client_id: 00000000-0000-0000-0000-000000000001
experiment:
  project: modernbert
  title: "ModernBERT FineWeb: Round 1"
`), "tau.yaml")
	if err != nil {
		t.Fatalf("Parse should retain the pre-v0.1 title compatibility alias: %v", err)
	}
	if got := ExperimentRunMetadata(cfg.Experiment).ExperimentID; got != "modernbert-fineweb-round-1" {
		t.Fatalf("legacy title experiment ID = %q", got)
	}
}

func TestParsePreservesNonOffloadExperimentMetadata(t *testing.T) {
	_, err := parse([]byte(`name: untracked-job
engine: job
entrypoint: train.sh
experiment:
  project: ModernBERT
  title: FineWeb
  group: "Bounded Runs"
`), "tau.yaml")
	if err != nil {
		t.Fatalf("parse should not tighten experiment metadata without metrics offload: %v", err)
	}
}

func TestParseRejectsUnsafeDirectJobMetricsOffload(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "missing history",
			yaml: `metrics:
  offload:
    enabled: true
experiment:
  project: pretraining
  title: tracked
`,
			want: "metrics.history requires at least one",
		},
		{
			name: "missing project",
			yaml: `metrics:
  history: [metrics.jsonl]
  offload:
    enabled: true
experiment:
  title: tracked
`,
			want: "experiment.project is required",
		},
		{
			name: "missing experiment identity",
			yaml: `metrics:
  history: [metrics.jsonl]
  offload:
    enabled: true
experiment:
  project: pretraining
`,
			want: "experiment.name is required",
		},
		{
			name: "invalid project ID",
			yaml: `metrics:
  history: [metrics.jsonl]
  offload:
    enabled: true
experiment:
  project: ModernBERT
  name: tracked
`,
			want: `experiment.project: project "ModernBERT" is invalid`,
		},
		{
			name: "invalid group ID",
			yaml: `metrics:
  history: [metrics.jsonl]
  offload:
    enabled: true
experiment:
  project: modernbert
  name: tracked
  group: bounded/run
`,
			want: `experiment.group: group "bounded/run" is invalid`,
		},
		{
			name: "absolute path outside data",
			yaml: `metrics:
  history: [/tmp/metrics.jsonl]
`,
			want: "absolute paths must be under /data",
		},
		{
			name: "relative path escapes output",
			yaml: `metrics:
  history: [../metrics.jsonl]
`,
			want: "must not escape storage.output",
		},
		{
			name: "unsupported policy",
			yaml: `metrics:
  history: [metrics.jsonl]
  offload:
    enabled: true
    endpoint: https://example.invalid
`,
			want: "field endpoint not found",
		},
		{
			name: "mutable offload image",
			yaml: `metrics:
  offload:
    image: example.com/taugrid-portal:latest
`,
			want: "must not use the unpinned :latest tag",
		},
		{
			name: "relative offload out",
			yaml: `metrics:
  offload:
    out: metrics-offload
`,
			want: "must be a clean absolute container path",
		},
		{
			name: "offload out outside shared mounts",
			yaml: `metrics:
  offload:
    out: /tmp/metrics-offload
`,
			want: "must be under /data or /var/run/tau",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parse([]byte(tt.yaml), "tau.yaml")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected %q, got %v", tt.want, err)
			}
		})
	}
}

func TestFieldCatalogCoversConfigFields(t *testing.T) {
	for _, path := range configFieldPaths() {
		info, ok := fieldCatalog[path]
		if !ok {
			t.Fatalf("missing field metadata for %s", path)
		}
		if strings.TrimSpace(info.Description) == "" {
			t.Fatalf("missing field description for %s", path)
		}
	}
}

func TestConfigFieldPathsIncludeStructSliceChildren(t *testing.T) {
	paths := map[string]bool{}
	for _, path := range configFieldPaths() {
		paths[path] = true
	}
	for _, want := range []string{
		"run.source.dir",
		"run.source.image",
		"run.source.path",
		"storage.image_assets.name",
		"storage.image_assets.image",
		"storage.image_assets.source_path",
		"storage.image_assets.mount_path",
	} {
		if !paths[want] {
			t.Fatalf("config field paths missing %s", want)
		}
	}
}

func TestJSONSchemaCoversCoreFields(t *testing.T) {
	raw, err := JSONSchema()
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	if schema["additionalProperties"] != false {
		t.Fatalf("root schema should reject unknown fields: %v", schema["additionalProperties"])
	}
	props := schema["properties"].(map[string]any)
	for _, section := range []string{"runtime", "compute", "policy", "storage", "profiler", "experiment"} {
		if _, ok := props[section]; !ok {
			t.Fatalf("schema missing core section %s", section)
		}
	}
	runtime := props["runtime"].(map[string]any)
	runtimeProps := runtime["properties"].(map[string]any)
	envSecret := runtimeProps["env_secret"].(map[string]any)
	if envSecret["x-tau-status"] != string(statusSupported) {
		t.Fatalf("runtime.env_secret status = %v, want supported", envSecret["x-tau-status"])
	}
	workingDir := runtimeProps["working_dir"].(map[string]any)
	if workingDir["x-tau-status"] != string(statusDirectOnly) {
		t.Fatalf("runtime.working_dir status = %v, want direct-only", workingDir["x-tau-status"])
	}
	if !strings.Contains(workingDir["description"].(string), "container.workingDir") {
		t.Fatalf("runtime.working_dir description does not name the Kubernetes field: %v", workingDir["description"])
	}
	for path, name := range map[string]map[string]any{
		"name":     props["name"].(map[string]any),
		"run.name": props["run"].(map[string]any)["properties"].(map[string]any)["name"].(map[string]any),
	} {
		if _, ok := name["maxLength"]; ok {
			t.Fatalf("%s must not publish an unconditional maxLength: %v", path, name)
		}
		if _, ok := name["pattern"]; ok {
			t.Fatalf("%s must not publish an unconditional pattern: %v", path, name)
		}
		if !strings.Contains(name["description"].(string), "execution target") {
			t.Fatalf("%s description does not explain target-dependent validation: %v", path, name)
		}
	}
}

func TestJSONSchemaDurationRendersAsString(t *testing.T) {
	raw, err := JSONSchema()
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	props := schema["properties"].(map[string]any)
	resilience := props["resilience"].(map[string]any)
	rProps := resilience["properties"].(map[string]any)
	bi := rProps["backoff_initial"].(map[string]any)
	if bi["type"] != "string" {
		t.Fatalf("backoff_initial schema type = %v, want 'string'", bi["type"])
	}
	bm := rProps["backoff_max"].(map[string]any)
	if bm["type"] != "string" {
		t.Fatalf("backoff_max schema type = %v, want 'string'", bm["type"])
	}
}

func TestJSONSchemaListsCanonicalGPUClasses(t *testing.T) {
	raw, err := JSONSchema()
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	props := schema["properties"].(map[string]any)
	policy := props["policy"].(map[string]any)["properties"].(map[string]any)
	gpuClass := policy["gpu_class"].(map[string]any)
	got := gpuClass["enum"].([]any)
	want := topology.SupportedGPUClasses()
	if len(got) != len(want) {
		t.Fatalf("gpu_class values = %#v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("gpu_class[%d] = %v, want %q", i, got[i], want[i])
		}
	}
}

func TestParseResilienceConfig(t *testing.T) {
	cfg, err := parse([]byte(`name: retry-test
engine: job
entrypoint: train.sh
resilience:
  max_retries: 3
  retry_on: [Preempted, Evicted]
  checkpoint_path: /data/ckpt
  backoff_initial: 30s
  backoff_max: 5m
`), "tau.yaml")
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if cfg.Resilience.MaxRetries != 3 {
		t.Errorf("MaxRetries = %d, want 3", cfg.Resilience.MaxRetries)
	}
	if len(cfg.Resilience.RetryOn) != 2 || cfg.Resilience.RetryOn[0] != "Preempted" {
		t.Errorf("RetryOn = %v, want [Preempted Evicted]", cfg.Resilience.RetryOn)
	}
	if cfg.Resilience.CheckpointPath != "/data/ckpt" {
		t.Errorf("CheckpointPath = %q, want /data/ckpt", cfg.Resilience.CheckpointPath)
	}
	if cfg.Resilience.BackoffInitial.Duration != 30*time.Second {
		t.Errorf("BackoffInitial = %v, want 30s", cfg.Resilience.BackoffInitial.Duration)
	}
	if cfg.Resilience.BackoffMax.Duration != 5*time.Minute {
		t.Errorf("BackoffMax = %v, want 5m", cfg.Resilience.BackoffMax.Duration)
	}
}

func TestReferenceMarkdownCallsOutScopeAndUnsupportedFields(t *testing.T) {
	got := ReferenceMarkdown()
	for _, want := range []string{
		"direct `tau run --config` files",
		"`run.image` | supported",
		"`runtime.env_secret` | supported",
		"`metrics.offload` | supported",
		"`metrics.offload.enabled` | supported",
		"`metrics.offload.image` | supported",
		"`metrics.offload.out` | supported",
		"`experiment.project` | supported",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("reference missing %q:\n%s", want, got)
		}
	}
}

var pathScopedStatuses = map[string]FieldStatus{
	"runtime.env_kv":             statusWorkflowOnly,
	"runtime.working_dir":        statusDirectOnly,
	"runtime.shm_size":           statusDirectOnly,
	"storage.publish":            statusDirectOnly,
	"storage.hot_size":           statusDirectOnly,
	"policy.clear_node_selector": statusDirectOnly,
}

func TestReferenceMarkdownShowsPathScopedStatus(t *testing.T) {
	got := ReferenceMarkdown()
	for path, want := range pathScopedStatuses {
		if row := fmt.Sprintf("`%s` | %s", path, want); !strings.Contains(got, row) {
			t.Errorf("reference missing %q", row)
		}
		if stale := fmt.Sprintf("`%s` | %s", path, statusSupported); strings.Contains(got, stale) {
			t.Errorf("reference still renders %q", stale)
		}
	}
}

func TestValidateReservedEnvKeys(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"exact match MASTER_ADDR", map[string]string{"MASTER_ADDR": "x"}, "MASTER_ADDR"},
		{"exact match MASTER_PORT", map[string]string{"MASTER_PORT": "6379"}, "MASTER_PORT"},
		{"TAU_DIST_BACKEND", map[string]string{"TAU_DIST_BACKEND": "nccl"}, "TAU_DIST_BACKEND"},
		{"TAU_WORLD_SIZE", map[string]string{"TAU_WORLD_SIZE": "8"}, "TAU_WORLD_SIZE"},
		{"TAU_NUM_WORKERS", map[string]string{"TAU_NUM_WORKERS": "4"}, "TAU_NUM_WORKERS"},
		{"unlisted TAU_ key", map[string]string{"TAU_EXPERIMENT": "x"}, "TAU_EXPERIMENT"},
		{"TAU_ key added after this build", map[string]string{"TAU_SOME_FUTURE_KEY": "x"}, "TAU_SOME_FUTURE_KEY"},
		{"lowercase TAU_ key", map[string]string{"tau_experiment": "x"}, "tau_experiment"},
		{"NCCL prefix", map[string]string{"NCCL_DEBUG": "INFO"}, "NCCL_DEBUG"},
		{"NCCL prefix other", map[string]string{"NCCL_SOCKET_IFNAME": "ib0"}, "NCCL_SOCKET_IFNAME"},
		{"case-insensitive", map[string]string{"master_addr": "x"}, "master_addr"},
		{"allowed key passes", map[string]string{"MY_VAR": "ok"}, ""},
		{"retry key passes", map[string]string{"TAU_RESUME_FROM": "/data/ckpt"}, ""},
		{"multiple conflicts first reported", map[string]string{"MASTER_ADDR": "x", "NCCL_DEBUG": "INFO"}, "MASTER_ADDR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Runtime{Env: tt.env}
			err := r.ValidateReservedEnvKeys(false)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestReservedTauEnvKeyIsANamespaceRule(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"TAU_RESUME_FROM", false},
		{"TAU_RETRY_ATTEMPT", false},
		{"TAU_RETRY_MAX", false},
		{"TAU_RETRY_REASON", false},
		{"TAU_EXPERIMENT", true},
		{"TAU_DIST_BACKEND", true},
		{"TAU_", true},
		{"tau_resume_from", true},
		{"Tau_Resume_From", true},
		{"tau_experiment", true},
		{"TAU_RESUME_FROM ", true},
		{" TAU_RESUME_FROM", false},
		{"MY_TAU_VAR", false},
		{"TAUX_THING", false},
		{"MY_VAR", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ReservedTauEnvKey(tt.name); got != tt.want {
				t.Fatalf("ReservedTauEnvKey(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestReservedTauEnvKeyErrorNamesThePermittedKeys(t *testing.T) {
	msg := ReservedTauEnvKeyError("TAU_EXPERIMENT").Error()
	if !strings.Contains(msg, "TAU_EXPERIMENT") {
		t.Fatalf("message does not name the rejected key: %s", msg)
	}
	for _, allowed := range TauEnvAllowed {
		if !strings.Contains(msg, allowed) {
			t.Fatalf("message does not name permitted key %q: %s", allowed, msg)
		}
	}
}

func TestWhitespaceEnvNamesNeverReachAWorkload(t *testing.T) {
	for _, name := range []string{" TAU_RESUME_FROM", "TAU_RESUME_FROM ", " PATH", "MY_VAR "} {
		if err := envspec.Validate([]envspec.Var{{Name: name, Value: "v"}}); err == nil {
			t.Errorf("envspec.Validate(%q) = nil; a name with surrounding space must be rejected", name)
		}
		if _, err := envspec.Merge(envspec.FromMap(map[string]string{name: "v"})); err == nil {
			t.Errorf("envspec.Merge(%q) = nil; the Job map path must reject it too", name)
		}
	}
}

func strPtr(s string) *string { return &s }
func intPtr(i int) *int       { return &i }

func TestNormalizeEngineCanonicalizesLegacyRayAlias(t *testing.T) {
	for input, want := range map[string]string{
		"":       "",
		"job":    EngineJob,
		"rayjob": EngineRayJob,
		"ray":    EngineRayJob,
		"RayJob": EngineRayJob,
	} {
		got, err := NormalizeEngine(input)
		if err != nil {
			t.Fatalf("NormalizeEngine(%q): %v", input, err)
		}
		if got != want {
			t.Fatalf("NormalizeEngine(%q) = %q, want %q", input, got, want)
		}
	}
	if _, err := NormalizeEngine("spark"); err == nil || !strings.Contains(err.Error(), "job or rayjob") {
		t.Fatalf("invalid engine error = %v", err)
	}
}

func TestRuntimeSecurityModeValidation(t *testing.T) {
	if err := (Security{Mode: SecurityModeRestricted}).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := (Security{Mode: "privileged"}).Validate(); err == nil {
		t.Fatal("expected unsupported security mode rejection")
	}
}

func TestConfigHashCoversBehaviorFields(t *testing.T) {
	base := Config{
		Run:     Run{Engine: EngineJob, Entrypoint: "train.py"},
		Runtime: Runtime{Image: "example.com/train:v1", Env: map[string]string{"EPOCHS": "1"}},
		Compute: Compute{CPURequest: "1"},
		Storage: Storage{Output: "/data/results"},
	}
	baseHash, err := base.Hash()
	if err != nil {
		t.Fatal(err)
	}
	variants := []Config{base, base, base, base, base}
	variants[0].Compute.CPURequest = "2"
	variants[1].Runtime.Env = map[string]string{"EPOCHS": "2"}
	variants[2].Storage.Output = "/data/other"
	variants[3].Run.Source = &Source{Dir: "./src", Image: "example.azurecr.io/rl-src:dev", Path: DefaultSourcePath}
	variants[4].Runtime.ShmSize = "64Gi"
	for i, variant := range variants {
		hash, err := variant.Hash()
		if err != nil {
			t.Fatal(err)
		}
		if hash == baseHash {
			t.Fatalf("variant %d did not change config hash", i)
		}
	}
}

func TestValidateExecution(t *testing.T) {
	tests := []struct {
		name      string
		engine    string
		execution Execution
		wantErr   string
	}{
		{name: "rayjob/ray-train", engine: "rayjob", execution: Execution{Launcher: strPtr("ray-train")}, wantErr: ""},
		{name: "rayjob/ray-tune", engine: "rayjob", execution: Execution{Launcher: strPtr("ray-tune"), Metric: "loss", Configs: map[string]any{"lr": []any{0.01}}}, wantErr: ""},
		{name: "rayjob/nil-launcher", engine: "rayjob", execution: Execution{}, wantErr: ""},
		{name: "legacy-ray-alias", engine: "ray", execution: Execution{Launcher: strPtr("ray-train")}, wantErr: ""},

		{name: "rayjob/torchrun", engine: "rayjob", execution: Execution{Launcher: strPtr("torchrun")}, wantErr: "torchrun is for engine: job"},
		{name: "rayjob/python", engine: "rayjob", execution: Execution{Launcher: strPtr("python")}, wantErr: "python is for engine: job"},
		{name: "rayjob/unknown", engine: "rayjob", execution: Execution{Launcher: strPtr("vllm")}, wantErr: "not valid for engine: rayjob"},
		{name: "rayjob/nodes>1", engine: "rayjob", execution: Execution{Nodes: intPtr(2)}, wantErr: "execution.nodes is for engine: job"},

		{name: "job/python", engine: "job", execution: Execution{Launcher: strPtr("python")}, wantErr: ""},
		{name: "job/torchrun", engine: "job", execution: Execution{Launcher: strPtr("torchrun")}, wantErr: ""},
		{name: "job/nil-launcher", engine: "job", execution: Execution{}, wantErr: ""},

		{name: "job/ray-train", engine: "job", execution: Execution{Launcher: strPtr("ray-train")}, wantErr: "requires engine: rayjob"},
		{name: "job/ray-tune", engine: "job", execution: Execution{Launcher: strPtr("ray-tune")}, wantErr: "requires engine: rayjob"},
		{name: "job/unknown", engine: "job", execution: Execution{Launcher: strPtr("deepspeed")}, wantErr: "not valid for engine: job"},

		{name: "inferred/torchrun", engine: "", execution: Execution{Launcher: strPtr("torchrun")}, wantErr: ""},
		{name: "inferred/python", engine: "", execution: Execution{Launcher: strPtr("python")}, wantErr: ""},
		{name: "inferred/nil-launcher", engine: "", execution: Execution{}, wantErr: ""},
		{name: "inferred/unknown", engine: "", execution: Execution{Launcher: strPtr("bogus")}, wantErr: "not valid"},
		{name: "inferred/ray-train-requires-engine", engine: "", execution: Execution{Launcher: strPtr("ray-train")}, wantErr: "requires engine: rayjob"},
		{name: "inferred/ray-tune-requires-engine", engine: "", execution: Execution{Launcher: strPtr("ray-tune")}, wantErr: "requires engine: rayjob"},

		{name: "ppn/torchrun-ok", engine: "job", execution: Execution{Launcher: strPtr("torchrun"), ProcessesPerNode: intPtr(4)}, wantErr: ""},
		{name: "ppn/python-ppn1-ok", engine: "job", execution: Execution{Launcher: strPtr("python"), ProcessesPerNode: intPtr(1)}, wantErr: ""},
		{name: "ppn/python-ppn2-rejected", engine: "job", execution: Execution{Launcher: strPtr("python"), ProcessesPerNode: intPtr(2)}, wantErr: "requires execution.launcher: torchrun"},
		{name: "ppn/ray-train-rejected", engine: "rayjob", execution: Execution{Launcher: strPtr("ray-train"), ProcessesPerNode: intPtr(4)}, wantErr: "requires execution.launcher: torchrun"},
		{name: "ppn/nil-launcher-rejected", engine: "job", execution: Execution{ProcessesPerNode: intPtr(2)}, wantErr: "requires execution.launcher: torchrun"},

		{name: "nodes<1", engine: "job", execution: Execution{Nodes: intPtr(0)}, wantErr: "execution.nodes must be >= 1"},
		{name: "nodes=1/rayjob-ok", engine: "rayjob", execution: Execution{Nodes: intPtr(1)}, wantErr: ""},
		{name: "nodes=2/job-ok", engine: "job", execution: Execution{Nodes: intPtr(2)}, wantErr: ""},

		{name: "case/Ray-Train", engine: "RayJob", execution: Execution{Launcher: strPtr("Ray-Train")}, wantErr: ""},
		{name: "case/TORCHRUN", engine: "job", execution: Execution{Launcher: strPtr("TORCHRUN")}, wantErr: ""},

		{name: "tune/valid", engine: "rayjob", execution: Execution{
			Launcher: strPtr("ray-tune"), Metric: "val_loss", Mode: "min",
			NumSamples: intPtr(5), MaxConcurrentTrials: intPtr(2),
			Configs: map[string]any{"lr": []any{0.001, 0.01}},
		}, wantErr: ""},
		{name: "tune/missing-metric", engine: "rayjob", execution: Execution{
			Launcher: strPtr("ray-tune"), Configs: map[string]any{"lr": []any{0.001}},
		}, wantErr: "execution.metric is required"},
		{name: "tune/missing-param-space", engine: "rayjob", execution: Execution{
			Launcher: strPtr("ray-tune"), Metric: "val_loss",
		}, wantErr: "execution.configs is required"},
		{name: "tune/bad-mode", engine: "rayjob", execution: Execution{
			Launcher: strPtr("ray-tune"), Metric: "val_loss", Mode: "fast",
			Configs: map[string]any{"lr": []any{0.001}},
		}, wantErr: "execution.mode must be min or max"},
		{name: "tune/fields-without-tune-launcher", engine: "rayjob", execution: Execution{
			Launcher: strPtr("ray-train"), Metric: "val_loss",
		}, wantErr: "require execution.launcher: ray-tune"},
		{name: "tune/mode-default-empty-ok", engine: "rayjob", execution: Execution{
			Launcher: strPtr("ray-tune"), Metric: "val_loss",
			Configs: map[string]any{"lr": []any{0.001}},
		}, wantErr: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Execution: tt.execution}
			err := cfg.ValidateExecution(tt.engine)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}

func TestParseRejectsRemovedEvalFields(t *testing.T) {
	cases := map[string]string{
		"task":     "name: e\ntask: eval\nengine: job\nscript: run.sh\n",
		"run.task": "name: e\nrun:\n  task: eval\n  engine: job\n  script: run.sh\n",
		"harness":  "name: e\nengine: job\nscript: run.sh\neval:\n  harness: custom\n",
		"model":    "name: e\nengine: job\nscript: run.sh\neval:\n  model: /data/ckpt\n",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parse([]byte(raw), "tau.yaml")
			if err == nil {
				t.Fatalf("expected removal error, got nil")
			}
			for _, want := range []string{"were removed", "runtime.env", "storage.output"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("migration error missing %q: %v", want, err)
				}
			}
		})
	}
}

func TestParseAllowsManagedWorkflowEvalBlock(t *testing.T) {
	raw := "schema_version: 1\nname: e\nworkflow:\n  file: manifest.yaml\n  main_script: train.py\neval:\n  cpu_workers: 2\n  upstream: train-model\n"
	if _, err := parse([]byte(raw), "tau.yaml"); err != nil {
		t.Fatalf("managed workflow eval block rejected: %v", err)
	}
}

func TestRuntimeValidateRejectsInvalidShmSize(t *testing.T) {
	for _, tc := range []struct {
		name    string
		shmSize string
		wantErr string
	}{
		{"zero", "0", "must be > 0"},
		{"zero with unit", "0Gi", "must be > 0"},
		{"negative", "-1Gi", "must be > 0"},
		{"negative bare", "-1", "must be > 0"},
		{"malformed", "lots", "not a valid Kubernetes resource quantity"},
		{"bad unit", "2TB", "not a valid Kubernetes resource quantity"},
		{"inner space", "16 Gi", "not a valid Kubernetes resource quantity"},
		{"surrounding whitespace", " 16Gi", "not a valid Kubernetes resource quantity"},
		{"blank", " ", "not a valid Kubernetes resource quantity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (Config{Runtime: Runtime{ShmSize: tc.shmSize}}).ValidateDirect()
			if err == nil || !strings.Contains(err.Error(), "runtime.shm_size") || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("runtime.shm_size %q error = %v, want %q", tc.shmSize, err, tc.wantErr)
			}
		})
	}
}

func TestRuntimeValidateAcceptsShmSize(t *testing.T) {
	for _, shmSize := range []string{"", "512Mi", "16Gi", "64Gi", "1G", "1073741824"} {
		if err := (Config{Runtime: Runtime{ShmSize: shmSize}}).ValidateDirect(); err != nil {
			t.Fatalf("runtime.shm_size %q should be accepted, got %v", shmSize, err)
		}
	}
}

func TestParseDirectConfigCarriesShmSize(t *testing.T) {
	for _, engine := range []string{EngineJob, EngineRayJob} {
		t.Run(engine, func(t *testing.T) {
			cfg, err := parse([]byte("name: shm\nengine: "+engine+"\nentrypoint: train.py\nruntime:\n  shm_size: 64Gi\n"), "tau.yaml")
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Runtime.ShmSize != "64Gi" {
				t.Fatalf("runtime.shm_size = %q, want 64Gi", cfg.Runtime.ShmSize)
			}
			if err := cfg.ValidateExecution(engine); err != nil {
				t.Fatalf("ValidateExecution(%q): %v", engine, err)
			}
		})
	}
}

func TestParseDirectConfigRejectsInvalidShmSize(t *testing.T) {
	for _, value := range []string{`"0"`, `"-1Gi"`, `"banana"`} {
		t.Run(value, func(t *testing.T) {
			_, err := parse([]byte("name: shm\nengine: job\nentrypoint: train.py\nruntime:\n  shm_size: "+value+"\n"), "tau.yaml")
			if err == nil || !strings.Contains(err.Error(), "runtime.shm_size") {
				t.Fatalf("parse(%s) error = %v, want runtime.shm_size validation error", value, err)
			}
		})
	}
}

func TestValidateExecutionRejectsShmSizeForManagedWorkflow(t *testing.T) {
	managed, err := parse([]byte("schema_version: 1\nname: managed-shm\nrun:\n  workload_kind: job\nruntime:\n  shm_size: 32Gi\n"), "managed.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if managed.Runtime.ShmSize != "32Gi" {
		t.Fatalf("managed projection dropped runtime.shm_size: %+v", managed.Runtime)
	}
	if err := managed.ValidateExecution(EngineJob); err == nil || !strings.Contains(err.Error(), "runtime.shm_size") {
		t.Fatalf("managed workflow error = %v, want runtime.shm_size rejection", err)
	}

	wrapper := Config{
		Runtime:  Runtime{ShmSize: "32Gi"},
		Workflow: Workflow{File: "workflow.yaml"},
	}
	if err := wrapper.ValidateExecution(EngineJob); err == nil || !strings.Contains(err.Error(), "runtime.shm_size") {
		t.Fatalf("workflow.file error = %v, want runtime.shm_size rejection", err)
	}
}

func TestJSONSchemaAndReferenceExposeRuntimeShmSize(t *testing.T) {
	raw, err := JSONSchema()
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	runtimeProps := schema["properties"].(map[string]any)["runtime"].(map[string]any)["properties"].(map[string]any)
	shmSize, ok := runtimeProps["shm_size"].(map[string]any)
	if !ok {
		t.Fatalf("schema missing runtime.shm_size: %+v", runtimeProps)
	}
	if shmSize["type"] != "string" {
		t.Fatalf("runtime.shm_size type = %v, want string", shmSize["type"])
	}
	if shmSize["x-tau-status"] != string(statusDirectOnly) {
		t.Fatalf("runtime.shm_size status = %v, want direct-only", shmSize["x-tau-status"])
	}
	ref := ReferenceMarkdown()
	if !strings.Contains(ref, "`runtime.shm_size` | direct-only") {
		t.Fatalf("reference missing runtime.shm_size row:\n%s", ref)
	}
}
