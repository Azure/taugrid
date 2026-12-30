// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

const (
	rayOriginLabel                = "ray.io/originated-from-cr-name"
	rayClusterLabel               = "ray.io/cluster"
	jobNameLabel                  = "job-name"
	batchJobNameLabel             = "batch.kubernetes.io/job-name"
	defaultComputeReleaseTimeout  = 12 * time.Minute
	defaultComputeReleaseInterval = 5 * time.Second
)

type computeReleaseOptions struct {
	Enabled  bool
	Wait     bool
	Timeout  time.Duration
	Interval time.Duration
}

type computeReleaseTarget struct {
	RayClusterName string
	CheckRay       bool
	CheckJobPods   bool
}

type computeReleaseHooks struct {
	wait func(context.Context, time.Duration) error
	now  func() time.Time
}

type heldCompute struct {
	Clusters []string
	Pods     int
	RayPods  int
	JobPods  int
	Nodes    []string
}

func (h heldCompute) released() bool { return len(h.Clusters) == 0 && h.Pods == 0 }

func (h heldCompute) String() string {
	parts := make([]string, 0, 3)
	if len(h.Clusters) > 0 {
		parts = append(parts, "RayCluster "+strings.Join(h.Clusters, ","))
	}
	parts = append(parts, fmt.Sprintf("%d pod(s) still holding capacity", h.Pods))
	if len(h.Nodes) > 0 {
		parts = append(parts, "on "+strings.Join(h.Nodes, ","))
	}
	return strings.Join(parts, ", ")
}

func normalizeComputeReleaseOptions(opts computeReleaseOptions) (computeReleaseOptions, error) {
	if opts.Timeout == 0 {
		opts.Timeout = defaultComputeReleaseTimeout
	}
	if opts.Interval == 0 {
		opts.Interval = defaultComputeReleaseInterval
	}
	if opts.Timeout <= 0 {
		return computeReleaseOptions{}, fmt.Errorf("--teardown-timeout must be > 0")
	}
	if opts.Interval <= 0 {
		return computeReleaseOptions{}, fmt.Errorf("--interval must be > 0")
	}
	return opts, nil
}

func normalizeComputeReleaseHooks(hooks computeReleaseHooks) computeReleaseHooks {
	if hooks.wait == nil {
		hooks.wait = waitStatusInterval
	}
	if hooks.now == nil {
		hooks.now = time.Now
	}
	return hooks
}

func waitForComputeRelease(
	ctx context.Context,
	r kubeRawRunner,
	ns, runName, capturedCluster string,
	w io.Writer,
	opts computeReleaseOptions,
	hooks computeReleaseHooks,
) error {
	return waitForComputeReleaseTarget(ctx, r, ns, runName, computeReleaseTarget{
		RayClusterName: capturedCluster,
		CheckRay:       true,
	}, w, opts, hooks)
}

func waitForComputeReleaseTarget(
	ctx context.Context,
	r kubeRawRunner,
	ns, runName string,
	target computeReleaseTarget,
	w io.Writer,
	opts computeReleaseOptions,
	hooks computeReleaseHooks,
) error {
	opts, err := normalizeComputeReleaseOptions(opts)
	if err != nil {
		return err
	}
	if !opts.Enabled {
		return nil
	}
	if !target.CheckRay && !target.CheckJobPods {
		return nil
	}
	hooks = normalizeComputeReleaseHooks(hooks)

	if !opts.Wait {
		reportAsyncTeardown(ctx, r, ns, runName, target, w)
		return nil
	}

	deadline := hooks.now().Add(opts.Timeout)
	announced := false
	var last heldCompute

	for {
		held, err := computeHeldByRun(ctx, r, ns, runName, target)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !target.CheckJobPods && isMissingRayCRD(err) {
				return nil
			}
			return err
		}
		last = held
		if held.released() {
			if announced {
				if target.CheckRay {
					fmt.Fprintf(w, "compute released: no RayCluster or pods remain for %s\n", runName)
				} else {
					fmt.Fprintf(w, "compute released: no pods remain for %s\n", runName)
				}
			}
			return nil
		}
		if !announced {
			announced = true
			fmt.Fprintf(w, "waiting for %s to release compute (%s)\n", runName, held)
		}

		if !hooks.now().Before(deadline) {
			break
		}
		if err := waitComputeReleaseInterval(ctx, hooks, deadline, opts.Interval); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}

	return computeReleaseTimeoutError(opts.Timeout, ns, runName, last)
}

func waitComputeReleaseInterval(ctx context.Context, hooks computeReleaseHooks, deadline time.Time, interval time.Duration) error {
	waitFor := interval
	if untilDeadline := deadline.Sub(hooks.now()); untilDeadline < waitFor {
		waitFor = untilDeadline
	}
	if waitFor <= 0 {
		return nil
	}
	if err := hooks.wait(ctx, waitFor); err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

func reportAsyncTeardown(ctx context.Context, r kubeRawRunner, ns, runName string, target computeReleaseTarget, w io.Writer) {
	held, err := computeHeldByRun(ctx, r, ns, runName, target)
	if err != nil {
		switch {
		case target.CheckJobPods && !target.CheckRay:
			fmt.Fprintf(w, "teardown is asynchronous: Job pods for %s may still be terminating on the node; poll: kubectl -n %s get pods -l %s=%s\n", runName, ns, jobNameLabel, runName)
		case target.CheckJobPods && target.CheckRay:
			fmt.Fprintf(w, "teardown is asynchronous: the RayCluster or Job pods may still be terminating and holding nodes; re-run with --wait to confirm release\n")
		default:
			fmt.Fprintf(w, "teardown is asynchronous: the RayCluster and its pods may still hold nodes; re-run with --wait to confirm release\n")
		}
		return
	}
	if held.released() {
		return
	}
	fmt.Fprintf(w, "teardown is asynchronous and NOT complete: %s\n", held)
	fmt.Fprintf(w, "those pods still hold their nodes, so resubmitting now can be admitted against quota they are still using\n")
	switch {
	case held.JobPods > 0 && len(held.Clusters) == 0 && held.RayPods == 0:
		fmt.Fprintf(w, "Job pods may still be terminating on the node; poll: kubectl -n %s get pods -l %s=%s\n", ns, jobNameLabel, runName)
	case held.JobPods > 0:
		fmt.Fprintf(w, "re-run with --wait, or poll: kubectl -n %s get pods -l %s and kubectl -n %s get pods -l %s=%s\n", ns, rayClusterLabel, ns, jobNameLabel, runName)
	default:
		fmt.Fprintf(w, "re-run with --wait, or poll: kubectl -n %s get pods -l %s\n", ns, rayClusterLabel)
	}
}

func computeReleaseTimeoutError(timeout time.Duration, ns, runName string, held heldCompute) error {
	if held.JobPods > 0 && len(held.Clusters) == 0 && held.RayPods == 0 {
		return fmt.Errorf(
			"timed out after %s waiting for %s/%s to release compute: %s; do NOT resubmit yet or the new run will be admitted against quota these pods still hold; inspect with: kubectl -n %s get pods -l %s=%s",
			timeout, ns, runName, held, ns, jobNameLabel, runName,
		)
	}
	recovery := fmt.Sprintf("kubectl -n %s delete rayclusters.ray.io -l %s=%s", ns, rayOriginLabel, runName)
	if len(held.Clusters) > 0 {
		recovery = fmt.Sprintf("kubectl -n %s delete rayclusters.ray.io %s", ns, strings.Join(held.Clusters, " "))
	}
	if held.JobPods > 0 {
		recovery = fmt.Sprintf("%s (and inspect Job pods with: kubectl -n %s get pods -l %s=%s)", recovery, ns, jobNameLabel, runName)
	}
	return fmt.Errorf(
		"timed out after %s waiting for %s/%s to release compute: %s; do NOT resubmit yet or the new run will be admitted against quota these pods still hold; recover with: %s",
		timeout, ns, runName, held, recovery,
	)
}

type computeReleasePod struct {
	Metadata struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	} `json:"metadata"`
	Spec struct {
		NodeName string `json:"nodeName"`
	} `json:"spec"`
	Status struct {
		Phase string `json:"phase"`
	} `json:"status"`
}

func listPodsBySelector(ctx context.Context, r kubeRawRunner, ns, selector, kind string) ([]computeReleasePod, error) {
	out, err := r.Raw(ctx, []string{"-n", ns, "get", "pods", "-l", selector, "-o", "json"}, nil)
	if err != nil {
		return nil, fmt.Errorf("listing %s pods in %s: %w", kind, ns, err)
	}
	var podList struct {
		Items []computeReleasePod `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &podList); err != nil {
		return nil, fmt.Errorf("decoding %s pods in %s: %w", kind, ns, err)
	}
	return podList.Items, nil
}

func podBelongsToJob(labels map[string]string, runName string) bool {
	return labels[jobNameLabel] == runName || labels[batchJobNameLabel] == runName
}

func computeHeldByRun(ctx context.Context, r kubeRawRunner, ns, runName string, target computeReleaseTarget) (heldCompute, error) {
	var held heldCompute
	nodes := map[string]bool{}
	seenPods := map[string]bool{}

	if target.CheckRay {
		clusters, err := listRunRayClusters(ctx, r, ns, runName, target.RayClusterName)
		if err != nil {
			return heldCompute{}, err
		}
		held.Clusters = clusters

		pods, err := listPodsBySelector(ctx, r, ns, rayClusterLabel, "Ray")
		if err != nil {
			return heldCompute{}, err
		}
		wanted := make(map[string]bool, len(clusters)+1)
		for _, c := range clusters {
			wanted[c] = true
		}
		if target.RayClusterName != "" {
			wanted[target.RayClusterName] = true
		}
		for _, pod := range pods {
			if !holdsCapacity(pod.Status.Phase) {
				continue
			}
			cluster := pod.Metadata.Labels[rayClusterLabel]
			if !wanted[cluster] && cluster != runName && !strings.HasPrefix(cluster, runName+"-") {
				continue
			}
			if pod.Metadata.Name != "" {
				if seenPods[pod.Metadata.Name] {
					continue
				}
				seenPods[pod.Metadata.Name] = true
			}
			held.Pods++
			held.RayPods++
			if pod.Spec.NodeName != "" {
				nodes[pod.Spec.NodeName] = true
			}
		}
	}

	if target.CheckJobPods {
		pods, err := listPodsBySelector(ctx, r, ns, jobNameLabel+"="+runName, "Job")
		if err != nil {
			return heldCompute{}, err
		}
		for _, pod := range pods {
			if !holdsCapacity(pod.Status.Phase) {
				continue
			}
			if !podBelongsToJob(pod.Metadata.Labels, runName) {
				continue
			}
			if pod.Metadata.Name != "" {
				if seenPods[pod.Metadata.Name] {
					continue
				}
				seenPods[pod.Metadata.Name] = true
			}
			held.Pods++
			held.JobPods++
			if pod.Spec.NodeName != "" {
				nodes[pod.Spec.NodeName] = true
			}
		}
	}

	held.Nodes = sortedNodeNames(nodes)
	return held, nil
}

func listRunRayClusters(ctx context.Context, r kubeRawRunner, ns, runName, capturedCluster string) ([]string, error) {
	out, err := r.Raw(ctx, []string{"-n", ns, "get", "rayclusters.ray.io", "-o", "json"}, nil)
	if err != nil {
		if isMissingRayCRD(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("listing RayClusters in %s: %w", ns, err)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		return nil, fmt.Errorf("decoding RayClusters in %s: %w", ns, err)
	}
	var names []string
	for _, item := range list.Items {
		if item.Metadata.Name == capturedCluster || item.Metadata.Labels[rayOriginLabel] == runName {
			names = append(names, item.Metadata.Name)
		}
	}
	sort.Strings(names)
	return names, nil
}

func holdsCapacity(phase string) bool {
	switch phase {
	case "Succeeded", "Failed":
		return false
	default:
		return true
	}
}

func isMissingRayCRD(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "the server doesn't have a resource type") ||
		strings.Contains(msg, "no matches for kind") ||
		strings.Contains(msg, "could not find the requested resource")
}

func sortedNodeNames(set map[string]bool) []string {
	if len(set) == 0 {
		return nil
	}
	names := make([]string, 0, len(set))
	for k := range set {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}
