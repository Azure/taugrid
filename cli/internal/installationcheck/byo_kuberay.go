// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package installationcheck

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

var requiredBYOKubeRayCRDs = []string{
	"rayclusters.ray.io",
	"rayjobs.ray.io",
	"rayservices.ray.io",
}

func DiscoverExternalKubeRayNamespace(
	ctx context.Context,
	runner Runner,
	release, systemNamespace, preferredNamespace string,
) (string, bool, error) {
	if target := strings.TrimSpace(preferredNamespace); target != "" {
		var doc deploymentListDoc
		if err := getJSON(ctx, runner, []string{"get", "deployments", "--namespace", target, "--output=json"}, &doc); err != nil {
			return "", false, nil
		}
		for _, deployment := range doc.Items {
			if isExternalKubeRayOperatorDeployment(deployment, release, systemNamespace) {
				ns := deployment.Metadata.Namespace
				if ns == "" {
					ns = target
				}
				return ns, true, nil
			}
		}
		return "", false, nil
	}

	var all deploymentListDoc
	if err := getJSON(ctx, runner, []string{"get", "deployments", "--all-namespaces", "--output=json"}, &all); err != nil {
		return "", false, nil
	}
	var namespaces []string
	seen := make(map[string]struct{})
	for _, deployment := range all.Items {
		if !isExternalKubeRayOperatorDeployment(deployment, release, systemNamespace) {
			continue
		}
		ns := deployment.Metadata.Namespace
		if ns == "" {
			continue
		}
		if _, ok := seen[ns]; !ok {
			seen[ns] = struct{}{}
			namespaces = append(namespaces, ns)
		}
	}
	sort.Strings(namespaces)
	if len(namespaces) == 0 {
		return "", false, nil
	}
	if len(namespaces) > 1 {
		return "", false, fmt.Errorf(
			"found existing KubeRay operators in multiple namespaces (%s); pass --kuberay-namespace to select one",
			strings.Join(namespaces, ", "),
		)
	}
	return namespaces[0], true, nil
}

func isKubeRayOperatorDeployment(deployment deploymentDoc) bool {
	name := strings.ToLower(deployment.Metadata.Name)
	if strings.HasPrefix(deployment.Metadata.Labels["helm.sh/chart"], "kuberay-operator-") {
		return true
	}
	if strings.EqualFold(deployment.Metadata.Labels["app.kubernetes.io/name"], "kuberay-operator") {
		return true
	}
	return strings.Contains(name, "kuberay") && strings.Contains(name, "operator")
}

func isExternalKubeRayOperatorDeployment(deployment deploymentDoc, release, systemNamespace string) bool {
	if !isKubeRayOperatorDeployment(deployment) {
		return false
	}
	sameRelease := release != "" && deployment.Metadata.Labels["app.kubernetes.io/instance"] == release
	sameNamespace := deployment.Metadata.Namespace == "" || deployment.Metadata.Namespace == systemNamespace
	return !(sameRelease && sameNamespace)
}

func checkBYOKubeRay(ctx context.Context, runner Runner, opts Options) Result {
	explicitNamespace := strings.TrimSpace(opts.KubeRayNamespace)
	deploy, namespace, found, err := findBYOKubeRayDeployment(ctx, runner, explicitNamespace)
	if err != nil {
		scope := explicitNamespace
		if scope == "" {
			scope = "cluster"
		}
		return fail("KubeRay", fmt.Sprintf("BYO KubeRay in %s: %v", scope, err))
	}
	if !found {
		if explicitNamespace != "" {
			return fail("KubeRay", fmt.Sprintf("BYO KubeRay in %s: operator Deployment not found; verify --kuberay-namespace", explicitNamespace))
		}
		hasCRDs, crdErr := hasAnyBYOKubeRayCRDs(ctx, runner)
		if crdErr == nil && hasCRDs {
			return fail("KubeRay", "ray.io CRDs are installed, but no BYO KubeRay operator Deployment was found; verify KubeRay or pass --kuberay-namespace")
		}
		return skip("KubeRay", "components.kuberayOperator.enabled is false in the Helm release")
	}
	if deployRes := deploymentReadinessResult("KubeRay", deploy); deployRes.Status != StatusPass {
		return fail("KubeRay", fmt.Sprintf("BYO KubeRay in %s: %s", namespace, deployRes.Detail))
	}
	if err := checkBYOKubeRayCRDs(ctx, runner); err != nil {
		return fail("KubeRay", fmt.Sprintf("BYO KubeRay in %s: %v", namespace, err))
	}
	return pass(
		"KubeRay",
		fmt.Sprintf(
			"BYO KubeRay Deployment %s/%s is available (%d/%d) and ray.io/v1 CRDs are healthy",
			namespace,
			deploy.Metadata.Name,
			deploy.Status.AvailableReplicas,
			deploy.Spec.Replicas,
		),
	)
}

func findBYOKubeRayDeployment(ctx context.Context, runner Runner, explicitNamespace string) (deploymentDoc, string, bool, error) {
	var doc deploymentListDoc
	var args []string
	if explicitNamespace != "" {
		args = []string{"get", "deployments", "--namespace", explicitNamespace, "--output=json"}
	} else {
		args = []string{"get", "deployments", "--all-namespaces", "--output=json"}
	}
	if err := getJSON(ctx, runner, args, &doc); err != nil {
		if explicitNamespace == "" {
			return deploymentDoc{}, "", false, nil
		}
		return deploymentDoc{}, explicitNamespace, false, fmt.Errorf("list deployments: %w; verify --kuberay-namespace", err)
	}
	var matches []deploymentDoc
	for _, deployment := range doc.Items {
		if isKubeRayOperatorDeployment(deployment) {
			matches = append(matches, deployment)
		}
	}
	if len(matches) == 0 {
		return deploymentDoc{}, explicitNamespace, false, nil
	}
	if len(matches) > 1 {
		return deploymentDoc{}, explicitNamespace, true, fmt.Errorf("found %d KubeRay operator Deployments; expected exactly one", len(matches))
	}
	resolvedNS := explicitNamespace
	if matches[0].Metadata.Namespace != "" {
		resolvedNS = matches[0].Metadata.Namespace
	}
	return matches[0], resolvedNS, true, nil
}

func hasAnyBYOKubeRayCRDs(ctx context.Context, runner Runner) (bool, error) {
	items, err := getCRDList(ctx, runner, requiredBYOKubeRayCRDs)
	if err != nil {
		return false, err
	}
	return len(items) > 0, nil
}

func checkBYOKubeRayCRDs(ctx context.Context, runner Runner) error {
	items, err := getCRDList(ctx, runner, requiredBYOKubeRayCRDs)
	if err != nil {
		return fmt.Errorf("inspect ray.io CRDs: %w", err)
	}
	byName := make(map[string]crdDoc, len(items))
	for _, crd := range items {
		byName[crd.Metadata.Name] = crd
	}
	var missing []string
	var incompatible []string
	for _, name := range requiredBYOKubeRayCRDs {
		crd, ok := byName[name]
		if !ok {
			missing = append(missing, name)
			continue
		}
		established, hasEstablished := findCondition(crd.Status.Conditions, "Established")
		if !hasEstablished || established.Status != "True" {
			incompatible = append(incompatible, name+" (not Established)")
			continue
		}
		servesV1 := false
		for _, version := range crd.Spec.Versions {
			if version.Name == "v1" && version.Served {
				servesV1 = true
				break
			}
		}
		if !servesV1 {
			incompatible = append(incompatible, name+" (missing served v1)")
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required ray.io CRDs: %s", strings.Join(missing, ", "))
	}
	if len(incompatible) > 0 {
		return fmt.Errorf("ray.io CRDs do not serve ray.io/v1: %s", strings.Join(incompatible, ", "))
	}
	return nil
}
