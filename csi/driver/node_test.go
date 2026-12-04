package driver

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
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
}

func (f *fakeMountPods) Ensure(_ context.Context, _ string, command []string, env []corev1.EnvVar, stagingParent string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureCalls++
	f.command, f.env, f.stagingParent = command, env, stagingParent
	return nil
}

func (f *fakeMountPods) Delete(_ context.Context, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleteCalls++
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
		unmount:        func(string) error { return nil },
		stageTimeout:   500 * time.Millisecond,
		unstageTimeout: 500 * time.Millisecond,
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
