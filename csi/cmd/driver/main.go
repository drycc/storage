// csi-driver 是 drycc storage 的 S3 CSI 组件入口，包含两个子命令：
//
//	driver  （默认）在节点上以 DaemonSet 运行，提供 CSI Identity/Node gRPC 服务；
//	mounter          在 mount pod 内运行，把通用挂载参数翻译成后端参数并 exec FUSE 后端。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/drycc/storage/csi/driver"
	"k8s.io/klog/v2"
)

const serviceAccountNamespacePath = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "mounter" {
		// mounter 子命令由后续任务实现；此处显式拒绝以免静默跑错组件。
		fmt.Fprintln(os.Stderr, "mounter subcommand is not implemented yet")
		os.Exit(1)
	}
	if len(args) > 0 && args[0] == "driver" {
		args = args[1:]
	}
	if err := runDriver(args); err != nil {
		klog.Fatal(err)
	}
}

func runDriver(args []string) error {
	fs := flag.NewFlagSet("driver", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	// klog 的 --v 等 flag 直接注册到本 fs，默认级别 2。
	klog.InitFlags(fs)

	var (
		driverName        = fs.String("driver-name", driver.DefaultDriverName, "CSI driver name")
		endpoint          = fs.String("endpoint", "unix:///csi/csi.sock", "CSI gRPC endpoint")
		nodeID            = fs.String("nodeid", os.Getenv("NODE_NAME"), "node id (defaults to NODE_NAME)")
		mountPodImage     = fs.String("mount-pod-image", "", "image used for mount pods")
		kubeletPluginsDir = fs.String("kubelet-plugins-dir", "/var/lib/kubelet/plugins", "kubelet plugins directory")
		kubeletPodsDir    = fs.String("kubelet-pods-dir", "/var/lib/kubelet/pods", "kubelet pods directory")
		namespace         = fs.String("namespace", "", "namespace for mount pods (defaults to the pod's service account namespace)")
	)
	if err := fs.Set("v", "2"); err != nil {
		return err
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	ns := *namespace
	if ns == "" {
		data, err := os.ReadFile(serviceAccountNamespacePath)
		if err != nil {
			return fmt.Errorf("read service account namespace: %w", err)
		}
		ns = strings.TrimSpace(string(data))
	}
	d, err := driver.NewDriver(&driver.Config{
		DriverName:        *driverName,
		Endpoint:          *endpoint,
		NodeID:            *nodeID,
		KubeletPluginsDir: *kubeletPluginsDir,
		KubeletPodsDir:    *kubeletPodsDir,
		MountPodImage:     *mountPodImage,
		Namespace:         ns,
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	defer klog.Flush()
	return d.Run(ctx)
}
