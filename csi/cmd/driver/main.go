// csi-driver 是 drycc storage 的 S3 CSI 组件入口，包含两个子命令：
//
//	driver  （默认）在节点上以 DaemonSet 运行，提供 CSI Identity/Node gRPC 服务；
//	mounter          在 mount pod 内运行，把通用挂载参数翻译成后端参数并 exec FUSE 后端。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/drycc/storage/csi/driver"
	"github.com/drycc/storage/csi/k8s"
	"github.com/drycc/storage/csi/mounter"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

const serviceAccountNamespacePath = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "mounter" {
		// mounter 成功时 exec 为后端进程，不会返回；返回即失败。
		if err := runMounter(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "mounter:", err)
			os.Exit(1)
		}
		return
	}
	if len(args) > 0 && args[0] == "driver" {
		args = args[1:]
	}
	if err := runDriver(args); err != nil {
		klog.Fatal(err)
	}
}

func runMounter(args []string) error {
	opts, err := mounter.Parse(args)
	if err != nil {
		return err
	}
	return mounter.Run(opts, os.Environ(), nil)
}

func runDriver(args []string) error {
	fs := flag.NewFlagSet("driver", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	// klog 的 --v 等 flag 直接注册到本 fs，默认级别 2。
	klog.InitFlags(fs)

	var (
		driverName         = fs.String("driver-name", driver.DefaultDriverName, "CSI driver name")
		endpoint           = fs.String("endpoint", "unix:///csi/csi.sock", "CSI gRPC endpoint")
		nodeID             = fs.String("nodeid", os.Getenv("NODE_NAME"), "node id (defaults to NODE_NAME)")
		mountPodImage      = fs.String("mount-pod-image", "", "image used for mount pods")
		mountPodResources  = fs.String("mount-pod-resources", "", "mount pod resource requirements as JSON, e.g. {\"requests\":{\"memory\":\"64Mi\"}}")
		mountPodPullPolicy = fs.String("mount-pod-pull-policy", string(corev1.PullIfNotPresent), "image pull policy for mount pods (Always|IfNotPresent|Never)")
		kubeletPluginsDir  = fs.String("kubelet-plugins-dir", "/var/lib/kubelet/plugins", "kubelet plugins directory")
		kubeletPodsDir     = fs.String("kubelet-pods-dir", "/var/lib/kubelet/pods", "kubelet pods directory")
		namespace          = fs.String("namespace", "", "namespace for mount pods (defaults to the pod's service account namespace)")
	)
	if err := fs.Set("v", "2"); err != nil {
		return err
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	var mountPodRes corev1.ResourceRequirements
	if *mountPodResources != "" {
		if err := json.Unmarshal([]byte(*mountPodResources), &mountPodRes); err != nil {
			return fmt.Errorf("parse --mount-pod-resources: %w", err)
		}
	}
	ns := *namespace
	if ns == "" {
		data, err := os.ReadFile(serviceAccountNamespacePath)
		if err != nil {
			return fmt.Errorf("read service account namespace: %w", err)
		}
		ns = strings.TrimSpace(string(data))
	}
	clientset, err := k8s.NewClientset()
	if err != nil {
		return err
	}
	d, err := driver.NewDriver(&driver.Config{
		DriverName:           *driverName,
		Endpoint:             *endpoint,
		NodeID:               *nodeID,
		KubeletPluginsDir:    *kubeletPluginsDir,
		KubeletPodsDir:       *kubeletPodsDir,
		MountPodImage:        *mountPodImage,
		Namespace:            ns,
		ResourceRequirements: mountPodRes,
		MountPods:            k8s.NewMountPodManager(clientset, *mountPodImage, ns, *nodeID, mountPodRes, corev1.PullPolicy(*mountPodPullPolicy)),
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	defer klog.Flush()
	// 启动时回收孤儿 mount pod（节点重启后卷目录已被 kubelet 清理的情况）。失败不阻塞服务。
	mgr := d.MountPodManager()
	pluginRoot := filepath.Join(*kubeletPluginsDir, "kubernetes.io/csi", *driverName)
	if err := mgr.CleanupOrphans(ctx, pluginRoot); err != nil {
		klog.Warningf("cleanup orphan mount pods: %v", err)
	}
	if err := d.CleanupDeadMounts(pluginRoot); err != nil {
		klog.Warningf("cleanup dead mounts: %v", err)
	}
	return d.Run(ctx)
}
