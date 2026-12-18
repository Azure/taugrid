// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/Azure/taugrid/core/kube"
	profile "github.com/Azure/taugrid/core/resourceprofile"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
	"k8s.io/client-go/dynamic"
)

type clusterProfilesListOptions struct {
	output string
	team   string
	lane   string
}

var newClusterProfileClient = func(kubeContext string) (dynamic.Interface, error) {
	config, err := kube.New(kubeContext).RESTConfig()
	if err != nil {
		return nil, fmt.Errorf("resolve Kubernetes client: %w", err)
	}
	client, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("create Kubernetes client: %w", err)
	}
	return client, nil
}

func newClusterProfilesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "profiles",
		Short: "Inspect ready TauCluster workload profiles",
		Long: `Inspect the ready workload profiles published by the singleton TauCluster
status. Workload profiles are the platform's authoritative catalog of
schedulable GPU shapes; list displays them as a compact table or JSON, and
export prints a deterministic offline snapshot of them.`,
		Example: `  tau cluster profiles list
  tau cluster profiles list --team research --lane training
  tau cluster profiles list --output json
  tau cluster profiles export
  tau cluster profiles export --output profiles.yaml`,
		Args: cobra.NoArgs,
		RunE: showGroupHelp,
	}
	cmd.AddCommand(newClusterProfilesListCmd(), newClusterProfilesExportCmd())
	return cmd
}

func newClusterProfilesListCmd() *cobra.Command {
	var kubeContext string
	var opts clusterProfilesListOptions
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List ready TauCluster workload profiles",
		Long: `Fetch the singleton TauCluster and list its current ready workload profiles as
a human-readable table or JSON array. Use --team and --lane to filter profiles
applicable to a specific team or workload lane.`,
		Example: `  tau cluster profiles list
  tau cluster profiles list --context aks-prod
  tau cluster profiles list --team research --lane training
  tau cluster profiles list --output json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := validateClusterProfilesListOutput(opts.output); err != nil {
				return err
			}
			client, err := newClusterProfileClient(kubeContext)
			if err != nil {
				return err
			}
			return listClusterProfiles(cmd.Context(), client, cmd.OutOrStdout(), opts)
		},
	}
	cmd.Flags().StringVar(&kubeContext, "context", defaultKubeContext(), kubeContextHelp())
	cmd.Flags().StringVarP(&opts.output, "output", "o", "table", "output format: table (human-readable) or json (machine-readable)")
	cmd.Flags().StringVar(&opts.team, "team", "", "filter profiles applicable to this team")
	cmd.Flags().StringVar(&opts.lane, "lane", "", "filter profiles applicable to this lane")
	return cmd
}

func validateClusterProfilesListOutput(output string) error {
	switch output {
	case "table", "json":
		return nil
	default:
		return fmt.Errorf("--output must be one of: table, json (got %q)", output)
	}
}

func listClusterProfiles(
	ctx context.Context,
	client dynamic.Interface,
	out io.Writer,
	opts clusterProfilesListOptions,
) error {
	if err := validateClusterProfilesListOutput(opts.output); err != nil {
		return err
	}
	set, err := profile.NewClusterProvider(client).ProfileSet(ctx)
	if err != nil {
		return err
	}
	teamFilter := normalizeProfileFilterLabel(opts.team)
	laneFilter := normalizeProfileFilterLabel(opts.lane)
	matched := make([]profile.ResolvedWorkloadProfile, 0, len(set.Profiles))
	for _, candidate := range set.Profiles {
		if err := profile.ValidateReady(candidate, set.Generation); err != nil {
			continue
		}
		if teamFilter != "" && !profileAppliesTo(candidate.Applicability.Teams, teamFilter) {
			continue
		}
		if laneFilter != "" && !profileAppliesTo(candidate.Applicability.Lanes, laneFilter) {
			continue
		}
		matched = append(matched, candidate)
	}
	sort.Slice(matched, func(i, j int) bool {
		return matched[i].Name < matched[j].Name
	})
	if opts.output == "json" {
		return writeJSON(out, matched)
	}
	if len(matched) == 0 {
		return writeEmptyClusterProfilesMessage(out, teamFilter, laneFilter)
	}
	return writeClusterProfilesTable(out, matched)
}

func writeEmptyClusterProfilesMessage(out io.Writer, teamFilter, laneFilter string) error {
	var filters []string
	if teamFilter != "" {
		filters = append(filters, fmt.Sprintf("team=%q", teamFilter))
	}
	if laneFilter != "" {
		filters = append(filters, fmt.Sprintf("lane=%q", laneFilter))
	}
	if len(filters) == 0 {
		_, err := fmt.Fprintln(out, "No ready workload profiles found.")
		return err
	}
	_, err := fmt.Fprintf(out, "No ready workload profiles match %s.\n", strings.Join(filters, ", "))
	return err
}

func writeClusterProfilesTable(out io.Writer, profiles []profile.ResolvedWorkloadProfile) error {
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tGPUS\tLANES\tTEAMS\tFLAVORS\tDESCRIPTION")
	for _, p := range profiles {
		fmt.Fprintf(
			tw,
			"%s\t%s\t%s\t%s\t%s\t%s\n",
			p.Name,
			formatProfileGPUs(p.GPUsPerWorker, p.WorkerCount),
			formatProfileApplicabilityList(p.Applicability.Lanes),
			formatProfileApplicabilityList(p.Applicability.Teams),
			formatProfileStringList(p.ResourceFlavors),
			dash(collapseProfileWhitespace(p.Description)),
		)
	}
	return tw.Flush()
}

func formatProfileGPUs(gpusPerWorker, workerCount int32) string {
	if workerCount <= 1 {
		return strconv.FormatInt(int64(gpusPerWorker), 10)
	}
	total := int64(workerCount) * int64(gpusPerWorker)
	return fmt.Sprintf("%d (%dx%d)", total, workerCount, gpusPerWorker)
}

func formatProfileApplicabilityList(values []string) string {
	if len(values) == 0 {
		return "*"
	}
	return strings.Join(values, ",")
}

func formatProfileStringList(values []string) string {
	if len(values) == 0 {
		return "-"
	}
	return strings.Join(values, ",")
}

func collapseProfileWhitespace(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func normalizeProfileFilterLabel(value string) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(value)), "_", "-"), " ", "-")
}

func profileAppliesTo(allowed []string, target string) bool {
	if len(allowed) == 0 {
		return true
	}
	return slices.Contains(allowed, target)
}

func newClusterProfilesExportCmd() *cobra.Command {
	var kubeContext string
	var outputPath string
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export the ready TauCluster workload profiles",
		Long: `Fetch the singleton TauCluster and export its current ready workload profile
status as a deterministic TauWorkloadProfileSnapshot. The command fails closed
when status is missing, stale, unready, or has a mismatched profile-set hash.
It reads only the ready TauCluster status published by the controller.`,
		Example: `  tau cluster profiles export
  tau cluster profiles export --output profiles.yaml --context aks-prod`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := newClusterProfileClient(kubeContext)
			if err != nil {
				return err
			}
			return exportClusterProfiles(cmd.Context(), client, cmd.OutOrStdout(), outputPath)
		},
	}
	cmd.Flags().StringVar(&kubeContext, "context", defaultKubeContext(), kubeContextHelp())
	cmd.Flags().StringVarP(&outputPath, "output", "o", "", "write the snapshot to this path instead of stdout")
	return cmd
}

func exportClusterProfiles(
	ctx context.Context,
	client dynamic.Interface,
	out io.Writer,
	outputPath string,
) error {
	set, err := profile.NewClusterProvider(client).ProfileSet(ctx)
	if err != nil {
		return err
	}
	snapshot, err := profile.NewProfileSetSnapshot(set.Generation, set.Profiles)
	if err != nil {
		return fmt.Errorf("create workload profile snapshot: %w", err)
	}
	if snapshot.ProfileSetHash != set.ProfileSetHash {
		return fmt.Errorf(
			"refuse workload profile export: snapshot hash %q does not match TauCluster status hash %q",
			snapshot.ProfileSetHash,
			set.ProfileSetHash,
		)
	}
	data, err := yaml.Marshal(snapshot)
	if err != nil {
		return fmt.Errorf("encode workload profile snapshot: %w", err)
	}
	if outputPath == "" {
		if _, err := out.Write(data); err != nil {
			return fmt.Errorf("write workload profile snapshot: %w", err)
		}
		return nil
	}
	return writeProfileSnapshotFile(outputPath, data)
}

func writeProfileSnapshotFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".snapshot-*")
	if err != nil {
		return fmt.Errorf("create workload profile snapshot next to %q: %w", path, err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("set workload profile snapshot permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write workload profile snapshot %q: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync workload profile snapshot %q: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close workload profile snapshot %q: %w", path, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace workload profile snapshot %q: %w", path, err)
	}
	return nil
}
