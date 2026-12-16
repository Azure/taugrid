#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

set -euo pipefail

readonly KUBECTL_BIN="${KUBECTL_BIN:-kubectl}"
readonly KUEUE_NAMESPACE="${TAUGRID_MANAGED_KUEUE_NAMESPACE:-kueue-system}"
readonly KUEUE_DEPLOYMENT="${TAUGRID_MANAGED_KUEUE_DEPLOYMENT:-kueue-controller-manager}"
readonly KUBERAY_NAMESPACE="${TAUGRID_MANAGED_KUBERAY_NAMESPACE:-kuberay-system}"
readonly KUBERAY_DEPLOYMENT="${TAUGRID_MANAGED_KUBERAY_DEPLOYMENT:-kuberay-operator}"
readonly TIMEOUT_SECONDS="${TAUGRID_MANAGED_PREFLIGHT_TIMEOUT_SECONDS:-120}"
readonly REQUEST_TIMEOUT_SECONDS="${TAUGRID_MANAGED_PREFLIGHT_REQUEST_TIMEOUT_SECONDS:-30}"
readonly RETRY_INTERVAL_SECONDS="${TAUGRID_MANAGED_PREFLIGHT_RETRY_INTERVAL_SECONDS:-2}"
DEADLINE=0

fail() {
  echo "Managed control-plane preflight failed: $*" >&2
  exit 1
}

run_kubectl_once() {
  local remaining=$((DEADLINE - SECONDS))
  if ((remaining <= 0)); then
    return 124
  fi

  local attempt_timeout=$remaining
  if ((attempt_timeout > REQUEST_TIMEOUT_SECONDS)); then
    attempt_timeout=$REQUEST_TIMEOUT_SECONDS
  fi
  local attempt_deadline=$((SECONDS + attempt_timeout))
  if ((attempt_deadline > DEADLINE)); then
    attempt_deadline=$DEADLINE
  fi

  local out_file err_file status pid
  out_file="$(mktemp)"
  err_file="$(mktemp)"
  if command -v timeout >/dev/null 2>&1 && timeout --version >/dev/null 2>&1; then
    if timeout --kill-after=2 "${attempt_timeout}" \
      "$KUBECTL_BIN" --request-timeout="${attempt_timeout}s" "$@" >"$out_file" 2>"$err_file"; then
      status=0
    else
      status=$?
      if ((status == 137 && SECONDS >= attempt_deadline)); then
        status=124
      fi
    fi
  else
    "$KUBECTL_BIN" --request-timeout="${attempt_timeout}s" "$@" >"$out_file" 2>"$err_file" &
    pid=$!
    status=""
    while kill -0 "$pid" 2>/dev/null; do
      if ((SECONDS >= attempt_deadline)); then
        kill "$pid" 2>/dev/null || true
        sleep 0.2
        kill -9 "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
        status=124
        break
      fi
      sleep 0.2
    done
    if [[ -z "$status" ]]; then
      if wait "$pid"; then
        status=0
      else
        status=$?
      fi
    fi
  fi

  if ((status == 0)); then
    cat "$out_file"
  elif [[ -s "$out_file" && ! -s "$err_file" ]]; then
    cat "$out_file" >&2
  fi
  if [[ -s "$err_file" ]]; then
    cat "$err_file" >&2
  fi
  rm -f "$out_file" "$err_file"
  return "$status"
}

run_kubectl_json() {
  local output=""
  local last_rc=0
  local rc
  local remaining
  local sleep_seconds

  while true; do
    remaining=$((DEADLINE - SECONDS))
    if ((remaining <= 0)); then
      if ((last_rc == 0)); then
        last_rc=124
      fi
      return "$last_rc"
    fi

    rc=0
    output="$(run_kubectl_once "$@")" || rc=$?
    if ((rc == 0)); then
      if jq -e 'type == "object"' <<<"$output" >/dev/null 2>&1; then
        printf '%s\n' "$output"
        return 0
      fi
      echo "Managed control-plane preflight received invalid JSON response" >&2
      rc=1
    fi
    last_rc=$rc

    remaining=$((DEADLINE - SECONDS))
    if ((remaining <= 0)); then
      return "$last_rc"
    fi

    sleep_seconds=$RETRY_INTERVAL_SECONDS
    if ((sleep_seconds > remaining)); then
      sleep_seconds=$remaining
    fi
    sleep "$sleep_seconds"
  done
}

api_ready() {
  local context="$1"
  local api_path="$2"
  shift 2
  local discovery
  local resource
  local rc=0

  discovery="$(run_kubectl_json --context "$context" get --raw "$api_path")" || rc=$?
  if ((rc == 124)); then
    fail "timed out after ${TIMEOUT_SECONDS}s discovering ${api_path}"
  elif ((rc != 0)); then
    fail "cannot discover ${api_path} within ${TIMEOUT_SECONDS}s"
  fi
  for resource in "$@"; do
    jq -e --arg resource "$resource" \
      'any(.resources[]?; .name == $resource)' <<<"$discovery" >/dev/null ||
      fail "${api_path} does not serve required resource ${resource}"
  done
}

deployment_ready() {
  local context="$1"
  local namespace="$2"
  local name="$3"
  local deployment
  local rc=0

  deployment="$(run_kubectl_json \
    --context "$context" \
    --namespace "$namespace" \
    get deployment "$name" \
    --output json)" || rc=$?
  if ((rc == 124)); then
    fail "timed out after ${TIMEOUT_SECONDS}s reading Deployment ${namespace}/${name}"
  elif ((rc != 0)); then
    fail "cannot read Deployment ${namespace}/${name} within ${TIMEOUT_SECONDS}s"
  fi
  jq -e '
    (.spec.replicas // 0) > 0 and
    (.status.observedGeneration // 0) >= .metadata.generation and
    (.status.availableReplicas // 0) >= .spec.replicas and
    any(.status.conditions[]?; .type == "Available" and .status == "True")
  ' <<<"$deployment" >/dev/null ||
    fail "Deployment ${namespace}/${name} is not available"
}

main() {
  local context="${1:-}"

  [ -n "$context" ] || fail "kube context is required"
  [[ "$TIMEOUT_SECONDS" =~ ^[1-9][0-9]*$ ]] ||
    fail "TAUGRID_MANAGED_PREFLIGHT_TIMEOUT_SECONDS must be a positive integer"
  [[ "$REQUEST_TIMEOUT_SECONDS" =~ ^[1-9][0-9]*$ ]] ||
    fail "TAUGRID_MANAGED_PREFLIGHT_REQUEST_TIMEOUT_SECONDS must be a positive integer"
  [[ "$RETRY_INTERVAL_SECONDS" =~ ^[1-9][0-9]*$ ]] ||
    fail "TAUGRID_MANAGED_PREFLIGHT_RETRY_INTERVAL_SECONDS must be a positive integer"
  command -v jq >/dev/null 2>&1 || fail "jq is required"
  command -v "$KUBECTL_BIN" >/dev/null 2>&1 || fail "${KUBECTL_BIN} is required"

  SECONDS=0
  DEADLINE="$TIMEOUT_SECONDS"

  api_ready "$context" /apis/kueue.x-k8s.io/v1beta2 \
    workloads clusterqueues localqueues resourceflavors topologies \
    workloadpriorityclasses cohorts
  api_ready "$context" /apis/ray.io/v1 \
    rayjobs rayclusters rayservices
  deployment_ready "$context" "$KUEUE_NAMESPACE" "$KUEUE_DEPLOYMENT"
  deployment_ready "$context" "$KUBERAY_NAMESPACE" "$KUBERAY_DEPLOYMENT"

  echo "Managed Kueue and KubeRay control planes are ready"
}

main "$@"
