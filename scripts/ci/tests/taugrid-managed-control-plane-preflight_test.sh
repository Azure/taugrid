#!/usr/bin/env bash
# Copyright (c) Microsoft Corporation.
# Licensed under the MIT License.

set -euo pipefail

REPO_ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../../.." && pwd)"
readonly REPO_ROOT
readonly PREFLIGHT="${REPO_ROOT}/scripts/ci/taugrid-managed-control-plane-preflight.sh"

export TAUGRID_MANAGED_KUEUE_NAMESPACE=kueue-system
export TAUGRID_MANAGED_KUEUE_DEPLOYMENT=kueue-controller-manager
export TAUGRID_MANAGED_KUBERAY_NAMESPACE=kuberay-system
export TAUGRID_MANAGED_KUBERAY_DEPLOYMENT=kuberay-operator
export TAUGRID_MANAGED_PREFLIGHT_TIMEOUT_SECONDS=120
export TAUGRID_MANAGED_PREFLIGHT_REQUEST_TIMEOUT_SECONDS=30
export TAUGRID_MANAGED_PREFLIGHT_RETRY_INTERVAL_SECONDS=1

fail() {
  echo "TauGrid managed control-plane preflight test failed: $*" >&2
  exit 1
}

fake_bin="$(mktemp -d)"
trap 'rm -rf "$fake_bin"' EXIT

cat >"${fake_bin}/kubectl" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

if ! [[ "$*" =~ --request-timeout=[1-9][0-9]*s ]]; then
  echo "kubectl invocation missing positive --request-timeout: $*" >&2
  exit 1
fi

next_attempt() {
  local counter_file="$1"
  local count=0
  if [[ -f "$counter_file" ]]; then
    count="$(cat "$counter_file")"
  fi
  count=$((count + 1))
  printf '%s\n' "$count" >"$counter_file"
  printf '%s\n' "$count"
}

case "$*" in
  *"get --raw /apis/kueue.x-k8s.io/v1beta2"*)
    attempt=1
    if [[ -n "${FAKE_DISCOVERY_COUNTER_FILE:-}" ]]; then
      attempt="$(next_attempt "$FAKE_DISCOVERY_COUNTER_FILE")"
    fi
    if [[ "${FAKE_STALL_DISCOVERY:-0}" == "1" ]]; then
      exec sleep 30
    fi
    if ((attempt <= ${FAKE_STALL_DISCOVERY_ATTEMPTS:-0})); then
      exec sleep 30
    fi
    if ((attempt <= ${FAKE_FAIL_DISCOVERY_ATTEMPTS:-0})); then
      echo "Error from server (ServiceUnavailable): apiserver temporarily unavailable" >&2
      exit 1
    fi
    if ((attempt <= ${FAKE_INVALID_JSON_DISCOVERY_ATTEMPTS:-0})); then
      printf '%s\n' 'not-json'
      exit 0
    fi
    jq -cn --arg missing "${FAKE_MISSING_KUEUE_RESOURCE:-}" '
      {
        resources: [
          "workloads",
          "clusterqueues",
          "localqueues",
          "resourceflavors",
          "topologies",
          "workloadpriorityclasses",
          "cohorts"
        ] | map(select(. != $missing) | {name: .})
      }
    '
    ;;
  *"get --raw /apis/ray.io/v1"*)
    printf '%s\n' '{"resources":[{"name":"rayjobs"},{"name":"rayclusters"},{"name":"rayservices"}]}'
    ;;
  *"--namespace kueue-system get deployment kueue-controller-manager --output json"*)
    printf '%s\n' '{"metadata":{"generation":2},"spec":{"replicas":1},"status":{"observedGeneration":2,"availableReplicas":1,"conditions":[{"type":"Available","status":"True"}]}}'
    ;;
  *"--namespace kuberay-system get deployment kuberay-operator --output json"*)
    attempt=1
    if [[ -n "${FAKE_DEPLOYMENT_COUNTER_FILE:-}" ]]; then
      attempt="$(next_attempt "$FAKE_DEPLOYMENT_COUNTER_FILE")"
    fi
    if [[ "${FAKE_STALL_DEPLOYMENT:-0}" == "1" ]]; then
      exec sleep 30
    fi
    if ((attempt <= ${FAKE_FAIL_DEPLOYMENT_ATTEMPTS:-0})); then
      echo "Unable to connect to the server: EOF" >&2
      exit 1
    fi
    if [[ "${FAKE_KUBERAY_AVAILABLE:-1}" == "1" ]]; then
      printf '%s\n' '{"metadata":{"generation":3},"spec":{"replicas":1},"status":{"observedGeneration":3,"availableReplicas":1,"conditions":[{"type":"Available","status":"True"}]}}'
    else
      printf '%s\n' '{"metadata":{"generation":3},"spec":{"replicas":1},"status":{"observedGeneration":3,"availableReplicas":0,"conditions":[{"type":"Available","status":"False"}]}}'
    fi
    ;;
  *)
    echo "unexpected kubectl invocation: $*" >&2
    exit 1
    ;;
esac
EOF
chmod +x "${fake_bin}/kubectl"

output="$(
  PATH="${fake_bin}:${PATH}" \
    KUBECTL_BIN="${fake_bin}/kubectl" \
    "$PREFLIGHT" target-cluster
)"
grep -Fq "Managed Kueue and KubeRay control planes are ready" <<<"$output" ||
  fail "ready managed control planes were not accepted"

for resource in topologies workloadpriorityclasses cohorts; do
  missing_api_output="${fake_bin}/missing-${resource}.txt"
  if PATH="${fake_bin}:${PATH}" \
    KUBECTL_BIN="${fake_bin}/kubectl" \
    FAKE_MISSING_KUEUE_RESOURCE="${resource}" \
    "$PREFLIGHT" target-cluster >"$missing_api_output" 2>&1; then
    fail "missing managed Kueue resource ${resource} was accepted"
  fi
  grep -Fq "does not serve required resource ${resource}" "$missing_api_output" ||
    fail "missing managed Kueue resource ${resource} error was not actionable"
done

unavailable_output="${fake_bin}/unavailable.txt"
if PATH="${fake_bin}:${PATH}" \
  KUBECTL_BIN="${fake_bin}/kubectl" \
  FAKE_KUBERAY_AVAILABLE=0 \
  "$PREFLIGHT" target-cluster >"$unavailable_output" 2>&1; then
  fail "unavailable managed KubeRay deployment was accepted"
fi
grep -Fq "Deployment kuberay-system/kuberay-operator is not available" "$unavailable_output" ||
  fail "unavailable managed KubeRay error was not actionable"

stalled_discovery_output="${fake_bin}/stalled-discovery.txt"
start_seconds=$SECONDS
if PATH="${fake_bin}:${PATH}" \
  KUBECTL_BIN="${fake_bin}/kubectl" \
  TAUGRID_MANAGED_PREFLIGHT_TIMEOUT_SECONDS=1 \
  FAKE_STALL_DISCOVERY=1 \
  "$PREFLIGHT" target-cluster >"$stalled_discovery_output" 2>&1; then
  fail "stalled discovery check was accepted"
fi
if ((SECONDS - start_seconds >= 10)); then
  fail "stalled discovery check did not honor deadline"
fi
grep -Fq "timed out after 1s discovering /apis/kueue.x-k8s.io/v1beta2" "$stalled_discovery_output" ||
  fail "stalled discovery error was not actionable"

stalled_deployment_output="${fake_bin}/stalled-deployment.txt"
start_seconds=$SECONDS
if PATH="${fake_bin}:${PATH}" \
  KUBECTL_BIN="${fake_bin}/kubectl" \
  TAUGRID_MANAGED_PREFLIGHT_TIMEOUT_SECONDS=2 \
  FAKE_STALL_DEPLOYMENT=1 \
  "$PREFLIGHT" target-cluster >"$stalled_deployment_output" 2>&1; then
  fail "stalled deployment check was accepted"
fi
if ((SECONDS - start_seconds >= 10)); then
  fail "stalled deployment check did not honor deadline"
fi
grep -Fq "timed out after 2s reading Deployment kuberay-system/kuberay-operator" "$stalled_deployment_output" ||
  fail "stalled deployment error was not actionable"

invalid_timeout_output="${fake_bin}/invalid-timeout.txt"
if PATH="${fake_bin}:${PATH}" \
  KUBECTL_BIN="${fake_bin}/kubectl" \
  TAUGRID_MANAGED_PREFLIGHT_TIMEOUT_SECONDS=0 \
  "$PREFLIGHT" target-cluster >"$invalid_timeout_output" 2>&1; then
  fail "invalid zero timeout was accepted"
fi
grep -Fq "TAUGRID_MANAGED_PREFLIGHT_TIMEOUT_SECONDS must be a positive integer" "$invalid_timeout_output" ||
  fail "invalid timeout error was not actionable"

invalid_request_timeout_output="${fake_bin}/invalid-request-timeout.txt"
if PATH="${fake_bin}:${PATH}" \
  KUBECTL_BIN="${fake_bin}/kubectl" \
  TAUGRID_MANAGED_PREFLIGHT_REQUEST_TIMEOUT_SECONDS=0 \
  "$PREFLIGHT" target-cluster >"$invalid_request_timeout_output" 2>&1; then
  fail "invalid zero request timeout was accepted"
fi
grep -Fq "TAUGRID_MANAGED_PREFLIGHT_REQUEST_TIMEOUT_SECONDS must be a positive integer" "$invalid_request_timeout_output" ||
  fail "invalid request timeout error was not actionable"

invalid_retry_interval_output="${fake_bin}/invalid-retry-interval.txt"
if PATH="${fake_bin}:${PATH}" \
  KUBECTL_BIN="${fake_bin}/kubectl" \
  TAUGRID_MANAGED_PREFLIGHT_RETRY_INTERVAL_SECONDS=0 \
  "$PREFLIGHT" target-cluster >"$invalid_retry_interval_output" 2>&1; then
  fail "invalid zero retry interval was accepted"
fi
grep -Fq "TAUGRID_MANAGED_PREFLIGHT_RETRY_INTERVAL_SECONDS must be a positive integer" "$invalid_retry_interval_output" ||
  fail "invalid retry interval error was not actionable"

transient_discovery_counter="${fake_bin}/transient-discovery.count"
transient_discovery_output="$(
  PATH="${fake_bin}:${PATH}" \
    KUBECTL_BIN="${fake_bin}/kubectl" \
    TAUGRID_MANAGED_PREFLIGHT_TIMEOUT_SECONDS=10 \
    FAKE_DISCOVERY_COUNTER_FILE="$transient_discovery_counter" \
    FAKE_FAIL_DISCOVERY_ATTEMPTS=1 \
    "$PREFLIGHT" target-cluster 2>"${fake_bin}/transient-discovery.err"
)"
grep -Fq "Managed Kueue and KubeRay control planes are ready" <<<"$transient_discovery_output" ||
  fail "transient discovery read error was not retried to success"
[[ "$(cat "$transient_discovery_counter")" == "2" ]] ||
  fail "expected 2 discovery attempts for transient read error, got $(cat "$transient_discovery_counter")"

transient_invalid_json_counter="${fake_bin}/transient-invalid-json.count"
transient_invalid_json_output="$(
  PATH="${fake_bin}:${PATH}" \
    KUBECTL_BIN="${fake_bin}/kubectl" \
    TAUGRID_MANAGED_PREFLIGHT_TIMEOUT_SECONDS=10 \
    FAKE_DISCOVERY_COUNTER_FILE="$transient_invalid_json_counter" \
    FAKE_INVALID_JSON_DISCOVERY_ATTEMPTS=1 \
    "$PREFLIGHT" target-cluster 2>"${fake_bin}/transient-invalid-json.err"
)"
grep -Fq "Managed Kueue and KubeRay control planes are ready" <<<"$transient_invalid_json_output" ||
  fail "transient invalid JSON discovery response was not retried to success"
[[ "$(cat "$transient_invalid_json_counter")" == "2" ]] ||
  fail "expected 2 discovery attempts for invalid JSON response, got $(cat "$transient_invalid_json_counter")"

transient_stall_counter="${fake_bin}/transient-stall.count"
transient_stall_output="$(
  PATH="${fake_bin}:${PATH}" \
    KUBECTL_BIN="${fake_bin}/kubectl" \
    TAUGRID_MANAGED_PREFLIGHT_TIMEOUT_SECONDS=6 \
    TAUGRID_MANAGED_PREFLIGHT_REQUEST_TIMEOUT_SECONDS=1 \
    FAKE_DISCOVERY_COUNTER_FILE="$transient_stall_counter" \
    FAKE_STALL_DISCOVERY_ATTEMPTS=1 \
    "$PREFLIGHT" target-cluster 2>"${fake_bin}/transient-stall.err"
)"
grep -Fq "Managed Kueue and KubeRay control planes are ready" <<<"$transient_stall_output" ||
  fail "transient stalled discovery attempt was not retried within shared deadline"
[[ "$(cat "$transient_stall_counter")" == "2" ]] ||
  fail "expected 2 discovery attempts for transient stall, got $(cat "$transient_stall_counter")"

transient_deployment_counter="${fake_bin}/transient-deployment.count"
transient_deployment_output="$(
  PATH="${fake_bin}:${PATH}" \
    KUBECTL_BIN="${fake_bin}/kubectl" \
    TAUGRID_MANAGED_PREFLIGHT_TIMEOUT_SECONDS=10 \
    FAKE_DEPLOYMENT_COUNTER_FILE="$transient_deployment_counter" \
    FAKE_FAIL_DEPLOYMENT_ATTEMPTS=1 \
    "$PREFLIGHT" target-cluster 2>"${fake_bin}/transient-deployment.err"
)"
grep -Fq "Managed Kueue and KubeRay control planes are ready" <<<"$transient_deployment_output" ||
  fail "transient deployment read error was not retried to success"
[[ "$(cat "$transient_deployment_counter")" == "2" ]] ||
  fail "expected 2 deployment attempts for transient read error, got $(cat "$transient_deployment_counter")"

persistent_discovery_counter="${fake_bin}/persistent-discovery.count"
persistent_discovery_output="${fake_bin}/persistent-discovery.txt"
start_seconds=$SECONDS
if PATH="${fake_bin}:${PATH}" \
  KUBECTL_BIN="${fake_bin}/kubectl" \
  TAUGRID_MANAGED_PREFLIGHT_TIMEOUT_SECONDS=3 \
  FAKE_DISCOVERY_COUNTER_FILE="$persistent_discovery_counter" \
  FAKE_FAIL_DISCOVERY_ATTEMPTS=99 \
  "$PREFLIGHT" target-cluster >"$persistent_discovery_output" 2>&1; then
  fail "persistent discovery read error was accepted"
fi
if ((SECONDS - start_seconds >= 10)); then
  fail "persistent discovery read error did not honor deadline"
fi
if (($(cat "$persistent_discovery_counter") < 2)); then
  fail "persistent discovery read error was not retried before failing"
fi
grep -Fq "cannot discover /apis/kueue.x-k8s.io/v1beta2 within 3s" "$persistent_discovery_output" ||
  fail "persistent discovery read error was not actionable"

persistent_deployment_counter="${fake_bin}/persistent-deployment.count"
persistent_deployment_output="${fake_bin}/persistent-deployment.txt"
start_seconds=$SECONDS
if PATH="${fake_bin}:${PATH}" \
  KUBECTL_BIN="${fake_bin}/kubectl" \
  TAUGRID_MANAGED_PREFLIGHT_TIMEOUT_SECONDS=3 \
  FAKE_DEPLOYMENT_COUNTER_FILE="$persistent_deployment_counter" \
  FAKE_FAIL_DEPLOYMENT_ATTEMPTS=99 \
  "$PREFLIGHT" target-cluster >"$persistent_deployment_output" 2>&1; then
  fail "persistent deployment read error was accepted"
fi
if ((SECONDS - start_seconds >= 10)); then
  fail "persistent deployment read error did not honor deadline"
fi
if (($(cat "$persistent_deployment_counter") < 2)); then
  fail "persistent deployment read error was not retried before failing"
fi
grep -Fq "cannot read Deployment kuberay-system/kuberay-operator within 3s" "$persistent_deployment_output" ||
  fail "persistent deployment read error was not actionable"

echo "TauGrid managed control-plane preflight tests passed"
