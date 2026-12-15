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

func workspaceConnectionMatchesContext(discovery workspaceconnection.Discovery, kubeContext string) bool {
	descriptorContext := strings.TrimSpace(discovery.Descriptor.Cluster.ContextName)
	kubeContext = strings.TrimSpace(kubeContext)
	return descriptorContext == "" || kubeContext == "" || kubeContext == descriptorContext
}

func systemNamespaceFromCommand(cmd *cobra.Command) string {
	return systemNamespaceFromCommandForContext(cmd, selectedContextFromCommand(cmd))
}

func systemNamespaceFromCommandForContext(cmd *cobra.Command, kubeContext string) string {
	if cmd != nil {
		if flag := cmd.Flag("system-namespace"); flag != nil {
			if namespace := strings.TrimSpace(flag.Value.String()); flag.Changed && namespace != "" {
				return namespace
			}
		}
	}
	effectiveContext := firstNonEmpty(kubeContext, selectedContextFromCommand(cmd))
	if workingDirectory, err := os.Getwd(); err == nil {
		if _, discovery, _, err := effectiveWorkspaceConnection(workingDirectory, projectNameFromCommand(cmd)); err == nil &&
			workspaceConnectionMatchesContext(discovery, effectiveContext) {
			return discovery.Descriptor.ResolvedSystemNamespace()
		}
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
	if flag := cmd.Flag("system-namespace"); flag != nil && flag.Changed {
		return systemNamespaceFromCommand(cmd)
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

func repositoryConnectionPinsSystemNamespace(cmd *cobra.Command, kubeContext string) (bool, error) {
	wd, err := os.Getwd()
	if err != nil {
		return false, err
	}
	projectName := projectNameFromCommand(cmd)
	_, discovery, _, err := effectiveWorkspaceConnection(wd, projectName)
	if err != nil {
		if errors.Is(err, workspaceconnection.ErrDescriptorNotFound) ||
			errors.Is(err, workspaceconnection.ErrAssignmentNotFound) ||
			(projectName == "" && strings.Contains(err.Error(), "lifecycle routing is ambiguous")) {
			return false, nil
		}
		return false, err
	}
	return workspaceConnectionMatchesContext(discovery, firstNonEmpty(kubeContext, selectedContextFromCommand(cmd))), nil
}

func discoverSystemWorkspaces(cmd *cobra.Command, r kubeRawRunner, kubeContext, namespace string) (string, tauworkspace.WorkspaceList, error) {
	if strings.TrimSpace(namespace) != tauworkspace.SystemNamespace || strings.TrimSpace(os.Getenv(systemNamespaceEnvironment)) != "" {
		return "", tauworkspace.WorkspaceList{}, nil
	}
	for _, name := range []string{"system-namespace", "platform-namespace", "namespace"} {
		if flag := cmd.Flag(name); flag != nil && flag.Changed && (name != "namespace" || strings.Contains(flag.Deprecated, "--system-namespace")) {
			return "", tauworkspace.WorkspaceList{}, nil
		}
	}
	pinned, err := repositoryConnectionPinsSystemNamespace(cmd, kubeContext)
	if err != nil {
		return "", tauworkspace.WorkspaceList{}, err
	}
	if pinned {
		return "", tauworkspace.WorkspaceList{}, nil
	}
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
