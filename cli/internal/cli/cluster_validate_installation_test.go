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
		got.PollInterval != 2*time.Second {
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
	installFakeInstallationValidation(t)

	var got installationcheck.Options
	waitForTauGridInstallation = func(_ context.Context, _ installationcheck.Runner, opts installationcheck.Options) (installationcheck.Report, error) {
		got = opts
		return readyInstallationReport(), nil
	}

	if out, err := runCluster(t, "validate", "installation", "--context", "aks-dev"); err != nil {
		t.Fatalf("validate installation errored: %v\n%s", err, out)
	}
	want := []string{"get", "values", defaultTauGridRelease, "--namespace", defaultTauGridNamespace, "--all", "--output", "json", "--kube-context", "aks-dev"}
	if !slices.Equal(helmArgs, want) {
		t.Fatalf("helm args:\n got: %#v\nwant: %#v", helmArgs, want)
	}
	if !slices.Equal(got.DisabledComponents, []installationcheck.Component{installationcheck.ComponentKueue, installationcheck.ComponentKubeRay, installationcheck.ComponentTauCore, installationcheck.ComponentPortal}) {
		t.Fatalf("disabled components = %v, want all disabled readiness components", got.DisabledComponents)
	}
}

func TestClusterValidateInstallationValidatesEverythingWhenReleaseValuesAreUnreadable(t *testing.T) {
	original := runHelmCommand
	runHelmCommand = func(context.Context, io.Reader, io.Writer, io.Writer, []string) error {
		return errors.New("secrets is forbidden")
	}
	t.Cleanup(func() { runHelmCommand = original })
	installFakeInstallationValidation(t)

	var got installationcheck.Options
	waitForTauGridInstallation = func(_ context.Context, _ installationcheck.Runner, opts installationcheck.Options) (installationcheck.Report, error) {
		got = opts
		return readyInstallationReport(), nil
	}

	out, err := runCluster(t, "validate", "installation")
	if err != nil {
		t.Fatalf("unreadable release values aborted validation: %v\n%s", err, out)
	}
	if got.DisabledComponents != nil {
		t.Fatalf("disabled components = %v, want every component validated", got.DisabledComponents)
	}
	if !strings.Contains(out, "validating every component") || !strings.Contains(out, "secrets is forbidden") {
		t.Fatalf("output did not explain the degraded read:\n%s", out)
	}
}

func TestClusterValidateInstallationAutoDiscoversSingleUmbrellaRelease(t *testing.T) {
	original := runHelmCommand
	runHelmCommand = func(_ context.Context, _ io.Reader, out, errOut io.Writer, args []string) error {
		switch {
		case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == defaultTauGridRelease:
			_, _ = io.WriteString(errOut, "Error: release: not found\n")
			return errors.New("exit status 1")
		case len(args) > 0 && args[0] == "list":
			_, _ = io.WriteString(out, `[{"name":"taugrid-portal","namespace":"tau","chart":"taugrid-0.4.10","status":"deployed"},{"name":"other","namespace":"default","chart":"nginx-1.0.0","status":"deployed"}]`)
			return nil
		case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == "taugrid-portal":
			_, _ = io.WriteString(out, `{"components":{"kuberayOperator":{"enabled":false}}}`)
			return nil
		default:
			return errors.New("unexpected helm args: " + strings.Join(args, " "))
		}
	}
	t.Cleanup(func() { runHelmCommand = original })
	installFakeInstallationValidation(t)

	var got installationcheck.Options
	waitForTauGridInstallation = func(_ context.Context, _ installationcheck.Runner, opts installationcheck.Options) (installationcheck.Report, error) {
		got = opts
		return readyInstallationReport(), nil
	}

	out, err := runCluster(t, "validate", "installation", "--context", "aks-flex")
	if err != nil {
		t.Fatalf("validate installation errored: %v\n%s", err, out)
	}
	if got.Release != "taugrid-portal" || got.SystemNamespace != "tau" {
		t.Fatalf("validation target = %s/%s, want tau/taugrid-portal", got.SystemNamespace, got.Release)
	}
	if !slices.Equal(got.DisabledComponents, []installationcheck.Component{installationcheck.ComponentKubeRay}) {
		t.Fatalf("disabled components = %v, want [kuberay]", got.DisabledComponents)
	}
	if !strings.Contains(out, `discovered TauGrid Helm release "taugrid-portal" in namespace "tau"`) {
		t.Fatalf("output missing discovery note:\n%s", out)
	}
}

func TestClusterValidateInstallationPrefersUmbrellaOverTaugridCore(t *testing.T) {
	original := runHelmCommand
	runHelmCommand = func(_ context.Context, _ io.Reader, out, errOut io.Writer, args []string) error {
		switch {
		case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == defaultTauGridRelease:
			_, _ = io.WriteString(errOut, "Error: release: not found\n")
			return errors.New("exit status 1")
		case len(args) > 0 && args[0] == "list":
			_, _ = io.WriteString(out, `[{"name":"taugrid-portal","namespace":"tau","chart":"taugrid-core-0.4.10"},{"name":"taugrid-prod","namespace":"tau-platform","chart":"taugrid-0.4.10"}]`)
			return nil
		case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == "taugrid-prod":
			_, _ = io.WriteString(out, `{}`)
			return nil
		default:
			return errors.New("unexpected helm args: " + strings.Join(args, " "))
		}
	}
	t.Cleanup(func() { runHelmCommand = original })
	installFakeInstallationValidation(t)

	var got installationcheck.Options
	waitForTauGridInstallation = func(_ context.Context, _ installationcheck.Runner, opts installationcheck.Options) (installationcheck.Report, error) {
		got = opts
		return readyInstallationReport(), nil
	}

	out, err := runCluster(t, "validate", "installation")
	if err != nil {
		t.Fatalf("validate installation errored: %v\n%s", err, out)
	}
	if got.Release != "taugrid-prod" || got.SystemNamespace != "tau-platform" {
		t.Fatalf("validation target = %s/%s, want tau-platform/taugrid-prod", got.SystemNamespace, got.Release)
	}
}

func TestClusterValidateInstallationFallsBackToTaugridCoreWhenNoUmbrellaExists(t *testing.T) {
	original := runHelmCommand
	runHelmCommand = func(_ context.Context, _ io.Reader, out, errOut io.Writer, args []string) error {
		switch {
		case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == defaultTauGridRelease:
			_, _ = io.WriteString(errOut, "Error: release: not found\n")
			return errors.New("exit status 1")
		case len(args) > 0 && args[0] == "list":
			_, _ = io.WriteString(out, `[{"name":"taugrid-portal","namespace":"tau","chart":"taugrid-core-0.4.10"}]`)
			return nil
		case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == "taugrid-portal":
			_, _ = io.WriteString(out, `{}`)
			return nil
		default:
			return errors.New("unexpected helm args: " + strings.Join(args, " "))
		}
	}
	t.Cleanup(func() { runHelmCommand = original })
	installFakeInstallationValidation(t)

	var got installationcheck.Options
	waitForTauGridInstallation = func(_ context.Context, _ installationcheck.Runner, opts installationcheck.Options) (installationcheck.Report, error) {
		got = opts
		return readyInstallationReport(), nil
	}

	out, err := runCluster(t, "validate", "installation")
	if err != nil {
		t.Fatalf("validate installation errored: %v\n%s", err, out)
	}
	if got.Release != "taugrid-portal" || got.SystemNamespace != "tau" {
		t.Fatalf("validation target = %s/%s, want tau/taugrid-portal", got.SystemNamespace, got.Release)
	}
}

func TestClusterValidateInstallationFailsFastOnMissingOrAmbiguousReleases(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		listJSON  string
		listErr   error
		valuesErr error
		wantParts []string
	}{
		{
			name:      "no releases installed",
			args:      []string{"validate", "installation"},
			listJSON:  `[]`,
			valuesErr: errors.New("release: not found"),
			wantParts: []string{`Helm release "taugrid" was not found in namespace "tau-system"`, "tau cluster install"},
		},
		{
			name:      "multiple ambiguous taugrid releases",
			args:      []string{"validate", "installation"},
			listJSON:  `[{"name":"grid-b","namespace":"ns-b","chart":"taugrid-0.4.10"},{"name":"grid-a","namespace":"ns-a","chart":"taugrid-0.4.9"}]`,
			valuesErr: errors.New("release: not found"),
			wantParts: []string{"multiple TauGrid releases were detected", "grid-a (namespace: ns-a, chart: taugrid-0.4.9)", "grid-b (namespace: ns-b, chart: taugrid-0.4.10)", "--release"},
		},
		{
			name:      "explicit missing release lists detected releases",
			args:      []string{"validate", "installation", "--release", "missing", "--namespace", "tau-system"},
			listJSON:  `[{"name":"taugrid-portal","namespace":"tau","chart":"taugrid-core-0.4.10"},{"name":"tau-core","namespace":"tau-platform","chart":"tau-core-controller-0.4.10"}]`,
			valuesErr: errors.New("release: not found"),
			wantParts: []string{`Helm release "missing" was not found in namespace "tau-system"`, "taugrid-portal (namespace: tau, chart: taugrid-core-0.4.10)", "tau-core (namespace: tau-platform, chart: tau-core-controller-0.4.10)"},
		},
		{
			name:      "release not found when helm list fails",
			args:      []string{"validate", "installation"},
			listErr:   errors.New("list failed"),
			valuesErr: errors.New("release: not found"),
			wantParts: []string{`Helm release "taugrid" was not found in namespace "tau-system"`, "release: not found"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			original := runHelmCommand
			runHelmCommand = func(_ context.Context, _ io.Reader, out, _ io.Writer, args []string) error {
				if len(args) > 0 && args[0] == "list" {
					if tc.listErr != nil {
						return tc.listErr
					}
					_, _ = io.WriteString(out, tc.listJSON)
					return nil
				}
				return tc.valuesErr
			}
			t.Cleanup(func() { runHelmCommand = original })
			installFakeInstallationValidation(t)

			waited := false
			waitForTauGridInstallation = func(context.Context, installationcheck.Runner, installationcheck.Options) (installationcheck.Report, error) {
				waited = true
				return readyInstallationReport(), nil
			}

			out, err := runCluster(t, tc.args...)
			if err == nil {
				t.Fatalf("expected fail-fast error, got nil\n%s", out)
			}
			if waited {
				t.Fatal("waitForTauGridInstallation must not run when the Helm release is missing or ambiguous")
			}
			for _, part := range tc.wantParts {
				if !strings.Contains(err.Error(), part) {
					t.Fatalf("error = %q, missing %q", err.Error(), part)
				}
			}
		})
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
