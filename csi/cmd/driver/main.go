// csi-driver is the entrypoint of the drycc storage S3 CSI component, with
// two subcommands:
//
//	driver  (default) runs on nodes as a DaemonSet, providing the CSI
//	         Identity/Node gRPC services;
//	mounter         runs inside mount pods, translating generic mount
//	         arguments into backend arguments and exec'ing the FUSE backend.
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
		// On success the mounter execs into the backend process and never
		// returns; returning means failure.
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
	// Register klog's --v and other flags directly on this fs; default level 2.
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
	// Reclaim orphan mount pods at startup (the case where kubelet already
	// cleaned up the volume directories after a node reboot). Failures do not
	// block serving.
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
