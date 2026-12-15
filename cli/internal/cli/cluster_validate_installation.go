// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/taugrid/cli/internal/installationcheck"
	"github.com/Azure/taugrid/core/kube"
)

const defaultInstallationValidationPollInterval = 5 * time.Second

var (
	helmListPageSize           = 256
	helmChartVersionPattern    = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-(?:0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*))*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	newInstallationCheckRunner = func(kubeContext string) installationcheck.Runner {
		return kube.New(kubeContext)
	}
	waitForTauGridInstallation = installationcheck.Wait
)

func newClusterValidateInstallationCmd() *cobra.Command {
	var (
		kubeContext string
		release     = defaultTauGridRelease
		namespace   = defaultTauGridNamespace
		timeoutText = "5m"
		pollText    = defaultInstallationValidationPollInterval.String()
	)

	cmd := &cobra.Command{
		Use:   "installation",
		Short: "Validate a Helm-installed TauGrid control plane",
		Long: `Run the same read-only readiness checks used by tau cluster install.

Validation covers the supported Kubernetes version, Kueue, KubeRay,
tau-core-controller, the singleton TauCluster, the Helm-owned baseline
ClusterQueue, the default Portal, and the narrow fail-closed quota decision
admission guard. It does not submit a workload or mutate the cluster.

Components the release turned off through components.<name>.enabled are reported
as SKIP and do not fail validation, so a cluster that keeps its own Kueue or
KubeRay can still use this command as a gate.`,
		Example: `  tau cluster validate installation
  tau cluster validate installation --release taugrid --namespace tau-system --timeout 10m`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			timeout, err := time.ParseDuration(timeoutText)
			if err != nil {
				return fmt.Errorf("invalid --timeout: %w", err)
			}
			if timeout <= 0 {
				return fmt.Errorf("invalid --timeout: must be greater than zero")
			}
			pollInterval, err := time.ParseDuration(pollText)
			if err != nil {
				return fmt.Errorf("invalid --poll-interval: %w", err)
			}
			if pollInterval <= 0 {
				return fmt.Errorf("invalid --poll-interval: must be greater than zero")
			}
			var disabled []installationcheck.Component
			values, valuesErr := tauGridReleaseValues(cmd, kubeContext, release, namespace)
			var inactiveStatus string
			if valuesErr == nil {
				status, statusErr := tauGridReleaseStatus(cmd, kubeContext, release, namespace)
				switch {
				case statusErr == nil && isInactiveHelmReleaseStatus(status):
					inactiveStatus = status
					valuesErr = fmt.Errorf("Helm release %q in namespace %q is %s", release, namespace, status)
				case isHelmReleaseNotFound(statusErr):
					valuesErr = statusErr
				}
			}
			if valuesErr == nil {
				if disabled, err = installationcheck.DisabledComponents(values); err != nil {
					fmt.Fprintf(cmd.OutOrStdout(), "Cannot read Helm release %s values (%v); validating every component.\n", release, err)
				}
			} else {
				releases, listErr := listActiveHelmReleases(cmd, kubeContext)
				if listErr != nil {
					if inactiveStatus != "" {
						return fmt.Errorf("Helm release %q in namespace %q is %s (listing Helm releases failed: %v)", release, namespace, inactiveStatus, listErr)
					}
					if isHelmReleaseNotFound(valuesErr) {
						return fmt.Errorf("Helm release %q was not found in namespace %q: %w (listing Helm releases failed: %v)", release, namespace, valuesErr, listErr)
					}
					fmt.Fprintf(cmd.OutOrStdout(), "Cannot read Helm release %s values (%v); validating every component.\n", release, valuesErr)
				} else {
					slices.SortFunc(releases, func(a, b helmRelease) int {
						return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Chart, b.Chart))
					})
					var matched *helmRelease
					var firstUmbrella helmRelease
					var umbrella, core, detected []string
					for i := range releases {
						r := releases[i]
						chart := strings.TrimSpace(r.Chart)
						if r.Name == release && (r.Namespace == "" || r.Namespace == namespace) {
							matched = &releases[i]
							break
						}
						desc := fmt.Sprintf("%s (namespace: %s, chart: %s)", r.Name, r.Namespace, chart)
						switch {
						case matchesHelmChart(chart, "taugrid"):
							if len(umbrella) == 0 {
								firstUmbrella = r
							}
							umbrella, detected = append(umbrella, desc), append(detected, desc)
						case matchesHelmChart(chart, "taugrid-core"):
							core, detected = append(core, desc), append(detected, desc)
						case matchesHelmChart(chart, "tau-core-controller"):
							detected = append(detected, desc)
						}
					}
					explicit := cmd.Flags().Changed("release") || cmd.Flags().Changed("namespace")
					missingDesc := fmt.Sprintf("Helm release %q was not found in namespace %q", release, namespace)
					if inactiveStatus != "" {
						missingDesc = fmt.Sprintf("Helm release %q in namespace %q is %s", release, namespace, inactiveStatus)
					}
					switch {
					case matched != nil:
						if matchesHelmChart(strings.TrimSpace(matched.Chart), "taugrid-core") {
							return fmt.Errorf("Helm release %q in namespace %q uses standalone chart %q, which is not supported by `tau cluster validate installation` because it validates the full `taugrid` umbrella chart installed by `tau cluster install`", matched.Name, firstNonEmpty(matched.Namespace, namespace), strings.TrimSpace(matched.Chart))
						}
						fmt.Fprintf(cmd.OutOrStdout(), "Cannot read Helm release %s values (%v); validating every component.\n", release, valuesErr)
					case !explicit && len(umbrella) == 1:
						release, namespace = firstUmbrella.Name, firstUmbrella.Namespace
						fmt.Fprintf(cmd.ErrOrStderr(), "note: discovered TauGrid Helm release %q in namespace %q (pass --release %s --namespace %s to pin it)\n", release, namespace, release, namespace)
						disabled = disabledTauGridComponents(cmd, kubeContext, release, namespace)
					case !explicit && len(umbrella) > 1:
						return fmt.Errorf("%s and multiple TauGrid releases were detected (%s); rerun with --release <name> --namespace <namespace>", missingDesc, strings.Join(umbrella, ", "))
					case !explicit && len(core) > 0:
						return fmt.Errorf("%s; detected standalone taugrid-core releases (%s), which are not supported by `tau cluster validate installation` because it validates the full `taugrid` umbrella chart installed by `tau cluster install`", missingDesc, strings.Join(core, ", "))
					case len(detected) > 0:
						return fmt.Errorf("%s; detected TauGrid releases: %s; rerun with --release <name> --namespace <namespace>", missingDesc, strings.Join(detected, ", "))
					default:
						return fmt.Errorf("%s; install TauGrid with `tau cluster install` or rerun with --release <name> --namespace <namespace>", missingDesc)
					}
				}
			}
			return runTauGridInstallationValidation(
				cmd.Context(),
				newInstallationCheckRunner(kubeContext),
				installationcheck.Options{
					Release:            release,
					SystemNamespace:    namespace,
					Timeout:            timeout,
					PollInterval:       pollInterval,
					DisabledComponents: disabled,
				},
				cmd.OutOrStdout(),
			)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&kubeContext, "context", defaultKubeContext(), kubeContextHelp())
	flags.StringVar(&release, "release", release, "Helm release name")
	flags.StringVar(&namespace, "namespace", namespace, "namespace containing all TauGrid system components")
	flags.StringVar(&timeoutText, "timeout", timeoutText, "maximum readiness wait")
	flags.StringVar(&pollText, "poll-interval", pollText, "readiness poll interval")
	return cmd
}

func runTauGridInstallationValidation(
	ctx context.Context,
	runner installationcheck.Runner,
	opts installationcheck.Options,
	out io.Writer,
) error {
	fmt.Fprintln(out, "Waiting for TauGrid installation readiness...")
	report, err := waitForTauGridInstallation(ctx, runner, opts)
	if len(report.Results) > 0 {
		fmt.Fprintln(out, report.Summary())
	}
	return err
}

func disabledTauGridComponents(cmd *cobra.Command, kubeContext, release, namespace string) []installationcheck.Component {
	var disabled []installationcheck.Component
	values, err := tauGridReleaseValues(cmd, kubeContext, release, namespace)
	if err == nil {
		disabled, err = installationcheck.DisabledComponents(values)
	}
	if err != nil {
		fmt.Fprintf(cmd.OutOrStdout(), "Cannot read Helm release %s values (%v); validating every component.\n", release, err)
		return nil
	}
	return disabled
}

type helmRelease struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Chart     string `json:"chart"`
	Status    string `json:"status"`
}

func listActiveHelmReleases(cmd *cobra.Command, kubeContext string) ([]helmRelease, error) {
	pageSize := helmListPageSize
	if pageSize <= 0 {
		pageSize = 256
	}
	var active []helmRelease
	for offset := 0; ; {
		args := []string{
			"list",
			"--all-namespaces",
			"--deployed",
			"--failed",
			"--pending",
			"--max", strconv.Itoa(pageSize),
			"--offset", strconv.Itoa(offset),
			"--output", "json",
		}
		var listOut bytes.Buffer
		if err := runHelmCommand(cmd.Context(), cmd.InOrStdin(), &listOut, io.Discard, appendKubeContext(args, kubeContext)); err != nil {
			return nil, err
		}
		var page []helmRelease
		if err := json.Unmarshal(listOut.Bytes(), &page); err != nil {
			return nil, err
		}
		for _, r := range page {
			if !isInactiveHelmReleaseStatus(r.Status) {
				active = append(active, r)
			}
		}
		if len(page) < pageSize {
			return active, nil
		}
		offset += len(page)
	}
}

func isInactiveHelmReleaseStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "uninstalled", "uninstalling", "superseded":
		return true
	default:
		return false
	}
}

func tauGridReleaseStatus(cmd *cobra.Command, kubeContext, release, namespace string) (string, error) {
	args := appendKubeContext(
		[]string{"get", "metadata", release, "--namespace", namespace, "--output", "json"},
		kubeContext,
	)
	var out, stderr bytes.Buffer
	if err := runHelmCommand(cmd.Context(), cmd.InOrStdin(), &out, &stderr, args); err != nil {
		if detail := strings.TrimSpace(stderr.String()); detail != "" && !strings.Contains(err.Error(), detail) {
			return "", fmt.Errorf("%w: %s", err, detail)
		}
		return "", err
	}
	var metadata struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(out.Bytes(), &metadata); err != nil {
		return "", err
	}
	return strings.TrimSpace(metadata.Status), nil
}

func matchesHelmChart(chart, name string) bool {
	version, ok := strings.CutPrefix(strings.TrimSpace(chart), name+"-")
	return ok && helmChartVersionPattern.MatchString(version)
}

func isHelmReleaseNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "release: not found") || strings.Contains(msg, "release not found")
}
