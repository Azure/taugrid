// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Azure/taugrid/cli/internal/installationcheck"
)

func TestClusterValidateInstallationUsesSharedReadinessPath(t *testing.T) {
	var got installationcheck.Options
	installFakeHelm(t, func(context.Context, io.Reader, io.Writer, io.Writer, []string) error {
		t.Fatal("validate installation must not run Helm beyond reading release values")
		return nil
	})
	newInstallationCheckRunner = func(contextName string) installationcheck.Runner {
		if contextName != "aks-dev" {
			t.Fatalf("context = %q, want aks-dev", contextName)
		}
		return nil
	}
	waitForTauGridInstallation = func(_ context.Context, _ installationcheck.Runner, opts installationcheck.Options) (installationcheck.Report, error) {
		got = opts
		return readyInstallationReport(), nil
	}

	out, err := runCluster(t,
		"validate", "installation",
		"--context", "aks-dev",
		"--release", "research-grid",
		"--namespace", "tau-control",
		"--timeout", "3m",
		"--poll-interval", "2s",
	)
	if err != nil {
		t.Fatalf("validate installation errored: %v\n%s", err, out)
	}
	if got.Release != "research-grid" ||
		got.SystemNamespace != "tau-control" ||
		got.Timeout != 3*time.Minute ||
		got.PollInterval != 2*time.Second ||
		got.ResolveDisabledComponents == nil {
		t.Fatalf("validation options = %+v", got)
	}
	if !strings.Contains(out, "Waiting for TauGrid installation readiness") ||
		!strings.Contains(out, "READY: 8/8 checks passed") {
		t.Fatalf("validation output missing readiness report:\n%s", out)
	}
}

func TestClusterValidateInstallationSkipsDisabledComponents(t *testing.T) {
	var helmArgs []string
	original := runHelmCommand
	runHelmCommand = func(_ context.Context, _ io.Reader, out, _ io.Writer, args []string) error {
		helmArgs = append([]string(nil), args...)
		_, _ = io.WriteString(out, `{"components":{"kueue":{"enabled":false},"kuberayOperator":{"enabled":false},"tauCoreController":{"enabled":false},"taugridCore":{"enabled":false}}}`)
		return nil
	}
	t.Cleanup(func() { runHelmCommand = original })
	installFakeInstallationRunner(t, readyInstallationRunner(`{"items":[]}`))

	out, err := runCluster(t, "validate", "installation", "--context", "aks-dev", "--timeout", "1s", "--poll-interval", "1ms")
	if err != nil {
		t.Fatalf("validate installation errored: %v\n%s", err, out)
	}
	want := []string{"get", "values", defaultTauGridRelease, "--namespace", defaultTauGridNamespace, "--all", "--output", "json", "--kube-context", "aks-dev"}
	if !slices.Equal(helmArgs, want) {
		t.Fatalf("helm args:\n got: %#v\nwant: %#v", helmArgs, want)
	}
	for _, wantText := range []string{
		"SKIP  Kueue",
		"SKIP  KubeRay",
		"SKIP  Portal",
		"SKIP  Tau controller",
		"READY: 2/2 checks passed",
	} {
		if !strings.Contains(out, wantText) {
			t.Fatalf("validation output missing %q:\n%s", wantText, out)
		}
	}
}

func TestClusterValidateInstallationRetriesTransientReleaseValuesRead(t *testing.T) {
	var attempts int
	original := runHelmCommand
	runHelmCommand = func(_ context.Context, _ io.Reader, out, _ io.Writer, args []string) error {
		attempts++
		if attempts == 1 {
			return errors.New("transient apiserver error")
		}
		_, _ = io.WriteString(out, `{"components":{"kueue":{"enabled":false},"kuberayOperator":{"enabled":false}}}`)
		return nil
	}
	t.Cleanup(func() { runHelmCommand = original })
	installFakeInstallationRunner(t, readyInstallationRunner(managedControlPlaneDeploymentsJSON))

	out, err := runCluster(t, "validate", "installation", "--context", "aks-dev", "--timeout", "1s", "--poll-interval", "1ms")
	if err != nil {
		t.Fatalf("validate installation failed after transient values read error: %v\n%s", err, out)
	}
	if attempts != 2 {
		t.Fatalf("helm get values attempts = %d, want 2", attempts)
	}
	for _, wantText := range []string{
		"transient apiserver error",
		"SKIP  Kueue",
		"SKIP  KubeRay",
		"READY: 6/6 checks passed",
	} {
		if !strings.Contains(out, wantText) {
			t.Fatalf("validation output missing %q:\n%s", wantText, out)
		}
	}
}

func TestClusterValidateInstallationValidatesEverythingWhenReleaseValuesAreUnreadable(t *testing.T) {
	original := runHelmCommand
	runHelmCommand = func(context.Context, io.Reader, io.Writer, io.Writer, []string) error {
		return errors.New("release: not found")
	}
	t.Cleanup(func() { runHelmCommand = original })
	installFakeInstallationRunner(t, readyInstallationRunner(fullInstallationDeploymentsJSON))

	out, err := runCluster(t, "validate", "installation", "--timeout", "1s", "--poll-interval", "1ms")
	if err != nil {
		t.Fatalf("unreadable release values aborted validation: %v\n%s", err, out)
	}
	if !strings.Contains(out, "validating every component") || !strings.Contains(out, "release: not found") {
		t.Fatalf("output did not explain the degraded read:\n%s", out)
	}
	if !strings.Contains(out, "READY: 8/8 checks passed") {
		t.Fatalf("output did not validate every component:\n%s", out)
	}
}

const (
	fullInstallationDeploymentsJSON = `{"items":[
		{"metadata":{"name":"taugrid-kueue-controller-manager","generation":2,"labels":{"helm.sh/chart":"kueue-0.18.2"}},"spec":{"replicas":1},"status":{"observedGeneration":2,"updatedReplicas":1,"readyReplicas":1,"availableReplicas":1}},
		{"metadata":{"name":"taugrid-kuberay-operator","generation":1,"labels":{"helm.sh/chart":"kuberay-operator-1.6.2"}},"spec":{"replicas":1},"status":{"observedGeneration":1,"updatedReplicas":1,"readyReplicas":1,"availableReplicas":1}},
		{"metadata":{"name":"tau-portal","generation":1,"labels":{"helm.sh/chart":"taugrid-core-0.3.0","app.kubernetes.io/component":"portal"}},"spec":{"replicas":1},"status":{"observedGeneration":1,"updatedReplicas":1,"readyReplicas":1,"availableReplicas":1}}
	]}`
	managedControlPlaneDeploymentsJSON = `{"items":[
		{"metadata":{"name":"tau-portal","generation":1,"labels":{"helm.sh/chart":"taugrid-core-0.3.0","app.kubernetes.io/component":"portal"}},"spec":{"replicas":1},"status":{"observedGeneration":1,"updatedReplicas":1,"readyReplicas":1,"availableReplicas":1}}
	]}`
)

func installFakeInstallationRunner(t *testing.T, runner installationcheck.Runner) {
	t.Helper()
	originalRunner := newInstallationCheckRunner
	newInstallationCheckRunner = func(string) installationcheck.Runner {
		return runner
	}
	t.Cleanup(func() {
		newInstallationCheckRunner = originalRunner
	})
}

func readyInstallationRunner(deploymentsJSON string) installationcheck.Runner {
	return namespaceMigrationRunner{
		"version --output=json": {
			output: `{"serverVersion":{"major":"1","minor":"30+","gitVersion":"v1.30.7"}}`,
		},
		"get deployments --namespace tau-system --selector app.kubernetes.io/instance=taugrid --output=json": {
			output: deploymentsJSON,
		},
		"get deployment tau-core-controller --namespace tau-system --output=json": {
			output: `{"metadata":{"name":"tau-core-controller","generation":4},"spec":{"replicas":1},"status":{"observedGeneration":4,"updatedReplicas":1,"readyReplicas":1,"availableReplicas":1}}`,
		},
		"get clusters.tau.azure.com cluster --output=json": {
			output: `{"metadata":{"generation":3},"status":{"phase":"Pending","observedGeneration":3,"conditions":[{"type":"NodesReady","status":"True","reason":"NodeLabelsReady","message":"2 matching nodes have the configured topology labels","observedGeneration":3}]}}`,
		},
		"get clusterqueues --selector app.kubernetes.io/instance=taugrid,app.kubernetes.io/part-of=taugrid --output=json": {
			output: `{"items":[{"metadata":{"name":"jobqueue"},"status":{"conditions":[{"type":"Active","status":"True","reason":"Ready","message":"Can admit new workloads"}]}}]}`,
		},
		"get validatingadmissionpolicy tau-quota-approval-guard --output=json": {
			output: `{"spec":{"failurePolicy":"Fail","matchConstraints":{"resourceRules":[{"apiGroups":["tau.azure.com"],"apiVersions":["v1alpha1"],"operations":["CREATE","UPDATE"],"resources":["quotarequests"]}]}}}`,
		},
		"get validatingadmissionpolicybinding tau-quota-approval-guard --output=json": {
			output: `{"spec":{"policyName":"tau-quota-approval-guard","validationActions":["Deny"]}}`,
		},
	}
}

func TestClusterValidateInstallationRejectsInvalidTimeout(t *testing.T) {
	out, err := runCluster(t, "validate", "installation", "--timeout", "later")
	if err == nil || !strings.Contains(err.Error(), "invalid --timeout") {
		t.Fatalf("invalid timeout error = %v\n%s", err, out)
	}
}

func TestClusterValidateInstallationRejectsNonPositivePollInterval(t *testing.T) {
	out, err := runCluster(t, "validate", "installation", "--poll-interval", "0s")
	if err == nil || !strings.Contains(err.Error(), "invalid --poll-interval") {
		t.Fatalf("invalid poll interval error = %v\n%s", err, out)
	}
}
