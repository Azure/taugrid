// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/core/kube"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/Azure/taugrid/core/workloadmeta"
)

var newClusterInspectRunner = func(kubeContext string) validateNodesRunner { return kube.New(kubeContext) }

type (
	ClusterInspectReport struct {
		Context         string             `json:"context,omitempty"`
		SystemNamespace string             `json:"systemNamespace,omitempty"`
		Fleet           []inspectNodeGroup `json:"fleet"`
		Kueue           struct {
			Installed       bool                    `json:"installed"`
			ClusterQueues   []inspectClusterQueue   `json:"clusterQueues,omitempty"`
			ResourceFlavors []inspectResourceFlavor `json:"resourceFlavors,omitempty"`
			UnwiredGPUNodes []string                `json:"unwiredGPUNodes,omitempty"`
		} `json:"kueue"`
		TauCluster struct {
			Installed          bool             `json:"installed"`
			Name               string           `json:"name,omitempty"`
			Phase              string           `json:"phase,omitempty"`
			Generation         int64            `json:"generation,omitempty"`
			ObservedGeneration int64            `json:"observedGeneration,omitempty"`
			ProfileCount       int              `json:"profileCount"`
			ReadyProfiles      []inspectProfile `json:"readyProfiles,omitempty"`
		} `json:"tauCluster"`
		Workspaces struct {
			Installed bool               `json:"installed"`
			Items     []inspectWorkspace `json:"items,omitempty"`
			PVCs      []inspectPVC       `json:"pvcs,omitempty"`
		} `json:"workspaces"`
		Warnings []string `json:"warnings"`
	}
	inspectNodeGroup struct {
		InstanceType string         `json:"instanceType"`
		GPUProduct   string         `json:"gpuProduct,omitempty"`
		Arch         string         `json:"arch"`
		TotalNodes   int            `json:"totalNodes"`
		ReadyNodes   int            `json:"readyNodes"`
		TotalGPUs    int            `json:"totalGPUs"`
		ReadyGPUs    int            `json:"readyGPUs"`
		Drivers      []string       `json:"drivers,omitempty"`
		CUDAs        []string       `json:"cudas,omitempty"`
		ZoneNodes    int            `json:"zoneNodes"`
		CSIDrivers   map[string]int `json:"csiDrivers,omitempty"`
	}
	inspectClusterQueue struct {
		Name     string   `json:"name"`
		Cohort   string   `json:"cohort,omitempty"`
		Flavors  []string `json:"flavors,omitempty"`
		GPUQuota int64    `json:"gpuQuota"`
		Admitted int32    `json:"admitted"`
		Pending  int32    `json:"pending"`
	}
	inspectResourceFlavor struct {
		Name       string            `json:"name"`
		NodeLabels map[string]string `json:"nodeLabels,omitempty"`
		Queues     []string          `json:"queues,omitempty"`
		GPU        bool              `json:"gpu"`
		ReadyNodes int               `json:"readyNodes"`
		ReadyGPUs  int               `json:"readyGPUs"`
	}
	inspectProfile struct {
		Name      string   `json:"name"`
		Shape     string   `json:"shape"`
		Lanes     []string `json:"lanes,omitempty"`
		Teams     []string `json:"teams,omitempty"`
		Placement string   `json:"placement,omitempty"`
		HotVolume string   `json:"hotVolume,omitempty"`
	}
	inspectWorkspace struct {
		Name            string `json:"name"`
		SystemNamespace string `json:"systemNamespace"`
		TargetNamespace string `json:"targetNamespace"`
		Phase           string `json:"phase"`
		Team            string `json:"team,omitempty"`
		Queue           string `json:"queue,omitempty"`
	}
	inspectPVC struct {
		Namespace    string                              `json:"namespace"`
		Name         string                              `json:"name"`
		StorageClass string                              `json:"storageClass,omitempty"`
		AccessModes  []corev1.PersistentVolumeAccessMode `json:"accessModes,omitempty"`
		Capacity     string                              `json:"capacity,omitempty"`
	}
)

func newClusterInspectCmd() *cobra.Command {
	var kubeContext, systemNamespace, output string
	cmd := &cobra.Command{
		Use:     "inspect",
		Short:   "Inspect cluster GPU fleet, Kueue queues, workload profiles, and workspaces",
		Example: "  tau cluster inspect\n  tau cluster inspect --context aks-ai-runtime-flex\n  tau cluster inspect --system-namespace tau-platform -o json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			format := strings.ToLower(strings.TrimSpace(output))
			if format != "table" && format != "json" {
				return fmt.Errorf("-o/--output must be one of: table, json")
			}
			ctxName := strings.TrimSpace(kubeContext)
			report, err := collectClusterInspectReport(cmd.Context(), newClusterInspectRunner(ctxName), ctxName, strings.TrimSpace(systemNamespace))
			if err != nil {
				return err
			}
			if format == "json" {
				return writeJSON(cmd.OutOrStdout(), report)
			}
			renderClusterInspectTable(cmd.OutOrStdout(), report)
			return nil
		},
	}
	cmd.Flags().StringVar(&kubeContext, "context", defaultKubeContext(), kubeContextHelp())
	cmd.Flags().StringVar(&systemNamespace, "system-namespace", "", "namespace containing TauWorkspace resources (default: all namespaces)")
	cmd.Flags().StringVarP(&output, "output", "o", "table", "output format: table or json")
	return cmd
}

func collectClusterInspectReport(ctx context.Context, r validateNodesRunner, kubeContext, systemNamespace string) (ClusterInspectReport, error) {
	report := ClusterInspectReport{Context: kubeContext, SystemNamespace: systemNamespace, Fleet: []inspectNodeGroup{}, Warnings: []string{}}
	warnIf := func(cond bool, format string, args ...any) {
		if cond {
			report.Warnings = append(report.Warnings, fmt.Sprintf(format, args...))
		}
	}

	nodeList, err := fetchJSON[topologyNodeListDoc](ctx, r, []string{"get", "nodes", "-o", "json"})
	if err != nil {
		return report, fmt.Errorf("list nodes: %w", err)
	}
	slices.SortFunc(nodeList.Items, func(a, b topologyNodeDoc) int { return cmp.Compare(a.Metadata.Name, b.Metadata.Name) })

	csiByNode := map[string][]string{}
	if csi, err := fetchJSON[csiNodeListDoc](ctx, r, []string{"get", "csinode", "-o", "json"}); err == nil {
		for _, item := range csi.Items {
			for _, d := range item.Spec.Drivers {
				csiByNode[item.Metadata.Name] = addUnique(csiByNode[item.Metadata.Name], d.Name)
			}
		}
	} else if isMissingCRD(err) || helperPlacementDiscoveryDenied(err) {
		warnIf(true, "CSINode drivers unavailable: %v", err)
	} else {
		return report, fmt.Errorf("list csinodes: %w", err)
	}

	var readyNodes []topologyNodeDoc
	gpusByNode, groupIdx := map[string]int{}, map[[3]string]int{}
	for _, n := range nodeList.Items {
		whole, mig := countNVIDIAResources(n.Status.Allocatable)
		gpus, lbl := cmp.Or(whole, mig), n.Metadata.Labels
		gpusByNode[n.Metadata.Name] = gpus
		key := [3]string{nodeInstanceType(lbl), cmp.Or(lbl["nvidia.com/gpu.product"], lbl[workloadmeta.NodeLabelGPUClass], lbl["kubernetes.azure.com/accelerator"]), cmp.Or(lbl["kubernetes.io/arch"], lbl["beta.kubernetes.io/arch"])}
		idx, ok := groupIdx[key]
		if !ok {
			idx, groupIdx[key] = len(report.Fleet), len(report.Fleet)
			report.Fleet = append(report.Fleet, inspectNodeGroup{InstanceType: key[0], GPUProduct: key[1], Arch: key[2], CSIDrivers: map[string]int{}})
		}
		g := &report.Fleet[idx]
		g.TotalNodes, g.TotalGPUs = g.TotalNodes+1, g.TotalGPUs+gpus
		if nodeIsReady(n) {
			readyNodes = append(readyNodes, n)
			g.ReadyNodes, g.ReadyGPUs = g.ReadyNodes+1, g.ReadyGPUs+gpus
		}
		g.Drivers, g.CUDAs = addUnique(g.Drivers, lbl["nvidia.com/cuda.driver-version.full"]), addUnique(g.CUDAs, lbl["nvidia.com/cuda.runtime-version.full"])
		if lbl["topology.kubernetes.io/zone"] != "" {
			g.ZoneNodes++
		}
		for _, d := range csiByNode[n.Metadata.Name] {
			g.CSIDrivers[d]++
		}
	}
	slices.SortFunc(report.Fleet, func(a, b inspectNodeGroup) int {
		return cmp.Or(cmp.Compare(b.TotalGPUs, a.TotalGPUs), cmp.Compare(a.InstanceType, b.InstanceType), cmp.Compare(a.GPUProduct, b.GPUProduct), cmp.Compare(a.Arch, b.Arch))
	})
	for _, g := range report.Fleet {
		warnIf(g.TotalGPUs > 0 && g.ZoneNodes < g.TotalNodes, "GPU node group %s is missing topology.kubernetes.io/zone on %d/%d node(s)", strings.TrimSpace(dash(g.InstanceType)+" "+g.GPUProduct), g.TotalNodes-g.ZoneNodes, g.TotalNodes)
	}

	var rfList struct{ Items []topologyResourceFlavorDoc }
	cqList, cqOK, err := fetchOptional[struct {
		Items []struct {
			topologyClusterQueueDoc
			Status struct{ AdmittedWorkloads, PendingWorkloads int32 }
		}
	}](ctx, r, "clusterqueues", "get", "clusterqueues.kueue.x-k8s.io", "-o", "json")
	if err != nil {
		return report, err
	}
	if cqOK {
		if rfList, report.Kueue.Installed, err = fetchOptional[struct{ Items []topologyResourceFlavorDoc }](ctx, r, "resourceflavors", "get", "resourceflavors.kueue.x-k8s.io", "-o", "json"); err != nil {
			return report, err
		}
	}
	if report.Kueue.Installed {
		rfExists, flavorRefs, gpuWired, wiredNodes := map[string]bool{}, map[string][]string{}, map[string]bool{}, map[string]bool{}
		for _, cq := range cqList.Items {
			flavors, gpuQuota := []string(nil), int64(0)
			for _, rg := range cq.Spec.ResourceGroups {
				for _, f := range rg.Flavors {
					flavors, flavorRefs[f.Name] = addUnique(flavors, f.Name), addUnique(flavorRefs[f.Name], cq.Metadata.Name)
					for _, res := range f.Resources {
						if isRenderedGPUResource(res.Name) {
							gpuQuota += res.NominalQuota.Int64()
							gpuWired[f.Name] = gpuWired[f.Name] || quotaHasCapacity(res.NominalQuota, res.BorrowingLimit, cq.hasCohort())
						}
					}
				}
			}
			report.Kueue.ClusterQueues = append(report.Kueue.ClusterQueues, inspectClusterQueue{Name: cq.Metadata.Name, Cohort: cmp.Or(cq.Spec.CohortName, cq.Spec.Cohort), Flavors: flavors, GPUQuota: gpuQuota, Admitted: cq.Status.AdmittedWorkloads, Pending: cq.Status.PendingWorkloads})
		}
		slices.SortFunc(report.Kueue.ClusterQueues, func(a, b inspectClusterQueue) int { return cmp.Compare(a.Name, b.Name) })
		for _, rf := range rfList.Items {
			rfExists[rf.Metadata.Name] = true
			mNodes, mGPUs := 0, 0
		nextNode:
			for _, n := range readyNodes {
				for k, v := range rf.Spec.NodeLabels {
					if n.Metadata.Labels[k] != v {
						continue nextNode
					}
				}
				mNodes, mGPUs = mNodes+1, mGPUs+gpusByNode[n.Metadata.Name]
				wiredNodes[n.Metadata.Name] = wiredNodes[n.Metadata.Name] || gpuWired[rf.Metadata.Name]
			}
			report.Kueue.ResourceFlavors = append(report.Kueue.ResourceFlavors, inspectResourceFlavor{Name: rf.Metadata.Name, NodeLabels: rf.Spec.NodeLabels, Queues: flavorRefs[rf.Metadata.Name], GPU: gpuWired[rf.Metadata.Name], ReadyNodes: mNodes, ReadyGPUs: mGPUs})
		}
		slices.SortFunc(report.Kueue.ResourceFlavors, func(a, b inspectResourceFlavor) int { return cmp.Compare(a.Name, b.Name) })
		for _, cq := range report.Kueue.ClusterQueues {
			for _, f := range cq.Flavors {
				warnIf(!rfExists[f], "ClusterQueue %s references missing ResourceFlavor %s", cq.Name, f)
			}
		}
		unwiredGPUs := 0
		for _, n := range readyNodes {
			if gpus := gpusByNode[n.Metadata.Name]; gpus > 0 && !wiredNodes[n.Metadata.Name] {
				report.Kueue.UnwiredGPUNodes = append(report.Kueue.UnwiredGPUNodes, n.Metadata.Name)
				unwiredGPUs += gpus
			}
		}
		warnIf(len(report.Kueue.UnwiredGPUNodes) > 0, "unwired GPU nodes: %d node(s) (%d GPUs) are Ready but not matched by any ClusterQueue ResourceFlavor (%s)", len(report.Kueue.UnwiredGPUNodes), unwiredGPUs, strings.Join(report.Kueue.UnwiredGPUNodes, ", "))
	}

	if tcList, tcOK, err := fetchOptional[struct {
		Items []struct {
			Metadata metav1.ObjectMeta
			Spec     struct{ WorkloadProfiles []profile.WorkloadProfile }
			Status   struct {
				Phase              string
				ObservedGeneration int64
				WorkloadProfiles   profile.ProfileSetStatus
			}
		}
	}](ctx, r, "tauclusters", "get", "clusters.tau.azure.com", "-o", "json"); err != nil {
		return report, err
	} else if report.TauCluster.Installed = tcOK; tcOK && len(tcList.Items) > 0 {
		sel := tcList.Items[0]
		for _, item := range tcList.Items[1:] {
			if item.Metadata.Name == profile.TauClusterName {
				sel = item
			}
		}
		tc := &report.TauCluster
		tc.Name, tc.Phase, tc.Generation, tc.ObservedGeneration = sel.Metadata.Name, sel.Status.Phase, sel.Metadata.Generation, sel.Status.ObservedGeneration
		tc.ProfileCount = cmp.Or(len(sel.Status.WorkloadProfiles.Profiles), max(int(sel.Status.WorkloadProfiles.Observed), len(sel.Spec.WorkloadProfiles)))
		slices.SortFunc(sel.Status.WorkloadProfiles.Profiles, func(a, b profile.ResolvedWorkloadProfile) int { return cmp.Compare(a.Name, b.Name) })
		var noHot []string
		for _, p := range sel.Status.WorkloadProfiles.Profiles {
			if !slices.ContainsFunc(p.Conditions, func(c metav1.Condition) bool {
				return c.Type == profile.ConditionReady && c.Status == metav1.ConditionTrue && (c.ObservedGeneration == 0 || tc.Generation == 0 || c.ObservedGeneration == tc.Generation)
			}) {
				continue
			}
			hot := ""
			if p.HotVolume != nil {
				hot = p.HotVolume.StorageClassName
			}
			if p.GPUsPerWorker > 0 && hot == "" {
				noHot = append(noHot, p.Name)
			}
			tc.ReadyProfiles = append(tc.ReadyProfiles, inspectProfile{Name: p.Name, Shape: fmt.Sprintf("%dx%d", p.WorkerCount, p.GPUsPerWorker), Lanes: p.Applicability.Lanes, Teams: p.Applicability.Teams, Placement: p.Placement, HotVolume: hot})
		}
		warnIf(tc.Phase != "Ready", "TauCluster %s phase is %s (expected Ready)", dash(tc.Name), dash(tc.Phase))
		warnIf(tc.Generation > 0 && tc.ObservedGeneration != tc.Generation, "TauCluster %s status is stale (observedGeneration %d != generation %d)", dash(tc.Name), tc.ObservedGeneration, tc.Generation)
		warnIf(len(noHot) > 0, "GPU workload profile(s) without hotVolume: %s", strings.Join(noHot, ", "))
	}

	wsArgs := []string{"get", "workspaces.tau.azure.com", "--all-namespaces", "-o", "json"}
	if systemNamespace != "" {
		wsArgs = []string{"get", "workspaces.tau.azure.com", "-n", systemNamespace, "-o", "json"}
	}
	if wsList, wsOK, err := fetchOptional[tauworkspace.WorkspaceList](ctx, r, "tauworkspaces", wsArgs...); err != nil {
		return report, err
	} else if report.Workspaces.Installed = wsOK; wsOK {
		slices.SortFunc(wsList.Items, func(a, b tauworkspace.Workspace) int {
			return cmp.Or(cmp.Compare(a.Metadata.Namespace, b.Metadata.Namespace), cmp.Compare(a.Metadata.Name, b.Metadata.Name))
		})
		targetNS := map[string]bool{}
		for _, w := range wsList.Items {
			ns, team := tauworkspace.ResolvedNamespace(w), ""
			if w.Spec.TeamRef != nil {
				team = w.Spec.TeamRef.Name
			}
			report.Workspaces.Items = append(report.Workspaces.Items, inspectWorkspace{Name: w.Metadata.Name, SystemNamespace: w.Metadata.Namespace, TargetNamespace: ns, Phase: w.Status.Phase, Team: team, Queue: tauworkspace.ResolvedLocalQueue(w)})
			warnIf(w.Status.Phase != "Ready", "workspace %s/%s phase is %s (expected Ready)", dash(w.Metadata.Namespace), w.Metadata.Name, dash(w.Status.Phase))
			if ns != "" {
				targetNS[ns] = true
			}
		}
		if len(targetNS) > 0 {
			pvcList, err := fetchJSON[corev1.PersistentVolumeClaimList](ctx, r, []string{"get", "pvc", "--all-namespaces", "-o", "json"})
			if err != nil && helperPlacementDiscoveryDenied(err) {
				err = nil
				for _, ns := range slices.Sorted(maps.Keys(targetNS)) {
					if nsDoc, nsErr := fetchJSON[corev1.PersistentVolumeClaimList](ctx, r, []string{"get", "pvc", "-n", ns, "-o", "json"}); nsErr == nil {
						pvcList.Items = append(pvcList.Items, nsDoc.Items...)
					} else if helperPlacementDiscoveryDenied(nsErr) {
						warnIf(true, "unable to list PVCs in namespace %s: %v", ns, nsErr)
					} else {
						return report, fmt.Errorf("list pvcs in namespace %s: %w", ns, nsErr)
					}
				}
			}
			if err != nil {
				return report, fmt.Errorf("list pvcs: %w", err)
			}
			for _, p := range pvcList.Items {
				if !targetNS[p.Namespace] || p.Status.Phase != corev1.ClaimBound {
					continue
				}
				sc, capStr, modes := "", "", p.Status.AccessModes
				if p.Spec.StorageClassName != nil {
					sc = *p.Spec.StorageClassName
				}
				if len(modes) == 0 {
					modes = p.Spec.AccessModes
				}
				if qty := p.Status.Capacity.Storage(); !qty.IsZero() {
					capStr = qty.String()
				} else if qty = p.Spec.Resources.Requests.Storage(); !qty.IsZero() {
					capStr = qty.String()
				}
				report.Workspaces.PVCs = append(report.Workspaces.PVCs, inspectPVC{Namespace: p.Namespace, Name: p.Name, StorageClass: sc, AccessModes: modes, Capacity: capStr})
			}
			slices.SortFunc(report.Workspaces.PVCs, func(a, b inspectPVC) int {
				return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
			})
		}
	}

	return report, nil
}

func fetchOptional[T any](ctx context.Context, r validateNodesRunner, label string, args ...string) (T, bool, error) {
	doc, err := fetchJSON[T](ctx, r, args)
	if err == nil || isMissingCRD(err) {
		return doc, err == nil, nil
	}
	return doc, false, fmt.Errorf("list %s: %w", label, err)
}

func isMissingCRD(err error) bool {
	return isUnknownResourceError(err) || strings.Contains(strings.ToLower(err.Error()), "could not find the requested resource")
}

func addUnique(s []string, v string) []string {
	if v = strings.TrimSpace(v); v != "" && !slices.Contains(s, v) {
		s = append(s, v)
		slices.Sort(s)
	}
	return s
}

func printInspectTable[T any](w io.Writer, header, empty string, items []T, format func(T) string) {
	if len(items) == 0 {
		fmt.Fprintln(w, "  "+empty)
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "  "+header)
	for _, item := range items {
		fmt.Fprintln(tw, "  "+format(item))
	}
	_ = tw.Flush()
}

func renderClusterInspectTable(w io.Writer, r ClusterInspectReport) {
	dashJoin := func(s []string) string { return dash(strings.Join(s, ", ")) }
	section := func(title string, installed bool) bool {
		fmt.Fprintln(w, "\n"+title)
		if !installed {
			fmt.Fprintln(w, "  not installed")
		}
		return installed
	}
	fmt.Fprintf(w, "Cluster: %s\n", dash(r.Context))
	if r.SystemNamespace != "" {
		fmt.Fprintf(w, "System Namespace: %s\n", r.SystemNamespace)
	}
	var totalNodes, readyNodes, totalGPUs, readyGPUs int
	for _, g := range r.Fleet {
		totalNodes, readyNodes, totalGPUs, readyGPUs = totalNodes+g.TotalNodes, readyNodes+g.ReadyNodes, totalGPUs+g.TotalGPUs, readyGPUs+g.ReadyGPUs
	}
	fmt.Fprintf(w, "\nNodes & GPU Fleet (%d/%d ready, %d/%d GPUs ready)\n", readyNodes, totalNodes, readyGPUs, totalGPUs)
	printInspectTable(w, "INSTANCE TYPE\tGPU PRODUCT\tARCH\tNODES\tGPUS\tDRIVER\tCUDA\tZONE\tCSI DRIVERS", "none", r.Fleet, func(g inspectNodeGroup) string {
		var csi []string
		for _, d := range slices.Sorted(maps.Keys(g.CSIDrivers)) {
			csi = append(csi, fmt.Sprintf("%s(%d/%d)", d, g.CSIDrivers[d], g.TotalNodes))
		}
		return fmt.Sprintf("%s\t%s\t%s\t%d/%d\t%d\t%s\t%s\t%d/%d\t%s", dash(g.InstanceType), dash(g.GPUProduct), dash(g.Arch), g.ReadyNodes, g.TotalNodes, g.TotalGPUs, dashJoin(g.Drivers), dashJoin(g.CUDAs), g.ZoneNodes, g.TotalNodes, dashJoin(csi))
	})
	if section("Kueue Queues & ResourceFlavors", r.Kueue.Installed) {
		printInspectTable(w, "CLUSTERQUEUE\tCOHORT\tFLAVORS\tGPU QUOTA\tADMITTED\tPENDING", "ClusterQueues: none", r.Kueue.ClusterQueues, func(cq inspectClusterQueue) string {
			return fmt.Sprintf("%s\t%s\t%s\t%d\t%d\t%d", cq.Name, dash(cq.Cohort), dashJoin(cq.Flavors), cq.GPUQuota, cq.Admitted, cq.Pending)
		})
		fmt.Fprintln(w)
		printInspectTable(w, "RESOURCEFLAVOR\tNODE LABELS\tQUEUES\tGPU\tREADY NODES\tREADY GPUS", "ResourceFlavors: none", r.Kueue.ResourceFlavors, func(rf inspectResourceFlavor) string {
			return fmt.Sprintf("%s\t%s\t%s\t%s\t%d\t%d", rf.Name, dash(formatNodeSelector(rf.NodeLabels)), dashJoin(rf.Queues), map[bool]string{false: "no", true: "yes"}[rf.GPU], rf.ReadyNodes, rf.ReadyGPUs)
		})
		if len(r.Kueue.UnwiredGPUNodes) > 0 {
			fmt.Fprintf(w, "\n  Unwired Ready GPU Nodes: %s\n", strings.Join(r.Kueue.UnwiredGPUNodes, ", "))
		}
	}
	if section("TauCluster & Workload Profiles", r.TauCluster.Installed) {
		if r.TauCluster.Name == "" {
			fmt.Fprintln(w, "  no TauCluster resource found")
		} else {
			fmt.Fprintf(w, "  cluster: %s  phase: %s  observedGeneration: %d  profiles: %d/%d ready\n", dash(r.TauCluster.Name), dash(r.TauCluster.Phase), r.TauCluster.ObservedGeneration, len(r.TauCluster.ReadyProfiles), r.TauCluster.ProfileCount)
			printInspectTable(w, "PROFILE\tSHAPE\tLANE\tTEAM\tPLACEMENT\tHOT VOLUME", "ready profiles: none", r.TauCluster.ReadyProfiles, func(p inspectProfile) string {
				return fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s", p.Name, p.Shape, dashJoin(p.Lanes), dashJoin(p.Teams), dash(p.Placement), dash(p.HotVolume))
			})
		}
	}
	if section("Workspaces & Durable PVCs", r.Workspaces.Installed) {
		printInspectTable(w, "WORKSPACE\tSYSTEM NS\tTARGET NS\tPHASE\tTEAM\tQUEUE", "none", r.Workspaces.Items, func(ws inspectWorkspace) string {
			return fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s", ws.Name, dash(ws.SystemNamespace), dash(ws.TargetNamespace), dash(ws.Phase), dash(ws.Team), dash(ws.Queue))
		})
		if len(r.Workspaces.Items) > 0 {
			fmt.Fprintln(w)
			printInspectTable(w, "NAMESPACE\tPVC\tSTORAGE CLASS\tACCESS MODES\tCAPACITY", "Durable Bound PVCs: none", r.Workspaces.PVCs, func(pvc inspectPVC) string {
				return fmt.Sprintf("%s\t%s\t%s\t%s\t%s", pvc.Namespace, pvc.Name, dash(pvc.StorageClass), dash(strings.ReplaceAll(strings.Trim(fmt.Sprint(pvc.AccessModes), "[]"), " ", ", ")), dash(pvc.Capacity))
			})
		}
	}
	if len(r.Warnings) > 0 {
		fmt.Fprintln(w, "\nWarnings")
		for _, warning := range r.Warnings {
			fmt.Fprintf(w, "  - %s\n", warning)
		}
	}
}
