#!/usr/bin/env bash
# kind 上的 CSI 全链路 E2E：读写、工作负载重建、driver 滚动升级不中断、卸载清理、凭证不泄漏。
# 用法：BACKEND=mountpoint|geesefs bash _tests/csi-e2e.sh
# 开关：E2E_REUSE=1（复用固定名集群，仅开发）、E2E_KEEP=1（失败现场保留集群）。
set -Eeuo pipefail

# 每次运行使用独立的临时目录，退出时清理（E2E_KEEP=1 时保留供调试）。
E2E_TMP=${E2E_TMP:-$(mktemp -d /tmp/drycc-csi-e2e.XXXXXX)}
mkdir -p "$E2E_TMP/bin"

BACKEND=${BACKEND:-mountpoint}
case "$BACKEND" in
  mountpoint|geesefs) ;;
  *) echo "unknown BACKEND: $BACKEND" >&2; exit 2 ;;
esac

: "${DEV_REGISTRY:?DEV_REGISTRY must be set by Woodpecker; no default is allowed}"
: "${CODENAME:?CODENAME must be set by Woodpecker; no default is allowed}"
VERSION=${VERSION:-git-$(git rev-parse --short HEAD)}
export DEV_REGISTRY CODENAME
NAMESPACE=storage-e2e
BUCKET=e2e-bucket-$BACKEND
PV_NAME=${PV_NAME:-csi-e2e-$BACKEND}
# PVC 名与凭证 Secret 名可覆盖（联调脚本用 controller 的命名）
PVC_NAME=${PVC_NAME:-$PV_NAME}
SECRET_NAME=${SECRET_NAME:-csi-e2e-creds}
WORKLOAD=csi-e2e-workload
ACCESS_KEY=e2e-access-key
SECRET_KEY=e2e-secret-key-7c0f9a2b4d

if [ "${E2E_REUSE:-0}" = "1" ]; then
  CLUSTER=drycc-csi-e2e-dev
else
  CLUSTER=drycc-csi-e2e-${E2E_SUFFIX:-$$-$(date +%s)}
fi

# 镜像 tag 按集群隔离：并发 E2E 不会在 podman 本地存储里互相覆盖同一 tag。
VERSION="$VERSION-$CLUSTER"
export VERSION
IMAGE=$DEV_REGISTRY/drycc/storage:$VERSION

# 复用模式必须用该集群固定的 kubeconfig 路径；一次性集群用 mktemp。
mkdir -p "$HOME/.cache/drycc-csi-e2e"
if [ -z "${KUBECONFIG:-}" ]; then
  if [ "${E2E_REUSE:-0}" = "1" ]; then
    export KUBECONFIG="$HOME/.cache/drycc-csi-e2e/kubeconfig-$CLUSTER"
  else
    KUBECONFIG=$(mktemp "$E2E_TMP/kubeconfig.XXXXXX")
    export KUBECONFIG
  fi
fi
export PATH="$E2E_TMP/bin:$PATH"
if ! command -v docker > /dev/null && command -v podman > /dev/null; then
  export KIND_EXPERIMENTAL_PROVIDER=podman
  # kind tails node logs for the systemd readiness line; rootless Podman's
  # journald relay can miss it. Keep the workaround local to this E2E run.
  cat > "$E2E_TMP/containers.conf" << 'EOF'
[containers]
log_driver = "k8s-file"
EOF
  export CONTAINERS_CONF="$E2E_TMP/containers.conf"
fi

log() { echo -e "\033[32m==> $*\033[0m"; }
fail() { echo -e "\033[31mFAIL: $*\033[0m" >&2; diagnostics; exit 1; }

diagnostics() {
  set +e
  echo "===== diagnostics ====="
  kubectl -n "$NAMESPACE" get pods -o wide 2>&1
  kubectl -n "$NAMESPACE" describe pv "$PV_NAME" 2>&1 | tail -20
  kubectl -n "$NAMESPACE" logs -l app=drycc-storage-csi -c csi-driver --tail=40 2>&1
  kubectl -n "$NAMESPACE" logs -l app=drycc-storage-csi-mount --tail=30 2>&1
  podman exec "$CLUSTER-control-plane" sh -c 'findmnt | grep -Ei "fuse|csi" || true' 2>&1
}

cleanup() {
  set +e
  [ -n "${PF_PID:-}" ] && kill "$PF_PID" 2>/dev/null
  if [ "${E2E_KEEP:-0}" != "1" ] && [ "${E2E_REUSE:-0}" != "1" ]; then
    kind delete cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" 2>/dev/null
    rm -f "$KUBECONFIG"
  fi
  if [ "${E2E_KEEP:-0}" != "1" ]; then
    rm -rf "$E2E_TMP"
  fi
}
trap cleanup EXIT

setup_kind() {
  if ! command -v kind > /dev/null; then
    log "install kind"
    curl -fsSL --retry 3 -o "$E2E_TMP/bin/kind" \
      https://github.com/kubernetes-sigs/kind/releases/latest/download/kind-linux-amd64
    chmod +x "$E2E_TMP/bin/kind"
  fi
  if [ "${E2E_REUSE:-0}" = "1" ] && kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
    log "reuse cluster $CLUSTER"
    return
  fi
  log "create kind cluster $CLUSTER"
  cat > "$E2E_TMP/kind-$CLUSTER.yaml" << EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
- role: control-plane
  extraMounts:
  - hostPath: /dev/fuse
    containerPath: /dev/fuse
EOF
  kind create cluster --name "$CLUSTER" --config "$E2E_TMP/kind-$CLUSTER.yaml" --kubeconfig "$KUBECONFIG"
  kubectl wait --for=condition=Ready nodes --all --timeout=120s
}

# kind load 偶发容器存储竞态（docker-archive modifying existing images），做有限重试。
kind_load_retry() {
  local archive=$1 attempt
  for attempt in 1 2 3; do
    if kind load image-archive "$archive" --name "$CLUSTER"; then
      return 0
    fi
    log "kind load 失败，重试 $attempt/3"
    sleep 3
  done
  return 1
}

# kind 节点无外网时，外部依赖镜像由宿主拉取后装载。
preload_external_images() {
  local images=(
    "registry.k8s.io/sig-storage/csi-node-driver-registrar:v2.15.0"
    "registry.k8s.io/sig-storage/livenessprobe:v2.16.0"
    "docker.io/library/busybox:1.37"
  )
  local img archive
  for img in "${images[@]}"; do
    podman image exists "$img" || podman pull "$img"
    archive="$E2E_TMP/csi-e2e-$(echo "$img" | tr '/:' '__').tar"
    podman save --format docker-archive -o "$archive" "$img" > /dev/null
    kind_load_retry "$archive"
    rm -f "$archive"
  done
}

build_and_load() {
  log "build image $IMAGE"
  # DRYCC_REGISTRY is not injected outside publish steps; pass the build-source
  # registry explicitly so the built tag always matches $IMAGE.
  DRYCC_REGISTRY="$DEV_REGISTRY" make podman-build
  log "load image into kind"
  # podman provider 下 kind load docker-image 的本地镜像检测不可靠，走 save + image-archive。
  local archive="$E2E_TMP/csi-e2e-image-$CLUSTER.tar"
  podman save --format docker-archive -o "$archive" "$IMAGE" > /dev/null
  kind_load_retry "$archive"
  rm -f "$archive"
  preload_external_images
}

install_chart() {
  log "helm install (backend=$BACKEND)"
  kubectl create namespace "$NAMESPACE" --dry-run=client -o yaml | kubectl apply -f -
  helm dependency build charts/storage > /dev/null
  helm upgrade --install drycc-storage charts/storage \
    --namespace "$NAMESPACE" \
    --set replicas=2 --set zones=1 --set drivesPerNode=1 \
    --set otelcolResources.limits.memory=512Mi \
    --set imageRegistry="$DEV_REGISTRY" --set imageTag="$VERSION" --set imagePullPolicy=IfNotPresent \
    --set accesskey="$ACCESS_KEY" --set secretkey="$SECRET_KEY" \
    --set csi.enabled=true \
    --wait --timeout 300s
  kubectl -n "$NAMESPACE" rollout status statefulset/drycc-storage --timeout=180s
  # 同 tag 重载镜像后必须强制滚动，否则 IfNotPresent 下 driver 仍跑旧代码。
  kubectl -n "$NAMESPACE" rollout restart daemonset/drycc-storage-csi
  kubectl -n "$NAMESPACE" rollout status daemonset/drycc-storage-csi --timeout=180s
}

create_bucket() {
  log "create bucket $BUCKET"
  kubectl -n "$NAMESPACE" port-forward svc/drycc-storage 19000:9000 > /dev/null 2>&1 &
  PF_PID=$!
  sleep 3
  RCLONE_CONFIG_STORAGE_TYPE=s3 \
  RCLONE_CONFIG_STORAGE_PROVIDER=Other \
  RCLONE_CONFIG_STORAGE_ENDPOINT=http://127.0.0.1:19000 \
  RCLONE_CONFIG_STORAGE_ACCESS_KEY_ID="$ACCESS_KEY" \
  RCLONE_CONFIG_STORAGE_SECRET_ACCESS_KEY="$SECRET_KEY" \
    rclone mkdir "storage:$BUCKET"
  kill "$PF_PID" 2>/dev/null || true
  PF_PID=

}

create_credentials_secret() {
  kubectl -n "$NAMESPACE" create secret generic "$SECRET_NAME" \
    --from-literal=accessKeyID="$ACCESS_KEY" --from-literal=secretAccessKey="$SECRET_KEY" \
    --dry-run=client -o yaml | kubectl apply -f -
}

create_volume_resources() {
  cat << EOF | kubectl apply -f -
apiVersion: v1
kind: PersistentVolume
metadata:
  name: $PV_NAME
spec:
  capacity:
    storage: 1Gi
  accessModes: [ReadWriteMany]
  storageClassName: ""
  persistentVolumeReclaimPolicy: Delete
  mountOptions:
  - backend $BACKEND
  - endpoint http://drycc-storage.$NAMESPACE.svc:9000
  - region us-east-1
  - force-path-style
  - allow-delete
  csi:
    driver: s3.csi.drycc.cc
    volumeHandle: $BUCKET
    nodeStageSecretRef:
      name: $SECRET_NAME
      namespace: $NAMESPACE
    nodePublishSecretRef:
      name: $SECRET_NAME
      namespace: $NAMESPACE
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $PVC_NAME
  namespace: $NAMESPACE
spec:
  accessModes: [ReadWriteMany]
  storageClassName: ""
  volumeName: $PV_NAME
  resources:
    requests:
      storage: 1Gi
EOF
}

create_workload() {
  workload_manifest | kubectl apply -f -
  kubectl -n "$NAMESPACE" wait --for=condition=Ready pod/$WORKLOAD --timeout=180s
}

create_bucket_and_volume() {
  create_bucket
  log "create secret + PV + PVC + workload"
  create_credentials_secret
  create_volume_resources
  create_workload
}

workload_manifest() {
  cat << EOF
apiVersion: v1
kind: Pod
metadata:
  name: $WORKLOAD
  namespace: $NAMESPACE
spec:
  securityContext:
    fsGroup: 1001
  containers:
  - name: app
    image: docker.io/library/busybox:1.37
    imagePullPolicy: IfNotPresent
    command: ["sh", "-c", "sleep 3600"]
    volumeMounts:
    - name: data
      mountPath: /data
  volumes:
  - name: data
    persistentVolumeClaim:
      claimName: $PVC_NAME
EOF
}

test_read_write() {
  log "read/write assertions"
  # shellcheck disable=SC2016 # 单引号内的 $ 由远端 sh 求值
  kubectl -n "$NAMESPACE" exec "$WORKLOAD" -- sh -c '
    set -e
    mkdir -p /data/dir
    echo "hello-csi" > /data/dir/file.txt
    [ "$(cat /data/dir/file.txt)" = "hello-csi" ]
    echo "second" > /data/dir/to-delete.txt
    rm /data/dir/to-delete.txt
    [ ! -e /data/dir/to-delete.txt ]
    ls -la /data/dir
  ' || fail "read/write"
  local group
  group=$(kubectl -n "$NAMESPACE" exec "$WORKLOAD" -- stat -c %g /data/dir/file.txt)
  [ "$group" = "1001" ] || fail "fsGroup 映射：期望 gid 1001，实际 $group"
}

# mountpoint 在通用 S3 桶上不支持 rename（仅 S3 directory bucket）；geesefs 支持。
# 这是有意的后端语义差异，不是缺陷——E2E 按后端分别固定该行为。
test_rename_semantics() {
  log "rename semantics ($BACKEND)"
  kubectl -n "$NAMESPACE" exec "$WORKLOAD" -- sh -c 'echo rename-me > /data/dir/rename-src.txt'
  if [ "$BACKEND" = "geesefs" ]; then
    # shellcheck disable=SC2016 # 远端 sh 求值
    kubectl -n "$NAMESPACE" exec "$WORKLOAD" -- sh -c '
      set -e
      mv /data/dir/rename-src.txt /data/dir/renamed.txt
      [ "$(cat /data/dir/renamed.txt)" = "rename-me" ]
    ' || fail "geesefs rename 应可用"
  else
    if kubectl -n "$NAMESPACE" exec "$WORKLOAD" -- mv /data/dir/rename-src.txt /data/dir/renamed.txt 2>/dev/null; then
      fail "mountpoint 在通用桶上应拒绝 rename"
    fi
    # shellcheck disable=SC2016 # 远端 sh 求值
    kubectl -n "$NAMESPACE" exec "$WORKLOAD" -- sh -c '[ "$(cat /data/dir/rename-src.txt)" = "rename-me" ]' || fail "rename 失败后源文件应完好"
  fi
}

test_workload_restart() {
  log "workload restart keeps data"
  kubectl -n "$NAMESPACE" delete pod "$WORKLOAD" --wait=true
  workload_manifest | kubectl apply -f -
  kubectl -n "$NAMESPACE" wait --for=condition=Ready pod/$WORKLOAD --timeout=180s
  kubectl -n "$NAMESPACE" exec "$WORKLOAD" -- sh -c 'cat /data/dir/file.txt | grep -q hello-csi' \
    || fail "workload restart 后数据丢失"
}

# mount pod 死亡（驱逐/崩溃）：该卷 I/O 报错（文档化边界）；负载重建后 driver 自愈重挂。
test_mount_failure_recovery() {
  log "mount failure recovery"
  local mpod
  mpod=$(kubectl -n "$NAMESPACE" get pods -l app=drycc-storage-csi-mount -o jsonpath='{.items[0].metadata.name}')
  kubectl -n "$NAMESPACE" delete pod "$mpod" --wait=true
  if kubectl -n "$NAMESPACE" exec "$WORKLOAD" -- ls /data > /dev/null 2>&1; then
    fail "mount pod 删除后 I/O 应报错（死挂载）"
  fi
  kubectl -n "$NAMESPACE" delete pod "$WORKLOAD" --wait=true
  workload_manifest | kubectl apply -f -
  kubectl -n "$NAMESPACE" wait --for=condition=Ready pod/$WORKLOAD --timeout=240s
  # shellcheck disable=SC2016 # 远端 sh 求值
  kubectl -n "$NAMESPACE" exec "$WORKLOAD" -- sh -c '
    set -e
    cat /data/dir/file.txt | grep -q hello-csi
    echo "recovered" > /data/dir/recovery.txt
    [ "$(cat /data/dir/recovery.txt)" = "recovered" ]
  ' || fail "mount pod 死亡后的自愈重挂失败"
}

test_rolling_upgrade() {
  log "rolling upgrade: writer in background"
  # 后台持续写心跳；FUSE 挂载中断会使写入失败、进程退出非零。
  # shellcheck disable=SC2016 # 单引号内的 $ 由远端 sh 求值
  kubectl -n "$NAMESPACE" exec "$WORKLOAD" -- sh -c '
    i=0
    while [ $i -lt 120 ]; do
      i=$((i+1))
      echo "$i $(date +%s)" > /data/heartbeat-$i.txt || exit 1
      sleep 1
    done
  ' > "$E2E_TMP/e2e-writer-$BACKEND.log" 2>&1 &
  local writer_pid=$!
  sleep 3
  log "rollout restart daemonset/drycc-storage-csi"
  kubectl -n "$NAMESPACE" rollout restart daemonset/drycc-storage-csi
  kubectl -n "$NAMESPACE" rollout status daemonset/drycc-storage-csi --timeout=180s
  if ! wait "$writer_pid"; then
    fail "滚动升级期间写入进程失败（挂载中断）"
  fi
  local lines
  lines=$(kubectl -n "$NAMESPACE" exec "$WORKLOAD" -- sh -c 'ls /data/heartbeat-*.txt | wc -l')
  log "heartbeat lines after upgrade: $lines"
  [ "$lines" -ge 100 ] || fail "心跳行数异常: $lines"
}

test_credentials_not_leaked() {
  log "credential leak assertions"
  if kubectl -n "$NAMESPACE" logs -l app=drycc-storage-csi -c csi-driver 2>/dev/null | grep -F "$SECRET_KEY"; then
    fail "driver 日志包含 secret"
  fi
  local mpod
  mpod=$(kubectl -n "$NAMESPACE" get pods -l app=drycc-storage-csi-mount -o jsonpath='{.items[0].metadata.name}')
  if kubectl -n "$NAMESPACE" get pod "$mpod" -o jsonpath='{.spec.containers[0].command}' | grep -F "$SECRET_KEY"; then
    fail "mount pod command 包含 secret"
  fi
  if kubectl get pv "$PV_NAME" -o yaml | grep -F "$SECRET_KEY"; then
    fail "PV spec 包含 secret"
  fi
}

test_unmount_cleanup() {
  log "unmount cleanup"
  kubectl -n "$NAMESPACE" delete pod "$WORKLOAD" --wait=true
  kubectl -n "$NAMESPACE" delete pvc "$PVC_NAME" --wait=true
  kubectl delete pv "$PV_NAME" --wait=true
  # mount pod 应被回收
  for _ in $(seq 1 30); do
    local count
    count=$(kubectl -n "$NAMESPACE" get pods -l app=drycc-storage-csi-mount --no-headers 2>/dev/null | wc -l)
    [ "$count" = "0" ] && break
    sleep 2
  done
  [ "$count" = "0" ] || fail "mount pod 未清理（剩 $count 个）"
  if podman exec "$CLUSTER-control-plane" sh -c "findmnt | grep -F '$BUCKET'"; then
    fail "节点上仍有残留挂载"
  fi
}

main() {
  log "CSI E2E: cluster=$CLUSTER backend=$BACKEND image=$IMAGE"
  setup_kind
  build_and_load
  install_chart
  create_bucket_and_volume
  test_read_write
  test_rename_semantics
  test_workload_restart
  test_mount_failure_recovery
  test_rolling_upgrade
  test_credentials_not_leaked
  test_unmount_cleanup
  log "ALL PASS (backend=$BACKEND)"
}

# 允许被其他脚本 source 以复用函数；仅直接执行时才跑 main。
if [ "${BASH_SOURCE[0]}" = "${0}" ]; then
  main "$@"
fi
