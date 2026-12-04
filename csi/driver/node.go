package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/drycc/storage/csi/mounter"
	"github.com/drycc/storage/csi/volumeid"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	mountutils "k8s.io/mount-utils"
)

const (
	defaultStageTimeout   = 120 * time.Second
	defaultUnstageTimeout = 60 * time.Second
	defaultPollInterval   = 500 * time.Millisecond
	defaultUnmountTimeout = 30 * time.Second
)

// mountState 描述路径的挂载状态。分类集中在此，避免各处对 ENOTCONN 的误判。
type mountState int

const (
	mountAbsent  mountState = iota // 未挂载（含路径不存在）
	mountHealthy                   // 挂载且 FUSE 连接健康
	mountDead                      // 挂载但连接已死（需 lazy detach）
)

// MountPods 是 mount pod 管理器的小接口（*k8s.MountPodManager 实现），便于注入 fake。
type MountPods interface {
	Ensure(ctx context.Context, volumeID string, command []string, env []corev1.EnvVar, stagingParent string) error
	Delete(ctx context.Context, volumeID string) error
}

// NodeServer 实现 CSI Node service。
// stage 由 mount pod 在宿主 staging 路径上完成 FUSE 挂载；driver 只负责编排与 bind mount。
type NodeServer struct {
	csi.UnimplementedNodeServer
	nodeID    string
	mountPods MountPods

	// 以下为测试注入点。
	isMountpoint   func(path string) (bool, error)
	statfs         func(path string) (*unix.Statfs_t, error)
	bindMount      func(source, target string, options []string) error
	unmountTarget  func(path string) error // 普通卸载
	unmount        func(path string) error // lazy detach（兜底）
	stageTimeout   time.Duration
	unstageTimeout time.Duration
	unmountTimeout time.Duration
	pollInterval   time.Duration

	locks  sync.Map // volumeID → *sync.Mutex，串行化同卷的 stage/unstage
	staged sync.Map // volumeID → stagingPath，已成功 stage 的卷（幂等）
}

// NewNodeServer 创建 Node service。
func NewNodeServer(cfg *Config) *NodeServer {
	m := mountutils.New("")
	return &NodeServer{
		nodeID:       cfg.NodeID,
		mountPods:    cfg.MountPods,
		isMountpoint: m.IsMountPoint,
		statfs: func(path string) (*unix.Statfs_t, error) {
			var st unix.Statfs_t
			if err := unix.Statfs(path, &st); err != nil {
				return nil, err
			}
			return &st, nil
		},
		bindMount: func(source, target string, options []string) error {
			return m.Mount(source, target, "", options)
		},
		unmountTarget:  m.Unmount,
		unmount:        func(path string) error { return unix.Unmount(path, unix.MNT_DETACH) },
		stageTimeout:   defaultStageTimeout,
		unstageTimeout: defaultUnstageTimeout,
		unmountTimeout: defaultUnmountTimeout,
		pollInterval:   defaultPollInterval,
	}
}

// NodeStageVolume 创建 mount pod 并等待 staging 路径成为挂载点。
func (n *NodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	if req.GetVolumeId() == "" || req.GetStagingTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id and staging target path are required")
	}
	lock := n.lockFor(req.GetVolumeId())
	lock.Lock()
	defer lock.Unlock()
	return n.stage(ctx, req)
}

// stage 是 NodeStageVolume 与 publish 自愈共用的实现，调用方须已持有该卷的锁。
func (n *NodeServer) stage(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	stagingPath := req.GetStagingTargetPath()
	mount := req.GetVolumeCapability().GetMount()
	if mount == nil {
		return nil, status.Error(codes.InvalidArgument, "only mount volumes are supported")
	}
	bucket := volumeid.BucketFromVolumeID(volumeID)
	command, env, err := mounter.MountCommand(bucket, stagingPath, mount.GetMountFlags(), mount.GetVolumeMountGroup(), req.GetSecrets())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	// 幂等：本 driver 已 stage 且挂载健康（含 FUSE 连接存活）时直接返回，不重复触碰 mount pod。
	if _, staged := n.staged.Load(volumeID); staged {
		if n.stagingHealthy(stagingPath) == nil {
			return &csi.NodeStageVolumeResponse{}, nil
		}
	}
	// 清理此前 mount pod 死亡留下的死 FUSE 挂载；否则 kubelet 的 MountDevice mkdir 会直接失败。
	if cleaned, err := n.cleanDeadMount(stagingPath); err != nil {
		return nil, status.Errorf(codes.Internal, "clean dead staging mount: %v", err)
	} else if cleaned {
		// 死挂载说明旧 mount pod 的后端进程已死，删旧 pod 以便 Ensure 重建。
		if err := n.mountPods.Delete(ctx, volumeID); err != nil {
			return nil, status.Errorf(codes.Internal, "delete stale mount pod: %v", err)
		}
	}
	if err := os.MkdirAll(stagingPath, 0o750); err != nil {
		return nil, status.Errorf(codes.Internal, "create staging dir: %v", err)
	}
	if err := n.mountPods.Ensure(ctx, volumeID, command, env, filepath.Dir(stagingPath)); err != nil {
		return nil, status.Errorf(codes.Internal, "ensure mount pod: %v", err)
	}
	if err := n.waitMounted(ctx, stagingPath, n.stageTimeout); err != nil {
		// 超时：回收 mount pod，避免 Failed 残留阻塞 kubelet 重试。
		// 用 WithoutCancel：此时 RPC ctx 可能已被 kubelet 取消，清理动作必须仍然生效。
		if delErr := n.mountPods.Delete(context.WithoutCancel(ctx), volumeID); delErr != nil {
			klog.Warningf("cleanup mount pod for volume %s after stage timeout: %v", volumeID, delErr)
		}
		return nil, status.Errorf(codes.DeadlineExceeded, "mount at %s not ready: %v", stagingPath, err)
	}
	n.staged.Store(volumeID, stagingPath)
	klog.Infof("staged volume %s (bucket %s) at %s", volumeID, bucket, stagingPath)
	return &csi.NodeStageVolumeResponse{}, nil
}

// NodeUnstageVolume 删除 mount pod（其 mount namespace 销毁即解除挂载），并清理残留。
func (n *NodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	stagingPath := req.GetStagingTargetPath()
	if volumeID == "" || stagingPath == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id and staging target path are required")
	}
	lock := n.lockFor(volumeID)
	lock.Lock()
	defer lock.Unlock()

	if err := n.mountPods.Delete(ctx, volumeID); err != nil {
		return nil, status.Errorf(codes.Internal, "delete mount pod: %v", err)
	}
	if err := n.waitUnmounted(ctx, stagingPath, n.unstageTimeout); err != nil {
		klog.Warningf("staging %s still mounted after mount pod deletion, lazy unmount", stagingPath)
		if err := n.unmount(stagingPath); err != nil {
			return nil, status.Errorf(codes.Internal, "lazy unmount %s: %v", stagingPath, err)
		}
	}
	n.staged.Delete(volumeID)
	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodePublishVolume 把 staging 挂载 bind 到 workload 的 target 路径。
// staging 掉挂或 FUSE 连接死亡（statfs ENOTCONN）时先自愈：重建 mount pod 重挂后再 bind。
func (n *NodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	stagingPath := req.GetStagingTargetPath()
	targetPath := req.GetTargetPath()
	if volumeID == "" || stagingPath == "" || targetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id, staging and target paths are required")
	}
	lock := n.lockFor(volumeID)
	lock.Lock()
	defer lock.Unlock()

	targetState, err := n.mountState(targetPath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "probe target %s: %v", targetPath, err)
	}
	switch targetState {
	case mountHealthy:
		return &csi.NodePublishVolumeResponse{}, nil // 幂等
	case mountDead:
		// 死 bind（mount pod 曾死亡）：先卸载再重挂。
		if err := n.unmount(targetPath); err != nil {
			return nil, status.Errorf(codes.Internal, "unmount dead target %s: %v", targetPath, err)
		}
	}
	if err := n.stagingHealthy(stagingPath); err != nil {
		klog.Warningf("staging %s unhealthy (%v), restaging volume %s", stagingPath, err, volumeID)
		if err := n.restage(ctx, req); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(targetPath, 0o750); err != nil {
		return nil, status.Errorf(codes.Internal, "create target dir: %v", err)
	}
	options := []string{"bind"}
	if req.GetReadonly() {
		options = append(options, "ro")
	}
	if err := n.bindMount(stagingPath, targetPath, options); err != nil {
		return nil, status.Errorf(codes.Internal, "bind mount %s -> %s: %v", stagingPath, targetPath, err)
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume 卸载 target 路径（普通卸载失败时 lazy detach 兜底，幂等）。
func (n *NodeServer) NodeUnpublishVolume(_ context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	targetPath := req.GetTargetPath()
	if req.GetVolumeId() == "" || targetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id and target path are required")
	}
	lock := n.lockFor(req.GetVolumeId())
	lock.Lock()
	defer lock.Unlock()
	state, err := n.mountState(targetPath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "probe target %s: %v", targetPath, err)
	}
	if state == mountAbsent {
		return &csi.NodeUnpublishVolumeResponse{}, nil
	}
	if state == mountDead {
		// 死挂载普通卸载必然失败，直接 lazy detach。
		if err := n.unmount(targetPath); err != nil {
			return nil, status.Errorf(codes.Internal, "lazy unmount dead target %s: %v", targetPath, err)
		}
		return &csi.NodeUnpublishVolumeResponse{}, nil
	}
	if err := n.unmountWithTimeout(targetPath); err != nil {
		klog.Warningf("unmount %s failed (%v), lazy detach", targetPath, err)
		if err := n.unmount(targetPath); err != nil {
			return nil, status.Errorf(codes.Internal, "lazy unmount %s: %v", targetPath, err)
		}
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// unmountWithTimeout 限时普通卸载；超时返回错误，由调用方决定是否 lazy detach。
// 卡死的 umount 不会无限持有卷锁。
func (n *NodeServer) unmountWithTimeout(path string) error {
	done := make(chan error, 1)
	go func() { done <- n.unmountTarget(path) }()
	select {
	case err := <-done:
		return err
	case <-time.After(n.unmountTimeout):
		return fmt.Errorf("unmount %s timed out after %s", path, n.unmountTimeout)
	}
}

func (n *NodeServer) stagingHealthy(stagingPath string) error {
	state, err := n.mountState(stagingPath)
	if err != nil {
		return err
	}
	if state != mountHealthy {
		return fmt.Errorf("staging %s is not a healthy mount", stagingPath)
	}
	return nil
}

// mountState 统一挂载状态分类：
// 仅路径不存在/未挂载为 absent；ENOTCONN（mount-utils IsCorruptedMnt）为 dead；
// 其余错误原样返回（调用方不得把未知错误当作"未挂载"或"成功"）。
func (n *NodeServer) mountState(path string) (mountState, error) {
	mounted, err := n.isMountpoint(path)
	if err != nil {
		if os.IsNotExist(err) {
			return mountAbsent, nil
		}
		if isDeadMountErr(err) {
			return mountDead, nil
		}
		return mountAbsent, fmt.Errorf("probe mount %s: %w", path, err)
	}
	if !mounted {
		return mountAbsent, nil
	}
	// findmnt 显示挂载不代表健康：FUSE 连接死亡时 statfs 返回 ENOTCONN。
	if _, err := n.statfs(path); err != nil {
		if isDeadMountErr(err) {
			return mountDead, nil
		}
		return mountAbsent, fmt.Errorf("statfs %s: %w", path, err)
	}
	return mountHealthy, nil
}

// isDeadMountErr 识别死 FUSE 挂载错误（ENOTCONN 及其包装形式）。
func isDeadMountErr(err error) bool {
	return mountutils.IsCorruptedMnt(err) || errors.Is(err, unix.ENOTCONN)
}

// NodeGetVolumeStats 通过 statfs 汇报容量。
// 注意：mountpoint/geesefs 汇报的是合成值，不代表真实配额；此处如实透传。
func (n *NodeServer) NodeGetVolumeStats(_ context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	if req.GetVolumeId() == "" || req.GetVolumePath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id and volume path are required")
	}
	// 只在健康挂载上报数：未挂载/死挂载路径会报出宿主文件系统的假数据。
	state, err := n.mountState(req.GetVolumePath())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "probe volume path: %v", err)
	}
	if state != mountHealthy {
		return nil, status.Errorf(codes.NotFound, "volume %s is not mounted at %s", req.GetVolumeId(), req.GetVolumePath())
	}
	st, err := n.statfs(req.GetVolumePath())
	if err != nil {
		return nil, status.Errorf(codes.Internal, "statfs %s: %v", req.GetVolumePath(), err)
	}
	total := int64(st.Blocks) * st.Bsize
	free := int64(st.Bfree) * st.Bsize
	available := int64(st.Bavail) * st.Bsize
	return &csi.NodeGetVolumeStatsResponse{
		Usage: []*csi.VolumeUsage{{
			Unit:      csi.VolumeUsage_BYTES,
			Total:     total,
			Used:      total - free,
			Available: available,
		}},
	}, nil
}

func (n *NodeServer) restage(ctx context.Context, req *csi.NodePublishVolumeRequest) error {
	volumeID := req.GetVolumeId()
	stagingPath := req.GetStagingTargetPath()
	if err := n.mountPods.Delete(ctx, volumeID); err != nil {
		return status.Errorf(codes.Internal, "delete stale mount pod: %v", err)
	}
	if state, _ := n.mountState(stagingPath); state != mountAbsent {
		if err := n.unmount(stagingPath); err != nil {
			return status.Errorf(codes.Internal, "unmount dead staging %s: %v", stagingPath, err)
		}
	}
	n.staged.Delete(volumeID)
	_, err := n.stage(ctx, &csi.NodeStageVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: stagingPath,
		VolumeCapability:  req.GetVolumeCapability(),
		Secrets:           req.GetSecrets(),
	})
	return err
}

// NodeGetCapabilities 声明 node 侧能力。
func (n *NodeServer) NodeGetCapabilities(_ context.Context, _ *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	capability := func(t csi.NodeServiceCapability_RPC_Type) *csi.NodeServiceCapability {
		return &csi.NodeServiceCapability{
			Type: &csi.NodeServiceCapability_Rpc{Rpc: &csi.NodeServiceCapability_RPC{Type: t}},
		}
	}
	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: []*csi.NodeServiceCapability{
			capability(csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME),
			capability(csi.NodeServiceCapability_RPC_GET_VOLUME_STATS),
			// kubelet 仅在声明该能力后才把 fsGroup 作为 volume_mount_group 传入。
			capability(csi.NodeServiceCapability_RPC_VOLUME_MOUNT_GROUP),
		},
	}, nil
}

// NodeGetInfo 返回节点标识；无拓扑限制。
func (n *NodeServer) NodeGetInfo(_ context.Context, _ *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: n.nodeID}, nil
}

// cleanDeadMount 清理 path 上的死 FUSE 挂载（mount pod 死亡后宿主上的残留）。
// 健康挂载不动；返回是否执行了卸载。
func (n *NodeServer) cleanDeadMount(path string) (bool, error) {
	state, err := n.mountState(path)
	if err != nil {
		return false, err
	}
	if state != mountDead {
		return false, nil
	}
	klog.Warningf("cleaning dead FUSE mount at %s", path)
	if err := n.unmount(path); err != nil {
		return false, fmt.Errorf("lazy unmount dead mount %s: %w", path, err)
	}
	return true, nil
}

// CleanupDeadMounts 清扫 pluginRoot 下所有卷的死 FUSE 挂载（driver 启动时调用）。
// 健康挂载（driver 升级后存活的存量卷）不受影响。
func (n *NodeServer) CleanupDeadMounts(pluginRoot string) error {
	entries, err := os.ReadDir(pluginRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := n.cleanDeadMount(filepath.Join(pluginRoot, entry.Name(), "globalmount")); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (n *NodeServer) lockFor(volumeID string) *sync.Mutex {
	lock, _ := n.locks.LoadOrStore(volumeID, &sync.Mutex{})
	return lock.(*sync.Mutex)
}

func (n *NodeServer) waitMounted(ctx context.Context, path string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, n.pollInterval, timeout, true, func(_ context.Context) (bool, error) {
		mounted, err := n.isMountpoint(path)
		if err != nil {
			return false, nil // 目录刚创建时可能尚未就绪，继续等待
		}
		return mounted, nil
	})
}

func (n *NodeServer) waitUnmounted(ctx context.Context, path string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, n.pollInterval, timeout, true, func(_ context.Context) (bool, error) {
		state, err := n.mountState(path)
		if err != nil {
			return false, nil // 探测异常时继续等，超时后由调用方 lazy unmount 兜底
		}
		return state == mountAbsent, nil
	})
}
