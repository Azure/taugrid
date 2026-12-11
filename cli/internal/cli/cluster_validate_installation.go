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
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Azure/taugrid/cli/internal/installationcheck"
	"github.com/Azure/taugrid/core/kube"
)

const defaultInstallationValidationPollInterval = 5 * time.Second

var (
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
			if values, valuesErr := tauGridReleaseValues(cmd, kubeContext, release, namespace); valuesErr == nil {
				if disabled, err = installationcheck.DisabledComponents(values); err != nil {
					fmt.Fprintf(cmd.OutOrStdout(), "Cannot read Helm release %s values (%v); validating every component.\n", release, err)
				}
			} else {
				type helmRelease struct{ Name, Namespace, Chart string }
				var releases []helmRelease
				var listOut bytes.Buffer
				if err = runHelmCommand(cmd.Context(), cmd.InOrStdin(), &listOut, io.Discard, appendKubeContext([]string{"list", "--all-namespaces", "--output", "json"}, kubeContext)); err == nil {
					err = json.Unmarshal(listOut.Bytes(), &releases)
				}
				found := err != nil
				if msg := strings.ToLower(valuesErr.Error()); found && (strings.Contains(msg, "release: not found") || strings.Contains(msg, "release not found")) {
					return fmt.Errorf("Helm release %q was not found in namespace %q: %w", release, namespace, valuesErr)
				}
				slices.SortFunc(releases, func(a, b helmRelease) int {
					return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name), cmp.Compare(a.Chart, b.Chart))
				})
				var firstUmbrella, firstCore helmRelease
				var umbrella, core, detected []string
				for _, r := range releases {
					if r.Name == release && (r.Namespace == "" || r.Namespace == namespace) {
						found = true
						break
					}
					chart := strings.TrimSpace(r.Chart)
					desc := fmt.Sprintf("%s (namespace: %s, chart: %s)", r.Name, r.Namespace, chart)
					switch {
					case strings.HasPrefix(chart, "taugrid-core-"):
						firstCore, core, detected = r, append(core, desc), append(detected, desc)
					case strings.HasPrefix(chart, "taugrid-"):
						firstUmbrella, umbrella, detected = r, append(umbrella, desc), append(detected, desc)
					case strings.HasPrefix(chart, "tau-core-controller-"):
						detected = append(detected, desc)
					}
				}
				candidate, candidates := firstUmbrella, umbrella
				if len(candidates) == 0 {
					candidate, candidates = firstCore, core
				}
				explicit := cmd.Flags().Changed("release") || cmd.Flags().Changed("namespace")
				switch {
				case found:
					fmt.Fprintf(cmd.OutOrStdout(), "Cannot read Helm release %s values (%v); validating every component.\n", release, valuesErr)
				case !explicit && len(candidates) == 1:
					release, namespace = candidate.Name, candidate.Namespace
					fmt.Fprintf(cmd.ErrOrStderr(), "note: discovered TauGrid Helm release %q in namespace %q (pass --release %s --namespace %s to pin it)\n", release, namespace, release, namespace)
					disabled = disabledTauGridComponents(cmd, kubeContext, release, namespace)
				case !explicit && len(candidates) > 1:
					return fmt.Errorf("Helm release %q was not found in namespace %q and multiple TauGrid releases were detected (%s); rerun with --release <name> --namespace <namespace>", release, namespace, strings.Join(candidates, ", "))
				case len(detected) > 0:
					return fmt.Errorf("Helm release %q was not found in namespace %q; detected TauGrid releases: %s; rerun with --release <name> --namespace <namespace>", release, namespace, strings.Join(detected, ", "))
				default:
					return fmt.Errorf("Helm release %q was not found in namespace %q; install TauGrid with `tau cluster install` or rerun with --release <name> --namespace <namespace>", release, namespace)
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
