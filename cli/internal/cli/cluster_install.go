// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/Azure/taugrid/cli/internal/installationcheck"
)

const (
	defaultTauGridRelease      = "taugrid"
	defaultTauGridNamespace    = "tau-system"
	defaultTauGridChartVersion = "0.4.10"
	defaultTauGridChart        = "oci://mcr.microsoft.com/aks/ai-runtime/helm/taugrid"
)

type clusterInstallSpec struct {
	KubeContext      string
	Release          string
	Namespace        string
	KueueNamespace   string
	KubeRayNamespace string
	Chart            string
	Version          string
	Timeout          string
	ValuesFiles      []string
	SetValues        []string
	SetString        []string
	CreateNS         bool
	Wait             bool
	Atomic           bool
	DryRun           bool
	DependencyUp     bool
	BYOKueue         bool
	BYOKubeRay       bool
	NoBaselineQueue  bool
	NoGPUMonitoring  bool
}

func newClusterInstallCmd() *cobra.Command {
	spec := clusterInstallSpec{
		Release:      defaultTauGridRelease,
		Namespace:    defaultTauGridNamespace,
		Chart:        defaultTauGridChart,
		Version:      defaultTauGridChartVersion,
		Timeout:      "15m",
		CreateNS:     true,
		Wait:         false,
		Atomic:       false,
		DependencyUp: true,
	}
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Install or upgrade the TauGrid Helm distribution",
		Args:  cobra.NoArgs,
		Long: `Install the versioned TauGrid distribution on an existing Kubernetes cluster.

The chart owns cluster-scoped installation state: Kueue, KubeRay, Tau APIs,
tau-core-controller, and the portable baseline queue.
On upgrade, Tau updates its own CRDs from the selected chart before running
Helm. Existing custom resources are retained; Helm rollback does not revert
these CRD updates. Third-party CRD migrations remain platform-owned.
Tau does not apply lane manifests, create PVCs, label nodes, or create workload
identity resources directly. Create a TauWorkspace after installation; the
controller reconciles its namespace, access, LocalQueue, and optional
ServiceAccount.

Storage-backed workloads must name an existing PVC in their target namespace.
The platform pre-provisions and owns that claim, its StorageClass, CSI setup,
cloud storage, access policy, and lifecycle outside TauGrid.`,
		Example: `  tau cluster install
  tau cluster install --dry-run
  tau cluster install --byo-kueue --no-baseline-queue --no-gpu-monitoring
  tau cluster install --namespace tau-system --set portal.enabled=false --wait`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runClusterInstall(cmd, spec)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&spec.KubeContext, "context", defaultKubeContext(), kubeContextHelp())
	flags.StringVar(&spec.Release, "release", spec.Release, "Helm release name")
	flags.StringVar(&spec.Namespace, "namespace", spec.Namespace, "namespace for all TauGrid system workloads and TauWorkspace objects")
	flags.StringVar(&spec.KueueNamespace, "kueue-namespace", "", "namespace of an existing BYO Kueue installation for readiness validation (default: kueue-system)")
	flags.StringVar(&spec.KubeRayNamespace, "kuberay-namespace", "", "namespace of an existing BYO KubeRay operator for readiness validation (auto-detected if omitted)")
	flags.StringVar(&spec.Chart, "chart", spec.Chart, "TauGrid chart reference or local chart path")
	flags.StringVar(&spec.Version, "version", spec.Version, "TauGrid chart version")
	flags.StringVar(&spec.Timeout, "timeout", spec.Timeout, "timeout for each Helm operation and the readiness wait")
	flags.StringArrayVarP(&spec.ValuesFiles, "values", "f", nil, "additional Helm values file (repeatable)")
	flags.StringArrayVar(&spec.SetValues, "set", nil, "set a Helm value (repeatable)")
	flags.StringArrayVar(&spec.SetString, "set-string", nil, "set a Helm string value (repeatable)")
	flags.BoolVar(&spec.CreateNS, "create-namespace", spec.CreateNS, "create the release namespace")
	flags.BoolVar(&spec.Wait, "wait", spec.Wait, "also run Helm's generic resource watcher before Tau's component-aware readiness validation")
	flags.BoolVar(&spec.Atomic, "atomic", spec.Atomic, "roll back on Helm failure (also enables Helm's generic watcher wait)")
	flags.BoolVar(&spec.DryRun, "dry-run", false, "summarize the chart manifests offline without contacting the cluster")
	flags.BoolVar(&spec.DependencyUp, "dependency-update", spec.DependencyUp, "update missing chart dependencies")
	flags.BoolVar(&spec.BYOKueue, "byo-kueue", false, "use an existing cluster Kueue installation instead of installing the bundled Kueue subchart (auto-detected during install when Kueue is already present)")
	flags.BoolVar(&spec.BYOKubeRay, "byo-kuberay", false, "use an existing cluster KubeRay operator instead of installing the bundled KubeRay subchart (auto-detected during install when KubeRay is already present)")
	flags.BoolVar(&spec.NoBaselineQueue, "no-baseline-queue", false, "skip creating the TauGrid baseline ClusterQueue and CPU ResourceFlavor when using BYO Kueue queues")
	flags.BoolVar(&spec.NoGPUMonitoring, "no-gpu-monitoring", false, "disable bundled GPU monitoring DaemonSets when external GPU monitoring is already installed")
	return cmd
}

func runClusterInstall(cmd *cobra.Command, spec clusterInstallSpec) error {
	if err := validateClusterInstallSpec(spec); err != nil {
		return err
	}
	validationTimeout, err := time.ParseDuration(spec.Timeout)
	if err != nil {
		return fmt.Errorf("invalid --timeout: %w", err)
	}
	if validationTimeout <= 0 {
		return fmt.Errorf("invalid --timeout: must be greater than zero")
	}
	printClusterInstallSummary(cmd, spec)
	if spec.DryRun {
		return renderClusterInstallPreview(cmd, spec)
	}
	releaseExists, err := tauGridReleaseExists(cmd, spec.KubeContext, spec.Release, spec.Namespace)
	if err != nil {
		return err
	}
	installationRunner := newInstallationCheckRunner(spec.KubeContext)
	if !spec.BYOKueue && !cmd.Flags().Changed("byo-kueue") && !setsHelmValueExplicitly(spec, "components.kueue.enabled") {
		detectedNS, found, err := installationcheck.DiscoverExternalKueueNamespace(
			cmd.Context(),
			installationRunner,
			spec.Release,
			spec.Namespace,
			spec.KueueNamespace,
		)
		if err != nil {
			return err
		}
		if found {
			fmt.Fprintf(
				cmd.OutOrStdout(),
				"Detected existing BYO Kueue controller in namespace %s; disabling bundled Kueue (components.kueue.enabled=false).\n",
				detectedNS,
			)
			spec.BYOKueue = true
			if strings.TrimSpace(spec.KueueNamespace) == "" {
				spec.KueueNamespace = detectedNS
			}
		}
	}
	if !spec.BYOKubeRay && !cmd.Flags().Changed("byo-kuberay") && !setsHelmValueExplicitly(spec, "components.kuberayOperator.enabled") {
		detectedNS, found, err := installationcheck.DiscoverExternalKubeRayNamespace(
			cmd.Context(),
			installationRunner,
			spec.Release,
			spec.Namespace,
			spec.KubeRayNamespace,
		)
		if err != nil {
			return err
		}
		if found {
			fmt.Fprintf(
				cmd.OutOrStdout(),
				"Detected existing BYO KubeRay operator in namespace %s; disabling bundled KubeRay (components.kuberayOperator.enabled=false).\n",
				detectedNS,
			)
			spec.BYOKubeRay = true
			if strings.TrimSpace(spec.KubeRayNamespace) == "" {
				spec.KubeRayNamespace = detectedNS
			}
		}
	}
	if releaseExists {
		if err := ensureSystemNamespaceMigrationSafe(cmd.Context(), installationRunner, spec.Namespace); err != nil {
			return err
		}
		if err := upgradeTauGridCRDs(cmd, installationRunner, spec); err != nil {
			return err
		}
	} else {
		hasLeftoverCRDs, err := hasExistingTauGridCRDs(cmd.Context(), installationRunner)
		if err != nil {
			return err
		}
		if hasLeftoverCRDs {
			if err := upgradeTauGridCRDs(cmd, installationRunner, spec); err != nil {
				return err
			}
		}
	}
	if err := checkExistingRayCRDsCompatible(cmd.Context(), installationRunner); err != nil {
		return err
	}
	if !releaseExists {
		if err := runClusterInstallHelm(cmd, spec, cmd.OutOrStdout(), clusterInstallBootstrapArgs(spec)); err != nil {
			return fmt.Errorf("install TauGrid control plane before queue policy: %w", err)
		}
	}
	if err := runClusterInstallHelm(cmd, spec, cmd.OutOrStdout(), clusterInstallArgs(spec)); err != nil {
		return err
	}
	disabled := disabledTauGridComponents(cmd, spec.KubeContext, spec.Release, spec.Namespace)
	if err := runTauGridInstallationValidation(
		cmd.Context(),
		installationRunner,
		installationcheck.Options{
			Release:            spec.Release,
			SystemNamespace:    spec.Namespace,
			KueueNamespace:     spec.KueueNamespace,
			KubeRayNamespace:   spec.KubeRayNamespace,
			Timeout:            validationTimeout,
			PollInterval:       defaultInstallationValidationPollInterval,
			DisabledComponents: disabled,
		},
		cmd.OutOrStdout(),
	); err != nil {
		return err
	}
	fmt.Fprintf(cmd.OutOrStdout(), `
TauGrid is installed and ready as Helm release %s in namespace %s.

Next:
  1. Create a workspace: tau workspace create --system-namespace %s --principal-name <external-group-or-team> --apply
  2. Wait for: kubectl get workspaces.tau.azure.com -n %s
  3. Before storage-backed runs, pre-provision a Bound PVC in the workspace namespace.
  4. Generate its repository with: tau workspace init-repo
  5. Give the repository to the researcher; they can run its checked-in target with: tau run train
`, spec.Release, spec.Namespace, spec.Namespace, spec.Namespace)
	return nil
}

func renderClusterInstallPreview(cmd *cobra.Command, spec clusterInstallSpec) error {
	var rendered bytes.Buffer
	if err := runClusterInstallHelm(cmd, spec, &rendered, clusterInstallRenderArgs(spec)); err != nil {
		return err
	}
	if err := printRenderedKindSummary(cmd.OutOrStdout(), rendered.Bytes()); err != nil {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), "\nRendered the TauGrid manifests offline. The cluster was not read or changed.")
	return nil
}

func validateClusterInstallSpec(spec clusterInstallSpec) error {
	for name, value := range map[string]string{
		"--release":   spec.Release,
		"--namespace": spec.Namespace,
		"--chart":     spec.Chart,
		"--version":   spec.Version,
		"--timeout":   spec.Timeout,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("%s must not be empty", name)
		}
	}
	return nil
}

func printClusterInstallSummary(cmd *cobra.Command, spec clusterInstallSpec) {
	helmWait := "bootstrap only (Tau readiness validation still runs after queue policy)"
	if spec.Wait {
		helmWait = "enabled for both passes"
	}
	rollback := "disabled"
	if spec.Atomic {
		rollback = "enabled (implies Helm watcher wait)"
	}
	fmt.Fprintf(cmd.OutOrStdout(), `TauGrid installation plan
  Release:    %s
  Namespace:  %s
  Chart:      %s
  Version:    %s
  Helm wait:  %s
  Rollback:   %s
  Tau CRDs:   update from the selected chart before an existing-release upgrade; not rolled back by Helm
  Defaults:   Kueue, KubeRay, tau-core-controller, TauCluster, baseline queue, quota admission guard, GPU monitoring, Portal
  Opt-in:     Stellar, lifecycle recorder, image prewarm
  Validation: Kubernetes >=1.30 and all required control-plane and Portal resources ready

`, spec.Release, spec.Namespace, spec.Chart, spec.Version, helmWait, rollback)
}

func runClusterInstallHelm(cmd *cobra.Command, spec clusterInstallSpec, out io.Writer, args []string) error {
	return runTauGridHelmCommand(cmd, spec.Chart, spec.Version, out, args)
}

func tauGridReleaseExists(cmd *cobra.Command, kubeContext, release, namespace string) (bool, error) {
	args := []string{
		"list",
		"--all-namespaces",
	}
	args = append(args, helmListAllStateFlags...)
	args = append(args, "--output", "json")
	if kubeContext != "" {
		args = append(args, "--kube-context", kubeContext)
	}
	var output bytes.Buffer
	if err := runHelmCommand(cmd.Context(), cmd.InOrStdin(), &output, cmd.ErrOrStderr(), args); err != nil {
		return false, fmt.Errorf("inspect existing TauGrid Helm release: %w", err)
	}
	var releases []struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	}
	if err := json.Unmarshal(output.Bytes(), &releases); err != nil {
		return false, fmt.Errorf("decode Helm release list: %w", err)
	}
	var otherNamespaces []string
	foundInTarget := false
	for _, r := range releases {
		if r.Name != release {
			continue
		}
		if r.Namespace == "" || r.Namespace == namespace {
			foundInTarget = true
			continue
		}
		otherNamespaces = append(otherNamespaces, r.Namespace)
	}
	if len(otherNamespaces) > 0 {
		sort.Strings(otherNamespaces)
		return false, fmt.Errorf(
			"Helm release %q already exists in namespace %s; a Helm release namespace cannot be changed in place: rerun with --namespace %s, or migrate and uninstall the existing release before installing it in %s",
			release,
			strings.Join(otherNamespaces, ", "),
			otherNamespaces[0],
			namespace,
		)
	}
	return foundInTarget, nil
}

func clusterInstallBootstrapArgs(spec clusterInstallSpec) []string {
	spec.Wait = true
	args := clusterInstallArgs(spec)
	return append(args, "--set", "baselineQueue.enabled=false")
}

func clusterInstallRenderArgs(spec clusterInstallSpec) []string {
	args := []string{
		"template", spec.Release, spec.Chart,
		"--namespace", spec.Namespace,
		"--version", spec.Version,
		"--include-crds",
	}
	if spec.KubeContext != "" {
		args = append(args, "--kube-context", spec.KubeContext)
	}
	if spec.DependencyUp {
		args = append(args, "--dependency-update")
	}
	return appendHelmValueArgs(args, spec)
}

func printRenderedKindSummary(out io.Writer, manifest []byte) error {
	counts := map[string]int{}
	dec := yaml.NewDecoder(bytes.NewReader(manifest))
	for {
		var obj struct {
			Kind string `yaml:"kind"`
		}
		err := dec.Decode(&obj)
		if errors.Is(err, io.EOF) {
			break
		}
		var typeErr *yaml.TypeError
		if errors.As(err, &typeErr) {
			continue
		}
		if err != nil {
			return fmt.Errorf("parse rendered manifest: %w", err)
		}
		if kind := strings.TrimSpace(obj.Kind); kind != "" {
			counts[kind]++
		}
	}

	kinds := make([]string, 0, len(counts))
	width := len("Total")
	total := 0
	for kind, count := range counts {
		kinds = append(kinds, kind)
		width = max(width, len(kind))
		total += count
	}
	sort.Slice(kinds, func(i, j int) bool {
		if counts[kinds[i]] != counts[kinds[j]] {
			return counts[kinds[i]] > counts[kinds[j]]
		}
		return kinds[i] < kinds[j]
	})

	fmt.Fprintln(out, "TauGrid render summary (nothing was applied)")
	for _, kind := range kinds {
		fmt.Fprintf(out, "  %-*s  %4d\n", width, kind, counts[kind])
	}
	fmt.Fprintf(out, "  %-*s  %4d objects\n", width, "Total", total)
	return nil
}

func clusterInstallArgs(spec clusterInstallSpec) []string {
	args := []string{
		"upgrade", "--install", spec.Release, spec.Chart,
		"--namespace", spec.Namespace,
		"--version", spec.Version,
		"--timeout", spec.Timeout,
		"--reset-values",
	}
	if spec.KubeContext != "" {
		args = append(args, "--kube-context", spec.KubeContext)
	}
	if spec.CreateNS {
		args = append(args, "--create-namespace")
	}
	if spec.DependencyUp {
		args = append(args, "--dependency-update")
	}
	if spec.Wait {
		args = append(args, "--wait")
	}
	if spec.Atomic {
		args = appendRollbackOnFailure(args)
	}
	return appendHelmValueArgs(appendForceConflicts(args), spec)
}

func setsHelmValueExplicitly(spec clusterInstallSpec, targetKey string) bool {
	for _, raw := range append(append([]string(nil), spec.SetValues...), spec.SetString...) {
		for entry := range strings.SplitSeq(raw, ",") {
			key, _, ok := strings.Cut(strings.TrimSpace(entry), "=")
			if ok && strings.TrimSpace(key) == targetKey {
				return true
			}
		}
	}
	return false
}

func appendHelmValueArgs(args []string, spec clusterInstallSpec) []string {
	for _, file := range spec.ValuesFiles {
		args = append(args, "--values", file)
	}
	if spec.BYOKueue {
		args = append(args, "--set", "components.kueue.enabled=false")
	}
	if spec.BYOKubeRay {
		args = append(args, "--set", "components.kuberayOperator.enabled=false")
	}
	if spec.NoBaselineQueue {
		args = append(args, "--set", "baselineQueue.enabled=false")
	}
	if spec.NoGPUMonitoring {
		args = append(args, "--set", "components.gpuMonitoring.enabled=false")
	}
	for _, value := range spec.SetValues {
		args = append(args, "--set", value)
	}
	for _, value := range spec.SetString {
		args = append(args, "--set-string", value)
	}
	return args
}
