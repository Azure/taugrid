// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package runconfig

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Azure/taugrid/core/envspec"
	"github.com/Azure/taugrid/core/experiment"
	"github.com/Azure/taugrid/core/exptelemetry"
	offloadcontract "github.com/Azure/taugrid/core/metricsoffload"
	"github.com/Azure/taugrid/core/topology"
	"github.com/distribution/reference"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

type Config struct {
	SchemaVersion any    `yaml:"schema_version"`
	Name          string `yaml:"name"`
	Engine        string `yaml:"engine"`
	Entrypoint    string `yaml:"entrypoint"`
	Script        string `yaml:"script"`
	Image         string `yaml:"image"`

	Run        Run        `yaml:"run"`
	Workflow   Workflow   `yaml:"workflow"`
	Runtime    Runtime    `yaml:"runtime"`
	Compute    Compute    `yaml:"compute"`
	Policy     Policy     `yaml:"policy"`
	Storage    Storage    `yaml:"storage"`
	Profiler   Profiler   `yaml:"profiler"`
	Metrics    Metrics    `yaml:"metrics"`
	Experiment Experiment `yaml:"experiment"`
	Execution  Execution  `yaml:"execution"`
	Resilience Resilience `yaml:"resilience"`
}

type managedConfigProjection struct {
	SchemaVersion any        `yaml:"schema_version"`
	Name          string     `yaml:"name"`
	Run           Run        `yaml:"run"`
	Workflow      Workflow   `yaml:"workflow"`
	Compute       Compute    `yaml:"compute"`
	Policy        Policy     `yaml:"policy"`
	Profiler      Profiler   `yaml:"profiler"`
	Metrics       Metrics    `yaml:"metrics"`
	Experiment    Experiment `yaml:"experiment"`
	Execution     Execution  `yaml:"execution"`
	Resilience    Resilience `yaml:"resilience"`
	Runtime       struct {
		Image      string            `yaml:"image"`
		WorkingDir string            `yaml:"working_dir"`
		ShmSize    string            `yaml:"shm_size"`
		Pip        []string          `yaml:"pip"`
		EnvKV      map[string]string `yaml:"env_kv"`
	} `yaml:"runtime"`
	Storage struct {
		DataPVC     string       `yaml:"data_pvc"`
		ResultPVC   string       `yaml:"result_pvc"`
		Output      string       `yaml:"output"`
		Publish     string       `yaml:"publish"`
		ImageAssets []ImageAsset `yaml:"image_assets"`
		HotSize     string       `yaml:"hot_size"`
	} `yaml:"storage"`
}

type Run struct {
	Name                    string  `yaml:"name"`
	Engine                  string  `yaml:"engine"`
	Entrypoint              string  `yaml:"entrypoint"`
	Script                  string  `yaml:"script"`
	Image                   string  `yaml:"image"`
	MainScript              string  `yaml:"main_script"`
	WorkloadKind            string  `yaml:"workload_kind"`
	SmokePairs              *int    `yaml:"smoke_pairs"`
	Source                  *Source `yaml:"source"`
	TTLSecondsAfterFinished *int64  `yaml:"ttl_seconds_after_finished"`

	WorkingDir         string   `yaml:"working_dir"`
	WorkingDirExcludes []string `yaml:"working_dir_excludes"`
}

const (
	SourceMountPath   = "/tau/source"
	DefaultSourcePath = "/workspace"
)

type Source struct {
	Image string `yaml:"image"`
	Path  string `yaml:"path"`
	Dir   string `yaml:"dir"`
}

type Workflow struct {
	File               string   `yaml:"file"`
	Script             string   `yaml:"script"`
	MainScript         string   `yaml:"main_script"`
	WorkloadKind       string   `yaml:"workload_kind"`
	ExtraScripts       []string `yaml:"extra_scripts"`
	UpstreamCheckpoint string   `yaml:"upstream_checkpoint"`
	SecretPayload      string   `yaml:"secret_payload"`
	SmokePairs         *int     `yaml:"smoke_pairs"`
}

type Runtime struct {
	Image      string            `yaml:"image"`
	WorkingDir string            `yaml:"working_dir"`
	ShmSize    string            `yaml:"shm_size"`
	Pip        []string          `yaml:"pip"`
	Env        map[string]string `yaml:"env"`
	EnvSecret  map[string]string `yaml:"env_secret"`
	EnvKV      map[string]string `yaml:"env_kv"`
	Security   Security          `yaml:"security"`
	RDMA       RDMA              `yaml:"rdma"`
}

type RDMA struct {
	Enabled bool `yaml:"enabled"`
}

const (
	DefaultShmSize     = "16Gi"
	DefaultRDMAShmSize = "32Gi"
)

var qualifiedNameSegmentRE = regexp.MustCompile(`^[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`)

func QualifiedNameSegmentRE() *regexp.Regexp { return qualifiedNameSegmentRE }

type NormalizedRDMA struct {
	Enabled bool
}

func NormalizeRDMA(cfg RDMA) NormalizedRDMA {
	if !cfg.Enabled {
		return NormalizedRDMA{}
	}
	return NormalizedRDMA{Enabled: true}
}

const (
	MaxJobRunNameLength          = validation.DNS1123LabelMaxLength
	MaxMultiNodeJobRunNameLength = 54
	MaxRayJobRunNameLength       = 47
)

func ValidateRunName(value, engine string, nodes int) error {
	if value == "" {
		return nil
	}
	normalizedEngine, err := NormalizeEngine(engine)
	if err != nil {
		return err
	}
	switch normalizedEngine {
	case "", EngineJob:
		if nodes > 1 {
			if problems := validation.IsDNS1123Label(value); len(problems) > 0 {
				return fmt.Errorf("run name %q for a multi-node Job must be a valid Kubernetes DNS label: %s", value, strings.Join(problems, "; "))
			}
			if len(value) > MaxMultiNodeJobRunNameLength {
				return fmt.Errorf("run name %q is too long for multi-node Job dispatch: the generated headless Service name must fit the 63-character DNS label limit; maximum run name length is %d", value, MaxMultiNodeJobRunNameLength)
			}
			return nil
		}
		if problems := validation.IsDNS1123Subdomain(value); len(problems) > 0 {
			return fmt.Errorf("run name %q for a Job must be a valid Kubernetes DNS subdomain: %s", value, strings.Join(problems, "; "))
		}
		if len(value) > MaxJobRunNameLength {
			return fmt.Errorf("run name %q is too long for a Job: maximum length is %d", value, MaxJobRunNameLength)
		}
	case EngineRayJob:
		if problems := validation.IsDNS1123Label(value); len(problems) > 0 {
			return fmt.Errorf("run name %q for a RayJob must be a valid Kubernetes DNS label: %s", value, strings.Join(problems, "; "))
		}
		if len(value) > MaxRayJobRunNameLength {
			return fmt.Errorf("run name %q is too long for a RayJob: KubeRay supports at most %d characters", value, MaxRayJobRunNameLength)
		}
	}
	return nil
}

const SecurityModeRestricted = "restricted"

type Security struct {
	Mode string `yaml:"mode"`
}

func (s Security) Validate() error {
	switch strings.TrimSpace(s.Mode) {
	case "", SecurityModeRestricted:
		return nil
	default:
		return fmt.Errorf("runtime.security.mode must be %q or omitted", SecurityModeRestricted)
	}
}

const (
	MaxLiteralEnvValueBytes          = 64 * 1024
	MaxLiteralEnvTotalBytes          = 128 * 1024
	MaxTTLSecondsAfterFinished int64 = 1<<31 - 1
)

type Compute struct {
	Workers         *int   `yaml:"workers"`
	GPUs            *int   `yaml:"gpus"`
	GPUsPerWorker   *int   `yaml:"gpus_per_worker"`
	CPUWorkers      *int   `yaml:"cpu_workers"`
	WorkloadKind    string `yaml:"workload_kind"`
	GPUResourceMode string `yaml:"gpu_resource_mode"`
	MIGProfile      string `yaml:"mig_profile"`
	CPURequest      string `yaml:"cpu_request"`
	MemoryRequest   string `yaml:"memory_request"`
	CPULimit        string `yaml:"cpu_limit"`
	MemoryLimit     string `yaml:"memory_limit"`
	HeadCPURequest  string `yaml:"head_cpu_request"`
	HeadMemRequest  string `yaml:"head_memory_request"`
	HeadCPULimit    string `yaml:"head_cpu_limit"`
	HeadMemLimit    string `yaml:"head_memory_limit"`
	WorkerCPUReq    string `yaml:"worker_cpu_request"`
	WorkerMemReq    string `yaml:"worker_memory_request"`
	WorkerCPULimit  string `yaml:"worker_cpu_limit"`
	WorkerMemLimit  string `yaml:"worker_memory_limit"`
}

func (c Compute) ValidateResourceQuantities() error {
	for _, field := range []struct {
		name  string
		value string
	}{
		{name: "compute.cpu_request", value: c.CPURequest},
		{name: "compute.memory_request", value: c.MemoryRequest},
		{name: "compute.cpu_limit", value: c.CPULimit},
		{name: "compute.memory_limit", value: c.MemoryLimit},
		{name: "compute.head_cpu_request", value: c.HeadCPURequest},
		{name: "compute.head_memory_request", value: c.HeadMemRequest},
		{name: "compute.head_cpu_limit", value: c.HeadCPULimit},
		{name: "compute.head_memory_limit", value: c.HeadMemLimit},
		{name: "compute.worker_cpu_request", value: c.WorkerCPUReq},
		{name: "compute.worker_memory_request", value: c.WorkerMemReq},
		{name: "compute.worker_cpu_limit", value: c.WorkerCPULimit},
		{name: "compute.worker_memory_limit", value: c.WorkerMemLimit},
	} {
		if err := ValidateResourceQuantity(field.name, field.value); err != nil {
			return err
		}
	}
	return nil
}

func ValidateResourceQuantity(field, value string) error {
	if value == "" {
		return nil
	}
	quantity, err := resource.ParseQuantity(value)
	if err != nil {
		return fmt.Errorf("%s %q is not a valid Kubernetes resource quantity", field, value)
	}
	if quantity.Sign() < 0 {
		return fmt.Errorf("%s must be >= 0, got %q", field, value)
	}
	return nil
}

type Policy struct {
	Workspace                string            `yaml:"workspace"`
	Namespace                string            `yaml:"namespace"`
	Profile                  string            `yaml:"profile"`
	Queue                    string            `yaml:"queue"`
	Team                     string            `yaml:"team"`
	Lane                     string            `yaml:"lane"`
	GPUClass                 string            `yaml:"gpu_class"`
	Mode                     string            `yaml:"mode"`
	Topology                 string            `yaml:"topology"`
	Shape                    string            `yaml:"shape"`
	Priority                 string            `yaml:"priority"`
	PriorityTier             string            `yaml:"priority_tier"`
	WorkloadProfileSnapshot  string            `yaml:"workload_profile_snapshot"`
	WorkloadPriorityClass    string            `yaml:"workload_priority_class"`
	PodPriorityClass         string            `yaml:"pod_priority_class"`
	PodPreemptionPolicy      string            `yaml:"pod_preemption_policy"`
	NodeSelector             map[string]string `yaml:"node_selector"`
	ClearNodeSelector        bool              `yaml:"clear_node_selector"`
	DisableDefaultPriorities *bool             `yaml:"disable_default_priorities"`
}

type Storage struct {
	DataPVC     string       `yaml:"data_pvc"`
	ResultPVC   string       `yaml:"result_pvc"`
	Output      string       `yaml:"output"`
	Publish     string       `yaml:"publish"`
	Volumes     []string     `yaml:"volumes"`
	Mounts      []string     `yaml:"mounts"`
	ImageAssets []ImageAsset `yaml:"image_assets"`

	Checkpoint string `yaml:"checkpoint"`
	HotSize    string `yaml:"hot_size"`
}

type ImageAsset struct {
	Name       string `yaml:"name"`
	Image      string `yaml:"image"`
	SourcePath string `yaml:"source_path"`
	MountPath  string `yaml:"mount_path"`
}

type Profiler struct {
	Mode     string `yaml:"mode"`
	Rank     string `yaml:"rank"`
	Warmup   string `yaml:"warmup"`
	Duration string `yaml:"duration"`
}

type Metrics struct {
	History []string       `yaml:"history"`
	Offload MetricsOffload `yaml:"offload"`
}

type MetricsOffload struct {
	Enabled               bool   `yaml:"enabled"`
	Runtime               string `yaml:"runtime"`
	Image                 string `yaml:"image"`
	Out                   string `yaml:"out"`
	DeliveryMode          string `yaml:"delivery_mode"`
	ADXClusterURI         string `yaml:"adx_cluster_uri"`
	ADXDatabase           string `yaml:"adx_database"`
	ADXTable              string `yaml:"adx_table"`
	ADXMapping            string `yaml:"adx_mapping"`
	ADXClientID           string `yaml:"adx_client_id"`
	ADXMaxAttempts        int    `yaml:"adx_max_attempts"`
	ADXRetryBackoff       string `yaml:"adx_retry_backoff"`
	ADXFinalStatusTimeout string `yaml:"adx_final_status_timeout"`
}

const (
	MetricsOffloadRuntimeCollectorV1 = "collector-v1"

	MetricsOffloadDeliveryADXRequired = "adx-required"
	MetricsOffloadMaxADXAttempts      = offloadcontract.MaxADXAttempts
	MetricsOffloadDefaultADXAttempts  = offloadcontract.DefaultADXAttempts

	MetricsOffloadDefaultADXRetryBackoff       = offloadcontract.DefaultADXRetryBackoff
	MetricsOffloadDefaultADXFinalStatusTimeout = offloadcontract.DefaultADXFinalStatusTimeout
	MetricsOffloadTerminalDrainGrace           = offloadcontract.TerminalDrainGrace
	MetricsOffloadMaxTerminalDrainTimeout      = offloadcontract.MaxTerminalDrainTimeout
)

type Experiment struct {
	Project string `yaml:"project"`
	Name    string `yaml:"name"`
	Group   string `yaml:"group"`
	Title   string `yaml:"title"`
}

func (e Experiment) resolvedID() string {
	if name := strings.TrimSpace(e.Name); name != "" {
		return name
	}
	if title := strings.TrimSpace(e.Title); title != "" {
		return experiment.IDFromTitle(title)
	}
	return strings.TrimSpace(e.Group)
}

type Execution struct {
	Launcher            *string        `yaml:"launcher"`
	ProcessesPerNode    *int           `yaml:"processes_per_node"`
	Nodes               *int           `yaml:"nodes"`
	Metric              string         `yaml:"metric"`
	Mode                string         `yaml:"mode"`
	NumSamples          *int           `yaml:"num_samples"`
	MaxConcurrentTrials *int           `yaml:"max_concurrent_trials"`
	Configs             map[string]any `yaml:"configs"`
	AllowNCCLOverride   bool           `yaml:"allow_nccl_override"`
}

type Resilience struct {
	MaxRetries     int      `yaml:"max_retries"`
	RetryOn        []string `yaml:"retry_on"`
	CheckpointPath string   `yaml:"checkpoint_path"`
	BackoffInitial Duration `yaml:"backoff_initial"`
	BackoffMax     Duration `yaml:"backoff_max"`
}

var resilienceRetryReasons = []string{"Preempted", "Evicted", "OOMKilled"}

func (r Resilience) Validate() error {
	if r.MaxRetries < 0 {
		return fmt.Errorf("resilience.max_retries must be >= 0")
	}
	for _, reason := range r.RetryOn {
		supported := false
		for _, allowed := range resilienceRetryReasons {
			if strings.EqualFold(reason, allowed) {
				supported = true
				break
			}
		}
		if !supported {
			return fmt.Errorf(
				"resilience.retry_on contains unsupported reason %q; supported reasons: %s",
				reason,
				strings.Join(resilienceRetryReasons, ", "),
			)
		}
	}
	return nil
}

type Duration struct{ time.Duration }

func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	d.Duration = parsed
	return nil
}

func Load(path string) (Config, error) {
	cfg, _, err := LoadWithDiagnostics(path)
	return cfg, err
}

func LoadWithDiagnostics(path string) (Config, []string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, nil, err
	}
	return parseWithDiagnostics(raw, path)
}

func parseWithDiagnostics(raw []byte, source string) (Config, []string, error) {
	if err := rejectRemovedEvalFields(raw, source); err != nil {
		return Config{}, nil, err
	}
	managed, err := rawLooksLikeManagedWorkflow(raw)
	if err != nil {
		return Config{}, nil, fmt.Errorf("parse %s: %w", source, err)
	}
	var cfg Config
	if managed {
		var projection managedConfigProjection
		if err := yaml.Unmarshal(raw, &projection); err != nil {
			return Config{}, nil, fmt.Errorf("parse %s: %w", source, err)
		}
		unknown, uerr := UnknownKeys(raw)
		if uerr != nil {
			return Config{}, nil, fmt.Errorf("parse %s: %w", source, uerr)
		}
		warnings := make([]string, 0, len(unknown))
		for _, key := range unknown {
			warnings = append(warnings, describeUnknownKey(key, source))
		}
		cfg := projection.config()
		return cfg, warnings, nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if err == io.EOF {
			return cfg, nil, nil
		}
		return Config{}, nil, fmt.Errorf("parse %s: %w", source, err)
	}
	if cfg.Run.Source != nil && cfg.Run.Source.Dir != "" && cfg.Run.Source.Path == "" {
		cfg.Run.Source.Path = DefaultSourcePath
	}
	if err := cfg.ValidateDirect(); err != nil {
		return Config{}, nil, fmt.Errorf("validate %s: %w", source, err)
	}
	return cfg, nil, nil
}

func (p managedConfigProjection) config() Config {
	return Config{
		SchemaVersion: p.SchemaVersion,
		Name:          p.Name,
		Run:           p.Run,
		Workflow:      p.Workflow,
		Runtime: Runtime{
			Image:      p.Runtime.Image,
			WorkingDir: p.Runtime.WorkingDir,
			ShmSize:    p.Runtime.ShmSize,
			Pip:        p.Runtime.Pip,
			EnvKV:      p.Runtime.EnvKV,
		},
		Compute: p.Compute,
		Policy:  p.Policy,
		Storage: Storage{
			DataPVC:     p.Storage.DataPVC,
			ResultPVC:   p.Storage.ResultPVC,
			Output:      p.Storage.Output,
			Publish:     p.Storage.Publish,
			ImageAssets: append([]ImageAsset{}, p.Storage.ImageAssets...),
			HotSize:     p.Storage.HotSize,
		},
		Profiler:   p.Profiler,
		Metrics:    p.Metrics,
		Experiment: p.Experiment,
		Execution:  p.Execution,
		Resilience: p.Resilience,
	}
}

func (c Config) ValidateDirect() error {
	if err := topology.ValidatePodPreemptionPolicy(c.Policy.PodPreemptionPolicy); err != nil {
		return err
	}
	if c.Compute.GPUs != nil && *c.Compute.GPUs < 0 {
		return fmt.Errorf("compute.gpus must be >= 0")
	}
	if err := c.Compute.ValidateResourceQuantities(); err != nil {
		return err
	}
	if err := c.Resilience.Validate(); err != nil {
		return err
	}
	if err := ValidateContainerWorkingDir(c.Runtime.WorkingDir); err != nil {
		return err
	}
	if err := ValidateShmSize(c.Runtime.ShmSize); err != nil {
		return err
	}
	if err := c.Run.Source.Validate(); err != nil {
		return err
	}
	if err := validateSourceDirExcludes(c.Run.Source, c.Run.WorkingDirExcludes); err != nil {
		return err
	}
	if err := c.Run.Source.ValidatePushTarget(firstNonEmpty(c.Runtime.Image, c.Run.Image, c.Image)); err != nil {
		return err
	}
	if c.Metrics.Offload.Enabled {
		if err := c.Run.Source.ValidatePushTargetAgainst("metrics collector image", c.Metrics.Offload.Image); err != nil {
			return err
		}
	}
	if err := c.Runtime.ValidateEnvSecrets(); err != nil {
		return err
	}
	if err := c.Runtime.ValidateEnvKV(); err != nil {
		return err
	}
	if err := c.Runtime.ValidateReservedEnvKeys(c.Execution.AllowNCCLOverride); err != nil {
		return err
	}
	if err := c.Runtime.Security.Validate(); err != nil {
		return err
	}
	if err := ValidateLiteralEnvPayloads(c.Runtime.Env); err != nil {
		return err
	}
	if err := c.Metrics.Validate(c.Experiment); err != nil {
		return err
	}
	return c.Storage.Validate()
}

func (c Config) Hash() (string, error) {
	return experiment.HashJSON(c)
}

func ValidateContainerWorkingDir(value string) error {
	if value == "" {
		return nil
	}
	if strings.TrimSpace(value) != value || !path.IsAbs(value) || path.Clean(value) != value || strings.Contains(value, `\`) {
		return fmt.Errorf("runtime.working_dir %q must be a clean absolute container path", value)
	}
	return nil
}

func ValidateShmSize(value string) error {
	if value == "" {
		return nil
	}
	quantity, err := resource.ParseQuantity(value)
	if err != nil {
		return fmt.Errorf("runtime.shm_size %q is not a valid Kubernetes resource quantity", value)
	}
	if quantity.Sign() <= 0 {
		return fmt.Errorf("runtime.shm_size must be > 0, got %q", value)
	}
	return nil
}

func (s Storage) Validate() error {
	if err := s.ValidateCheckpoint(); err != nil {
		return err
	}
	if err := s.ValidateImageAssets(); err != nil {
		return err
	}
	if err := s.ValidateHotSize(); err != nil {
		return err
	}
	switch s.Publish {
	case "", "staged":
		return nil
	default:
		return fmt.Errorf("storage.publish must be one of: staged")
	}
}

var (
	imageAssetNameRE   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	imageAssetDigestRE = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

func (s *Source) Validate() error {
	if s == nil {
		return nil
	}
	sourcePath := s.Path
	if s.Dir != "" {
		if strings.TrimSpace(s.Dir) == "" || strings.TrimSpace(s.Dir) != s.Dir || strings.ContainsAny(s.Dir, "\r\n\x00") {
			return fmt.Errorf("run.source.dir %q must be a non-empty clean path", s.Dir)
		}
		named, err := reference.ParseNormalizedNamed(s.Image)
		if err != nil || named.String() != s.Image || named.Name() != strings.ToLower(named.Name()) {
			return fmt.Errorf("run.source.image must be a valid OCI image reference without an @sha256 digest when run.source.dir is set")
		}
		if _, pinned := named.(reference.Digested); pinned {
			return fmt.Errorf("run.source.image must not include an @sha256 digest when run.source.dir is set")
		}
		if sourcePath == "" {
			sourcePath = DefaultSourcePath
		}
	} else if err := validatePinnedImage("run.source.image", s.Image); err != nil {
		return err
	}
	if s.Dir != "" {
		return ValidateLocalSourcePath(sourcePath)
	}
	if err := validateImageAssetPath("run.source.path", sourcePath); err != nil {
		return err
	}
	if sourcePath == "/tau-source" || strings.HasPrefix(sourcePath, "/tau-source/") {
		return fmt.Errorf("run.source.path %q is hidden by Tau's staging volume", sourcePath)
	}
	return nil
}

// ValidateLocalSourcePath validates a container destination path used in a
// generated Dockerfile COPY when building a local run.source.dir image.
func ValidateLocalSourcePath(sourcePath string) error {
	if err := validateImageAssetPath("run.source.path", sourcePath); err != nil {
		return err
	}
	if strings.ContainsAny(sourcePath, " \t\r\n\v\f\\\x00") {
		return fmt.Errorf("run.source.path %q must not contain whitespace, backslashes, or null bytes when run.source.dir is set", sourcePath)
	}
	if strings.Contains(sourcePath, "$") {
		return fmt.Errorf("run.source.path %q must not contain '$' variable expansion when run.source.dir is set", sourcePath)
	}
	if strings.ContainsAny(sourcePath, `"'`) {
		return fmt.Errorf("run.source.path %q must not contain quotes when run.source.dir is set", sourcePath)
	}
	for _, reserved := range []string{"/bin", "/sbin", "/usr", "/lib", "/lib64", "/etc", "/dev", "/proc", "/sys"} {
		if imageAssetPathsOverlap(sourcePath, reserved) {
			return fmt.Errorf("run.source.path %q overlaps source image system path %s when run.source.dir is set", sourcePath, reserved)
		}
	}
	if sourcePath == "/tau-source" || strings.HasPrefix(sourcePath, "/tau-source/") {
		return fmt.Errorf("run.source.path %q is hidden by Tau's staging volume", sourcePath)
	}
	return nil
}

func validateSourceDirExcludes(source *Source, excludes []string) error {
	if source == nil || source.Dir == "" || len(excludes) == 0 {
		return nil
	}
	return fmt.Errorf(
		"run.source.dir cannot be combined with run.working_dir_excludes; " +
			"run.working_dir_excludes applies only to Ray run.working_dir packaging; " +
			"exclude files from local source image builds with a .dockerignore file in run.source.dir instead",
	)
}

func (s *Source) ValidatePushTarget(runtimeImage string) error {
	return s.ValidatePushTargetAgainst("Job runtime image", runtimeImage)
}

func (s *Source) ValidatePushTargetAgainst(role, targetImage string) error {
	if s == nil || s.Dir == "" {
		return nil
	}
	targetImage = strings.TrimSpace(targetImage)
	if targetImage == "" {
		return nil
	}
	srcNamed, err := reference.ParseNormalizedNamed(s.Image)
	if err != nil {
		return fmt.Errorf("run.source.image %q: %w", s.Image, err)
	}
	targetNamed, err := reference.ParseNormalizedNamed(targetImage)
	if err != nil {
		return nil
	}
	srcTagged, srcHasTag := reference.TagNameOnly(srcNamed).(reference.NamedTagged)
	targetTagged, targetHasTag := reference.TagNameOnly(targetNamed).(reference.NamedTagged)
	if srcHasTag && targetHasTag {
		srcRepo := normalizedPushTargetRepo(srcTagged)
		targetRepo := normalizedPushTargetRepo(targetTagged)
		if srcRepo == targetRepo && srcTagged.Tag() == targetTagged.Tag() {
			return fmt.Errorf(
				"run.source.image %q targets the same image tag (%s:%s) as the %s %q; pushing the source image would overwrite the %s; use a dedicated source repository or tag",
				s.Image,
				srcRepo,
				srcTagged.Tag(),
				role,
				targetImage,
				role,
			)
		}
	}
	return nil
}

func normalizedPushTargetRepo(named reference.Named) string {
	domain := strings.ToLower(reference.Domain(named))
	if domain != "" {
		host, port := domain, ""
		if h, p, err := net.SplitHostPort(domain); err == nil {
			host, port = h, p
		} else if strings.HasPrefix(domain, "[") && strings.HasSuffix(domain, "]") {
			host = domain[1 : len(domain)-1]
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			addr = addr.Unmap()
			host = addr.String()
			switch {
			case port != "" && port != "443":
				domain = net.JoinHostPort(host, port)
			case addr.Is6():
				domain = "[" + host + "]"
			default:
				domain = host
			}
		} else if port == "443" {
			if strings.Contains(host, ":") {
				domain = "[" + host + "]"
			} else {
				domain = host
			}
		}
	}
	repoPath := reference.Path(named)
	if domain == "" {
		return repoPath
	}
	return domain + "/" + repoPath
}

func (s Source) PinDigest(digest string) (string, error) {
	named, err := reference.ParseNormalizedNamed(s.Image)
	if err != nil {
		return "", fmt.Errorf("run.source.image %q: %w", s.Image, err)
	}
	pinned := named.Name() + "@" + strings.TrimSpace(digest)
	if err := validatePinnedImage("run.source.image", pinned); err != nil {
		return "", err
	}
	return pinned, nil
}

func (s *Source) ValidateEntrypoint(entrypoint string) error {
	if s == nil {
		return nil
	}
	entrypoint = strings.TrimSpace(entrypoint)
	if entrypoint == "" {
		return fmt.Errorf("run.source requires entrypoint")
	}
	if path.IsAbs(entrypoint) || entrypoint == "." || entrypoint == ".." || path.Clean(entrypoint) != entrypoint || strings.HasPrefix(entrypoint, "../") || strings.Contains(entrypoint, `\`) {
		return fmt.Errorf("entrypoint %q must be a clean relative path inside run.source", entrypoint)
	}
	return nil
}

func (s Storage) ValidateImageAssets() error {
	if len(s.ImageAssets) > 8 {
		return fmt.Errorf("storage.image_assets supports at most 8 entries")
	}
	names := map[string]struct{}{}
	mounts := map[string]struct{}{}
	for i, asset := range s.ImageAssets {
		field := fmt.Sprintf("storage.image_assets[%d]", i)
		if asset.Name == "" || len(asset.Name) > 50 || !imageAssetNameRE.MatchString(asset.Name) {
			return fmt.Errorf("%s.name must be a lowercase DNS label no longer than 50 characters", field)
		}
		if _, ok := names[asset.Name]; ok {
			return fmt.Errorf("storage.image_assets name %q is declared more than once", asset.Name)
		}
		names[asset.Name] = struct{}{}
		if err := validatePinnedImage(field+".image", asset.Image); err != nil {
			return err
		}
		if err := validateImageAssetPath(field+".source_path", asset.SourcePath); err != nil {
			return err
		}
		if asset.SourcePath == "/tau-asset" || strings.HasPrefix(asset.SourcePath, "/tau-asset/") {
			return fmt.Errorf("%s.source_path %q is hidden by Tau's staging volume", field, asset.SourcePath)
		}
		if err := validateImageAssetPath(field+".mount_path", asset.MountPath); err != nil {
			return err
		}
		for _, reserved := range []string{"/data", "/mnt", "/script", "/manifest", "/tmp", "/dev/shm", "/var/run/tau", SourceMountPath} {
			if imageAssetPathsOverlap(asset.MountPath, reserved) {
				return fmt.Errorf("%s.mount_path %q overlaps Tau-reserved path %s", field, asset.MountPath, reserved)
			}
		}
		if _, ok := mounts[asset.MountPath]; ok {
			return fmt.Errorf("storage.image_assets mount_path %q is declared more than once", asset.MountPath)
		}
		for mount := range mounts {
			if imageAssetPathsOverlap(asset.MountPath, mount) {
				return fmt.Errorf("storage.image_assets mount paths %q and %q overlap", mount, asset.MountPath)
			}
		}
		mounts[asset.MountPath] = struct{}{}
	}
	return nil
}

func validatePinnedImage(field, image string) error {
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		return fmt.Errorf("%s must be a complete lowercase OCI image reference pinned by an @sha256:<64 lowercase hex> digest", field)
	}
	digested, pinned := named.(reference.Digested)
	if !pinned || named.String() != image || image != strings.ToLower(image) || !imageAssetDigestRE.MatchString(digested.Digest().String()) {
		return fmt.Errorf("%s must be a complete lowercase OCI image reference pinned by an @sha256:<64 lowercase hex> digest", field)
	}
	return nil
}

func imageAssetPathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func validateImageAssetPath(field, value string) error {
	if value == "" || !strings.HasPrefix(value, "/") || value == "/" || path.Clean(value) != value {
		return fmt.Errorf("%s must be a clean absolute path below /", field)
	}
	return nil
}

func (s Storage) ValidateHotSize() error {
	if s.HotSize == "" {
		return nil
	}
	quantity, err := resource.ParseQuantity(s.HotSize)
	if err != nil {
		return fmt.Errorf("storage.hot_size %q is not a valid Kubernetes resource quantity", s.HotSize)
	}
	if quantity.Sign() <= 0 {
		return fmt.Errorf("storage.hot_size must be > 0, got %q", s.HotSize)
	}
	return nil
}

func (s Storage) ValidateCheckpoint() error {
	checkpoint := strings.TrimSpace(s.Checkpoint)
	if checkpoint == "" {
		return nil
	}
	if checkpoint != s.Checkpoint {
		return fmt.Errorf("storage.checkpoint: must not have surrounding whitespace (got %q)", s.Checkpoint)
	}
	if strings.HasPrefix(checkpoint, "/") || strings.Contains(checkpoint, `\`) {
		return fmt.Errorf("storage.checkpoint: must be a relative path inside the run's checkpoint dir, without '.' or '..' segments (got %q)", s.Checkpoint)
	}
	for _, part := range strings.Split(checkpoint, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("storage.checkpoint: must be a relative path inside the run's checkpoint dir, without '.' or '..' segments (got %q)", s.Checkpoint)
		}
	}
	return nil
}

func (m Metrics) Validate(experimentConfig Experiment) error {
	for i, raw := range m.History {
		value := strings.TrimSpace(raw)
		if value == "" {
			return fmt.Errorf("metrics.history[%d] must not be empty", i)
		}
		clean := path.Clean(value)
		if path.IsAbs(clean) {
			if clean != "/data" && !strings.HasPrefix(clean, "/data/") {
				return fmt.Errorf("metrics.history[%d] %q: absolute paths must be under /data", i, raw)
			}
			continue
		}
		if clean == ".." || strings.HasPrefix(clean, "../") {
			return fmt.Errorf("metrics.history[%d] %q: relative paths must not escape storage.output", i, raw)
		}
	}
	runtime, err := ResolveMetricsOffloadRuntime(m.Offload.Runtime)
	if err != nil {
		return err
	}
	if image := strings.TrimSpace(m.Offload.Image); image != "" {
		if image != m.Offload.Image {
			return fmt.Errorf("metrics offload image must not contain whitespace")
		}
		if err := ValidateMetricsOffloadRuntimeImage(runtime, image); err != nil {
			return err
		}
	}
	if out := strings.TrimSpace(m.Offload.Out); out != "" {
		if out != m.Offload.Out || !path.IsAbs(out) || path.Clean(out) != out || strings.Contains(out, `\`) {
			return fmt.Errorf("metrics.offload.out %q must be a clean absolute container path", m.Offload.Out)
		}
		if !strings.HasPrefix(out, "/data/") && !strings.HasPrefix(out, "/var/run/tau/") {
			return fmt.Errorf("metrics.offload.out %q must be under /data or /var/run/tau", m.Offload.Out)
		}
	}
	_, err = ResolveMetricsOffloadDeliveryMode(m.Offload.DeliveryMode)
	if err != nil {
		return err
	}
	if runtime != MetricsOffloadRuntimeCollectorV1 {
		return fmt.Errorf("metrics.offload.runtime must be %q", MetricsOffloadRuntimeCollectorV1)
	}
	if !m.Offload.Enabled {
		return nil
	}
	if len(m.History) == 0 {
		return fmt.Errorf("metrics.history requires at least one JSONL path when metrics.offload.enabled is true")
	}
	projectID := strings.TrimSpace(experimentConfig.Project)
	if projectID == "" {
		return fmt.Errorf("experiment.project is required when metrics.offload.enabled is true")
	}
	experimentID := experimentConfig.resolvedID()
	if experimentID == "" {
		return fmt.Errorf("experiment.name is required when metrics.offload.enabled is true")
	}
	if err := exptelemetry.ValidateID("project", projectID); err != nil {
		return fmt.Errorf("experiment.project: %w", err)
	}
	if err := exptelemetry.ValidateID("experiment", experimentID); err != nil {
		return fmt.Errorf("experiment.name: %w", err)
	}
	if groupID := strings.TrimSpace(experimentConfig.Group); groupID != "" {
		if err := exptelemetry.ValidateID("group", groupID); err != nil {
			return fmt.Errorf("experiment.group: %w", err)
		}
	}
	if m.Offload.ADXMaxAttempts < 0 || m.Offload.ADXMaxAttempts > MetricsOffloadMaxADXAttempts {
		return fmt.Errorf("metrics.offload.adx_max_attempts must be between 0 and %d", MetricsOffloadMaxADXAttempts)
	}
	var retryBackoff, finalStatusTimeout time.Duration
	for field, value := range map[string]struct {
		raw    string
		target *time.Duration
	}{
		"adx_retry_backoff":        {raw: m.Offload.ADXRetryBackoff, target: &retryBackoff},
		"adx_final_status_timeout": {raw: m.Offload.ADXFinalStatusTimeout, target: &finalStatusTimeout},
	} {
		if strings.TrimSpace(value.raw) == "" {
			continue
		}
		parsed, err := time.ParseDuration(value.raw)
		if err != nil || parsed <= 0 {
			return fmt.Errorf("metrics.offload.%s must be a positive duration (got %q)", field, value.raw)
		}
		*value.target = parsed
	}
	if _, err := MetricsOffloadTerminalDrainTimeout(
		m.Offload.ADXMaxAttempts,
		retryBackoff,
		finalStatusTimeout,
	); err != nil {
		return fmt.Errorf("metrics.offload: %w", err)
	}
	return nil
}

func MetricsOffloadTerminalDrainTimeout(maxAttempts int, retryBackoff, finalStatusTimeout time.Duration) (time.Duration, error) {
	return offloadcontract.TerminalDrainTimeout(maxAttempts, retryBackoff, finalStatusTimeout)
}

func ResolveMetricsOffloadRuntime(value string) (string, error) {
	switch value {
	case "":
		return MetricsOffloadRuntimeCollectorV1, nil
	case MetricsOffloadRuntimeCollectorV1:
		return MetricsOffloadRuntimeCollectorV1, nil
	default:
		return "", fmt.Errorf(
			"metrics.offload.runtime %q is unsupported (supported: %s)",
			value,
			MetricsOffloadRuntimeCollectorV1,
		)
	}
}

func ResolveMetricsOffloadDeliveryMode(value string) (string, error) {
	switch strings.TrimSpace(value) {
	case "":
		return MetricsOffloadDeliveryADXRequired, nil
	case MetricsOffloadDeliveryADXRequired:
		return MetricsOffloadDeliveryADXRequired, nil
	default:
		return "", fmt.Errorf(
			"metrics.offload.delivery_mode must be %q (got %q)",
			MetricsOffloadDeliveryADXRequired,
			value,
		)
	}
}

func ValidateMetricsOffloadRuntimeImage(runtime, image string) error {
	if _, err := ResolveMetricsOffloadRuntime(runtime); err != nil {
		return err
	}
	return ValidateMetricsOffloadImage(image)
}

func ValidateMetricsOffloadImage(image string) error {
	image = strings.TrimSpace(image)
	if image == "" {
		return fmt.Errorf("metrics offload image is required when metrics offload is enabled")
	}
	if strings.ContainsAny(image, " \t\r\n") {
		return fmt.Errorf("metrics offload image must not contain whitespace")
	}
	if strings.Contains(image, "@sha256:") {
		return nil
	}
	lastSlash := strings.LastIndex(image, "/")
	lastColon := strings.LastIndex(image, ":")
	if lastColon <= lastSlash || lastColon == len(image)-1 {
		return fmt.Errorf("metrics offload image %q must include an explicit non-latest tag or @sha256 digest", image)
	}
	if strings.EqualFold(image[lastColon+1:], "latest") {
		return fmt.Errorf("metrics offload image must not use the unpinned :latest tag")
	}
	return nil
}

var TauEnvAllowed = []string{
	"TAU_RESUME_FROM",
	"TAU_RETRY_ATTEMPT",
	"TAU_RETRY_MAX",
	"TAU_RETRY_REASON",
}

var reservedEnvKeys = map[string]bool{
	"MASTER_ADDR": true,
	"MASTER_PORT": true,
}

func ReservedTauEnvKey(name string) bool {
	if !strings.HasPrefix(strings.ToUpper(name), "TAU_") {
		return false
	}
	return !slices.Contains(TauEnvAllowed, name)
}

func ReservedTauEnvKeyError(name string) error {
	return fmt.Errorf("env %q is reserved: Tau owns the TAU_ namespace; the only TAU_ keys you can set are %s", name, strings.Join(TauEnvAllowed, ", "))
}

func (r Runtime) ValidateReservedEnvKeys(allowNCCLOverride bool) error {
	if len(r.Env) == 0 && len(r.EnvSecret) == 0 {
		return nil
	}
	var conflicts []string
	collect := func(name string) {
		upper := strings.ToUpper(name)
		switch {
		case reservedEnvKeys[upper], ReservedTauEnvKey(name):
			conflicts = append(conflicts, name)
		case !allowNCCLOverride && strings.HasPrefix(upper, "NCCL_"):
			conflicts = append(conflicts, name)
		}
	}
	for name := range r.Env {
		collect(name)
	}
	for name := range r.EnvSecret {
		collect(name)
	}
	if len(conflicts) == 0 {
		return nil
	}
	sort.Strings(conflicts)
	return fmt.Errorf("runtime.env contains Tau-managed keys that cannot be overridden: %s; remove them from runtime.env (settable TAU_ keys: %s)", strings.Join(conflicts, ", "), strings.Join(TauEnvAllowed, ", "))
}

func ValidateLiteralEnvPayloads(env map[string]string) error {
	total := 0
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		value := env[name]
		valueBytes := len(value)
		if valueBytes > MaxLiteralEnvValueBytes {
			return fmt.Errorf(
				"literal environment variable %q is %d bytes; maximum is %d bytes: publish source or artifacts once and reference a digest-pinned OCI image with run.source instead of embedding content in environment variables",
				name,
				valueBytes,
				MaxLiteralEnvValueBytes,
			)
		}
		total += len(name) + 1 + valueBytes + 1
	}
	if total > MaxLiteralEnvTotalBytes {
		return fmt.Errorf(
			"literal environment payload is %d bytes; maximum is %d bytes: publish source or artifacts once and reference a digest-pinned OCI image with run.source instead of embedding content in environment variables",
			total,
			MaxLiteralEnvTotalBytes,
		)
	}
	return nil
}

const (
	EngineJob    = "job"
	EngineRayJob = "rayjob"
)

var engineAliases = map[string]string{
	"":           "",
	EngineJob:    EngineJob,
	"ray":        EngineRayJob,
	EngineRayJob: EngineRayJob,
}

func NormalizeEngine(engine string) (string, error) {
	raw := strings.ToLower(strings.TrimSpace(engine))
	normalized, ok := engineAliases[raw]
	if !ok {
		return "", fmt.Errorf("engine %q is not valid; use job or rayjob", raw)
	}
	return normalized, nil
}

func (c Config) ValidateExecution(engine string) error {
	var err error
	engine, err = NormalizeEngine(engine)
	if err != nil {
		return err
	}
	if err := topology.ValidatePodPreemptionPolicy(c.Policy.PodPreemptionPolicy); err != nil {
		return err
	}
	if c.Policy.PodPreemptionPolicy != "" && (c.Workflow.File != "" || c.LooksLikeManagedWorkflow()) {
		return fmt.Errorf("policy.pod_preemption_policy requires direct Job or RayJob dispatch")
	}
	if err := ValidateContainerWorkingDir(c.Runtime.WorkingDir); err != nil {
		return err
	}
	if err := ValidateShmSize(c.Runtime.ShmSize); err != nil {
		return err
	}
	if c.Runtime.ShmSize != "" && (c.Workflow.File != "" || c.LooksLikeManagedWorkflow()) {
		return fmt.Errorf("runtime.shm_size requires direct Job or RayJob dispatch and cannot be used with workflow.file")
	}
	if c.Run.TTLSecondsAfterFinished != nil {
		if *c.Run.TTLSecondsAfterFinished <= 0 {
			return fmt.Errorf("run.ttl_seconds_after_finished must be > 0")
		}
		if *c.Run.TTLSecondsAfterFinished > MaxTTLSecondsAfterFinished {
			return fmt.Errorf(
				"run.ttl_seconds_after_finished must be <= %d (Kubernetes int32 maximum)",
				MaxTTLSecondsAfterFinished,
			)
		}
		if c.Workflow.File != "" || c.LooksLikeManagedWorkflow() {
			return fmt.Errorf("run.ttl_seconds_after_finished requires direct Job or RayJob dispatch and cannot be used with workflow.file")
		}
	}
	if strings.TrimSpace(c.Runtime.WorkingDir) != "" {
		if c.Workflow.File != "" || c.LooksLikeManagedWorkflow() {
			return fmt.Errorf("runtime.working_dir requires direct Job dispatch and cannot be used with workflow.file")
		}
		if engine != "job" {
			return fmt.Errorf("runtime.working_dir requires engine: job")
		}
		if c.Run.Source != nil {
			return fmt.Errorf("runtime.working_dir and run.source cannot be used together; run.source fixes the container working directory at %s", SourceMountPath)
		}
		if strings.TrimSpace(c.Run.WorkingDir) != "" {
			return fmt.Errorf("runtime.working_dir and run.working_dir cannot be used together; runtime.working_dir sets a Job container path while run.working_dir ships a local project through Ray")
		}
	}
	if c.Run.Source != nil {
		if c.Workflow.File != "" || c.LooksLikeManagedWorkflow() {
			return fmt.Errorf("run.source requires direct Job dispatch and cannot be used with workflow.file")
		}
		if engine != "job" {
			return fmt.Errorf("run.source requires engine: job")
		}
		if strings.TrimSpace(c.Run.WorkingDir) != "" {
			return fmt.Errorf("run.source and run.working_dir cannot be used together")
		}
		if err := validateSourceDirExcludes(c.Run.Source, c.Run.WorkingDirExcludes); err != nil {
			return err
		}
		entrypoint := firstNonEmpty(c.Run.Entrypoint, c.Run.Script, c.Entrypoint, c.Script)
		if err := c.Run.Source.ValidateEntrypoint(entrypoint); err != nil {
			return err
		}
	}
	if len(c.Storage.ImageAssets) > 0 {
		if c.Workflow.File != "" || c.LooksLikeManagedWorkflow() {
			return fmt.Errorf("storage.image_assets requires direct Job dispatch and cannot be used with workflow.file")
		}
		if engine != "job" {
			return fmt.Errorf("storage.image_assets requires engine: job")
		}
	}
	if c.Runtime.RDMA.Enabled && c.Workflow.File != "" {
		return fmt.Errorf("runtime.rdma cannot be set with workflow.file; configure runtime.rdma in the referenced managed manifest")
	}
	var launcher string
	if c.Execution.Launcher != nil {
		launcher = strings.ToLower(strings.TrimSpace(*c.Execution.Launcher))
	}

	if c.Execution.Nodes != nil && *c.Execution.Nodes < 1 {
		return fmt.Errorf("execution.nodes must be >= 1 (got %d)", *c.Execution.Nodes)
	}

	switch engine {
	case EngineJob:
		switch launcher {
		case "", "python", "torchrun":
		case "ray-train", "ray-tune":
			return fmt.Errorf("execution.launcher %q requires engine: rayjob (needs a Ray cluster); got engine: job", launcher)
		default:
			return fmt.Errorf("execution.launcher %q is not valid for engine: job; use python or torchrun", launcher)
		}
	case EngineRayJob:
		switch launcher {
		case "", "ray-train", "ray-tune":
		case "torchrun":
			return fmt.Errorf("execution.launcher torchrun is for engine: job; Ray Train manages distributed init via TorchConfig")
		case "python":
			return fmt.Errorf("execution.launcher python is for engine: job; use ray-train for engine: rayjob")
		default:
			return fmt.Errorf("execution.launcher %q is not valid for engine: rayjob; use ray-train or ray-tune", launcher)
		}
		if c.Execution.Nodes != nil && *c.Execution.Nodes > 1 {
			return fmt.Errorf("execution.nodes is for engine: job; use compute.workers for RayJob pod count")
		}
	case "":
		switch launcher {
		case "", "python", "torchrun":
		case "ray-train", "ray-tune":
			return fmt.Errorf("execution.launcher %q requires engine: rayjob; set engine: rayjob explicitly", launcher)
		default:
			return fmt.Errorf("execution.launcher %q is not valid; use python, torchrun (engine: job) or ray-train, ray-tune (engine: rayjob)", launcher)
		}
	}

	if c.Policy.ClearNodeSelector {
		switch {
		case c.Workflow.File != "" || c.LooksLikeManagedWorkflow():
			return fmt.Errorf("policy.clear_node_selector requires native job dispatch; managed workflow dispatch cannot clear profile/topology node selectors")
		case engine == EngineRayJob:
			return fmt.Errorf("policy.clear_node_selector requires engine: job; RayJobs cannot clear profile/topology node selectors")
		}
	}

	if c.Execution.ProcessesPerNode != nil && *c.Execution.ProcessesPerNode > 1 && launcher != "torchrun" {
		return fmt.Errorf("execution.processes_per_node > 1 requires execution.launcher: torchrun")
	}

	hasTuneFields := c.Execution.Metric != "" || c.Execution.Mode != "" ||
		c.Execution.NumSamples != nil || c.Execution.MaxConcurrentTrials != nil
	if hasTuneFields && launcher != "ray-tune" {
		return fmt.Errorf("execution.metric/mode/num_samples/max_concurrent_trials require execution.launcher: ray-tune")
	}
	if launcher == "ray-tune" {
		if c.Execution.Metric == "" {
			return fmt.Errorf("execution.metric is required for launcher: ray-tune")
		}
		if len(c.Execution.Configs) == 0 {
			return fmt.Errorf("execution.configs is required for launcher: ray-tune (defines the search space)")
		}
		switch strings.ToLower(c.Execution.Mode) {
		case "", "min", "max":
		default:
			return fmt.Errorf("execution.mode must be min or max, got %q", c.Execution.Mode)
		}
	}

	return c.validateConfigs(engine, launcher)
}

var torchrunDenylist = map[string]bool{
	"standalone":     true,
	"nnodes":         true,
	"nproc-per-node": true,
	"node-rank":      true,
	"rdzv-backend":   true,
	"rdzv-endpoint":  true,
	"rdzv-id":        true,
	"master-addr":    true,
	"master-port":    true,
	"module":         true,
	"no-python":      true,
	"run-path":       true,
}

var rayTrainAllowedSections = map[string]bool{
	"torch_config":   true,
	"scaling_config": true,
	"failure_config": true,
}

var rayTrainScalingDenylist = map[string]bool{
	"num_workers":          true,
	"resources_per_worker": true,
}

func (c Config) validateConfigs(engine, launcher string) error {
	if len(c.Execution.Configs) == 0 {
		return nil
	}

	effectiveLauncher := launcher
	if effectiveLauncher == "" {
		switch engine {
		case EngineRayJob:
			effectiveLauncher = "ray-train"
		default:
			effectiveLauncher = "python"
		}
	}

	switch effectiveLauncher {
	case "torchrun":
		return validateTorchrunConfigs(c.Execution.Configs)
	case "python":
		return validateJobConfigs(c.Execution.Configs)
	case "ray-train":
		return validateRayTrainConfigs(c.Execution.Configs)
	case "ray-tune":
		return nil
	}
	return nil
}

func validateTorchrunConfigs(configs map[string]any) error {
	seen := make(map[string]string)
	for key, val := range configs {
		if err := validateConfigKey(key); err != nil {
			return fmt.Errorf("execution.configs: %w", err)
		}
		if err := validateConfigScalarValue(key, val); err != nil {
			return fmt.Errorf("execution.configs: %w", err)
		}
		canonical := strings.ReplaceAll(strings.ToLower(key), "_", "-")
		if torchrunDenylist[canonical] {
			return fmt.Errorf("execution.configs: %q is a Tau-managed torchrun flag and cannot be overridden", key)
		}
		if prev, ok := seen[canonical]; ok {
			return fmt.Errorf("execution.configs: %q and %q are the same flag (canonical: --%s)", prev, key, canonical)
		}
		seen[canonical] = key
	}
	return nil
}

func validateJobConfigs(configs map[string]any) error {
	for key, val := range configs {
		if err := validateConfigKey(key); err != nil {
			return fmt.Errorf("execution.configs: %w", err)
		}
		if err := validateConfigScalarValue(key, val); err != nil {
			return fmt.Errorf("execution.configs: %w", err)
		}
	}
	return nil
}

func validateRayTrainConfigs(configs map[string]any) error {
	for section := range configs {
		if !rayTrainAllowedSections[section] {
			return fmt.Errorf("execution.configs: %q is not a valid Ray Train config section; use torch_config, scaling_config, or failure_config", section)
		}
		sectionMap, ok := configs[section].(map[string]any)
		if !ok {
			return fmt.Errorf("execution.configs.%s must be a map, not a scalar or list", section)
		}
		if section == "scaling_config" {
			for field := range sectionMap {
				if rayTrainScalingDenylist[field] {
					return fmt.Errorf("execution.configs.scaling_config.%s is Tau-managed (derived from compute.workers × gpus_per_worker); remove it", field)
				}
			}
		}
	}
	return nil
}

var configKeyRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

func validateConfigKey(key string) error {
	if !configKeyRE.MatchString(key) {
		return fmt.Errorf("key %q is invalid; must match [A-Za-z0-9][A-Za-z0-9_.-]*", key)
	}
	return nil
}

func validateConfigScalarValue(key string, val any) error {
	if val == nil {
		return fmt.Errorf("key %q has null value; use empty string for a bare flag", key)
	}
	switch val.(type) {
	case string, int, int64, float64, bool:
		return nil
	}
	return fmt.Errorf("key %q has non-scalar value (type %T); only string, int, float, and bool are allowed", key, val)
}

func (r Runtime) ValidateEnvSecrets() error {
	if len(r.EnvSecret) == 0 {
		return nil
	}
	for name := range r.EnvSecret {
		if _, ok := r.Env[name]; ok {
			return fmt.Errorf("runtime.env_secret.%s conflicts with runtime.env.%s; set each env var in only one place", name, name)
		}
	}
	_, err := r.EnvSecretVars()
	return err
}

func (r Runtime) EnvSecretVars() ([]envspec.Var, error) {
	if len(r.EnvSecret) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(r.EnvSecret))
	for name := range r.EnvSecret {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	out := make([]envspec.Var, 0, len(keys))
	for _, name := range keys {
		ref, err := envspec.ParseSecretKeyRefSpec(r.EnvSecret[name])
		if err != nil {
			return nil, fmt.Errorf("runtime.env_secret.%s: %w", name, err)
		}
		out = append(out, envspec.Secret(name, ref.Name, ref.Key))
	}
	if err := envspec.Validate(out); err != nil {
		return nil, fmt.Errorf("runtime.env_secret: %w", err)
	}
	return out, nil
}

func (r Runtime) ValidateEnvKV() error {
	if len(r.EnvKV) == 0 {
		return nil
	}
	for name := range r.EnvKV {
		if _, ok := r.Env[name]; ok {
			return fmt.Errorf("runtime.env_kv.%s conflicts with runtime.env.%s; set each env var in only one place", name, name)
		}
		if _, ok := r.EnvSecret[name]; ok {
			return fmt.Errorf("runtime.env_kv.%s conflicts with runtime.env_secret.%s; set each env var in only one place", name, name)
		}
	}
	return nil
}

func (c Config) LooksLikeManagedWorkflow() bool {
	return c.SchemaVersion != nil && firstNonEmpty(c.Run.Engine, c.Engine) == ""
}

func rawLooksLikeManagedWorkflow(raw []byte) (bool, error) {
	var probe struct {
		SchemaVersion any    `yaml:"schema_version"`
		Engine        string `yaml:"engine"`
		Run           struct {
			Engine string `yaml:"engine"`
		} `yaml:"run"`
	}
	if err := yaml.Unmarshal(raw, &probe); err != nil {
		return false, err
	}
	return probe.SchemaVersion != nil && firstNonEmpty(probe.Run.Engine, probe.Engine) == "", nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func rejectRemovedEvalFields(raw []byte, source string) error {
	var probe struct {
		Task string         `yaml:"task"`
		Eval map[string]any `yaml:"eval"`
		Run  struct {
			Task string `yaml:"task"`
		} `yaml:"run"`
	}
	if err := yaml.Unmarshal(raw, &probe); err != nil {
		return nil
	}
	task := strings.ToLower(strings.TrimSpace(firstNonEmpty(probe.Run.Task, probe.Task)))
	_, hasHarness := probe.Eval["harness"]
	_, hasModel := probe.Eval["model"]
	if task != "eval" && !hasHarness && !hasModel {
		return nil
	}
	return fmt.Errorf(`validate %s: task: eval, eval.harness, and eval.model were removed; evaluation is an ordinary run.
Drop task/eval.harness/eval.model from the config, keep engine: job, and pass the checkpoint and
results paths to your image through runtime.env, for example:

  runtime:
    env:
      MODEL_PATH: /data/checkpoints/my-7b
      RESULTS_PATH: /data/evals/mmlu.json

Keep storage.output pointing at the same results path so tau run get can
retrieve it`, source)
}
