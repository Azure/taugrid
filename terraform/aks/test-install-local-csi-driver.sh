#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

set -euo pipefail

script_directory="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
owner_label="tau.azure.com/managed-by=terraform-aks"
call_log="$(mktemp)"
trap 'rm -f "$call_log"' EXIT

run_installer() {
  : > "$call_log"
  (
    az() { :; }
    helm() {
      if [[ "$1" == "version" ]]; then
        printf '%s' "${HELM_VERSION:-v3.19.0}"
      else
        printf 'helm %s\n' "$*" >> "$call_log"
      fi
    }
    kubectl() {
      if [[ "$1 $2" == "get secret" ]]; then
        if [[ "$*" == *",$owner_label "* ]]; then
          printf '%s' "${OWNED_REVISIONS:-}"
        else
          printf '%s' "${RELEASE_REVISIONS:-}"
        fi
      elif [[ "$1 $2" == "get csidriver" ]]; then
        printf '%s' "${REGISTERED_DRIVER:-}"
      elif [[ "$1" == "apply" ]]; then
        printf 'kubectl %s\n' "$*" >> "$call_log"
      fi
    }

    set -- subscription resource-group cluster kubeconfig 0.4.1 values.yaml storage-class.yaml "$owner_label"
    source "$script_directory/install-local-csi-driver.sh"
  )
}

expected_helm_arguments="local-csi-driver oci://localcsidriver.azurecr.io/acstor/charts/local-csi-driver --version 0.4.1 --namespace local-csi-driver --labels $owner_label --values values.yaml --wait --timeout 15m"

expect_calls() {
  local description="$1"
  local expected="$2"
  if [[ "$(<"$call_log")" != "$expected" ]]; then
    echo "$description" >&2
    echo "got:" >&2
    cat "$call_log" >&2
    exit 1
  fi
}

expect_refusal() {
  local description="$1"
  if run_installer >/dev/null 2>&1; then
    echo "$description" >&2
    exit 1
  fi
  if [[ -s "$call_log" ]]; then
    echo "$description, and still ran:" >&2
    cat "$call_log" >&2
    exit 1
  fi
}

run_installer
expect_calls "A fresh cluster must get a new labelled release and the StorageClass." \
  "helm install $expected_helm_arguments --create-namespace"$'\n'"kubectl apply -f storage-class.yaml"

RELEASE_REVISIONS=$'secret/sh.helm.release.v1.local-csi-driver.v1\nsecret/sh.helm.release.v1.local-csi-driver.v2'
OWNED_REVISIONS="$RELEASE_REVISIONS"
REGISTERED_DRIVER="csidriver.storage.k8s.io/localdisk.csi.acstor.io"
run_installer
expect_calls "A release installed by this module must be upgraded in place." \
  "helm upgrade $expected_helm_arguments"$'\n'"kubectl apply -f storage-class.yaml"

HELM_VERSION="v4.1.1"
run_installer
expect_calls "Helm 4 must upgrade with client-side apply so it doesn't conflict with the driver's webhook certificate." \
  "helm upgrade $expected_helm_arguments --server-side=false"$'\n'"kubectl apply -f storage-class.yaml"
HELM_VERSION=""

RELEASE_REVISIONS="secret/sh.helm.release.v1.local-csi-driver.v1"
OWNED_REVISIONS="$RELEASE_REVISIONS"
REGISTERED_DRIVER=""
run_installer
expect_calls "A failed first install by this module must be retried as an upgrade." \
  "helm upgrade $expected_helm_arguments"$'\n'"kubectl apply -f storage-class.yaml"

RELEASE_REVISIONS="secret/sh.helm.release.v1.local-csi-driver.v1"
OWNED_REVISIONS=""
REGISTERED_DRIVER=""
expect_refusal "The installer must not upgrade another operator's release while the CSIDriver is absent"

REGISTERED_DRIVER="csidriver.storage.k8s.io/localdisk.csi.acstor.io"
expect_refusal "The installer must not upgrade another operator's release"

RELEASE_REVISIONS=$'secret/sh.helm.release.v1.local-csi-driver.v1\nsecret/sh.helm.release.v1.local-csi-driver.v2'
OWNED_REVISIONS="secret/sh.helm.release.v1.local-csi-driver.v2"
expect_refusal "The installer must not upgrade a release with unlabelled revisions"

RELEASE_REVISIONS=""
OWNED_REVISIONS=""
REGISTERED_DRIVER="csidriver.storage.k8s.io/localdisk.csi.acstor.io"
expect_refusal "The installer must not install a second copy of a driver registered by another install"
