package k8s

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/drycc/storage/csi/volumeid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
)

const (
	mountPodAppLabel = "drycc-storage-csi-mount"
	volumeLabel      = "storage.drycc.cc/volume"
	nodeLabel        = "storage.drycc.cc/node"

	// deleteTimeout 是等待 mount pod 消失的上限：pod 消失即其 mount namespace 销毁，
	// 内核挂载随之解除（传播回宿主）。
	deleteTimeout = 120 * time.Second
)

// MountPodManager 管理本节点上的 mount pod（每卷一个）。
// pod 直接以 NodeName 落到本节点，绕过调度器与 taint。
type MountPodManager struct {
	client     kubernetes.Interface
	image      string
	namespace  string
	nodeID     string
	resources  corev1.ResourceRequirements
	pullPolicy corev1.PullPolicy
	statFn     func(string) (os.FileInfo, error) // 测试注入点
}

// NewMountPodManager 创建管理器。image 与 driver 同镜像（mounter 子命令入口）。
func NewMountPodManager(client kubernetes.Interface, image, namespace, nodeID string, res corev1.ResourceRequirements, pullPolicy corev1.PullPolicy) *MountPodManager {
	return &MountPodManager{
		client: client, image: image, namespace: namespace, nodeID: nodeID,
		resources: res, pullPolicy: pullPolicy, statFn: os.Stat,
	}
}

// Ensure 保证 mount pod 存在且存活：Running/Pending 时幂等，进程已退出（Failed/Succeeded）时删旧重建。
func (m *MountPodManager) Ensure(ctx context.Context, volumeID string, command []string, env []corev1.EnvVar, stagingParent string) error {
	name := volumeid.PodName(volumeID, m.nodeID)
	existing, err := m.client.CoreV1().Pods(m.namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		if existing.Status.Phase == corev1.PodRunning || existing.Status.Phase == corev1.PodPending {
			return nil
		}
		if err := m.deleteAndWait(ctx, name); err != nil {
			return err
		}
	case apierrors.IsNotFound(err):
	default:
		return fmt.Errorf("get mount pod %s: %w", name, err)
	}
	pod := m.buildPod(name, volumeID, command, env, stagingParent)
	if _, err := m.client.CoreV1().Pods(m.namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return fmt.Errorf("create mount pod %s: %w", name, err)
	}
	klog.Infof("created mount pod %s for volume %s", name, volumeID)
	return nil
}

// Delete 删除 mount pod 并等待其消失（幂等）。
func (m *MountPodManager) Delete(ctx context.Context, volumeID string) error {
	return m.deleteAndWait(ctx, volumeid.PodName(volumeID, m.nodeID))
}

// CleanupOrphans 回收孤儿 mount pod：本节点、staging 目录已不存在的 pod。
// driver 启动时调用（节点重启后 kubelet 清理了卷目录，但 mount pod 可能残留）。
// stagingRoot 之外的 hostPath 一律不动。
func (m *MountPodManager) CleanupOrphans(ctx context.Context, stagingRoot string) error {
	selector := labels.Set{"app": mountPodAppLabel, nodeLabel: volumeid.NodeLabelValue(m.nodeID)}.AsSelector().String()
	pods, err := m.client.CoreV1().Pods(m.namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return fmt.Errorf("list mount pods: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		hostPath := stagingHostPath(pod)
		if hostPath == "" || !withinRoot(hostPath, stagingRoot) {
			continue
		}
		// 检查确切的 staging 挂载路径（父目录可能残留）。
		if _, err := m.statFn(hostPath + "/globalmount"); err == nil {
			continue // staging 目录仍在，挂载可能存活，保留
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("stat staging dir %s: %w", hostPath, err)
		}
		if err := m.client.CoreV1().Pods(m.namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete orphan mount pod %s: %w", pod.Name, err)
		}
		klog.Infof("reclaimed orphan mount pod %s (staging %s gone)", pod.Name, hostPath)
	}
	return nil
}

func (m *MountPodManager) buildPod(name, volumeID string, command []string, env []corev1.EnvVar, stagingParent string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: m.namespace,
			Labels: map[string]string{
				"app":       mountPodAppLabel,
				volumeLabel: volumeID,
				nodeLabel:   volumeid.NodeLabelValue(m.nodeID),
			},
		},
		Spec: corev1.PodSpec{
			NodeName:      m.nodeID,
			RestartPolicy: corev1.RestartPolicyOnFailure,
			Containers: []corev1.Container{{
				Name:            "mounter",
				Image:           m.image,
				ImagePullPolicy: m.pullPolicy, // 与 driver 一致：同 tag 更新时不至于用旧缓存
				Command:         command,
				Env:             env,
				Resources:       m.resources,
				SecurityContext: &corev1.SecurityContext{
					Privileged: ptr(true),
					RunAsUser:  ptr(int64(0)), // 覆盖镜像的 USER 1001：挂载需要 root
				},
				VolumeMounts: []corev1.VolumeMount{{
					Name:             "staging",
					MountPath:        stagingParent,
					MountPropagation: ptr(corev1.MountPropagationBidirectional),
				}},
			}},
			Volumes: []corev1.Volume{{
				Name: "staging",
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{
						Path: stagingParent,
						Type: ptr(corev1.HostPathDirectoryOrCreate),
					},
				},
			}},
		},
	}
}

func (m *MountPodManager) deleteAndWait(ctx context.Context, name string) error {
	err := m.client.CoreV1().Pods(m.namespace).Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete mount pod %s: %w", name, err)
	}
	return wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, deleteTimeout, true,
		func(ctx context.Context) (bool, error) {
			_, err := m.client.CoreV1().Pods(m.namespace).Get(ctx, name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				return true, nil
			}
			if err != nil {
				return false, err
			}
			return false, nil
		})
}

func stagingHostPath(pod *corev1.Pod) string {
	for _, v := range pod.Spec.Volumes {
		if v.Name == "staging" && v.HostPath != nil {
			return v.HostPath.Path
		}
	}
	return ""
}

func withinRoot(path, root string) bool {
	path, root = filepath.Clean(path), filepath.Clean(root)
	return path == root || strings.HasPrefix(path, root+string(os.PathSeparator))
}

func ptr[T any](v T) *T { return &v }
