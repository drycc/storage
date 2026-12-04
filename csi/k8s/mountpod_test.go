package k8s

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/drycc/storage/csi/volumeid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
)

type runtimeObject = runtime.Object

func newFakeClientset(objects ...runtime.Object) kubernetes.Interface {
	return fake.NewSimpleClientset(objects...)
}

func mountPodFixture(volumeID, nodeID string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      volumeid.PodName(volumeID, nodeID),
			Namespace: "kube-system",
			Labels: map[string]string{
				"app":                     mountPodAppLabel,
				"storage.drycc.cc/volume": volumeID,
				"storage.drycc.cc/node":   nodeID,
			},
		},
		Spec: corev1.PodSpec{
			NodeName:   nodeID,
			Containers: []corev1.Container{{Name: "mounter", Command: []string{"original"}}},
			Volumes: []corev1.Volume{{
				Name: "staging",
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{Path: "/staging/" + volumeID},
				},
			}},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func newTestManager(pods ...*corev1.Pod) *MountPodManager {
	objects := make([]runtimeObject, 0, len(pods))
	for _, p := range pods {
		objects = append(objects, p)
	}
	m := NewMountPodManager(newFakeClientset(objects...), "registry.example/drycc/storage:test", "kube-system", "node-1", corev1.ResourceRequirements{}, corev1.PullAlways)
	m.statFn = func(path string) (os.FileInfo, error) { return os.Stat(path) }
	return m
}

func TestEnsureCreatesPod(t *testing.T) {
	m := newTestManager()
	env := []corev1.EnvVar{{Name: "ACCESS_KEY_ID", Value: "AK"}, {Name: "SECRET_ACCESS_KEY", Value: "SK"}}
	if err := m.Ensure(context.Background(), "bucket-a", []string{"/usr/bin/csi-driver", "mounter", "--bucket", "bucket-a"}, env, "/staging/bucket-a"); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	pod, err := m.client.CoreV1().Pods("kube-system").Get(context.Background(), volumeid.PodName("bucket-a", "node-1"), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pod: %v", err)
	}
	if pod.Labels["app"] != "drycc-storage-csi-mount" ||
		pod.Labels["storage.drycc.cc/volume"] != "bucket-a" ||
		pod.Labels["storage.drycc.cc/node"] != "node-1" {
		t.Errorf("labels = %v", pod.Labels)
	}
	if pod.Spec.RestartPolicy != corev1.RestartPolicyOnFailure {
		t.Errorf("restartPolicy = %v, want OnFailure", pod.Spec.RestartPolicy)
	}
	if pod.Spec.NodeName != "node-1" {
		t.Errorf("nodeName = %q, want node-1 (mount pod 必须落在本节点)", pod.Spec.NodeName)
	}
	c := pod.Spec.Containers[0]
	if c.Image != "registry.example/drycc/storage:test" {
		t.Errorf("image = %q", c.Image)
	}
	if c.ImagePullPolicy != corev1.PullAlways {
		t.Errorf("mount pod 必须继承 driver 的 imagePullPolicy，实际 %q", c.ImagePullPolicy)
	}
	if len(c.Command) < 2 || c.Command[0] != "/usr/bin/csi-driver" || c.Command[1] != "mounter" {
		t.Errorf("command = %v", c.Command)
	}
	sc := c.SecurityContext
	if sc == nil || sc.Privileged == nil || !*sc.Privileged {
		t.Error("mount pod 必须 privileged")
	}
	if sc.RunAsUser == nil || *sc.RunAsUser != 0 {
		t.Error("mount pod 必须以 root 运行（覆盖镜像 USER 1001）")
	}
	if len(c.VolumeMounts) != 1 || c.VolumeMounts[0].MountPropagation == nil ||
		*c.VolumeMounts[0].MountPropagation != corev1.MountPropagationBidirectional {
		t.Errorf("volumeMounts = %v, want Bidirectional propagation", c.VolumeMounts)
	}
	hp := pod.Spec.Volumes[0].HostPath
	if hp == nil || hp.Path != "/staging/bucket-a" {
		t.Errorf("hostPath = %v", pod.Spec.Volumes[0])
	}
}

func TestEnsureIdempotentWhenRunning(t *testing.T) {
	existing := mountPodFixture("bucket-a", "node-1", corev1.PodRunning)
	existing.Spec.Containers[0].Command = []string{"original"}
	m := newTestManager(existing)
	if err := m.Ensure(context.Background(), "bucket-a", []string{"new"}, nil, "/staging/bucket-a"); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	pod, _ := m.client.CoreV1().Pods("kube-system").Get(context.Background(), existing.Name, metav1.GetOptions{})
	if pod.Spec.Containers[0].Command[0] != "original" {
		t.Errorf("running pod 被改写: %v", pod.Spec.Containers[0].Command)
	}
}

func TestEnsureRecreatesFailedPod(t *testing.T) {
	existing := mountPodFixture("bucket-a", "node-1", corev1.PodFailed)
	m := newTestManager(existing)
	if err := m.Ensure(context.Background(), "bucket-a", []string{"new"}, nil, "/staging/bucket-a"); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	pod, _ := m.client.CoreV1().Pods("kube-system").Get(context.Background(), existing.Name, metav1.GetOptions{})
	if pod.Spec.Containers[0].Command[0] != "new" {
		t.Errorf("failed pod 未被重建: %v", pod.Spec.Containers[0].Command)
	}
	if pod.Status.Phase == corev1.PodFailed {
		t.Error("重建后的 pod 不应保留 Failed 状态")
	}
}

func TestDelete(t *testing.T) {
	existing := mountPodFixture("bucket-a", "node-1", corev1.PodRunning)
	m := newTestManager(existing)
	if err := m.Delete(context.Background(), "bucket-a"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	_, err := m.client.CoreV1().Pods("kube-system").Get(context.Background(), existing.Name, metav1.GetOptions{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("pod 未被删除: %v", err)
	}
}

func TestDeleteIdempotent(t *testing.T) {
	m := newTestManager()
	if err := m.Delete(context.Background(), "no-such-volume"); err != nil {
		t.Fatalf("Delete 对不存在的卷应幂等: %v", err)
	}
}

func TestCleanupOrphans(t *testing.T) {
	keep := mountPodFixture("keep", "node-1", corev1.PodRunning)
	orphan := mountPodFixture("orphan", "node-1", corev1.PodRunning)
	partial := mountPodFixture("partial", "node-1", corev1.PodRunning)
	otherNode := mountPodFixture("other", "node-2", corev1.PodRunning)
	m := newTestManager(keep, orphan, otherNode, partial)
	existingDir := t.TempDir()
	m.statFn = func(path string) (os.FileInfo, error) {
		// 只有 keep 的完整 staging 挂载路径存在；orphan 的 globalmount 已消失。
		if path == keep.Spec.Volumes[0].HostPath.Path+"/globalmount" {
			return os.Stat(existingDir)
		}
		return nil, os.ErrNotExist
	}
	if err := m.CleanupOrphans(context.Background(), "/staging"); err != nil {
		t.Fatalf("CleanupOrphans: %v", err)
	}
	if _, err := m.client.CoreV1().Pods("kube-system").Get(context.Background(), keep.Name, metav1.GetOptions{}); err != nil {
		t.Errorf("staging 存在的 pod 应保留: %v", err)
	}
	if _, err := m.client.CoreV1().Pods("kube-system").Get(context.Background(), orphan.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("孤儿 pod 应被回收: %v", err)
	}
	if _, err := m.client.CoreV1().Pods("kube-system").Get(context.Background(), otherNode.Name, metav1.GetOptions{}); err != nil {
		t.Errorf("其他节点的 pod 不应被回收: %v", err)
	}
	if _, err := m.client.CoreV1().Pods("kube-system").Get(context.Background(), partial.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("父目录在但 globalmount 消失的 pod 也算孤儿，应回收: %v", err)
	}
}

func TestEnsureLongNodeName(t *testing.T) {
	m := newTestManager()
	m.nodeID = strings.Repeat("n", 100)
	if err := m.Ensure(context.Background(), "bucket-a", []string{"cmd"}, nil, "/staging/bucket-a"); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	pod, err := m.client.CoreV1().Pods("kube-system").Get(context.Background(), volumeid.PodName("bucket-a", m.nodeID), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pod: %v", err)
	}
	if len(pod.Labels["storage.drycc.cc/node"]) > 63 {
		t.Errorf("节点标签值超过 63 字符: %q", pod.Labels["storage.drycc.cc/node"])
	}
	if pod.Spec.NodeName != m.nodeID {
		t.Errorf("spec.nodeName 必须保留完整节点名")
	}
}
