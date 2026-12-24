#!/usr/bin/env bash
set -euo pipefail

BASE_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
CHART_DIR="${BASE_DIR}/charts/storage"
TEST_TMPDIR=$(mktemp -d "${TMPDIR:-/tmp}/storage-rbac.XXXXXX")
trap 'rm -rf "${TEST_TMPDIR}"' EXIT

command -v helm > /dev/null || { echo "ERROR: helm is required to render the storage chart" >&2; exit 1; }

function render_chart {
  local output=$1
  shift
  helm template drycc "${CHART_DIR}" \
    --set accesskey=test-access \
    --set secretkey=test-secret \
    "$@" > "${output}"
}

# Extract a single YAML document matching "<kind>" and metadata "<name>".
function extract_doc {
  local file=$1
  local target_kind=$2
  local target_name=$3
  awk -v target_kind="${target_kind}" -v target_name="${target_name}" '
    BEGIN { doc = ""; kind = ""; name = ""; in_meta = 0 }
    /^---/ {
      if (kind == target_kind && name == target_name) {
        printf "%s", doc
        found = 1
        exit 0
      }
      doc = ""; kind = ""; name = ""; in_meta = 0
      next
    }
    {
      doc = doc $0 "\n"
      if ($0 ~ /^kind:[[:space:]]*/) {
        kind = $2
        gsub(/"/, "", kind)
      }
      if ($0 ~ /^metadata:[[:space:]]*$/) {
        in_meta = 1
        next
      }
      if (in_meta && $0 ~ /^[^[:space:]#]/) {
        in_meta = 0
      }
      if (in_meta && $0 ~ /^  name:[[:space:]]*/) {
        name = $2
        gsub(/"/, "", name)
      }
    }
    END {
      if (!found && kind == target_kind && name == target_name) {
        printf "%s", doc
      }
    }
  ' "${file}"
}

function assert_contains {
  local content=$1
  local pattern=$2
  local message=$3
  if ! printf '%s\n' "${content}" | grep -Eq "${pattern}"; then
    echo "FAIL: ${message}" >&2
    exit 1
  fi
}

function assert_not_contains {
  local content=$1
  local pattern=$2
  local message=$3
  if printf '%s\n' "${content}" | grep -Eq "${pattern}"; then
    echo "FAIL: ${message}" >&2
    exit 1
  fi
}

# 1. Default render (csi.enabled=true): CSI and storage ServiceAccounts are
#    isolated, storage StatefulSet disables token automount, and pod/event
#    permissions live in the namespace-scoped Role rather than the ClusterRole.
enabled_render="${TEST_TMPDIR}/csi-enabled.yaml"
render_chart "${enabled_render}"

storage_sa=$(extract_doc "${enabled_render}" "ServiceAccount" "drycc-storage")
csi_sa=$(extract_doc "${enabled_render}" "ServiceAccount" "drycc-storage-csi")
statefulset=$(extract_doc "${enabled_render}" "StatefulSet" "drycc-storage")
daemonset=$(extract_doc "${enabled_render}" "DaemonSet" "drycc-storage-csi")
cluster_role=$(extract_doc "${enabled_render}" "ClusterRole" "drycc-storage-csi")
cluster_binding=$(extract_doc "${enabled_render}" "ClusterRoleBinding" "drycc-storage-csi")
ns_role=$(extract_doc "${enabled_render}" "Role" "drycc-storage-csi")
ns_binding=$(extract_doc "${enabled_render}" "RoleBinding" "drycc-storage-csi")

[[ -n "${storage_sa}" ]] || { echo "FAIL: ServiceAccount/drycc-storage not rendered" >&2; exit 1; }
[[ -n "${csi_sa}" ]] || { echo "FAIL: ServiceAccount/drycc-storage-csi not rendered" >&2; exit 1; }
[[ -n "${statefulset}" ]] || { echo "FAIL: StatefulSet/drycc-storage not rendered" >&2; exit 1; }
[[ -n "${daemonset}" ]] || { echo "FAIL: DaemonSet/drycc-storage-csi not rendered" >&2; exit 1; }
[[ -n "${cluster_role}" ]] || { echo "FAIL: ClusterRole/drycc-storage-csi not rendered" >&2; exit 1; }
[[ -n "${cluster_binding}" ]] || { echo "FAIL: ClusterRoleBinding/drycc-storage-csi not rendered" >&2; exit 1; }
[[ -n "${ns_role}" ]] || { echo "FAIL: Role/drycc-storage-csi not rendered" >&2; exit 1; }
[[ -n "${ns_binding}" ]] || { echo "FAIL: RoleBinding/drycc-storage-csi not rendered" >&2; exit 1; }

assert_contains "${statefulset}" '^[[:space:]]*serviceAccountName:[[:space:]]*drycc-storage$' \
  "StatefulSet/drycc-storage must use serviceAccountName: drycc-storage"
assert_contains "${statefulset}" '^[[:space:]]*automountServiceAccountToken:[[:space:]]*false$' \
  "StatefulSet/drycc-storage must set automountServiceAccountToken: false"
assert_contains "${daemonset}" '^[[:space:]]*serviceAccountName:[[:space:]]*drycc-storage-csi$' \
  "DaemonSet/drycc-storage-csi must use serviceAccountName: drycc-storage-csi"

assert_not_contains "${cluster_role}" '"pods"' \
  "ClusterRole/drycc-storage-csi must not grant cluster-wide pods permissions"
assert_not_contains "${cluster_role}" '"events"' \
  "ClusterRole/drycc-storage-csi must not grant cluster-wide events permissions"
assert_contains "${cluster_role}" '"csinodes"' \
  "ClusterRole/drycc-storage-csi must retain csinodes permissions"
assert_contains "${cluster_role}" '"nodes"' \
  "ClusterRole/drycc-storage-csi must retain nodes permissions"

assert_contains "${ns_role}" '"pods"' \
  "Role/drycc-storage-csi must grant namespace-scoped pods permissions"
assert_contains "${ns_role}" '"events"' \
  "Role/drycc-storage-csi must grant namespace-scoped events permissions"

assert_contains "${cluster_binding}" '^[[:space:]]*name:[[:space:]]*drycc-storage-csi$' \
  "ClusterRoleBinding/drycc-storage-csi must bind drycc-storage-csi"
assert_not_contains "${cluster_binding}" '^[[:space:]]*name:[[:space:]]*drycc-storage$' \
  "ClusterRoleBinding/drycc-storage-csi must not bind drycc-storage"
assert_contains "${ns_binding}" '^[[:space:]]*kind:[[:space:]]*Role$' \
  "RoleBinding/drycc-storage-csi must reference Role"
assert_contains "${ns_binding}" '^[[:space:]]*name:[[:space:]]*drycc-storage-csi$' \
  "RoleBinding/drycc-storage-csi must bind drycc-storage-csi"
assert_not_contains "${ns_binding}" '^[[:space:]]*name:[[:space:]]*drycc-storage$' \
  "RoleBinding/drycc-storage-csi must not bind drycc-storage"

# 2. Render with csi.enabled=false: no CSI ServiceAccount, DaemonSet, or RBAC.
disabled_render="${TEST_TMPDIR}/csi-disabled.yaml"
render_chart "${disabled_render}" --set csi.enabled=false

[[ -n "$(extract_doc "${disabled_render}" "ServiceAccount" "drycc-storage")" ]] \
  || { echo "FAIL: ServiceAccount/drycc-storage missing when csi.enabled=false" >&2; exit 1; }
assert_contains "$(extract_doc "${disabled_render}" "StatefulSet" "drycc-storage")" \
  '^[[:space:]]*automountServiceAccountToken:[[:space:]]*false$' \
  "StatefulSet/drycc-storage must keep automountServiceAccountToken: false when csi.enabled=false"

for kind in ServiceAccount DaemonSet ClusterRole ClusterRoleBinding Role RoleBinding; do
  if [[ -n "$(extract_doc "${disabled_render}" "${kind}" "drycc-storage-csi")" ]]; then
    echo "FAIL: ${kind}/drycc-storage-csi must not be rendered when csi.enabled=false" >&2
    exit 1
  fi
done

echo "PASS: storage and CSI ServiceAccounts and RBAC scopes are properly isolated"
