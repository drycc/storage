package driver

import (
	"context"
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
	unmount        func(path string) error // lazy detach
	stageTimeout   time.Duration
	unstageTimeout time.Duration
	pollInterval   time.Duration

	locks  sync.Map // volumeID → *sync.Mutex，串行化同卷的 stage/unstage
	staged sync.Map // volumeID → stagingPath，已成功 stage 的卷（幂等）
}

// NewNodeServer 创建 Node service。
func NewNodeServer(cfg *Config) *NodeServer {
	m := mountutils.New("")
	return &NodeServer{
		nodeID:         cfg.NodeID,
		mountPods:      cfg.MountPods,
		isMountpoint:   m.IsMountPoint,
		unmount:        func(path string) error { return unix.Unmount(path, unix.MNT_DETACH) },
		stageTimeout:   defaultStageTimeout,
		unstageTimeout: defaultUnstageTimeout,
		pollInterval:   defaultPollInterval,
	}
}

// NodeStageVolume 创建 mount pod 并等待 staging 路径成为挂载点。
func (n *NodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	stagingPath := req.GetStagingTargetPath()
	if volumeID == "" || stagingPath == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id and staging target path are required")
	}
	mount := req.GetVolumeCapability().GetMount()
	if mount == nil {
		return nil, status.Error(codes.InvalidArgument, "only mount volumes are supported")
	}
	bucket := volumeid.BucketFromVolumeID(volumeID)
	command, env, err := mounter.MountCommand(bucket, stagingPath, mount.GetMountFlags(), mount.GetVolumeMountGroup(), req.GetSecrets())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	lock := n.lockFor(volumeID)
	lock.Lock()
	defer lock.Unlock()

	// 幂等：本 driver 已 stage 且挂载健康时直接返回，不重复触碰 mount pod。
	if _, staged := n.staged.Load(volumeID); staged {
		if mounted, err := n.isMountpoint(stagingPath); err == nil && mounted {
			return &csi.NodeStageVolumeResponse{}, nil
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
		if delErr := n.mountPods.Delete(ctx, volumeID); delErr != nil {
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
		},
	}, nil
}

// NodeGetInfo 返回节点标识；无拓扑限制。
func (n *NodeServer) NodeGetInfo(_ context.Context, _ *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: n.nodeID}, nil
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
		mounted, err := n.isMountpoint(path)
		if err != nil {
			return true, nil // 路径不存在/不可读即视为已卸载
		}
		return !mounted, nil
	})
}
