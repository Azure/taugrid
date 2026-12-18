// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"context"
	"fmt"
	"path"
	"strings"

	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
)

type workspacePlacement struct {
	Workspace    string
	WorkspaceUID string
	Namespace    string
	LocalQueue   string
	ClusterQueue string
}

func resolveWorkspacePlacement(w tauworkspace.Workspace, connection workspaceconnection.ActiveConnection) (workspacePlacement, error) {
	return resolveWorkspacePlacementForUse(w, connection, true)
}

func resolveExistingWorkspacePlacement(
	w tauworkspace.Workspace,
	connection workspaceconnection.ActiveConnection,
) (workspacePlacement, error) {
	return resolveWorkspacePlacementForUse(w, connection, false)
}

func resolveWorkspacePlacementForUse(
	w tauworkspace.Workspace,
	connection workspaceconnection.ActiveConnection,
	requireReady bool,
) (workspacePlacement, error) {
	if requireReady && !tauworkspace.Ready(w) {
		return workspacePlacement{}, fmt.Errorf("workspace %q is not Ready (phase=%s)", w.Metadata.Name, w.Status.Phase)
	}
	if expected := strings.TrimSpace(connection.Workspace); expected != "" && expected != strings.TrimSpace(w.Metadata.Name) {
		return workspacePlacement{}, fmt.Errorf("active connection workspace %q conflicts with TauWorkspace %q", expected, w.Metadata.Name)
	}
	if expected, actual := strings.TrimSpace(connection.WorkspaceUID), strings.TrimSpace(w.Metadata.UID); expected != "" && actual != expected {
		return workspacePlacement{}, fmt.Errorf(
			"active connection workspace UID %q conflicts with TauWorkspace %q UID %q; reconnect the repository workspace",
			expected,
			w.Metadata.Name,
			actual,
		)
	}

	placement := workspacePlacement{
		Workspace:    strings.TrimSpace(w.Metadata.Name),
		WorkspaceUID: strings.TrimSpace(w.Metadata.UID),
		Namespace:    firstNonEmpty(w.Status.Target.ResolvedNamespace, w.Spec.Target.Namespace, w.Metadata.Name),
		LocalQueue:   firstNonEmpty(w.Status.Queue.LocalQueue, w.Spec.Queue),
		ClusterQueue: strings.TrimSpace(w.Status.Queue.ClusterQueue),
	}
	if workspaceConnectionQueueCompatible(w, connection, placement) {
		placement.LocalQueue = strings.TrimSpace(connection.Queue)
		placement.ClusterQueue = strings.TrimSpace(connection.ClusterQueue)
	}
	if placement.Namespace == "" {
		return workspacePlacement{}, fmt.Errorf("workspace %q has no resolved target namespace", w.Metadata.Name)
	}
	if placement.LocalQueue == "" {
		return workspacePlacement{}, fmt.Errorf("workspace %q has no resolved LocalQueue", w.Metadata.Name)
	}
	for _, cached := range []struct {
		field  string
		value  string
		actual string
	}{
		{field: "namespace", value: connection.Namespace, actual: placement.Namespace},
		{field: "LocalQueue", value: connection.Queue, actual: placement.LocalQueue},
	} {
		if value := strings.TrimSpace(cached.value); value != "" && value != cached.actual {
			return workspacePlacement{}, fmt.Errorf(
				"active connection %s %q conflicts with TauWorkspace %q %s %q; reconnect the repository workspace",
				cached.field,
				value,
				w.Metadata.Name,
				cached.field,
				cached.actual,
			)
		}
	}
	return placement, nil
}

func workspaceConnectionQueueCompatible(
	w tauworkspace.Workspace,
	connection workspaceconnection.ActiveConnection,
	placement workspacePlacement,
) bool {
	return tauworkspace.ClassifyQueueRoute(w).AllowsCompatibleAlias() &&
		connection.QueueVerified &&
		strings.TrimSpace(connection.Namespace) == placement.Namespace &&
		strings.TrimSpace(connection.Queue) != "" &&
		strings.TrimSpace(connection.Queue) != placement.LocalQueue &&
		strings.TrimSpace(connection.ClusterQueue) != ""
}

type compatibleQueueVerifyFunc func(ctx context.Context, kubeContext, kubeconfigPath, namespace, queue string) (string, error)

func verifyCompatibleQueueWithKubectl(
	ctx context.Context,
	kubeContext, kubeconfigPath, namespace, queue string,
) (string, error) {
	return (workspaceconnection.KubectlVerifier{}).VerifyCompatibleQueue(
		ctx,
		workspaceconnection.Descriptor{
			Cluster: workspaceconnection.ClusterDescriptor{ContextName: kubeContext},
		},
		kubeconfigPath,
		namespace,
		queue,
	)
}

func revalidateCachedWorkspaceQueueConnection(
	ctx context.Context,
	kubeContext, expectedNamespace string,
	currentWorkspace tauworkspace.Workspace,
	connection workspaceconnection.ActiveConnection,
	verifyQueue compatibleQueueVerifyFunc,
) (workspaceconnection.ActiveConnection, error) {
	if !tauworkspace.Ready(currentWorkspace) || currentWorkspace.Spec.TeamRef == nil {
		return connection, nil
	}
	if expected := strings.TrimSpace(connection.Workspace); expected != "" && expected != strings.TrimSpace(currentWorkspace.Metadata.Name) {
		return connection, nil
	}
	if expected, actual := strings.TrimSpace(connection.WorkspaceUID), strings.TrimSpace(currentWorkspace.Metadata.UID); expected != "" && actual != expected {
		return connection, nil
	}
	workspaceNamespace := firstNonEmpty(
		currentWorkspace.Status.Target.ResolvedNamespace,
		currentWorkspace.Spec.Target.Namespace,
		currentWorkspace.Metadata.Name,
	)
	if workspaceNamespace == "" || (expectedNamespace != "" && expectedNamespace != workspaceNamespace) {
		return connection, nil
	}
	if strings.TrimSpace(connection.Namespace) != workspaceNamespace {
		return connection, nil
	}
	cachedQueue := strings.TrimSpace(connection.Queue)
	if cachedQueue == "" || !connection.QueueVerified {
		return connection, nil
	}
	queueRoute := tauworkspace.ClassifyQueueRoute(currentWorkspace)
	if cachedQueue == queueRoute.LocalQueue || !queueRoute.AllowsCompatibleAlias() {
		return connection, nil
	}
	clusterQueue, err := verifyQueue(
		ctx,
		kubeContext,
		connection.KubeconfigPath,
		workspaceNamespace,
		cachedQueue,
	)
	if err != nil {
		return connection, fmt.Errorf("LocalQueue %s/%s: %w", workspaceNamespace, cachedQueue, err)
	}
	clusterQueue = strings.TrimSpace(clusterQueue)
	if clusterQueue == "" {
		return connection, fmt.Errorf("LocalQueue %s/%s has no backing ClusterQueue", workspaceNamespace, cachedQueue)
	}
	connection.ClusterQueue = clusterQueue
	return connection, nil
}

func applyWorkspaceDefaults(o unresolvedRunOptions, w tauworkspace.Workspace, runName string) (unresolvedRunOptions, error) {
	return applyWorkspaceDefaultsWithConnection(o, w, runName, workspaceconnection.ActiveConnection{})
}

func applyWorkspaceDefaultsWithConnection(
	o unresolvedRunOptions,
	w tauworkspace.Workspace,
	runName string,
	connection workspaceconnection.ActiveConnection,
) (unresolvedRunOptions, error) {
	placement, err := resolveWorkspacePlacement(w, connection)
	if err != nil {
		return o, err
	}
	o.experiment.Workspace = placement.Workspace
	o.workspace = placement.Workspace
	o.workspaceResultScope = w.Spec.Defaults.OutputRoot
	o.workspaceClusterQueue = placement.ClusterQueue
	if w.Spec.TeamRef != nil {
		o.workspaceTeam = strings.TrimSpace(w.Spec.TeamRef.Name)
	}
	if err := applyWorkspaceTeam(&o); err != nil {
		return o, err
	}
	workspaceNamespace := placement.Namespace
	if o.namespace != "" && o.namespace != workspaceNamespace {
		return o, fmt.Errorf("namespace %q conflicts with TauWorkspace %q target namespace %q", o.namespace, w.Metadata.Name, workspaceNamespace)
	}
	o.namespace = workspaceNamespace
	workspaceQueue := placement.LocalQueue
	queueAuto := o.queueAuto || isAutoQueue(o.queue)
	if o.queue != "" && !queueAuto && o.queue != workspaceQueue {
		return o, fmt.Errorf("queue %q conflicts with TauWorkspace %q LocalQueue %q", o.queue, w.Metadata.Name, workspaceQueue)
	}
	if !queueAuto {
		o.queue = workspaceQueue
		o.workspaceQueueResolved = workspaceQueue != ""
		o.workspaceClusterQueue = placement.ClusterQueue
	} else {
		o.queueAuto = true
	}
	if o.priorityTier == "" {
		o.priorityTier = workspacePriorityTier(w.Spec.Defaults.Priority)
	}
	if o.ttlSecondsAfterFinished == 0 && w.Spec.Defaults.TTLSecondsAfterFinished != nil {
		if ttl := *w.Spec.Defaults.TTLSecondsAfterFinished; ttl >= tauworkspace.MinTTLSecondsAfterFinished {
			o.ttlSecondsAfterFinished = ttl
		}
	}
	if w.Spec.WorkloadIdentity != nil && w.Spec.WorkloadIdentity.ServiceAccountName != "" {
		o.azureWorkloadIdentity = true
		if o.serviceAccountName == "" {
			o.serviceAccountName = w.Spec.WorkloadIdentity.ServiceAccountName
		}
	}
	if o.output != "" && w.Spec.Defaults.OutputRoot != "" {
		if err := validateRunOutputScope(o.output, w.Spec.Defaults.OutputRoot); err != nil {
			return o, fmt.Errorf("storage.output %q is outside TauWorkspace %q output root %q", o.output, w.Metadata.Name, w.Spec.Defaults.OutputRoot)
		}
	}
	if o.output == "" && w.Spec.Defaults.OutputRoot != "" && runName != "" && workspaceCanSetOutput(o) && workspaceHasDurableOutputMount(o) {
		o.output = path.Join(w.Spec.Defaults.OutputRoot, runName)
	}
	return o, nil
}

func validateRunOutputScope(output, scope string) error {
	output = path.Clean(strings.TrimSpace(output))
	scope = path.Clean(strings.TrimSpace(scope))
	if output == "." || scope == "." || (output != scope && !strings.HasPrefix(output, scope+"/")) {
		return fmt.Errorf("output path is outside the assigned result scope")
	}
	return nil
}

func workspaceCanSetOutput(o unresolvedRunOptions) bool {
	return o.file == ""
}

func workspaceHasDurableOutputMount(o unresolvedRunOptions) bool {
	return firstNonEmpty(o.dataPVC, o.resultPVC) != "" || len(o.volumeSpecs) > 0 || len(o.mountSpecs) > 0
}

func workspacePriorityTier(priority string) string {
	switch priority {
	case "normal":
		return ""
	default:
		return priority
	}
}

func managedWorkspaceClusterQueueName(workspace string) string {
	return tauworkspace.ManagedQueueName(workspace)
}

func applyWorkspaceTeam(o *unresolvedRunOptions) error {
	workspaceTeam := strings.TrimSpace(o.workspaceTeam)
	if workspaceTeam == "" {
		return nil
	}
	team := strings.TrimSpace(o.team)
	if team != "" && !o.teamInferred && !o.teamFromWorkspace && team != workspaceTeam {
		return fmt.Errorf("policy.team %q conflicts with TauWorkspace team %q", team, workspaceTeam)
	}
	if team == "" || o.teamInferred {
		o.teamFromWorkspace = true
	}
	o.team = workspaceTeam
	o.teamInferred = false
	return nil
}
