// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package installationcheck

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

var requiredBYOKueueCRDs = []string{
	"clusterqueues.kueue.x-k8s.io",
	"localqueues.kueue.x-k8s.io",
	"resourceflavors.kueue.x-k8s.io",
	"topologies.kueue.x-k8s.io",
	"workloads.kueue.x-k8s.io",
}

var coreRequiredBYOKueueFrameworks = []string{
	"batch/job",
	"kubeflow.org/mpijob",
}

var rayRequiredBYOKueueFrameworks = []string{
	"ray.io/raycluster",
	"ray.io/rayjob",
	"ray.io/rayservice",
}

type crdDoc struct {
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
		Conditions []conditionDoc `json:"conditions"`
	} `json:"status"`
}

type configMapListDoc struct {
	Items []struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	} `json:"items"`
}

type webhookConfigurationListDoc struct {
	Items []struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Webhooks []struct {
			Name         string `json:"name"`
			ClientConfig struct {
				URL     string `json:"url"`
				Service *struct {
					Namespace string `json:"namespace"`
					Name      string `json:"name"`
				} `json:"service"`
			} `json:"clientConfig"`
		} `json:"webhooks"`
	} `json:"items"`
}

type serviceDoc struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
}

func DiscoverExternalKueueNamespace(
	ctx context.Context,
	runner Runner,
	release, systemNamespace, preferredNamespace string,
) (string, bool, error) {
	target := strings.TrimSpace(preferredNamespace)
	if target == "" {
		target = defaultKueueNamespace
	}
	var doc deploymentListDoc
	if err := getJSON(ctx, runner, []string{"get", "deployments", "--namespace", target, "--output=json"}, &doc); err == nil {
		for _, deployment := range doc.Items {
			if isExternalKueueControllerDeployment(deployment, release, systemNamespace) {
				ns := deployment.Metadata.Namespace
				if ns == "" {
					ns = target
				}
				return ns, true, nil
			}
		}
	}
	if strings.TrimSpace(preferredNamespace) != "" {
		return "", false, nil
	}
	var all deploymentListDoc
	if err := getJSON(ctx, runner, []string{"get", "deployments", "--all-namespaces", "--output=json"}, &all); err != nil {
		return "", false, nil
	}
	var namespaces []string
	seen := make(map[string]struct{})
	for _, deployment := range all.Items {
		if !isExternalKueueControllerDeployment(deployment, release, systemNamespace) {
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
			"found existing Kueue controllers in multiple namespaces (%s); pass --kueue-namespace to select one",
			strings.Join(namespaces, ", "),
		)
	}
	return namespaces[0], true, nil
}

func isExternalKueueControllerDeployment(deployment deploymentDoc, release, systemNamespace string) bool {
	if !isKueueControllerDeployment(deployment) {
		return false
	}
	sameRelease := release != "" && deployment.Metadata.Labels["app.kubernetes.io/instance"] == release
	sameNamespace := deployment.Metadata.Namespace == "" || deployment.Metadata.Namespace == systemNamespace
	return !(sameRelease && sameNamespace)
}

func checkBYOKueue(ctx context.Context, runner Runner, opts Options) Result {
	explicitNamespace := strings.TrimSpace(opts.KueueNamespace)
	namespace := explicitNamespace
	if namespace == "" {
		namespace = defaultKueueNamespace
	}

	deploy, resolvedNS, err := findBYOKueueDeployment(ctx, runner, namespace, explicitNamespace == "")
	if err != nil {
		return fail("Kueue", fmt.Sprintf("BYO Kueue in %s: %v", namespace, err))
	}
	namespace = resolvedNS
	if deployRes := deploymentReadinessResult("Kueue", deploy); deployRes.Status != StatusPass {
		return fail("Kueue", fmt.Sprintf("BYO Kueue in %s: %s", namespace, deployRes.Detail))
	}

	if err := checkBYOKueueCRDs(ctx, runner); err != nil {
		return fail("Kueue", fmt.Sprintf("BYO Kueue in %s: %v", namespace, err))
	}

	requiredFrameworks := requiredKueueFrameworks(opts)
	if err := checkBYOKueueFrameworks(ctx, runner, namespace, requiredFrameworks); err != nil {
		return fail("Kueue", fmt.Sprintf("BYO Kueue in %s: %v", namespace, err))
	}

	if err := checkBYOKueueWebhooks(ctx, runner, namespace); err != nil {
		return fail("Kueue", fmt.Sprintf("BYO Kueue in %s: %v", namespace, err))
	}

	return pass(
		"Kueue",
		fmt.Sprintf(
			"BYO Kueue Deployment %s/%s is available (%d/%d), v1beta2 CRDs, required frameworks, and webhooks are healthy",
			namespace,
			deploy.Metadata.Name,
			deploy.Status.AvailableReplicas,
			deploy.Spec.Replicas,
		),
	)
}

func findBYOKueueDeployment(ctx context.Context, runner Runner, namespace string, allowClusterDiscovery bool) (deploymentDoc, string, error) {
	var doc deploymentListDoc
	args := []string{"get", "deployments", "--namespace", namespace, "--output=json"}
	if err := getJSON(ctx, runner, args, &doc); err != nil {
		return deploymentDoc{}, namespace, fmt.Errorf("list deployments: %w; verify --kueue-namespace", err)
	}
	var matches []deploymentDoc
	for _, deployment := range doc.Items {
		if isKueueControllerDeployment(deployment) {
			matches = append(matches, deployment)
		}
	}
	if len(matches) == 0 && allowClusterDiscovery {
		var all deploymentListDoc
		if err := getJSON(ctx, runner, []string{"get", "deployments", "--all-namespaces", "--output=json"}, &all); err == nil {
			for _, deployment := range all.Items {
				if isKueueControllerDeployment(deployment) {
					matches = append(matches, deployment)
				}
			}
			if len(matches) == 1 && matches[0].Metadata.Namespace != "" {
				return matches[0], matches[0].Metadata.Namespace, nil
			}
		}
	}
	if len(matches) == 0 {
		return deploymentDoc{}, namespace, fmt.Errorf("controller Deployment not found; install Kueue or pass --kueue-namespace")
	}
	if len(matches) > 1 {
		return deploymentDoc{}, namespace, fmt.Errorf("found %d Kueue controller Deployments; expected exactly one", len(matches))
	}
	resolvedNS := namespace
	if matches[0].Metadata.Namespace != "" {
		resolvedNS = matches[0].Metadata.Namespace
	}
	return matches[0], resolvedNS, nil
}

func isKueueControllerDeployment(deployment deploymentDoc) bool {
	name := strings.ToLower(deployment.Metadata.Name)
	if strings.Contains(name, "kueueviz") {
		return false
	}
	if strings.HasPrefix(deployment.Metadata.Labels["helm.sh/chart"], "kueue-") {
		return true
	}
	if strings.EqualFold(deployment.Metadata.Labels["app.kubernetes.io/name"], "kueue") &&
		(deployment.Metadata.Labels["control-plane"] == "controller-manager" ||
			strings.Contains(name, "controller")) {
		return true
	}
	return strings.Contains(name, "kueue") && strings.Contains(name, "controller")
}

func getCRDList(ctx context.Context, runner Runner, names []string) ([]crdDoc, error) {
	args := append([]string{"get", "crd"}, names...)
	args = append(args, "--ignore-not-found", "--output=json")
	output, err := runner.Raw(ctx, args, nil)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return nil, nil
	}
	var doc struct {
		Kind  string   `json:"kind"`
		Items []crdDoc `json:"items"`
	}
	if err := json.Unmarshal([]byte(trimmed), &doc); err != nil {
		return nil, fmt.Errorf("decode kubectl output for %q: %w", strings.Join(args, " "), err)
	}
	if doc.Kind == "CustomResourceDefinition" {
		var single crdDoc
		if err := json.Unmarshal([]byte(trimmed), &single); err != nil {
			return nil, fmt.Errorf("decode kubectl output for %q: %w", strings.Join(args, " "), err)
		}
		if single.Metadata.Name == "" {
			return nil, nil
		}
		return []crdDoc{single}, nil
	}
	return doc.Items, nil
}

func checkBYOKueueCRDs(ctx context.Context, runner Runner) error {
	items, err := getCRDList(ctx, runner, requiredBYOKueueCRDs)
	if err != nil {
		return fmt.Errorf("inspect Kueue CRDs: %w", err)
	}
	byName := make(map[string]crdDoc, len(items))
	for _, crd := range items {
		byName[crd.Metadata.Name] = crd
	}
	var missing []string
	var incompatible []string
	for _, name := range requiredBYOKueueCRDs {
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
		servesV1Beta2 := false
		for _, version := range crd.Spec.Versions {
			if version.Name == "v1beta2" && version.Served {
				servesV1Beta2 = true
				break
			}
		}
		if !servesV1Beta2 {
			incompatible = append(incompatible, name+" (missing served v1beta2)")
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required Kueue CRDs: %s", strings.Join(missing, ", "))
	}
	if len(incompatible) > 0 {
		return fmt.Errorf("Kueue CRDs do not serve kueue.x-k8s.io/v1beta2: %s", strings.Join(incompatible, ", "))
	}
	return nil
}

func requiredKueueFrameworks(opts Options) []string {
	frameworks := append([]string(nil), coreRequiredBYOKueueFrameworks...)
	if !slices.Contains(opts.DisabledComponents, ComponentKubeRay) || strings.TrimSpace(opts.KubeRayNamespace) != "" {
		frameworks = append(frameworks, rayRequiredBYOKueueFrameworks...)
	}
	sort.Strings(frameworks)
	return frameworks
}

func checkBYOKueueFrameworks(ctx context.Context, runner Runner, namespace string, required []string) error {
	var doc configMapListDoc
	args := []string{"get", "configmaps", "--namespace", namespace, "--output=json"}
	if err := getJSON(ctx, runner, args, &doc); err != nil {
		return fmt.Errorf("inspect Kueue manager config: %w", err)
	}
	var rawConfig string
	for _, cm := range doc.Items {
		if content := strings.TrimSpace(cm.Data["controller_manager_config.yaml"]); content != "" {
			rawConfig = content
			if strings.Contains(strings.ToLower(cm.Metadata.Name), "kueue") {
				break
			}
		}
	}
	if rawConfig == "" {
		return fmt.Errorf("ConfigMap with controller_manager_config.yaml not found in %s", namespace)
	}
	var cfg struct {
		Integrations struct {
			Frameworks []string `yaml:"frameworks"`
		} `yaml:"integrations"`
	}
	if err := yaml.Unmarshal([]byte(rawConfig), &cfg); err != nil {
		return fmt.Errorf("parse controller_manager_config.yaml: %w", err)
	}
	enabled := make(map[string]struct{}, len(cfg.Integrations.Frameworks))
	for _, framework := range cfg.Integrations.Frameworks {
		enabled[strings.TrimSpace(framework)] = struct{}{}
	}
	var missing []string
	for _, framework := range required {
		if _, ok := enabled[framework]; !ok {
			missing = append(missing, framework)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("integrations.frameworks is missing required TauGrid frameworks: %s", strings.Join(missing, ", "))
	}
	return nil
}

func checkBYOKueueWebhooks(ctx context.Context, runner Runner, namespace string) error {
	services := make(map[string]struct{})
	for _, resource := range []string{"validatingwebhookconfigurations", "mutatingwebhookconfigurations"} {
		var doc webhookConfigurationListDoc
		if err := getJSON(ctx, runner, []string{"get", resource, "--output=json"}, &doc); err != nil {
			return fmt.Errorf("inspect %s: %w", resource, err)
		}
		matched := false
		for _, item := range doc.Items {
			nameMatch := strings.Contains(strings.ToLower(item.Metadata.Name), "kueue")
			for _, wh := range item.Webhooks {
				svc := wh.ClientConfig.Service
				if svc != nil && svc.Namespace == namespace && (nameMatch || strings.Contains(strings.ToLower(svc.Name), "kueue")) {
					matched = true
					if svc.Name != "" {
						services[svc.Name] = struct{}{}
					}
				} else if nameMatch && strings.TrimSpace(wh.ClientConfig.URL) != "" {
					matched = true
				}
			}
		}
		if !matched {
			return fmt.Errorf("no healthy Kueue %s found targeting namespace %s", resource, namespace)
		}
	}
	serviceNames := make([]string, 0, len(services))
	for name := range services {
		serviceNames = append(serviceNames, name)
	}
	sort.Strings(serviceNames)
	for _, svcName := range serviceNames {
		var svc serviceDoc
		if err := getJSON(ctx, runner, []string{"get", "service", svcName, "--namespace", namespace, "--output=json"}, &svc); err != nil {
			return fmt.Errorf("webhook Service %s/%s is unavailable: %w", namespace, svcName, err)
		}
	}
	return nil
}

func checkExternalClusterQueues(ctx context.Context, runner Runner) Result {
	var queues clusterQueueListDoc
	if err := getJSON(ctx, runner, []string{"get", "clusterqueues", "--output=json"}, &queues); err != nil {
		return fail("Baseline queue", fmt.Sprintf("baselineQueue.enabled is false, but failed to inspect BYO ClusterQueues: %v", err))
	}
	var active []string
	for _, queue := range queues.Items {
		cond, ok := findCondition(queue.Status.Conditions, "Active")
		if ok && cond.Status == "True" {
			active = append(active, queue.Metadata.Name)
		}
	}
	sort.Strings(active)
	if len(active) == 0 {
		return skip("Baseline queue", "baselineQueue.enabled is false in the Helm release; no Active BYO ClusterQueues observed yet")
	}
	return pass(
		"Baseline queue",
		fmt.Sprintf("baselineQueue.enabled is false; %d Active BYO ClusterQueue(s) available (%s)", len(active), strings.Join(active, ", ")),
	)
}
