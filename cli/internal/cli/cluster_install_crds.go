// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/Azure/taugrid/cli/internal/installationcheck"
)

var tauGridCRDNames = []string{
	"clusters.tau.azure.com",
	"quotarequests.tau.azure.com",
	"teams.tau.azure.com",
	"workspaces.tau.azure.com",
}

var rayCRDNames = []string{
	"rayclusters.ray.io",
	"rayjobs.ray.io",
	"rayservices.ray.io",
}

type clusterCRDDoc struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Versions []struct {
			Name   string `json:"name"`
			Served bool   `json:"served"`
		} `json:"versions"`
	} `json:"spec"`
	Status struct {
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	} `json:"status"`
}

func fetchExistingCRDs(ctx context.Context, runner installationcheck.Runner, names []string) ([]clusterCRDDoc, error) {
	args := append([]string{"get", "crd"}, names...)
	args = append(args, "--ignore-not-found", "--output=json")
	out, err := runner.Raw(ctx, args, nil)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return nil, nil
	}
	var list struct {
		Kind  string          `json:"kind"`
		Items []clusterCRDDoc `json:"items"`
	}
	if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
		return nil, fmt.Errorf("decode CRD list: %w", err)
	}
	if list.Kind == "CustomResourceDefinition" {
		var single clusterCRDDoc
		if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
			return nil, fmt.Errorf("decode CRD: %w", err)
		}
		if single.Metadata.Name == "" {
			return nil, nil
		}
		return []clusterCRDDoc{single}, nil
	}
	return list.Items, nil
}

func hasExistingTauGridCRDs(ctx context.Context, runner installationcheck.Runner) (bool, error) {
	crds, err := fetchExistingCRDs(ctx, runner, tauGridCRDNames)
	if err != nil {
		return false, fmt.Errorf("inspect pre-existing TauGrid CRDs: %w", err)
	}
	return len(crds) > 0, nil
}

func checkExistingRayCRDsCompatible(ctx context.Context, runner installationcheck.Runner) error {
	crds, err := fetchExistingCRDs(ctx, runner, rayCRDNames)
	if err != nil {
		return fmt.Errorf("inspect pre-existing ray.io CRDs: %w", err)
	}
	if len(crds) == 0 {
		return nil
	}
	var issues []string
	for _, crd := range crds {
		established := false
		for _, cond := range crd.Status.Conditions {
			if cond.Type == "Established" && cond.Status == "True" {
				established = true
				break
			}
		}
		if !established {
			issues = append(issues, crd.Metadata.Name+" (not Established)")
			continue
		}
		servesV1 := false
		for _, v := range crd.Spec.Versions {
			if v.Name == "v1" && v.Served {
				servesV1 = true
				break
			}
		}
		if !servesV1 {
			issues = append(issues, crd.Metadata.Name+" (missing served v1)")
		}
	}
	if len(issues) > 0 {
		return fmt.Errorf(
			"pre-existing ray.io CRDs are incompatible with TauGrid (Helm does not upgrade existing CRDs): %s; upgrade the ray.io CRDs before running tau cluster install",
			strings.Join(issues, ", "),
		)
	}
	return nil
}

func upgradeTauGridCRDs(cmd *cobra.Command, runner installationcheck.Runner, spec clusterInstallSpec) error {
	var rendered bytes.Buffer
	if err := runClusterInstallHelm(cmd, spec, &rendered, clusterInstallRenderArgs(spec)); err != nil {
		return fmt.Errorf("render TauGrid CRDs before upgrade: %w", err)
	}
	crds, err := tauGridCRDManifest(rendered.Bytes())
	if err != nil {
		return err
	}
	if len(crds) == 0 {
		return nil
	}
	args := []string{"apply", "--field-manager=taugrid-crds", "-f", "-"}
	if _, err := runner.Raw(cmd.Context(), append(append([]string(nil), args...), "--dry-run=server"), crds); err != nil {
		return fmt.Errorf("validate TauGrid CRD upgrade: %w", err)
	}
	fmt.Fprintln(cmd.OutOrStdout(), "Updating TauGrid CRDs from the selected chart; existing custom resources are retained.")
	out, err := runner.Raw(cmd.Context(), args, crds)
	if out != "" {
		fmt.Fprint(cmd.OutOrStdout(), out)
	}
	if err != nil {
		return fmt.Errorf("update TauGrid CRDs before Helm upgrade: %w", err)
	}
	if _, err := runner.Raw(cmd.Context(), []string{
		"wait", "--for=condition=Established", "--timeout=" + spec.Timeout, "-f", "-",
	}, crds); err != nil {
		return fmt.Errorf("wait for upgraded TauGrid CRDs: %w", err)
	}
	return nil
}

func tauGridCRDManifest(rendered []byte) ([]byte, error) {
	var manifest bytes.Buffer
	decoder := yaml.NewDecoder(bytes.NewReader(rendered))
	encoder := yaml.NewEncoder(&manifest)
	defer encoder.Close()
	for {
		var object map[string]any
		err := decoder.Decode(&object)
		if errors.Is(err, io.EOF) {
			break
		}
		var typeErr *yaml.TypeError
		if errors.As(err, &typeErr) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("parse rendered TauGrid CRDs: %w", err)
		}
		if object["apiVersion"] != "apiextensions.k8s.io/v1" || object["kind"] != "CustomResourceDefinition" {
			continue
		}
		spec, _ := object["spec"].(map[string]any)
		if spec["group"] != "tau.azure.com" {
			continue
		}
		if err := encoder.Encode(object); err != nil {
			return nil, fmt.Errorf("encode TauGrid CRD: %w", err)
		}
	}
	return manifest.Bytes(), nil
}
