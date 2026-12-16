// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package controller

import "github.com/Azure/taugrid/controllers/tau-core/internal/labelkeys"

const (
	labelManagedBy                  = "app.kubernetes.io/managed-by"
	labelManagedByValue             = "tau-core-controller"
	labelTeam                       = labelkeys.LabelTeam
	labelWorkspace                  = labelkeys.LabelWorkspace
	labelWorkspaceLocalQueue        = labelkeys.LabelLocalQueue
	labelKueueDefaultLocalQueue     = "kueue.x-k8s.io/default-local-queue"
	labelPSAEnforce                 = "pod-security.kubernetes.io/enforce"
	labelPSAAudit                   = "pod-security.kubernetes.io/audit"
	labelPSAWarn                    = "pod-security.kubernetes.io/warn"
	labelAzureWIUse                 = "azure.workload.identity/use"
	labelUnboundedSite              = "unbounded-cloud.io/site"
	labelUnboundedNetworkDomain     = "unbounded-cloud.io/network-domain"
	labelUnboundedAcceleratorDomain = "unbounded-cloud.io/accelerator-domain"
	labelFlexSite                   = "net.unbounded-cloud.io/site"
	labelFlexNetworkDomain          = "net.unbounded-cloud.io/network-domain"
	labelFlexAcceleratorDomain      = "net.unbounded-cloud.io/accelerator-domain"
	labelRegion                     = "topology.kubernetes.io/region"
	labelHostname                   = "kubernetes.io/hostname"
	labelAKSCloud                   = "aks.azure.com/cloud"
	labelAKSRegion                  = "aks.azure.com/region"
	labelAKSAgentPool               = "kubernetes.azure.com/agentpool"
	labelAzureManaged               = "kubernetes.azure.com/managed"
	labelAzureManagedCluster        = "kubernetes.azure.com/managed-cluster"
	labelStretchManaged             = "aks.azure.com/stretch-managed"
	labelDiscoverGPUFlavors         = labelkeys.LabelDiscoverGPUFlavors

	tauGPUNodeTopologyName = "taugrid-gpu-topology"

	annotationApproved             = labelkeys.AnnotationApproved
	annotationRejected             = labelkeys.AnnotationRejected
	annotationReviewedBy           = labelkeys.AnnotationReviewedBy
	annotationAzureWIClientID      = "azure.workload.identity/client-id"
	annotationResultScope          = labelkeys.AnnotationResultScope
	annotationV0Primary            = labelkeys.AnnotationV0Primary
	annotationOwnerUID             = labelkeys.AnnotationOwnerUID
	annotationAdoptionNamespaceUID = labelkeys.AnnotationAdoptionNamespaceUID
	annotationManagedQuotaKeys     = labelkeys.AnnotationManagedQuotaKeys

	workspaceFinalizer = labelkeys.FinalizerWorkspaceCleanup
	teamFinalizer      = labelkeys.FinalizerTeamCleanup

	defaultRoleName            = "tau-researcher-v1"
	clusterQueueReaderRoleName = "tau-clusterqueue-reader-v1"
)
