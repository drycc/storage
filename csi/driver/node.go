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

// mountState describes the mount state of a path. The classification is
// centralized here to avoid misjudging ENOTCONN everywhere.
type mountState int

const (
	mountAbsent  mountState = iota // not mounted (including nonexistent path)
	mountHealthy                   // mounted and the FUSE connection is healthy
	mountDead                      // mounted but the connection is dead (needs lazy detach)
)

// MountPods is the narrow interface of the mount pod manager (implemented by
// *k8s.MountPodManager) that allows injecting fakes.
type MountPods interface {
	Ensure(ctx context.Context, volumeID string, command []string, env []corev1.EnvVar, stagingParent string) error
	Delete(ctx context.Context, volumeID string) error
}

// NodeServer implements the CSI Node service.
// stage is performed by a mount pod doing the FUSE mount on the host staging
// path; the driver only orchestrates and does the bind mount.
type NodeServer struct {
	csi.UnimplementedNodeServer
	nodeID    string
	mountPods MountPods

	// The following are test injection points.
	isMountpoint   func(path string) (bool, error)
	statfs         func(path string) (*unix.Statfs_t, error)
	bindMount      func(source, target string, options []string) error
	unmountTarget  func(path string) error // normal unmount
	unmount        func(path string) error // lazy detach (last resort)
	stageTimeout   time.Duration
	unstageTimeout time.Duration
	unmountTimeout time.Duration
	pollInterval   time.Duration

	locks  sync.Map // volumeID → *sync.Mutex, serializes stage/unstage of the same volume
	staged sync.Map // volumeID → stagingPath, volumes that were staged successfully (idempotent)
}

// NewNodeServer creates the Node service.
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

// NodeStageVolume creates the mount pod and waits for the staging path to
// become a mountpoint.
func (n *NodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	if req.GetVolumeId() == "" || req.GetStagingTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id and staging target path are required")
	}
	lock := n.lockFor(req.GetVolumeId())
	lock.Lock()
	defer lock.Unlock()
	return n.stage(ctx, req)
}

// stage is the implementation shared by NodeStageVolume and the publish
// self-healing path; the caller must already hold the lock for this volume.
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

	// Idempotent: when this driver has already staged the volume and the mount
	// is healthy (FUSE connection alive), return directly without touching the
	// mount pod again.
	if _, staged := n.staged.Load(volumeID); staged {
		if n.stagingHealthy(stagingPath) == nil {
			return &csi.NodeStageVolumeResponse{}, nil
		}
	}
	// Clean up any dead FUSE mount left behind by a previous mount pod death;
	// otherwise kubelet's MountDevice mkdir fails outright.
	if cleaned, err := n.cleanDeadMount(stagingPath); err != nil {
		return nil, status.Errorf(codes.Internal, "clean dead staging mount: %v", err)
	} else if cleaned {
		// A dead mount means the previous mount pod's backend process is dead;
		// delete the old pod so Ensure can recreate it.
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
		// Timeout: reclaim the mount pod so a leftover Failed pod does not
		// block kubelet retries.
		// Use WithoutCancel: the RPC ctx may already be cancelled by kubelet
		// at this point, but the cleanup must still take effect.
		if delErr := n.mountPods.Delete(context.WithoutCancel(ctx), volumeID); delErr != nil {
			klog.Warningf("cleanup mount pod for volume %s after stage timeout: %v", volumeID, delErr)
		}
		return nil, status.Errorf(codes.DeadlineExceeded, "mount at %s not ready: %v", stagingPath, err)
	}
	n.staged.Store(volumeID, stagingPath)
	klog.Infof("staged volume %s (bucket %s) at %s", volumeID, bucket, stagingPath)
	return &csi.NodeStageVolumeResponse{}, nil
}

// NodeUnstageVolume deletes the mount pod (destroying its mount namespace
// unmounts it) and cleans up leftovers.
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
	if state, _ := n.mountState(stagingPath); state == mountDead {
		// A dead mount never heals itself; lazy detach directly, no need to
		// wait for a timeout.
		if err := n.unmount(stagingPath); err != nil {
			return nil, status.Errorf(codes.Internal, "lazy unmount dead staging %s: %v", stagingPath, err)
		}
	} else if err := n.waitUnmounted(ctx, stagingPath, n.unstageTimeout); err != nil {
		klog.Warningf("staging %s still mounted after mount pod deletion, lazy unmount", stagingPath)
		if err := n.unmount(stagingPath); err != nil {
			return nil, status.Errorf(codes.Internal, "lazy unmount %s: %v", stagingPath, err)
		}
	}
	n.staged.Delete(volumeID)
	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodePublishVolume bind mounts the staging mount to the workload's target path.
// If staging went away or the FUSE connection died (statfs ENOTCONN), it first
// self-heals: rebuilds the mount pod, remounts, then binds.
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
		return &csi.NodePublishVolumeResponse{}, nil // idempotent
	case mountDead:
		// Dead bind (the mount pod died at some point): unmount first, then
		// remount.
		if err := n.unmount(targetPath); err != nil {
			return nil, status.Errorf(codes.Internal, "unmount dead target %s: %v", targetPath, err)
		}
	}
	if err := n.stagingHealthy(stagingPath); err != nil {
		klog.Warningf("staging %s unhealthy (%v), restaging volume %s", stagingPath, err, volumeID)
		// Go straight to stage: it first validates credentials (MountCommand)
		// internally, then cleans up dead mounts and rebuilds the mount pod.
		// Note secrets come from nodePublishSecretRef — the PV must configure
		// both nodeStageSecretRef and nodePublishSecretRef.
		if _, err := n.stage(ctx, &csi.NodeStageVolumeRequest{
			VolumeId:          volumeID,
			StagingTargetPath: stagingPath,
			VolumeCapability:  req.GetVolumeCapability(),
			Secrets:           req.GetSecrets(),
		}); err != nil {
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

// NodeUnpublishVolume unmounts the target path (falling back to lazy detach
// when a normal unmount fails; idempotent).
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
		// A normal unmount of a dead mount always fails; lazy detach directly.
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

// unmountWithTimeout performs a normal unmount with a time limit; on timeout
// it returns an error and the caller decides whether to lazy detach.
// A stuck umount cannot hold the volume lock forever.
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

// mountState classifies mount states uniformly:
// only a nonexistent path / not mounted counts as absent; ENOTCONN
// (mount-utils IsCorruptedMnt) counts as dead;
// any other error is returned as-is (callers must not treat unknown errors
// as "not mounted" or as "success").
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
	// findmnt reporting a mount does not mean it is healthy: when the FUSE
	// connection is dead, statfs returns ENOTCONN.
	if _, err := n.statfs(path); err != nil {
		if isDeadMountErr(err) {
			return mountDead, nil
		}
		return mountAbsent, fmt.Errorf("statfs %s: %w", path, err)
	}
	return mountHealthy, nil
}

// isDeadMountErr recognizes dead FUSE mount errors (ENOTCONN and its wrapped forms).
func isDeadMountErr(err error) bool {
	return mountutils.IsCorruptedMnt(err) || errors.Is(err, unix.ENOTCONN)
}

// NodeGetVolumeStats reports capacity via statfs.
// Note: mountpoint/geesefs report synthetic values that do not reflect the
// real quota; they are passed through as-is here.
func (n *NodeServer) NodeGetVolumeStats(_ context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	if req.GetVolumeId() == "" || req.GetVolumePath() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume id and volume path are required")
	}
	// Only report stats on a healthy mount: an unmounted / dead mount path
	// would report bogus data from the host filesystem.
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

// NodeGetCapabilities declares node-side capabilities.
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
			// kubelet only passes fsGroup as volume_mount_group once this
			// capability is declared.
			capability(csi.NodeServiceCapability_RPC_VOLUME_MOUNT_GROUP),
		},
	}, nil
}

// NodeGetInfo returns the node identity; no topology constraints.
func (n *NodeServer) NodeGetInfo(_ context.Context, _ *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{NodeId: n.nodeID}, nil
}

// cleanDeadMount cleans up a dead FUSE mount at path (leftovers on the host
// after a mount pod dies).
// Healthy mounts are left alone; returns whether an unmount was performed.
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

// CleanupDeadMounts sweeps dead FUSE mounts of all volumes under pluginRoot
// (called at driver startup).
// Healthy mounts (existing volumes that survived a driver upgrade) are unaffected.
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
			return false, nil // the directory may not be ready right after creation; keep waiting
		}
		return mounted, nil
	})
}

func (n *NodeServer) waitUnmounted(ctx context.Context, path string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, n.pollInterval, timeout, true, func(_ context.Context) (bool, error) {
		state, err := n.mountState(path)
		if err != nil {
			return false, nil // keep waiting on probe errors; the caller falls back to lazy unmount after timeout
		}
		return state == mountAbsent, nil
	})
}
