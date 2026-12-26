// Package driver implements the Identity/Node services and assembly of the
// drycc storage S3 CSI driver.
package driver

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/drycc/storage/csi/k8s"
	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"
)

// DefaultDriverName is the default CSI driver name, matching the chart's
// CSIDriver object name.
const DefaultDriverName = "s3.csi.drycc.dev"

// Version is injected at build time via -ldflags
// (-X .../driver.Version=vX.Y.Z).
var Version = "dev"

// Config is the driver's static configuration, all injected by chart/flags.
type Config struct {
	DriverName           string
	Endpoint             string // unix:///csi/csi.sock
	NodeID               string
	KubeletPluginsDir    string
	KubeletPodsDir       string
	MountPodImage        string
	Namespace            string
	ResourceRequirements corev1.ResourceRequirements // default resources for mount pods
	// MountPods is the mount pod manager for this node; the Node service
	// depends on it (Task 5).
	MountPods *k8s.MountPodManager
}

// Driver assembles the CSI services and runs the gRPC server.
type Driver struct {
	cfg      Config
	identity *IdentityServer
	node     *NodeServer // when nil, only Identity is served
}

// NewDriver validates and fills in Config, and assembles the Identity service.
func NewDriver(cfg *Config) (*Driver, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config is required")
	}
	if cfg.DriverName == "" {
		cfg.DriverName = DefaultDriverName
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = "unix:///csi/csi.sock"
	}
	if cfg.NodeID == "" {
		return nil, fmt.Errorf("node id is required")
	}
	d := &Driver{
		cfg:      *cfg,
		identity: NewIdentityServer(cfg.DriverName, Version),
	}
	if cfg.MountPods != nil {
		d.node = NewNodeServer(cfg)
	}
	return d, nil
}

// MountPodManager returns the mount pod manager for this node (nil when not
// configured).
func (d *Driver) MountPodManager() *k8s.MountPodManager {
	return d.cfg.MountPods
}

// CleanupDeadMounts sweeps dead FUSE mounts of all volumes on this node
// (called at startup; see NodeServer.CleanupDeadMounts).
func (d *Driver) CleanupDeadMounts(pluginRoot string) error {
	if d.node == nil {
		return nil
	}
	return d.node.CleanupDeadMounts(pluginRoot)
}

// Run starts the gRPC server and blocks until ctx is cancelled.
func (d *Driver) Run(ctx context.Context) error {
	addr := strings.TrimPrefix(d.cfg.Endpoint, "unix://")
	if addr == d.cfg.Endpoint {
		return fmt.Errorf("only unix:// endpoints are supported, got %q", d.cfg.Endpoint)
	}
	if err := os.MkdirAll(filepath.Dir(addr), 0o750); err != nil {
		return fmt.Errorf("create socket dir: %w", err)
	}
	// Remove any socket file left over from an abnormal previous exit.
	if err := os.Remove(addr); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove stale socket: %w", err)
	}
	lis, err := net.Listen("unix", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	server := grpc.NewServer()
	csi.RegisterIdentityServer(server, d.identity)
	if d.node != nil {
		csi.RegisterNodeServer(server, d.node)
	}
	klog.Infof("csi driver %s listening on %s (node %s)", d.cfg.DriverName, addr, d.cfg.NodeID)
	go func() {
		<-ctx.Done()
		server.GracefulStop()
	}()
	if err := server.Serve(lis); err != nil {
		return fmt.Errorf("grpc serve: %w", err)
	}
	return nil
}
