package driver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
)

type fakeMountPods struct {
	mu            sync.Mutex
	ensureCalls   int
	deleteCalls   int
	command       []string
	env           []corev1.EnvVar
	stagingParent string
	onDelete      func()
	onEnsure      func(stagingParent string)
	deleteCtxErr  error
}

func (f *fakeMountPods) Ensure(_ context.Context, _ string, command []string, env []corev1.EnvVar, stagingParent string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureCalls++
	f.command, f.env, f.stagingParent = command, env, stagingParent
	if f.onEnsure != nil {
		f.onEnsure(stagingParent)
	}
	return nil
}

func (f *fakeMountPods) Delete(ctx context.Context, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
	f.deleteCtxErr = ctx.Err()
	if f.onDelete != nil {
		f.onDelete()
	}
	return nil
}

func newTestNodeServer(pods MountPods) *NodeServer {
	return &NodeServer{
		nodeID:         "node-1",
		mountPods:      pods,
		isMountpoint:   func(string) (bool, error) { return true, nil },
		statfs:         func(string) (*unix.Statfs_t, error) { return &unix.Statfs_t{}, nil },
		unmount:        func(string) error { return nil },
		stageTimeout:   500 * time.Millisecond,
		unstageTimeout: 500 * time.Millisecond,
		unmountTimeout: 5 * time.Second,
		pollInterval:   10 * time.Millisecond,
	}
}

func stageRequest(volumeID string, secrets map[string]string, stagingPath string) *csi.NodeStageVolumeRequest {
	return &csi.NodeStageVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: stagingPath,
		VolumeCapability: &csi.VolumeCapability{
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{
				MountFlags:       []string{"backend geesefs", "endpoint http://e"},
				VolumeMountGroup: "1001",
			}},
		},
		Secrets: secrets,
	}
}

func TestNodeStageVolume(t *testing.T) {
	pods := &fakeMountPods{}
	n := newTestNodeServer(pods)
	req := stageRequest("my-bucket", map[string]string{"accessKeyID": "AK-SECRET", "secretAccessKey": "SK-SECRET"}, filepath.Join(t.TempDir(), "my-bucket", "globalmount"))
	if _, err := n.NodeStageVolume(context.Background(), req); err != nil {
		t.Fatalf("NodeStageVolume: %v", err)
	}
	if pods.ensureCalls != 1 {
		t.Fatalf("ensureCalls = %d, want 1", pods.ensureCalls)
	}
	joined := strings.Join(pods.command, " ")
	for _, want := range []string{"--bucket my-bucket", "--target " + req.StagingTargetPath, "--backend geesefs", "--gid 1001"} {
		if !strings.Contains(joined, want) {
			t.Errorf("command missing %q: %v", want, pods.command)
		}
	}
	if strings.Contains(joined, "AK-SECRET") || strings.Contains(joined, "SK-SECRET") {
		t.Errorf("command leaks credentials: %v", pods.command)
	}
	if len(pods.env) != 2 || pods.env[0].Value != "AK-SECRET" {
		t.Errorf("env = %v", pods.env)
	}
	if pods.stagingParent != filepath.Dir(req.StagingTargetPath) {
		t.Errorf("stagingParent = %q, want %q", pods.stagingParent, filepath.Dir(req.StagingTargetPath))
	}
}

func TestNodeStageVolumeMissingSecrets(t *testing.T) {
	n := newTestNodeServer(&fakeMountPods{})
	_, err := n.NodeStageVolume(context.Background(), stageRequest("b", nil, filepath.Join(t.TempDir(), "globalmount")))
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("code = %v, want InvalidArgument (err=%v)", status.Code(err), err)
	}
}

func TestNodeStageVolumeMountTimeout(t *testing.T) {
	pods := &fakeMountPods{}
	n := newTestNodeServer(pods)
	n.isMountpoint = func(string) (bool, error) { return false, nil }
	n.stageTimeout = 100 * time.Millisecond
	_, err := n.NodeStageVolume(context.Background(), stageRequest("b", map[string]string{"accessKeyID": "AK", "secretAccessKey": "SK"}, filepath.Join(t.TempDir(), "b", "globalmount")))
	if status.Code(err) != codes.DeadlineExceeded {
		t.Errorf("code = %v, want DeadlineExceeded (err=%v)", status.Code(err), err)
	}
	if pods.deleteCalls != 1 {
		t.Errorf("超时后应删除 mount pod，deleteCalls = %d", pods.deleteCalls)
	}
}

func TestNodeStageVolumeConcurrentSameVolume(t *testing.T) {
	pods := &fakeMountPods{}
	n := newTestNodeServer(pods)
	req := stageRequest("b", map[string]string{"accessKeyID": "AK", "secretAccessKey": "SK"}, filepath.Join(t.TempDir(), "b", "globalmount"))
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = n.NodeStageVolume(context.Background(), req)
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("concurrent stage: %v", err)
		}
	}
	if pods.ensureCalls != 1 {
		t.Errorf("并发 stage 同卷 Ensure 应只执行一次，实际 %d", pods.ensureCalls)
	}
}

func TestNodeUnstageVolume(t *testing.T) {
	mounted := true
	pods := &fakeMountPods{}
	pods.onDelete = func() { mounted = false }
	n := newTestNodeServer(pods)
	n.isMountpoint = func(string) (bool, error) { return mounted, nil }
	req := stageRequest("b", map[string]string{"accessKeyID": "AK", "secretAccessKey": "SK"}, filepath.Join(t.TempDir(), "b", "globalmount"))
	if _, err := n.NodeStageVolume(context.Background(), req); err != nil {
		t.Fatalf("stage: %v", err)
	}
	unmounted := false
	n.unmount = func(string) error { unmounted = true; return nil }
	if _, err := n.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId: "b", StagingTargetPath: req.StagingTargetPath,
	}); err != nil {
		t.Fatalf("NodeUnstageVolume: %v", err)
	}
	if pods.deleteCalls != 1 {
		t.Errorf("deleteCalls = %d, want 1", pods.deleteCalls)
	}
	if unmounted {
		t.Error("干净卸载不应触发强制 lazy unmount")
	}
}

func TestNodeUnstageVolumeResidualMount(t *testing.T) {
	pods := &fakeMountPods{}
	n := newTestNodeServer(pods)
	n.isMountpoint = func(string) (bool, error) { return true, nil } // 卸载后仍残留
	n.unstageTimeout = 100 * time.Millisecond
	unmounted := false
	n.unmount = func(string) error { unmounted = true; return nil }
	if _, err := n.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
		VolumeId: "b", StagingTargetPath: filepath.Join(t.TempDir(), "globalmount"),
	}); err != nil {
		t.Fatalf("NodeUnstageVolume: %v", err)
	}
	if !unmounted {
		t.Error("残留挂载应触发 lazy unmount")
	}
}

func TestNodeGetCapabilities(t *testing.T) {
	n := newTestNodeServer(&fakeMountPods{})
	resp, err := n.NodeGetCapabilities(context.Background(), &csi.NodeGetCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("NodeGetCapabilities: %v", err)
	}
	got := map[csi.NodeServiceCapability_RPC_Type]bool{}
	for _, c := range resp.Capabilities {
		got[c.GetRpc().Type] = true
	}
	if !got[csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME] {
		t.Error("缺少 STAGE_UNSTAGE_VOLUME")
	}
	if !got[csi.NodeServiceCapability_RPC_GET_VOLUME_STATS] {
		t.Error("缺少 GET_VOLUME_STATS")
	}
	if !got[csi.NodeServiceCapability_RPC_VOLUME_MOUNT_GROUP] {
		t.Error("缺少 VOLUME_MOUNT_GROUP（kubelet 仅在该能力声明后才传 fsGroup）")
	}
}

func TestNodeGetInfo(t *testing.T) {
	n := newTestNodeServer(&fakeMountPods{})
	resp, err := n.NodeGetInfo(context.Background(), &csi.NodeGetInfoRequest{})
	if err != nil {
		t.Fatalf("NodeGetInfo: %v", err)
	}
	if resp.NodeId != "node-1" {
		t.Errorf("nodeId = %q, want node-1", resp.NodeId)
	}
	if resp.MaxVolumesPerNode != 0 {
		t.Errorf("maxVolumesPerNode = %d, want 0（不限制）", resp.MaxVolumesPerNode)
	}
}

func publishRequest(volumeID, stagingPath, targetPath string, readonly bool) *csi.NodePublishVolumeRequest {
	return &csi.NodePublishVolumeRequest{
		VolumeId:          volumeID,
		StagingTargetPath: stagingPath,
		TargetPath:        targetPath,
		VolumeCapability: &csi.VolumeCapability{
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{
				MountFlags: []string{"backend mountpoint"},
			}},
		},
		Readonly: readonly,
		Secrets:  map[string]string{"accessKeyID": "AK", "secretAccessKey": "SK"},
	}
}

// publishFixture 构造一个挂载状态可编程的 NodeServer。
type publishFixture struct {
	mounted    map[string]bool
	bindSrc    string
	bindDst    string
	bindOpts   []string
	bindCalls  int
	lazyCalls  int
	normalErr  error
	statfsErr  error
	normalCall int
}

func newPublishFixture(stagingPath string) (*NodeServer, *fakeMountPods, *publishFixture) {
	pods := &fakeMountPods{}
	f := &publishFixture{mounted: map[string]bool{stagingPath: true}}
	n := newTestNodeServer(pods)
	n.isMountpoint = func(p string) (bool, error) { return f.mounted[p], nil }
	n.statfs = func(string) (*unix.Statfs_t, error) { return nil, f.statfsErr }
	n.bindMount = func(src, dst string, opts []string) error {
		f.bindCalls++
		f.bindSrc, f.bindDst, f.bindOpts = src, dst, opts
		f.mounted[dst] = true
		return nil
	}
	n.unmountTarget = func(p string) error {
		f.normalCall++
		if f.normalErr != nil {
			return f.normalErr
		}
		f.mounted[p] = false
		return nil
	}
	n.unmount = func(p string) error { f.lazyCalls++; f.mounted[p] = false; return nil }
	return n, pods, f
}

func TestNodePublishVolumeBind(t *testing.T) {
	base := t.TempDir()
	staging := base + "/staging"
	target := base + "/target"
	n, pods, f := newPublishFixture(staging)
	req := publishRequest("b", staging, target, false)
	if _, err := n.NodePublishVolume(context.Background(), req); err != nil {
		t.Fatalf("NodePublishVolume: %v", err)
	}
	if f.bindSrc != staging || f.bindDst != target {
		t.Errorf("bind %s -> %s, want %s -> %s", f.bindSrc, f.bindDst, staging, target)
	}
	if len(f.bindOpts) != 1 || f.bindOpts[0] != "bind" {
		t.Errorf("bindOpts = %v, want [bind]", f.bindOpts)
	}
	if pods.ensureCalls != 0 || pods.deleteCalls != 0 {
		t.Errorf("健康 staging 不应触发重挂: ensure=%d delete=%d", pods.ensureCalls, pods.deleteCalls)
	}
}

func TestNodePublishVolumeReadonly(t *testing.T) {
	base := t.TempDir()
	n, _, f := newPublishFixture(base + "/staging")
	if _, err := n.NodePublishVolume(context.Background(), publishRequest("b", base+"/staging", base+"/target", true)); err != nil {
		t.Fatalf("NodePublishVolume: %v", err)
	}
	found := false
	for _, o := range f.bindOpts {
		if o == "ro" {
			found = true
		}
	}
	if !found {
		t.Errorf("readonly 应加 ro 选项: %v", f.bindOpts)
	}
}

func TestNodePublishVolumeDeadStagingSelfHeal(t *testing.T) {
	base := t.TempDir()
	staging := base + "/staging"
	n, pods, f := newPublishFixture(staging)
	f.statfsErr = unix.ENOTCONN // FUSE 连接已死：findmnt 仍显示挂载但 IO 报错
	// 新 mount pod 起来后 staging 恢复挂载。
	pods.onEnsure = func(string) { f.mounted[staging] = true }
	if _, err := n.NodePublishVolume(context.Background(), publishRequest("b", staging, base+"/target", false)); err != nil {
		t.Fatalf("NodePublishVolume: %v", err)
	}
	if pods.deleteCalls != 1 {
		t.Errorf("死挂载应删除旧 mount pod，deleteCalls = %d", pods.deleteCalls)
	}
	if pods.ensureCalls != 1 {
		t.Errorf("应重走 stage 流程，ensureCalls = %d", pods.ensureCalls)
	}
	if f.bindCalls != 1 {
		t.Errorf("自愈后应完成 bind，bindCalls = %d", f.bindCalls)
	}
}

func TestNodePublishVolumeIdempotent(t *testing.T) {
	base := t.TempDir()
	staging := base + "/staging"
	target := base + "/target"
	n, _, f := newPublishFixture(staging)
	f.mounted[target] = true // target 已挂载
	if _, err := n.NodePublishVolume(context.Background(), publishRequest("b", staging, target, false)); err != nil {
		t.Fatalf("NodePublishVolume: %v", err)
	}
	if f.bindCalls != 0 {
		t.Errorf("已挂载的 target 应幂等返回，bindCalls = %d", f.bindCalls)
	}
}

func TestNodeUnpublishVolume(t *testing.T) {
	base := t.TempDir()
	staging := base + "/staging"
	target := base + "/target"
	n, _, f := newPublishFixture(staging)
	f.mounted[target] = true
	if _, err := n.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
		VolumeId: "b", TargetPath: target,
	}); err != nil {
		t.Fatalf("NodeUnpublishVolume: %v", err)
	}
	if f.normalCall != 1 {
		t.Errorf("normalCall = %d, want 1", f.normalCall)
	}
	if f.lazyCalls != 0 {
		t.Errorf("正常卸载不应 lazy，lazyCalls = %d", f.lazyCalls)
	}
}

func TestNodeUnpublishVolumeIdempotent(t *testing.T) {
	base := t.TempDir()
	n, _, f := newPublishFixture(base + "/staging")
	if _, err := n.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
		VolumeId: "b", TargetPath: base + "/not-mounted",
	}); err != nil {
		t.Fatalf("未挂载的 target 应幂等成功: %v", err)
	}
	if f.normalCall != 0 {
		t.Errorf("normalCall = %d, want 0", f.normalCall)
	}
}

func TestNodeUnpublishVolumeForceFallback(t *testing.T) {
	base := t.TempDir()
	staging := base + "/staging"
	target := base + "/target"
	n, _, f := newPublishFixture(staging)
	f.mounted[target] = true
	f.normalErr = unix.EBUSY
	if _, err := n.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
		VolumeId: "b", TargetPath: target,
	}); err != nil {
		t.Fatalf("NodeUnpublishVolume: %v", err)
	}
	if f.lazyCalls != 1 {
		t.Errorf("普通卸载失败应 lazy detach，lazyCalls = %d", f.lazyCalls)
	}
}

func TestNodeGetVolumeStats(t *testing.T) {
	n := newTestNodeServer(&fakeMountPods{})
	n.statfs = func(string) (*unix.Statfs_t, error) {
		return &unix.Statfs_t{Blocks: 100, Bsize: 4096, Bfree: 50, Bavail: 40}, nil
	}
	resp, err := n.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
		VolumeId: "b", VolumePath: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NodeGetVolumeStats: %v", err)
	}
	if len(resp.Usage) != 1 || resp.Usage[0].Unit != csi.VolumeUsage_BYTES {
		t.Fatalf("usage = %v, want single BYTES entry", resp.Usage)
	}
	u := resp.Usage[0]
	if u.Total != 409600 || u.Used != 204800 || u.Available != 163840 {
		t.Errorf("usage = %+v, want total=409600 used=204800 available=163840", u)
	}
}

func TestNodeGetVolumeStatsNotMounted(t *testing.T) {
	n := newTestNodeServer(&fakeMountPods{})
	n.isMountpoint = func(string) (bool, error) { return false, nil }
	_, err := n.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{
		VolumeId: "b", VolumePath: t.TempDir(),
	})
	if err == nil {
		t.Fatal("未挂载路径不应返回宿主文件系统的统计数据")
	}
}

func TestNodeGetVolumeStatsInvalidPath(t *testing.T) {
	n := NewNodeServer(&Config{NodeID: "node-1"})
	if _, err := n.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{VolumeId: "b"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("缺 volumePath 应为 InvalidArgument，实际 %v", err)
	}
}

func TestStageCleansDeadMount(t *testing.T) {
	base := t.TempDir()
	staging := filepath.Join(base, "globalmount")
	mounted := true
	statfsDead := true
	lazyCalls := 0
	pods := &fakeMountPods{}
	n := newTestNodeServer(pods)
	n.isMountpoint = func(string) (bool, error) { return mounted, nil }
	n.statfs = func(string) (*unix.Statfs_t, error) {
		if statfsDead {
			return nil, unix.ENOTCONN
		}
		return &unix.Statfs_t{}, nil
	}
	n.unmount = func(string) error { lazyCalls++; mounted = false; return nil }
	pods.onEnsure = func(string) { mounted = true; statfsDead = false }
	_, err := n.NodeStageVolume(context.Background(), stageRequest("b",
		map[string]string{"accessKeyID": "AK", "secretAccessKey": "SK"}, staging))
	if err != nil {
		t.Fatalf("NodeStageVolume 应自愈死挂载: %v", err)
	}
	if lazyCalls != 1 {
		t.Errorf("死挂载应被 lazy unmount，lazyCalls = %d", lazyCalls)
	}
	if pods.deleteCalls != 1 {
		t.Errorf("应删除旧 mount pod 再重建，deleteCalls = %d", pods.deleteCalls)
	}
	if pods.ensureCalls != 1 {
		t.Errorf("ensureCalls = %d, want 1", pods.ensureCalls)
	}
}

func TestCleanupDeadMounts(t *testing.T) {
	root := t.TempDir()
	for _, v := range []string{"vol-dead", "vol-healthy"} {
		if err := os.MkdirAll(filepath.Join(root, v, "globalmount"), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	n := newTestNodeServer(&fakeMountPods{})
	n.isMountpoint = func(string) (bool, error) { return true, nil }
	n.statfs = func(path string) (*unix.Statfs_t, error) {
		if strings.Contains(path, "vol-dead") {
			return nil, unix.ENOTCONN
		}
		return &unix.Statfs_t{}, nil
	}
	var cleaned []string
	n.unmount = func(path string) error { cleaned = append(cleaned, path); return nil }
	if err := n.CleanupDeadMounts(root); err != nil {
		t.Fatalf("CleanupDeadMounts: %v", err)
	}
	if len(cleaned) != 1 || !strings.Contains(cleaned[0], "vol-dead") {
		t.Errorf("只应清理死挂载，实际 %v", cleaned)
	}
}

func TestStageFastPathRequiresHealthyMount(t *testing.T) {
	staging := filepath.Join(t.TempDir(), "globalmount")
	mounted := true
	dead := true
	lazyCalls := 0
	pods := &fakeMountPods{}
	n := newTestNodeServer(pods)
	n.staged.Store("b", staging) // 之前 stage 过
	n.isMountpoint = func(string) (bool, error) { return mounted, nil }
	n.statfs = func(string) (*unix.Statfs_t, error) {
		if dead {
			return nil, unix.ENOTCONN
		}
		return &unix.Statfs_t{}, nil
	}
	n.unmount = func(string) error { lazyCalls++; mounted = false; return nil }
	pods.onEnsure = func(string) { mounted = true; dead = false }
	_, err := n.NodeStageVolume(context.Background(), stageRequest("b",
		map[string]string{"accessKeyID": "AK", "secretAccessKey": "SK"}, staging))
	if err != nil {
		t.Fatalf("NodeStageVolume: %v", err)
	}
	if lazyCalls != 1 || pods.deleteCalls != 1 || pods.ensureCalls != 1 {
		t.Errorf("已 stage 的死挂载必须清理重建，不能提前返回成功: lazy=%d delete=%d ensure=%d",
			lazyCalls, pods.deleteCalls, pods.ensureCalls)
	}
}

func TestCleanDeadMountProbeError(t *testing.T) {
	n := newTestNodeServer(&fakeMountPods{})
	lazyCalls := 0
	n.unmount = func(string) error { lazyCalls++; return nil }
	// isMountpoint 本身返回 ENOTCONN：同样属于死挂载，必须清理
	n.isMountpoint = func(string) (bool, error) { return false, unix.ENOTCONN }
	if _, err := n.cleanDeadMount("/x"); err != nil {
		t.Fatalf("cleanDeadMount: %v", err)
	}
	if lazyCalls != 1 {
		t.Errorf("ENOTCONN 探测错误应视为死挂载并卸载，lazyCalls = %d", lazyCalls)
	}
	// 无关错误应原样失败，不得静默清理
	n.isMountpoint = func(string) (bool, error) { return false, unix.EPERM }
	if _, err := n.cleanDeadMount("/x"); err == nil {
		t.Error("无关探测错误应返回 error")
	}
}

func TestNodePublishVolumeDeadTarget(t *testing.T) {
	base := t.TempDir()
	staging := base + "/staging"
	target := base + "/target"
	n, _, f := newPublishFixture(staging)
	f.mounted[target] = true
	n.statfs = func(p string) (*unix.Statfs_t, error) {
		if p == target {
			return nil, unix.ENOTCONN // target 是死 bind
		}
		return &unix.Statfs_t{}, nil
	}
	if _, err := n.NodePublishVolume(context.Background(), publishRequest("b", staging, target, false)); err != nil {
		t.Fatalf("NodePublishVolume: %v", err)
	}
	if f.lazyCalls != 1 {
		t.Errorf("死 target 应先 lazy detach，lazyCalls = %d", f.lazyCalls)
	}
	if f.bindCalls != 1 {
		t.Errorf("清理后应重新 bind，bindCalls = %d", f.bindCalls)
	}
}

func TestNodeUnpublishVolumeDeadTarget(t *testing.T) {
	base := t.TempDir()
	staging := base + "/staging"
	target := base + "/target"
	n, _, f := newPublishFixture(staging)
	f.mounted[target] = true
	n.statfs = func(p string) (*unix.Statfs_t, error) {
		if p == target {
			return nil, unix.ENOTCONN
		}
		return &unix.Statfs_t{}, nil
	}
	if _, err := n.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
		VolumeId: "b", TargetPath: target,
	}); err != nil {
		t.Fatalf("NodeUnpublishVolume: %v", err)
	}
	if f.normalCall != 0 || f.lazyCalls != 1 {
		t.Errorf("死挂载应直接 lazy detach: normal=%d lazy=%d", f.normalCall, f.lazyCalls)
	}
}

func TestNodeUnpublishVolumeProbeError(t *testing.T) {
	base := t.TempDir()
	n, _, f := newPublishFixture(base + "/staging")
	n.isMountpoint = func(string) (bool, error) { return false, unix.EPERM }
	_, err := n.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
		VolumeId: "b", TargetPath: base + "/target",
	})
	if status.Code(err) != codes.Internal {
		t.Errorf("无关探测错误应 Internal，实际 %v", err)
	}
	if f.normalCall != 0 || f.lazyCalls != 0 {
		t.Errorf("探测失败不应触发卸载: normal=%d lazy=%d", f.normalCall, f.lazyCalls)
	}
}

func TestNodeUnpublishVolumeBoundedUnmount(t *testing.T) {
	base := t.TempDir()
	staging := base + "/staging"
	target := base + "/target"
	n, _, f := newPublishFixture(staging)
	f.mounted[target] = true
	block := make(chan struct{})
	defer close(block)
	n.unmountTarget = func(string) error {
		f.normalCall++
		<-block // 模拟 umount 卡死
		return nil
	}
	n.unmountTimeout = 50 * time.Millisecond
	if _, err := n.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{
		VolumeId: "b", TargetPath: target,
	}); err != nil {
		t.Fatalf("NodeUnpublishVolume: %v", err)
	}
	if f.normalCall != 1 || f.lazyCalls != 1 {
		t.Errorf("卡死的普通卸载应在超时后 lazy detach: normal=%d lazy=%d", f.normalCall, f.lazyCalls)
	}
}

func TestPublishRecoveryFailsFastWithoutSecrets(t *testing.T) {
	base := t.TempDir()
	staging := base + "/staging"
	n, pods, f := newPublishFixture(staging)
	f.statfsErr = unix.ENOTCONN // staging 死挂载
	req := publishRequest("b", staging, base+"/target", false)
	req.Secrets = nil // PV 未配置 nodePublishSecretRef 时，publish 拿不到凭证
	_, err := n.NodePublishVolume(context.Background(), req)
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("缺凭证应 InvalidArgument，实际 %v", err)
	}
	// 必须先失败，不能删掉 mount pod / 卸载后才发现无法重挂。
	if pods.deleteCalls != 0 || f.lazyCalls != 0 {
		t.Errorf("凭证校验必须先于任何破坏性动作: delete=%d lazy=%d", pods.deleteCalls, f.lazyCalls)
	}
}
