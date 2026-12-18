// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	tauv1alpha1 "github.com/Azure/taugrid/controllers/tau-core/api/v1alpha1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	notReadyRequeue = 30 * time.Second
	readyRequeue    = 5 * time.Minute
)

type TauWorkspaceReconciler struct {
	client.Client
	APIReader       client.Reader
	SystemNamespace string
}

// +kubebuilder:rbac:groups=tau.azure.com,resources=workspaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=tau.azure.com,resources=clusters;teams,verbs=get;list;watch
// +kubebuilder:rbac:groups=tau.azure.com,resources=workspaces,verbs=update;patch
// +kubebuilder:rbac:groups=tau.azure.com,resources=workspaces/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=localqueues,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=clusterqueues,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kueue.x-k8s.io,resources=workloads,verbs=get;list;watch

func (r *TauWorkspaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("tauworkspace", req.NamespacedName.String())

	var workspace tauv1alpha1.TauWorkspace
	if err := r.apiReader().Get(ctx, req.NamespacedName, &workspace); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if workspace.Namespace != systemNamespace(r.SystemNamespace) {
		logger.Info("ignoring workspace outside system namespace", "systemNamespace", systemNamespace(r.SystemNamespace))
		return ctrl.Result{}, nil
	}
	storedQueue := workspace.Spec.Queue
	if !workspace.ObjectMeta.DeletionTimestamp.IsZero() {
		unlock := lockTeamQuota()
		defer unlock()
		uid := workspace.UID
		if err := r.apiReader().Get(ctx, req.NamespacedName, &workspace); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
		if workspace.UID != uid {
			return ctrl.Result{}, fmt.Errorf("workspace %q changed identity while waiting for quota locks; retrying", workspace.Name)
		}
		if workspace.DeletionTimestamp.IsZero() {
			return ctrl.Result{Requeue: true}, nil
		}
		storedQueue = workspace.Spec.Queue
		if controllerutil.ContainsFinalizer(&workspace, workspaceFinalizer) {
			if workspace.UID == "" || workspace.Annotations[annotationOwnerUID] != string(workspace.UID) {
				migrated, err := r.migrateLegacyWorkspaceOwnership(ctx, &workspace)
				if err != nil {
					return ctrl.Result{}, err
				}
				if migrated {
					return ctrl.Result{Requeue: true}, nil
				}
			}
			if err := r.cleanupWorkspaceAccess(ctx, &workspace); err != nil {
				return ctrl.Result{}, err
			}
			workspace.Spec.Queue = storedQueue
			controllerutil.RemoveFinalizer(&workspace, workspaceFinalizer)
			if err := r.Update(ctx, &workspace); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}
	if !controllerutil.ContainsFinalizer(&workspace, workspaceFinalizer) {
		controllerutil.AddFinalizer(&workspace, workspaceFinalizer)
		if err := r.Update(ctx, &workspace); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}
	compatibilityUpdated, err := r.ensureV0PrimaryDiscoveryCompatibility(ctx, &workspace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if compatibilityUpdated {
		return ctrl.Result{Requeue: true}, nil
	}
	migrated, err := r.migrateLegacyWorkspaceOwnership(ctx, &workspace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if migrated {
		return ctrl.Result{Requeue: true}, nil
	}
	if strings.TrimSpace(workspace.Spec.Queue) == "" {
		resolved, err := r.getDefaultWorkspaceQueue(ctx)
		if err != nil {
			return r.reportUnresolvedQueue(ctx, &workspace, err.Error())
		}
		workspace.Spec.Queue = resolved
	}
	return r.syncWorkspace(ctx, &workspace)
}

func (r *TauWorkspaceReconciler) apiReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *TauWorkspaceReconciler) SetupWithManager(mgr ctrl.Manager, teamAPIAvailable bool) error {
	controller := ctrl.NewControllerManagedBy(mgr).
		For(&tauv1alpha1.TauWorkspace{}).
		Watches(
			&tauv1alpha1.TauCluster{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				cluster, ok := obj.(*tauv1alpha1.TauCluster)
				if !ok || cluster.Name != tauv1alpha1.TauClusterSingletonName {
					return nil
				}
				var workspaces tauv1alpha1.TauWorkspaceList
				if err := r.List(ctx, &workspaces, client.InNamespace(systemNamespace(r.SystemNamespace))); err != nil {
					return nil
				}
				requests := make([]reconcile.Request, 0, len(workspaces.Items))
				for i := range workspaces.Items {
					requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&workspaces.Items[i])})
				}
				return requests
			}),
			builder.WithPredicates(metricsOffloadChangePredicate()),
		)
	for _, object := range workspaceWatchObjects(teamAPIAvailable) {
		controller = controller.Watches(object, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			team, ok := obj.(*tauv1alpha1.TauTeam)
			if !ok {
				return nil
			}
			var workspaces tauv1alpha1.TauWorkspaceList
			if err := r.List(ctx, &workspaces, client.InNamespace(team.Namespace)); err != nil {
				return nil
			}
			requests := make([]reconcile.Request, 0, len(workspaces.Items))
			for i := range workspaces.Items {
				workspace := &workspaces.Items[i]
				if workspace.Spec.TeamRef != nil && workspace.Spec.TeamRef.Name == team.Name {
					requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(workspace)})
				}
			}
			return requests
		}))
	}
	return controller.Complete(r)
}

func workspaceWatchObjects(teamAPIAvailable bool) []client.Object {
	if !teamAPIAvailable {
		return nil
	}
	return []client.Object{&tauv1alpha1.TauTeam{}}
}
