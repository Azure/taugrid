// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/Azure/taugrid/cli/internal/metricsoffload"
	"github.com/Azure/taugrid/cli/internal/storage"
	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/core/exptelemetry"
	"github.com/Azure/taugrid/core/runconfig"
	"github.com/Azure/taugrid/core/workloadmeta"
	"k8s.io/apimachinery/pkg/runtime"
)

type metricsOffloadIdentityStatus uint8

const (
	metricsOffloadIdentityNone metricsOffloadIdentityStatus = iota
	metricsOffloadIdentityInherited
	metricsOffloadIdentityMissingWorkspace
	metricsOffloadIdentityServiceAccountMismatch
)

type metricsOffloadIdentityResolution struct {
	status        metricsOffloadIdentityStatus
	effectiveSA   string
	workspaceSA   string
	workspaceName string
}

type tauClusterMetricsOffloadTransport struct {
	Spec tauworkspace.TauClusterSpec `json:"spec"`
}

func cloneBoolPtr(value *bool) *bool {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func cloneWorkspaceMetricsOffload(value *tauworkspace.WorkspaceMetricsOffloadOverride) *tauworkspace.WorkspaceMetricsOffloadOverride {
	if value == nil {
		return nil
	}
	copied := *value
	copied.Enabled = cloneBoolPtr(value.Enabled)
	return &copied
}

func cloneWorkspaceWorkloadIdentity(value *tauworkspace.WorkspaceWorkloadIdentity) *tauworkspace.WorkspaceWorkloadIdentity {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func cloneClusterMetricsOffload(value *tauworkspace.TauMetricsOffloadDefaults) *tauworkspace.TauMetricsOffloadDefaults {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func decodeClusterMetricsOffloadDefaults(object map[string]any) (*tauworkspace.TauMetricsOffloadDefaults, error) {
	if object == nil {
		return nil, nil
	}
	var decoded tauClusterMetricsOffloadTransport
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object, &decoded); err != nil {
		return nil, fmt.Errorf("decode TauCluster workspaceDefaults.metricsOffload: %w", err)
	}
	return cloneClusterMetricsOffload(decoded.Spec.WorkspaceDefaults.MetricsOffload), nil
}

func effectiveMetricsOffloadDefaultsEnabled(o unresolvedRunOptions) (enabled bool, workspaceDisabled bool) {
	if o.clusterMetricsOffload != nil && o.clusterMetricsOffload.Enabled {
		enabled = true
	}
	if o.workspaceMetricsOffload != nil && o.workspaceMetricsOffload.Enabled != nil {
		enabled = *o.workspaceMetricsOffload.Enabled
		workspaceDisabled = !enabled
	}
	return enabled, workspaceDisabled
}

func resolveDirectMetricsOffloadPolicy(o resolvedDirectRunOptions) (metricsoffload.Options, metricsOffloadIdentityResolution, error) {
	var policy metricsoffload.Options

	if c := o.clusterMetricsOffload; c != nil {
		policy.Image = strings.TrimSpace(c.Image)
		policy.Out = strings.TrimSpace(c.Out)
		policy.ADXClusterURI = strings.TrimSpace(c.ADXClusterURI)
		policy.ADXDatabase = strings.TrimSpace(c.ADXDatabase)
		policy.ADXTable = strings.TrimSpace(c.ADXTable)
		policy.ADXMapping = strings.TrimSpace(c.ADXMapping)
	}

	if w := o.workspaceMetricsOffload; w != nil {
		if value := strings.TrimSpace(w.Image); value != "" {
			policy.Image = value
		}
		if value := strings.TrimSpace(w.Out); value != "" {
			policy.Out = value
		}
		if value := strings.TrimSpace(w.ADXClusterURI); value != "" {
			policy.ADXClusterURI = value
		}
		if value := strings.TrimSpace(w.ADXDatabase); value != "" {
			policy.ADXDatabase = value
		}
		if value := strings.TrimSpace(w.ADXTable); value != "" {
			policy.ADXTable = value
		}
		if value := strings.TrimSpace(w.ADXMapping); value != "" {
			policy.ADXMapping = value
		}
	}

	identity := metricsOffloadIdentityResolution{
		effectiveSA:   strings.TrimSpace(o.serviceAccountName),
		workspaceName: strings.TrimSpace(o.workspace),
	}
	wsClientID := ""
	if o.workspaceWorkloadIdentity != nil {
		identity.workspaceSA = strings.TrimSpace(o.workspaceWorkloadIdentity.ServiceAccountName)
		wsClientID = strings.TrimSpace(o.workspaceWorkloadIdentity.ClientID)
	}
	wsOverrideClientID := ""
	if o.workspaceMetricsOffload != nil {
		wsOverrideClientID = strings.TrimSpace(o.workspaceMetricsOffload.ADXClientID)
	}
	switch {
	case identity.workspaceSA == "":
		identity.status = metricsOffloadIdentityMissingWorkspace
	case identity.effectiveSA != identity.workspaceSA:
		identity.status = metricsOffloadIdentityServiceAccountMismatch
	default:
		if inherited := firstNonEmpty(wsOverrideClientID, wsClientID); inherited != "" {
			policy.ADXClientID = inherited
			identity.status = metricsOffloadIdentityInherited
		} else {
			identity.status = metricsOffloadIdentityMissingWorkspace
		}
	}

	if value := strings.TrimSpace(o.metricsOffloadRuntime); value != "" {
		policy.Runtime = value
	}
	if value := strings.TrimSpace(o.metricsOffloadImage); value != "" {
		policy.Image = value
	}
	if value := strings.TrimSpace(o.metricsOffloadOut); value != "" {
		policy.Out = value
	}
	if value := strings.TrimSpace(o.metricsOffloadDeliveryMode); value != "" {
		policy.DeliveryMode = value
	}
	if value := strings.TrimSpace(o.metricsOffloadADXClusterURI); value != "" {
		policy.ADXClusterURI = value
	}
	if value := strings.TrimSpace(o.metricsOffloadADXDatabase); value != "" {
		policy.ADXDatabase = value
	}
	if value := strings.TrimSpace(o.metricsOffloadADXTable); value != "" {
		policy.ADXTable = value
	}
	if value := strings.TrimSpace(o.metricsOffloadADXMapping); value != "" {
		policy.ADXMapping = value
	}
	if value := strings.TrimSpace(o.metricsOffloadADXClientID); value != "" {
		policy.ADXClientID = value
	}
	policy.ADXMaxAttempts = o.metricsOffloadADXMaxAttempts
	if raw := strings.TrimSpace(o.metricsOffloadADXRetryBackoff); raw != "" {
		value, err := time.ParseDuration(raw)
		if err != nil || value <= 0 {
			return metricsoffload.Options{}, identity, fmt.Errorf("metrics.offload.adx_retry_backoff must be a positive duration (got %q)", raw)
		}
		policy.ADXRetryBackoff = value
	}
	if raw := strings.TrimSpace(o.metricsOffloadADXFinalStatusTimeout); raw != "" {
		value, err := time.ParseDuration(raw)
		if err != nil || value <= 0 {
			return metricsoffload.Options{}, identity, fmt.Errorf("metrics.offload.adx_final_status_timeout must be a positive duration (got %q)", raw)
		}
		policy.ADXFinalStatusTimeout = value
	}
	if err := applyDirectMetricsOffloadEnvPolicy(&policy); err != nil {
		return metricsoffload.Options{}, identity, err
	}
	return policy, identity, nil
}

func resolveMetricsOffloadInheritance(o unresolvedRunOptions, runName string) (unresolvedRunOptions, string) {
	if strings.TrimSpace(o.file) != "" {
		return o, ""
	}
	if o.metricsOffloadEnabledExplicit != nil {
		o.metricsOffloadEnabled = *o.metricsOffloadEnabledExplicit
		return o, ""
	}
	if o.metricsOffloadEnabled {
		return o, ""
	}
	if len(o.metricsHistory) == 0 {
		return o, ""
	}
	if strings.TrimSpace(o.workloadProfileSnapshot) != "" {
		return o, "metrics.history is set, but metrics offload was not auto-enabled because offline workload_profile_snapshot runs have no live TauCluster or TauWorkspace defaults; set metrics.offload.enabled: false to silence"
	}

	defaultsEnabled, workspaceDisabled := effectiveMetricsOffloadDefaultsEnabled(o)
	if !defaultsEnabled {
		if workspaceDisabled {
			return o, fmt.Sprintf(
				"metrics.history is set, but metrics offload is disabled by TauWorkspace %q defaults; set metrics.offload.enabled: false to silence or true to override",
				o.workspace,
			)
		}
		return o, "metrics.history is set, but metrics offload was not auto-enabled because TauCluster workspaceDefaults.metricsOffload is not enabled; set metrics.offload.enabled: false to silence"
	}

	engine, err := resolveDirectRunEngine(o)
	if err != nil {
		return o, fmt.Sprintf("metrics.history is set, but metrics offload was not auto-enabled: %v", err)
	}
	if engine == directRunEngineJob && o.nodes > 1 {
		return o, "metrics.history is set, but metrics offload was not auto-enabled because multi-node Indexed Jobs (execution.nodes > 1) are not supported; set metrics.offload.enabled: false to silence"
	}
	if strings.TrimSpace(o.script) == "" {
		return o, "metrics.history is set, but metrics offload was not auto-enabled because run.entrypoint is required; set metrics.offload.enabled: false to silence"
	}
	if strings.TrimSpace(o.workspace) == "" {
		return o, "metrics.history is set, but metrics offload was not auto-enabled because no TauWorkspace was resolved; set metrics.offload.enabled: false to silence"
	}
	if reason := validateAutoEnableExperimentMetadata(o.experiment); reason != "" {
		return o, fmt.Sprintf("metrics.history is set, but metrics offload was not auto-enabled: %s; set metrics.offload.enabled: false to silence", reason)
	}
	if !directRunHasWritableDurableOutput(o, engine, runName) {
		return o, "metrics.history is set, but metrics offload was not auto-enabled because storage.output requires a writable PVC mounted under /data; set metrics.offload.enabled: false to silence"
	}

	policy, identity, err := resolveDirectMetricsOffloadPolicy(resolveDirectRunOptions(o))
	if err != nil {
		return o, fmt.Sprintf("metrics.history is set, but metrics offload was not auto-enabled: %v", err)
	}
	rt, err := metricsoffload.ResolveRuntime(policy.Runtime)
	if err != nil {
		return o, fmt.Sprintf("metrics.history is set, but metrics offload was not auto-enabled: %v", err)
	}
	if _, err := metricsoffload.ResolveDeliveryMode(policy.DeliveryMode); err != nil {
		return o, fmt.Sprintf("metrics.history is set, but metrics offload was not auto-enabled: %v", err)
	}
	if err := runconfig.ValidateMetricsOffloadOut(policy.Out); err != nil {
		return o, fmt.Sprintf("metrics.history is set, but metrics offload was not auto-enabled: %v", err)
	}
	if _, err := metricsoffload.TerminalDrainTimeout(
		policy.ADXMaxAttempts,
		policy.ADXRetryBackoff,
		policy.ADXFinalStatusTimeout,
	); err != nil {
		return o, fmt.Sprintf("metrics.history is set, but metrics offload was not auto-enabled: %v", err)
	}
	if strings.TrimSpace(policy.Image) != "" {
		if err := metricsoffload.ValidateRuntimeImage(rt, policy.Image); err != nil {
			return o, fmt.Sprintf("metrics.history is set, but metrics offload was not auto-enabled: %v", err)
		}
	}

	var missing []string
	if strings.TrimSpace(policy.Image) == "" {
		missing = append(missing, "image")
	}
	if strings.TrimSpace(policy.ADXClusterURI) == "" {
		missing = append(missing, "adx_cluster_uri")
	}
	if strings.TrimSpace(policy.ADXDatabase) == "" {
		missing = append(missing, "adx_database")
	}
	if strings.TrimSpace(policy.ADXClientID) == "" {
		if len(missing) == 0 {
			switch identity.status {
			case metricsOffloadIdentityServiceAccountMismatch:
				return o, fmt.Sprintf(
					"metrics.history is set, but metrics offload was not auto-enabled because --service-account %q does not match TauWorkspace %q workloadIdentity.serviceAccountName %q (workspace clientId was not inherited); set metrics.offload.adx_client_id explicitly or metrics.offload.enabled: false",
					identity.effectiveSA,
					identity.workspaceName,
					identity.workspaceSA,
				)
			case metricsOffloadIdentityMissingWorkspace:
				return o, fmt.Sprintf(
					"metrics.history is set, but metrics offload was not auto-enabled because TauWorkspace %q is missing workloadIdentity (serviceAccountName/clientId) for adx_client_id; configure spec.workloadIdentity or set metrics.offload.enabled: false",
					identity.workspaceName,
				)
			}
		}
		missing = append(missing, "adx_client_id")
	}
	if len(missing) > 0 {
		return o, fmt.Sprintf(
			"metrics.history is set, but metrics offload was not auto-enabled because required field(s) are missing: %s; configure TauCluster/TauWorkspace defaults or set metrics.offload.enabled: false",
			strings.Join(missing, ", "),
		)
	}

	o.metricsOffloadEnabled = true
	return o, ""
}

func validateAutoEnableExperimentMetadata(exp runExperimentMetadata) string {
	projectID := strings.TrimSpace(exp.Project)
	if projectID == "" {
		return "experiment.project is required"
	}
	experimentID := strings.TrimSpace(exp.ExperimentID)
	if experimentID == "" {
		return "experiment.name is required"
	}
	if err := exptelemetry.ValidateID("project", projectID); err != nil {
		return fmt.Sprintf("experiment.project: %v", err)
	}
	if err := exptelemetry.ValidateID("experiment", experimentID); err != nil {
		return fmt.Sprintf("experiment.name: %v", err)
	}
	if groupID := strings.TrimSpace(exp.RunGroupID); groupID != "" {
		if err := exptelemetry.ValidateID("group", groupID); err != nil {
			return fmt.Sprintf("experiment.group: %v", err)
		}
	}
	return ""
}

func directRunHasWritableDurableOutput(o unresolvedRunOptions, engine directRunEngine, runName string) bool {
	var (
		annotations    map[string]string
		outputDir      string
		outputWritable bool
		err            error
	)
	switch engine {
	case directRunEngineJob:
		effectiveOutput := o.output
		if effectiveOutput == "" && firstNonEmpty(o.dataPVC, o.resultPVC) != "" {
			effectiveOutput = defaultRunOutputPath(runName)
		}
		pvcMount, volumes, volumeMounts, storageErr := resolveRunJobStorage(resolveRunJobOptions(o))
		if storageErr != nil {
			return false
		}
		annotations, outputDir, outputWritable, err = buildRunJobOutputAnnotations(runName, effectiveOutput, pvcMount, volumes, volumeMounts)
	case directRunEngineRayJob:
		dataPVC, flagErr := cleanStorageFlag("storage.data_pvc", firstNonEmpty(o.dataPVC, o.resultPVC))
		if flagErr != nil {
			return false
		}
		annotations, outputDir, outputWritable, err = buildPrimaryPVCOutputAnnotations(runName, o.output, dataPVC)
	default:
		return false
	}
	if err != nil {
		return false
	}
	outputDir = path.Clean(strings.TrimSpace(outputDir))
	return outputWritable &&
		strings.TrimSpace(annotations[workloadmeta.AnnotationResultPVC]) != "" &&
		outputDir != "." &&
		(outputDir == storage.DurableRoot || strings.HasPrefix(outputDir, storage.DurableRoot+"/"))
}
