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
	var helmCalls [][]string
	original := runHelmCommand
	runHelmCommand = func(_ context.Context, _ io.Reader, out, _ io.Writer, args []string) error {
		helmCalls = append(helmCalls, append([]string(nil), args...))
		switch {
		case len(args) > 1 && args[0] == "get" && args[1] == "values":
			_, _ = io.WriteString(out, `{"components":{"kueue":{"enabled":false},"kuberayOperator":{"enabled":false},"tauCoreController":{"enabled":false},"taugridCore":{"enabled":false}}}`)
			return nil
		case len(args) > 1 && args[0] == "get" && args[1] == "metadata":
			_, _ = io.WriteString(out, `{"status":"deployed"}`)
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

	if out, err := runCluster(t, "validate", "installation", "--context", "aks-dev"); err != nil {
		t.Fatalf("validate installation errored: %v\n%s", err, out)
	}
	wantValues := []string{"get", "values", defaultTauGridRelease, "--namespace", defaultTauGridNamespace, "--all", "--output", "json", "--kube-context", "aks-dev"}
	wantMetadata := []string{"get", "metadata", defaultTauGridRelease, "--namespace", defaultTauGridNamespace, "--output", "json", "--kube-context", "aks-dev"}
	if len(helmCalls) != 2 || !slices.Equal(helmCalls[0], wantValues) || !slices.Equal(helmCalls[1], wantMetadata) {
		t.Fatalf("helm calls:\n got: %#v\nwant: [%#v, %#v]", helmCalls, wantValues, wantMetadata)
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

func TestClusterValidateInstallationReportsUnsupportedStandaloneTaugridCore(t *testing.T) {
	original := runHelmCommand
	runHelmCommand = func(_ context.Context, _ io.Reader, out, errOut io.Writer, args []string) error {
		switch {
		case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == defaultTauGridRelease:
			_, _ = io.WriteString(errOut, "Error: release: not found\n")
			return errors.New("exit status 1")
		case len(args) > 0 && args[0] == "list":
			_, _ = io.WriteString(out, `[{"name":"taugrid-portal","namespace":"tau","chart":"taugrid-core-0.4.10","status":"deployed"}]`)
			return nil
		default:
			return errors.New("unexpected helm args: " + strings.Join(args, " "))
		}
	}
	t.Cleanup(func() { runHelmCommand = original })
	installFakeInstallationValidation(t)

	waited := false
	waitForTauGridInstallation = func(context.Context, installationcheck.Runner, installationcheck.Options) (installationcheck.Report, error) {
		waited = true
		return readyInstallationReport(), nil
	}

	out, err := runCluster(t, "validate", "installation")
	if err == nil {
		t.Fatalf("expected standalone taugrid-core to fail fast, got nil\n%s", out)
	}
	if waited {
		t.Fatal("waitForTauGridInstallation must not run for standalone taugrid-core releases")
	}
	for _, part := range []string{"standalone taugrid-core", "not supported", "taugrid-portal (namespace: tau, chart: taugrid-core-0.4.10)"} {
		if !strings.Contains(err.Error(), part) {
			t.Fatalf("error = %q, missing %q", err.Error(), part)
		}
	}
}

func TestClusterValidateInstallationMatchesExactChartNameAndVersion(t *testing.T) {
	t.Run("matchesHelmChart", func(t *testing.T) {
		tests := []struct {
			chart string
			name  string
			want  bool
		}{
			{chart: "taugrid-0.4.10", name: "taugrid", want: true},
			{chart: "taugrid-v0.4.10", name: "taugrid", want: true},
			{chart: "taugrid-0.4.10-rc.1+build.2", name: "taugrid", want: true},
			{chart: "taugrid-monitoring-1.0.0", name: "taugrid", want: false},
			{chart: "taugrid-core-0.4.10", name: "taugrid", want: false},
			{chart: "taugrid-0.4", name: "taugrid", want: false},
			{chart: "taugrid-core-0.4.10", name: "taugrid-core", want: true},
			{chart: "taugrid-core-extra-0.4.10", name: "taugrid-core", want: false},
			{chart: "tau-core-controller-0.4.10", name: "tau-core-controller", want: true},
			{chart: "tau-core-controller-extra-0.4.10", name: "tau-core-controller", want: false},
		}
		for _, tc := range tests {
			if got := matchesHelmChart(tc.chart, tc.name); got != tc.want {
				t.Fatalf("matchesHelmChart(%q, %q) = %v, want %v", tc.chart, tc.name, got, tc.want)
			}
		}
	})

	t.Run("unrelated taugrid-monitoring does not beat taugrid-core", func(t *testing.T) {
		original := runHelmCommand
		runHelmCommand = func(_ context.Context, _ io.Reader, out, errOut io.Writer, args []string) error {
			switch {
			case len(args) > 2 && args[0] == "get" && args[1] == "values":
				_, _ = io.WriteString(errOut, "Error: release: not found\n")
				return errors.New("exit status 1")
			case len(args) > 0 && args[0] == "list":
				_, _ = io.WriteString(out, `[{"name":"monitoring","namespace":"obs","chart":"taugrid-monitoring-1.0.0","status":"deployed"},{"name":"taugrid-portal","namespace":"tau","chart":"taugrid-core-0.4.10","status":"deployed"}]`)
				return nil
			default:
				return errors.New("unexpected helm args: " + strings.Join(args, " "))
			}
		}
		t.Cleanup(func() { runHelmCommand = original })
		installFakeInstallationValidation(t)

		waited := false
		waitForTauGridInstallation = func(context.Context, installationcheck.Runner, installationcheck.Options) (installationcheck.Report, error) {
			waited = true
			return readyInstallationReport(), nil
		}

		out, err := runCluster(t, "validate", "installation")
		if err == nil {
			t.Fatalf("expected standalone taugrid-core error, got nil\n%s", out)
		}
		if waited {
			t.Fatal("must not validate unrelated taugrid-monitoring release")
		}
		if !strings.Contains(err.Error(), "standalone taugrid-core") || strings.Contains(err.Error(), "taugrid-monitoring-1.0.0") {
			t.Fatalf("error = %q, want standalone taugrid-core rejection without taugrid-monitoring", err.Error())
		}
	})

	t.Run("unrelated taugrid-monitoring does not make real umbrella ambiguous", func(t *testing.T) {
		original := runHelmCommand
		runHelmCommand = func(_ context.Context, _ io.Reader, out, errOut io.Writer, args []string) error {
			switch {
			case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == defaultTauGridRelease:
				_, _ = io.WriteString(errOut, "Error: release: not found\n")
				return errors.New("exit status 1")
			case len(args) > 0 && args[0] == "list":
				_, _ = io.WriteString(out, `[{"name":"monitoring","namespace":"obs","chart":"taugrid-monitoring-1.0.0","status":"deployed"},{"name":"taugrid-prod","namespace":"tau-platform","chart":"taugrid-0.4.10-rc.1","status":"deployed"}]`)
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
	})
}

func TestClusterValidateInstallationListsAllActiveReleasesInOneCall(t *testing.T) {
	helmFlagValue := func(args []string, flag string) string {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == flag {
				return args[i+1]
			}
		}
		return ""
	}

	t.Run("detects equally named umbrella releases in one unlimited list call", func(t *testing.T) {
		original := runHelmCommand
		listCalls := 0
		var listArgs []string
		runHelmCommand = func(_ context.Context, _ io.Reader, out, errOut io.Writer, args []string) error {
			switch {
			case len(args) > 2 && args[0] == "get" && args[1] == "values":
				_, _ = io.WriteString(errOut, "Error: release: not found\n")
				return errors.New("exit status 1")
			case len(args) > 0 && args[0] == "list":
				listCalls++
				listArgs = append([]string(nil), args...)
				_, _ = io.WriteString(out, `[{"name":"taugrid-shared","namespace":"ns-a","chart":"taugrid-0.4.10","status":"deployed"},{"name":"taugrid-shared","namespace":"ns-b","chart":"taugrid-0.4.10","status":"deployed"}]`)
				return nil
			default:
				return errors.New("unexpected helm args: " + strings.Join(args, " "))
			}
		}
		t.Cleanup(func() { runHelmCommand = original })
		installFakeInstallationValidation(t)

		waited := false
		waitForTauGridInstallation = func(context.Context, installationcheck.Runner, installationcheck.Options) (installationcheck.Report, error) {
			waited = true
			return readyInstallationReport(), nil
		}

		out, err := runCluster(t, "validate", "installation")
		if err == nil {
			t.Fatalf("expected ambiguity error for equally named umbrella releases, got nil\n%s", out)
		}
		if waited {
			t.Fatal("must not validate when two equally named umbrella releases exist")
		}
		if listCalls != 1 {
			t.Fatalf("helm list calls = %d, want 1", listCalls)
		}
		if gotMax := helmFlagValue(listArgs, "--max"); gotMax != "0" {
			t.Fatalf("helm list --max = %q, want 0 (args=%v)", gotMax, listArgs)
		}
		if slices.Contains(listArgs, "--offset") {
			t.Fatalf("helm list args must not paginate with --offset: %v", listArgs)
		}
		for _, part := range []string{"multiple TauGrid releases were detected", "taugrid-shared (namespace: ns-a, chart: taugrid-0.4.10)", "taugrid-shared (namespace: ns-b, chart: taugrid-0.4.10)"} {
			if !strings.Contains(err.Error(), part) {
				t.Fatalf("error = %q, missing %q", err.Error(), part)
			}
		}
	})

	t.Run("discovers unique umbrella release with --max 0", func(t *testing.T) {
		original := runHelmCommand
		listCalls := 0
		var listArgs []string
		runHelmCommand = func(_ context.Context, _ io.Reader, out, errOut io.Writer, args []string) error {
			switch {
			case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == defaultTauGridRelease:
				_, _ = io.WriteString(errOut, "Error: release: not found\n")
				return errors.New("exit status 1")
			case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == "grid-later":
				_, _ = io.WriteString(out, `{}`)
				return nil
			case len(args) > 0 && args[0] == "list":
				listCalls++
				listArgs = append([]string(nil), args...)
				_, _ = io.WriteString(out, `[{"name":"a","namespace":"default","chart":"nginx-1.0.0","status":"deployed"},{"name":"grid-later","namespace":"tau-later","chart":"taugrid-0.4.10","status":"deployed"}]`)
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
		if listCalls != 1 {
			t.Fatalf("helm list calls = %d, want 1", listCalls)
		}
		if gotMax := helmFlagValue(listArgs, "--max"); gotMax != "0" {
			t.Fatalf("helm list --max = %q, want 0 (args=%v)", gotMax, listArgs)
		}
		if got.Release != "grid-later" || got.SystemNamespace != "tau-later" {
			t.Fatalf("validation target = %s/%s, want tau-later/grid-later", got.SystemNamespace, got.Release)
		}
	})
}

func TestClusterValidateInstallationIgnoresUninstalledReleaseHistory(t *testing.T) {
	var listArgs []string
	original := runHelmCommand
	runHelmCommand = func(_ context.Context, _ io.Reader, out, errOut io.Writer, args []string) error {
		switch {
		case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == defaultTauGridRelease:
			_, _ = io.WriteString(errOut, "Error: release: not found\n")
			return errors.New("exit status 1")
		case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == "taugrid-prod":
			_, _ = io.WriteString(out, `{}`)
			return nil
		case len(args) > 0 && args[0] == "list":
			listArgs = append([]string(nil), args...)
			_, _ = io.WriteString(out, `[{"name":"taugrid","namespace":"tau-system","chart":"taugrid-0.4.8","status":"uninstalled"},{"name":"taugrid-old","namespace":"tau-old","chart":"taugrid-0.4.9","status":"uninstalled"},{"name":"taugrid-removing","namespace":"tau-rm","chart":"taugrid-0.4.9","status":"uninstalling"},{"name":"taugrid-superseded","namespace":"tau-sup","chart":"taugrid-0.4.9","status":"superseded"},{"name":"taugrid-prod","namespace":"tau-platform","chart":"taugrid-0.4.10","status":"deployed"}]`)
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
	for _, wantFlag := range []string{"--deployed", "--failed", "--pending"} {
		if !slices.Contains(listArgs, wantFlag) {
			t.Fatalf("helm list args %v missing %s", listArgs, wantFlag)
		}
	}
	if got.Release != "taugrid-prod" || got.SystemNamespace != "tau-platform" {
		t.Fatalf("validation target = %s/%s, want tau-platform/taugrid-prod", got.SystemNamespace, got.Release)
	}
}

func TestClusterValidateInstallationSkipsUninstalledDefaultReleaseWithKeptHistory(t *testing.T) {
	t.Run("discovers active umbrella release elsewhere", func(t *testing.T) {
		original := runHelmCommand
		runHelmCommand = func(_ context.Context, _ io.Reader, out, _ io.Writer, args []string) error {
			switch {
			case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == defaultTauGridRelease:
				// Simulate `helm uninstall --keep-history`: `helm get values` still succeeds.
				_, _ = io.WriteString(out, `{"components":{"kueue":{"enabled":false}}}`)
				return nil
			case len(args) > 2 && args[0] == "get" && args[1] == "metadata" && args[2] == defaultTauGridRelease:
				_, _ = io.WriteString(out, `{"name":"taugrid","namespace":"tau-system","status":"uninstalled"}`)
				return nil
			case len(args) > 0 && args[0] == "list":
				_, _ = io.WriteString(out, `[{"name":"taugrid-prod","namespace":"tau-platform","chart":"taugrid-0.4.10","status":"deployed"}]`)
				return nil
			case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == "taugrid-prod":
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
		if got.Release != "taugrid-prod" || got.SystemNamespace != "tau-platform" {
			t.Fatalf("validation target = %s/%s, want tau-platform/taugrid-prod", got.SystemNamespace, got.Release)
		}
		if !slices.Equal(got.DisabledComponents, []installationcheck.Component{installationcheck.ComponentKubeRay}) {
			t.Fatalf("disabled components = %v, want [kuberay]", got.DisabledComponents)
		}
		if !strings.Contains(out, `discovered TauGrid Helm release "taugrid-prod" in namespace "tau-platform"`) {
			t.Fatalf("output missing discovery note:\n%s", out)
		}
	})

	t.Run("fails fast when default release is uninstalled and no active release exists", func(t *testing.T) {
		original := runHelmCommand
		runHelmCommand = func(_ context.Context, _ io.Reader, out, _ io.Writer, args []string) error {
			switch {
			case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == defaultTauGridRelease:
				_, _ = io.WriteString(out, `{}`)
				return nil
			case len(args) > 2 && args[0] == "get" && args[1] == "metadata" && args[2] == defaultTauGridRelease:
				_, _ = io.WriteString(out, `{"name":"taugrid","namespace":"tau-system","status":"uninstalled"}`)
				return nil
			case len(args) > 0 && args[0] == "list":
				_, _ = io.WriteString(out, `[]`)
				return nil
			default:
				return errors.New("unexpected helm args: " + strings.Join(args, " "))
			}
		}
		t.Cleanup(func() { runHelmCommand = original })
		installFakeInstallationValidation(t)

		waited := false
		waitForTauGridInstallation = func(context.Context, installationcheck.Runner, installationcheck.Options) (installationcheck.Report, error) {
			waited = true
			return readyInstallationReport(), nil
		}

		out, err := runCluster(t, "validate", "installation")
		if err == nil {
			t.Fatalf("expected fail-fast error for uninstalled release, got nil\n%s", out)
		}
		if waited {
			t.Fatal("waitForTauGridInstallation must not poll an uninstalled release")
		}
		if !strings.Contains(err.Error(), `Helm release "taugrid" in namespace "tau-system" is uninstalled`) {
			t.Fatalf("error = %q, want uninstalled release detail", err.Error())
		}
	})

	t.Run("fails fast when default release is uninstalled and helm list fails", func(t *testing.T) {
		original := runHelmCommand
		runHelmCommand = func(_ context.Context, _ io.Reader, out, _ io.Writer, args []string) error {
			switch {
			case len(args) > 2 && args[0] == "get" && args[1] == "values" && args[2] == defaultTauGridRelease:
				_, _ = io.WriteString(out, `{}`)
				return nil
			case len(args) > 2 && args[0] == "get" && args[1] == "metadata" && args[2] == defaultTauGridRelease:
				_, _ = io.WriteString(out, `{"name":"taugrid","namespace":"tau-system","status":"uninstalled"}`)
				return nil
			case len(args) > 0 && args[0] == "list":
				return errors.New("list forbidden")
			default:
				return errors.New("unexpected helm args: " + strings.Join(args, " "))
			}
		}
		t.Cleanup(func() { runHelmCommand = original })
		installFakeInstallationValidation(t)

		waited := false
		waitForTauGridInstallation = func(context.Context, installationcheck.Runner, installationcheck.Options) (installationcheck.Report, error) {
			waited = true
			return readyInstallationReport(), nil
		}

		out, err := runCluster(t, "validate", "installation")
		if err == nil {
			t.Fatalf("expected fail-fast error when uninstalled release cannot list alternatives, got nil\n%s", out)
		}
		if waited {
			t.Fatal("waitForTauGridInstallation must not poll an uninstalled release when helm list fails")
		}
		if !strings.Contains(err.Error(), `Helm release "taugrid" in namespace "tau-system" is uninstalled`) || !strings.Contains(err.Error(), "list forbidden") {
			t.Fatalf("error = %q, want uninstalled status and list failure detail", err.Error())
		}
	})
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
