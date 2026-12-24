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

	// deleteTimeout is the upper bound for waiting on mount pod
	// disappearance: once the pod is gone its mount namespace is destroyed,
	// and the kernel unmount follows (propagated back to the host).
	deleteTimeout = 120 * time.Second
)

// MountPodManager manages the mount pods on this node (one per volume).
// The pod lands on this node directly via NodeName, bypassing the scheduler
// and taints.
type MountPodManager struct {
	client     kubernetes.Interface
	image      string
	namespace  string
	nodeID     string
	resources  corev1.ResourceRequirements
	pullPolicy corev1.PullPolicy
	statFn     func(string) (os.FileInfo, error) // test injection point
}

// NewMountPodManager creates the manager. image is the same image as the
// driver (the mounter subcommand entrypoint).
func NewMountPodManager(client kubernetes.Interface, image, namespace, nodeID string, res corev1.ResourceRequirements, pullPolicy corev1.PullPolicy) *MountPodManager {
	return &MountPodManager{
		client: client, image: image, namespace: namespace, nodeID: nodeID,
		resources: res, pullPolicy: pullPolicy, statFn: os.Stat,
	}
}

// Ensure guarantees the mount pod exists and is alive: idempotent while
// Running/Pending; when the process has exited (Failed/Succeeded), it deletes
// the old pod and recreates it.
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

// Delete deletes the mount pod and waits for it to disappear (idempotent).
func (m *MountPodManager) Delete(ctx context.Context, volumeID string) error {
	return m.deleteAndWait(ctx, volumeid.PodName(volumeID, m.nodeID))
}

// CleanupOrphans reclaims orphan mount pods: pods on this node whose staging
// directory no longer exists.
// Called at driver startup (after a node reboot kubelet cleaned up the volume
// directories, but mount pods may be left behind).
// hostPath entries outside stagingRoot are never touched.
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
		// Check the exact staging mount path (the parent directory may be a
		// leftover).
		if _, err := m.statFn(hostPath + "/globalmount"); err == nil {
			continue // the staging directory still exists; the mount may be alive, keep it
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
			NodeName:                     m.nodeID,
			RestartPolicy:                corev1.RestartPolicyOnFailure,
			AutomountServiceAccountToken: ptr(false),
			Containers: []corev1.Container{{
				Name:            "mounter",
				Image:           m.image,
				ImagePullPolicy: m.pullPolicy, // same as the driver: with the same tag, avoid using a stale cached image on updates
				Command:         command,
				Env:             env,
				Resources:       m.resources,
				SecurityContext: &corev1.SecurityContext{
					Privileged: ptr(true),
					RunAsUser:  ptr(int64(0)), // override the image's USER 1001: mounting requires root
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
