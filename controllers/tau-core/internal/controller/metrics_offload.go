// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"strings"

	tauv1alpha1 "github.com/Azure/taugrid/controllers/tau-core/api/v1alpha1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

func validateMetricsOffloadImage(image string) error {
	image = strings.TrimSpace(image)
	if image == "" {
		return fmt.Errorf("metrics offload image is required when metrics offload is enabled")
	}
	if strings.ContainsAny(image, " \t\r\n") {
		return fmt.Errorf("metrics offload image must not contain whitespace")
	}
	if strings.Contains(image, "@sha256:") {
		return nil
	}
	lastSlash := strings.LastIndex(image, "/")
	lastColon := strings.LastIndex(image, ":")
	if lastColon <= lastSlash || lastColon == len(image)-1 {
		return fmt.Errorf("metrics offload image %q must include an explicit non-latest tag or @sha256 digest", image)
	}
	if strings.EqualFold(image[lastColon+1:], "latest") {
		return fmt.Errorf("metrics offload image must not use the unpinned :latest tag")
	}
	return nil
}

func validateClusterMetricsOffloadDefaults(defaults *tauv1alpha1.TauMetricsOffloadDefaults) error {
	if defaults == nil {
		return nil
	}
	image := strings.TrimSpace(defaults.Image)
	if image != "" {
		if image != defaults.Image {
			return fmt.Errorf("workspaceDefaults.metricsOffload.image must not contain leading or trailing whitespace")
		}
		if err := validateMetricsOffloadImage(image); err != nil {
			return fmt.Errorf("workspaceDefaults.metricsOffload.image: %w", err)
		}
	}
	uri := strings.TrimSpace(defaults.ADXClusterURI)
	if uri != "" {
		if uri != defaults.ADXClusterURI || strings.ContainsAny(uri, " \t\r\n") {
			return fmt.Errorf("workspaceDefaults.metricsOffload.adxClusterURI %q must not contain whitespace", defaults.ADXClusterURI)
		}
		parsed, err := url.Parse(uri)
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return fmt.Errorf("workspaceDefaults.metricsOffload.adxClusterURI %q must be a valid https:// URL", defaults.ADXClusterURI)
		}
	}
	out := strings.TrimSpace(defaults.Out)
	if out != "" {
		if out != defaults.Out || !path.IsAbs(out) || path.Clean(out) != out || strings.Contains(out, `\`) {
			return fmt.Errorf("workspaceDefaults.metricsOffload.out %q must be a clean absolute container path", defaults.Out)
		}
		if out != "/data" && !strings.HasPrefix(out, "/data/") && out != "/var/run/tau" && !strings.HasPrefix(out, "/var/run/tau/") {
			return fmt.Errorf("workspaceDefaults.metricsOffload.out %q must be under /data or /var/run/tau", defaults.Out)
		}
	}
	if !defaults.Enabled {
		return nil
	}
	if image == "" {
		return fmt.Errorf("workspaceDefaults.metricsOffload.image is required when enabled is true")
	}
	if uri == "" {
		return fmt.Errorf("workspaceDefaults.metricsOffload.adxClusterURI is required when enabled is true")
	}
	if strings.TrimSpace(defaults.ADXDatabase) == "" {
		return fmt.Errorf("workspaceDefaults.metricsOffload.adxDatabase is required when enabled is true")
	}
	return nil
}

func metricsOffloadReadinessCondition(cluster *tauv1alpha1.TauCluster) *metav1.Condition {
	defaults := cluster.Spec.WorkspaceDefaults.MetricsOffload
	if defaults == nil {
		return nil
	}
	generation := cluster.Generation
	if err := validateClusterMetricsOffloadDefaults(defaults); err != nil {
		c := condition(
			tauv1alpha1.ConditionMetricsOffloadReady,
			metav1.ConditionFalse,
			"InvalidMetricsOffloadDefaults",
			err.Error(),
			generation,
		)
		return &c
	}
	if !defaults.Enabled {
		c := condition(
			tauv1alpha1.ConditionMetricsOffloadReady,
			metav1.ConditionTrue,
			"MetricsOffloadDisabled",
			"cluster metrics offload defaults are disabled",
			generation,
		)
		return &c
	}
	c := condition(
		tauv1alpha1.ConditionMetricsOffloadReady,
		metav1.ConditionTrue,
		"MetricsOffloadReady",
		fmt.Sprintf("cluster metrics offload defaults target %s/%s", defaults.ADXClusterURI, defaults.ADXDatabase),
		generation,
	)
	return &c
}

func normalizeMetricsOffloadDefaults(in *tauv1alpha1.TauMetricsOffloadDefaults) *tauv1alpha1.TauMetricsOffloadDefaults {
	if in == nil {
		return nil
	}
	return &tauv1alpha1.TauMetricsOffloadDefaults{
		Enabled:       in.Enabled,
		Image:         strings.TrimSpace(in.Image),
		ADXClusterURI: strings.TrimSpace(in.ADXClusterURI),
		ADXDatabase:   strings.TrimSpace(in.ADXDatabase),
		ADXTable:      strings.TrimSpace(in.ADXTable),
		ADXMapping:    strings.TrimSpace(in.ADXMapping),
		Out:           strings.TrimSpace(in.Out),
	}
}

func clusterMetricsOffloadEnabled(ctx context.Context, reader client.Reader) (bool, error) {
	var cluster tauv1alpha1.TauCluster
	if err := reader.Get(ctx, client.ObjectKey{Name: tauv1alpha1.TauClusterSingletonName}, &cluster); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	defaults := cluster.Spec.WorkspaceDefaults.MetricsOffload
	return defaults != nil && defaults.Enabled && validateClusterMetricsOffloadDefaults(defaults) == nil, nil
}

func workspaceMetricsOffloadDisabled(workspace *tauv1alpha1.TauWorkspace) bool {
	return workspace.Spec.Defaults.MetricsOffload != nil &&
		workspace.Spec.Defaults.MetricsOffload.Enabled != nil &&
		!*workspace.Spec.Defaults.MetricsOffload.Enabled
}

func metricsOffloadChangePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			cluster, ok := e.Object.(*tauv1alpha1.TauCluster)
			return ok && cluster.Name == tauv1alpha1.TauClusterSingletonName &&
				cluster.Spec.WorkspaceDefaults.MetricsOffload != nil
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			cluster, ok := e.Object.(*tauv1alpha1.TauCluster)
			return ok && cluster.Name == tauv1alpha1.TauClusterSingletonName &&
				cluster.Spec.WorkspaceDefaults.MetricsOffload != nil
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldCluster, oldOK := e.ObjectOld.(*tauv1alpha1.TauCluster)
			newCluster, newOK := e.ObjectNew.(*tauv1alpha1.TauCluster)
			if !oldOK || !newOK || newCluster.Name != tauv1alpha1.TauClusterSingletonName {
				return false
			}
			return !apiequality.Semantic.DeepEqual(
				oldCluster.Spec.WorkspaceDefaults.MetricsOffload,
				newCluster.Spec.WorkspaceDefaults.MetricsOffload,
			)
		},
		GenericFunc: func(event.GenericEvent) bool {
			return false
		},
	}
}
