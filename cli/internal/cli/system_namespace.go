// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package cli

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	tauworkspace "github.com/Azure/taugrid/cli/internal/workspace"
	"github.com/Azure/taugrid/cli/internal/workspaceconnection"
)

const systemNamespaceEnvironment = "TAU_SYSTEM_NAMESPACE"

type resolvedSystemNamespace struct {
	Namespace string
	Pinned    bool
}

func defaultSystemNamespace() string {
	if namespace := strings.TrimSpace(os.Getenv(systemNamespaceEnvironment)); namespace != "" {
		return namespace
	}
	return tauworkspace.SystemNamespace
}

func systemNamespaceHelp() string {
	return "namespace containing TauGrid system objects (default: repository workspace connection, $" + systemNamespaceEnvironment + ", or " + tauworkspace.SystemNamespace + ")"
}

func projectNameFromCommand(cmd *cobra.Command) string {
	if cmd == nil {
		return ""
	}
	if flag := cmd.Flag("project"); flag != nil {
		return strings.TrimSpace(flag.Value.String())
	}
	return ""
}

func selectedContextFromCommand(cmd *cobra.Command) string {
	if cmd == nil {
		return ""
	}
	for _, name := range []string{"context", "kube-context", "aks-cluster"} {
		if flag := cmd.Flag(name); flag != nil {
			if value := strings.TrimSpace(flag.Value.String()); value != "" {
				return value
			}
		}
	}
	return ""
}

func explicitSystemNamespaceFlag(cmd *cobra.Command) (string, bool) {
	if cmd == nil {
		return "", false
	}
	changed := false
	for _, name := range []string{"system-namespace", "platform-namespace", "namespace"} {
		flag := cmd.Flag(name)
		if flag == nil || !flag.Changed {
			continue
		}
		if name == "namespace" && !strings.Contains(flag.Deprecated, "--system-namespace") {
			continue
		}
		changed = true
		if value := strings.TrimSpace(flag.Value.String()); value != "" {
			return value, true
		}
	}
	return "", changed
}

func workspaceConnectionMatchesContext(discovery workspaceconnection.Discovery, kubeContext string) bool {
	descriptorContext := strings.TrimSpace(discovery.Descriptor.Cluster.ContextName)
	kubeContext = strings.TrimSpace(kubeContext)
	return descriptorContext == "" || kubeContext == "" || kubeContext == descriptorContext
}

func resolveSystemNamespaceDiscovery(
	cmd *cobra.Command,
	source *runConnectionSource,
) (workspaceconnection.Discovery, bool, error) {
	if source != nil && source.Discovery != nil {
		return *source.Discovery, true, nil
	}
	startDir := ""
	projectName := projectNameFromCommand(cmd)
	if source != nil {
		startDir = strings.TrimSpace(source.StartDir)
		projectName = firstNonEmpty(source.Project, projectName)
	}
	if startDir == "" {
		if source != nil && !source.Git {
			return workspaceconnection.Discovery{}, false, nil
		}
		var err error
		startDir, err = os.Getwd()
		if err != nil {
			return workspaceconnection.Discovery{}, false, err
		}
	}
	_, discovery, _, err := effectiveWorkspaceConnection(startDir, projectName)
	if err != nil {
		if errors.Is(err, workspaceconnection.ErrDescriptorNotFound) ||
			errors.Is(err, workspaceconnection.ErrAssignmentNotFound) ||
			(projectName == "" && strings.Contains(err.Error(), "lifecycle routing is ambiguous")) {
			return workspaceconnection.Discovery{}, false, nil
		}
		return workspaceconnection.Discovery{}, false, err
	}
	return discovery, true, nil
}

func resolveSystemNamespace(
	cmd *cobra.Command,
	kubeContext string,
	connection workspaceconnection.ActiveConnection,
	source *runConnectionSource,
) (resolvedSystemNamespace, error) {
	if flagNS, ok := explicitSystemNamespaceFlag(cmd); ok {
		return resolvedSystemNamespace{
			Namespace: firstNonEmpty(flagNS, defaultSystemNamespace()),
			Pinned:    true,
		}, nil
	}
	if ns := strings.TrimSpace(connection.SystemNamespace); ns != "" {
		return resolvedSystemNamespace{
			Namespace: ns,
			Pinned:    true,
		}, nil
	}
	effectiveContext := firstNonEmpty(kubeContext, connection.ContextName, selectedContextFromCommand(cmd))
	if discovery, found, err := resolveSystemNamespaceDiscovery(cmd, source); err != nil {
		return resolvedSystemNamespace{}, err
	} else if found && workspaceConnectionMatchesContext(discovery, effectiveContext) {
		return resolvedSystemNamespace{
			Namespace: discovery.Descriptor.ResolvedSystemNamespace(),
			Pinned:    true,
		}, nil
	}
	if envNS := strings.TrimSpace(os.Getenv(systemNamespaceEnvironment)); envNS != "" {
		return resolvedSystemNamespace{
			Namespace: envNS,
			Pinned:    true,
		}, nil
	}
	if cmd != nil {
		if flag := cmd.Flag("system-namespace"); flag != nil {
			if ns := strings.TrimSpace(flag.Value.String()); ns != "" {
				return resolvedSystemNamespace{
					Namespace: ns,
					Pinned:    ns != tauworkspace.SystemNamespace,
				}, nil
			}
		}
	}
	return resolvedSystemNamespace{
		Namespace: tauworkspace.SystemNamespace,
		Pinned:    false,
	}, nil
}

func resolveSystemNamespaceForContext(cmd *cobra.Command, kubeContext string) (resolvedSystemNamespace, error) {
	return resolveSystemNamespace(cmd, kubeContext, workspaceconnection.ActiveConnection{}, nil)
}

func resolveSystemNamespaceForSource(
	cmd *cobra.Command,
	kubeContext string,
	connection workspaceconnection.ActiveConnection,
	source runConnectionSource,
) (resolvedSystemNamespace, error) {
	return resolveSystemNamespace(cmd, kubeContext, connection, &source)
}

func systemNamespaceFromCommand(cmd *cobra.Command) string {
	return systemNamespaceFromCommandForContext(cmd, selectedContextFromCommand(cmd))
}

func systemNamespaceFromCommandForContext(cmd *cobra.Command, kubeContext string) string {
	if resolved, err := resolveSystemNamespaceForContext(cmd, kubeContext); err == nil && resolved.Namespace != "" {
		return resolved.Namespace
	}
	if cmd != nil {
		if flag := cmd.Flag("system-namespace"); flag != nil {
			if namespace := strings.TrimSpace(flag.Value.String()); namespace != "" {
				return namespace
			}
		}
	}
	return defaultSystemNamespace()
}

func systemNamespaceForConnection(cmd *cobra.Command, connection workspaceconnection.ActiveConnection) string {
	if flagNS, ok := explicitSystemNamespaceFlag(cmd); ok && flagNS != "" {
		return flagNS
	}
	if namespace := strings.TrimSpace(connection.SystemNamespace); namespace != "" {
		return namespace
	}
	return systemNamespaceFromCommandForContext(cmd, connection.ContextName)
}

func resolveSystemNamespaceAlias(cmd *cobra.Command, systemNamespace, legacyFlag, legacyNamespace string) (string, error) {
	systemNamespace = strings.TrimSpace(systemNamespace)
	legacyNamespace = strings.TrimSpace(legacyNamespace)
	systemChanged := cmd.Flags().Changed("system-namespace")
	legacyChanged := cmd.Flags().Changed(legacyFlag)
	if systemChanged && legacyChanged && systemNamespace != legacyNamespace {
		return "", fmt.Errorf("--system-namespace %q conflicts with deprecated --%s %q", systemNamespace, legacyFlag, legacyNamespace)
	}
	if legacyChanged {
		return legacyNamespace, nil
	}
	if systemChanged {
		return systemNamespace, nil
	}
	return systemNamespaceFromCommand(cmd), nil
}

func discoverSystemWorkspaces(cmd *cobra.Command, r kubeRawRunner, kubeContext, namespace string) (string, tauworkspace.WorkspaceList, error) {
	if strings.TrimSpace(namespace) != tauworkspace.SystemNamespace {
		return "", tauworkspace.WorkspaceList{}, nil
	}
	resolved, err := resolveSystemNamespaceForContext(cmd, kubeContext)
	if err != nil {
		return "", tauworkspace.WorkspaceList{}, err
	}
	if resolved.Pinned || resolved.Namespace != tauworkspace.SystemNamespace {
		return "", tauworkspace.WorkspaceList{}, nil
	}
	return discoverSystemWorkspacesUnpinned(cmd, r, kubeContext)
}

func discoverSystemWorkspacesUnpinned(cmd *cobra.Command, r kubeRawRunner, kubeContext string) (string, tauworkspace.WorkspaceList, error) {
	raw, err := r.Raw(cmd.Context(), []string{"get", "workspaces.tau.azure.com", "--all-namespaces", "-o", "json"}, nil)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "forbidden") {
			return "", tauworkspace.WorkspaceList{}, nil
		}
		return "", tauworkspace.WorkspaceList{}, describeWorkspaceLookupError(err, kubeContext)
	}
	list, err := tauworkspace.ParseList([]byte(raw))
	if err != nil {
		return "", tauworkspace.WorkspaceList{}, err
	}
	seen := map[string]struct{}{}
	for _, item := range list.Items {
		if ns := strings.TrimSpace(item.Metadata.Namespace); ns != "" {
			seen[ns] = struct{}{}
		}
	}
	namespaces := slices.Sorted(maps.Keys(seen))
	if len(namespaces) > 1 {
		return "", tauworkspace.WorkspaceList{}, fmt.Errorf("TauWorkspaces exist in multiple namespaces (%s); pass --system-namespace <namespace> or set %s to select one", strings.Join(namespaces, ", "), systemNamespaceEnvironment)
	}
	if len(namespaces) == 0 || namespaces[0] == tauworkspace.SystemNamespace {
		return "", tauworkspace.WorkspaceList{}, nil
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "note: discovered TauGrid system namespace %q (pass --system-namespace %s or set %s to pin it)\n", namespaces[0], namespaces[0], systemNamespaceEnvironment)
	return namespaces[0], list, nil
}
