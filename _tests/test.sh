#!/usr/bin/env bash
set -euo pipefail

BASE_DIR=$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")
: "${STORAGE_IMAGE:?STORAGE_IMAGE must name the locally built image to test}"
RUSTFS_ACCESS_KEY=f4c4281665bc11ee8e0400163e04a9cd
RUSTFS_SECRET_KEY=f4c4281665bc11ee8e0400163e04a9cd

command -v curl > /dev/null || { echo "ERROR: curl is required to verify otelcol metrics" >&2; exit 1; }

# Per-run rclone config dir: never touch a pre-existing /tmp/.config/rclone.
RCLONE_CONFIG_DIR=$(mktemp -d /tmp/storage-test-rclone.XXXXXX)

function start-storage {
  mkdir -p "${BASE_DIR}/data"
  # Clean up same-named containers left over from the previous run
  # (especially interrupted CI runs) to avoid name conflicts.
  podman rm -f test-storage test-storage-otelcol 2>/dev/null || true
  podman run --rm -d --name test-storage-otelcol --pull=never \
    "${STORAGE_IMAGE}" \
    otelcol --config=/etc/otelcol/otelcol.yaml
  OTELCOL_IP=$(podman inspect --format "{{ .NetworkSettings.IPAddress }}" test-storage-otelcol)
  podman run --rm -d --name test-storage --pull=never \
    -e RUSTFS_ACCESS_KEY=${RUSTFS_ACCESS_KEY} \
    -e RUSTFS_SECRET_KEY=${RUSTFS_SECRET_KEY} \
    "${STORAGE_IMAGE}" \
    rustfs /tmp --address :9000 --console-address :9001 --obs-endpoint="http://${OTELCOL_IP}:4318"
}

# shellcheck disable=SC2317
function clean_before_exit {
  # delay before exiting, so stdout/stderr flushes through the logging system
  podman rm -f test-storage test-storage-otelcol 2>/dev/null || true
  rm -rf "${BASE_DIR}/data"
  rm -rf "${RCLONE_CONFIG_DIR}"
}
trap clean_before_exit EXIT

# print_container_diagnostics <name>: dump the state and recent logs of a
# test-owned container BEFORE the EXIT trap removes it. Without this, a
# port-wait failure leaves no evidence to tell "rustfs slow/alive" apart
# from "rustfs crashed/OOM" or container networking trouble (daily cron
# pipelines 524/525 failed with no diagnosable output).
function print_container_diagnostics {
  local name=$1
  echo "diagnostics: container ${name}" >&2
  podman inspect --type container --format \
    '  state: {{.State.Status}} exit={{.State.ExitCode}} oom={{.State.OOMKilled}} error={{.State.Error}}' \
    "${name}" >&2 || echo "  (container already removed)" >&2
  echo "  recent logs:" >&2
  podman logs --tail 40 "${name}" >&2 2>&1 || true
}

function main {
  start-storage
  S3_IP=$(podman inspect --format "{{ .NetworkSettings.IPAddress }}" test-storage)
  S3_ENDPOINT=http://${S3_IP}:9000
  # wait for port
  echo -e "\\033[32m---> Waitting for ${S3_IP}:9000\\033[0m"
  if ! wait-for-port --host="${S3_IP}" --timeout 120 9000; then
    echo "ERROR: S3 port 9000 on ${S3_IP} did not open within 120s" >&2
    print_container_diagnostics test-storage
    print_container_diagnostics test-storage-otelcol
    exit 1
  fi
  echo -e "\\033[32m---> S3 service ${S3_IP}:9000 ready...\\033[0m"
  # test by rclone client
  cat > "${RCLONE_CONFIG_DIR}/rclone.conf" << EOF
[storage]
type = s3
provider = Other
endpoint = ${S3_ENDPOINT}
access_key_id = ${RUSTFS_ACCESS_KEY}
secret_access_key = ${RUSTFS_SECRET_KEY}
EOF
  rclone --config "${RCLONE_CONFIG_DIR}/rclone.conf" mkdir storage:test
  rclone --config "${RCLONE_CONFIG_DIR}/rclone.conf" copyto "${BASE_DIR}"/test.sh storage:test/test.sh
  # verify rustfs OTLP metrics arrive at the collector's prometheus exporter
  echo -e "\\033[32m---> Waiting for rustfs_* metrics on ${OTELCOL_IP}:9200\\033[0m"
  metrics_found=false
  for _ in $(seq 1 24); do
    if curl -fsS --connect-timeout 5 --max-time 15 "http://${OTELCOL_IP}:9200/metrics" 2>/dev/null | grep '^rustfs_' > /dev/null; then
      metrics_found=true
      break
    fi
    sleep 5
  done
  if [ "$metrics_found" != true ]; then
    echo "ERROR: no rustfs_* metrics on http://${OTELCOL_IP}:9200/metrics after 24 attempts; OTLP delivery is broken" >&2
    exit 1
  fi
}

main