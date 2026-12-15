#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

set -euo pipefail

subscription_id="$1"
resource_group="$2"
cluster_name="$3"
kubeconfig="$4"
chart_version="$5"
values_file="$6"
storage_class_manifest="$7"
owner_label="$8"
release="local-csi-driver"
namespace="local-csi-driver"
chart="oci://localcsidriver.azurecr.io/acstor/charts/local-csi-driver"
csi_driver="localdisk.csi.acstor.io"

az aks get-credentials \
  --admin \
  --subscription "$subscription_id" \
  --resource-group "$resource_group" \
  --name "$cluster_name" \
  --file "$kubeconfig" \
  --overwrite-existing

release_revisions="$(kubectl get secret --namespace "$namespace" --selector "owner=helm,name=$release" --output=name)"
owned_revisions="$(kubectl get secret --namespace "$namespace" --selector "owner=helm,name=$release,$owner_label" --output=name)"
helm_arguments=(
  "$release" "$chart"
  --version "$chart_version"
  --namespace "$namespace"
  --labels "$owner_label"
  --values "$values_file"
  --wait
  --timeout 15m
)
if [[ "$(helm version --template '{{.Version}}')" != v3.* ]]; then
  helm_arguments+=(--server-side=false)
fi

if [[ -n "$release_revisions" ]]; then
  if [[ "$owned_revisions" != "$release_revisions" ]]; then
    echo "Helm release $namespace/$release was not installed by this module: its revisions lack the label $owner_label. Set local_nvme_enabled = false and reuse that install's StorageClass, or uninstall it first." >&2
    exit 1
  fi
  helm upgrade "${helm_arguments[@]}"
else
  registered_driver="$(kubectl get csidriver "$csi_driver" --ignore-not-found --output=name)"
  if [[ -n "$registered_driver" ]]; then
    echo "CSIDriver $csi_driver is already registered by an install that this module didn't create, for example Azure Container Storage. Only one copy of the driver can run per cluster. Set local_nvme_enabled = false and reuse that install's StorageClass." >&2
    exit 1
  fi
  helm install "${helm_arguments[@]}" --create-namespace
fi

kubectl apply -f "$storage_class_manifest"
