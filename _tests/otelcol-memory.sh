#!/usr/bin/env bash
set -euo pipefail

BASE_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
CHART_DIR="${BASE_DIR}/charts/storage"
COLLECTOR_CONFIG="${BASE_DIR}/rootfs/etc/otelcol/otelcol.yaml"
TEST_TMPDIR=$(mktemp -d "${TMPDIR:-/tmp}/storage-otelcol-memory.XXXXXX")
trap 'rm -rf "${TEST_TMPDIR}"' EXIT

command -v helm > /dev/null || { echo "ERROR: helm is required to render the storage chart" >&2; exit 1; }

function memory_bytes {
  local quantity=$1
  local value
  local multiplier

  case "${quantity}" in
    *Ki)
      value=${quantity%Ki}
      multiplier=1024
      ;;
    *Mi)
      value=${quantity%Mi}
      multiplier=$((1024 * 1024))
      ;;
    *Gi)
      value=${quantity%Gi}
      multiplier=$((1024 * 1024 * 1024))
      ;;
    *)
      echo "ERROR: unsupported memory quantity: ${quantity}" >&2
      return 1
      ;;
  esac

  if [[ ! ${value} =~ ^[0-9]+$ ]]; then
    echo "ERROR: invalid memory quantity: ${quantity}" >&2
    return 1
  fi
  echo "$((value * multiplier))"
}

function render_chart {
  local output=$1
  shift
  helm template drycc "${CHART_DIR}" \
    --set accesskey=test-access \
    --set secretkey=test-secret \
    "$@" > "${output}"
}

function sidecar_memory_limit {
  awk '
    $0 == "      - name: drycc-storage-otelcol" { in_sidecar = 1; next }
    in_sidecar && $0 ~ /^      - name: / { exit }
    in_sidecar && $1 == "memory:" { gsub(/"/, "", $2); print $2; exit }
  ' "$1"
}

default_render="${TEST_TMPDIR}/default.yaml"
render_chart "${default_render}"
container_limit=$(sidecar_memory_limit "${default_render}")
collector_limit_mib=$(awk '$1 == "limit_mib:" { print $2; exit }' "${COLLECTOR_CONFIG}")

if [[ -z ${container_limit} || -z ${collector_limit_mib} ]]; then
  echo "ERROR: could not read the rendered sidecar limit and collector limit_mib" >&2
  exit 1
fi

expected_default_limit=512Mi
if [[ ${container_limit} != "${expected_default_limit}" ]]; then
  echo "FAIL: default otelcol container limit is '${container_limit}', want '${expected_default_limit}'" >&2
  exit 1
fi

container_limit_bytes=$(memory_bytes "${container_limit}")
collector_limit_bytes=$((collector_limit_mib * 1024 * 1024))
headroom_bytes=$((container_limit_bytes - collector_limit_bytes))
minimum_headroom_bytes=$((256 * 1024 * 1024))

if (( headroom_bytes < minimum_headroom_bytes )); then
  echo "FAIL: otelcol container ${container_limit} leaves only $((headroom_bytes / 1024 / 1024)) MiB above the collector's ${collector_limit_mib} MiB hard heap limit; at least 256 MiB is required for non-heap overhead" >&2
  exit 1
fi

override_render="${TEST_TMPDIR}/override.yaml"
render_chart "${override_render}" --set otelcolResources.limits.memory=640Mi
override_limit=$(sidecar_memory_limit "${override_render}")
if [[ ${override_limit} != "640Mi" ]]; then
  echo "FAIL: otelcolResources override rendered as '${override_limit}', want '640Mi'" >&2
  exit 1
fi

echo "PASS: default otelcol container ${container_limit} leaves $((headroom_bytes / 1024 / 1024)) MiB above the collector's ${collector_limit_mib} MiB hard heap limit; operator overrides are preserved"
