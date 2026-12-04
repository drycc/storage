// Package driver 实现 drycc storage S3 CSI driver 的 Identity/Node service 与装配。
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

// DefaultDriverName 是默认的 CSI driver 名，与 chart 的 CSIDriver 对象名一致。
const DefaultDriverName = "s3.csi.drycc.cc"

// Version 由构建时 -ldflags 注入（-X .../driver.Version=vX.Y.Z）。
var Version = "dev"

// Config 是 driver 的静态配置，全部由 chart/flags 注入。
type Config struct {
	DriverName           string
	Endpoint             string // unix:///csi/csi.sock
	NodeID               string
	KubeletPluginsDir    string
	KubeletPodsDir       string
	MountPodImage        string
	Namespace            string
	ResourceRequirements corev1.ResourceRequirements // mount pod 的默认资源
	// MountPods 是本节点的 mount pod 管理器，Node service 依赖（Task 5）。
	MountPods *k8s.MountPodManager
}

// Driver 装配 CSI 各 service 并运行 gRPC server。
type Driver struct {
	cfg      Config
	identity *IdentityServer
	node     *NodeServer // nil 时只提供 Identity
}

// NewDriver 校验并回填 Config，装配 Identity service。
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

// MountPodManager 返回本节点的 mount pod 管理器（未配置时为 nil）。
func (d *Driver) MountPodManager() *k8s.MountPodManager {
	return d.cfg.MountPods
}

// CleanupDeadMounts 清扫本节点所有卷的死 F 挂载（启动时调用，见 NodeServer.CleanupDeadMounts）。
func (d *Driver) CleanupDeadMounts(pluginRoot string) error {
	if d.node == nil {
		return nil
	}
	return d.node.CleanupDeadMounts(pluginRoot)
}

// Run 启动 gRPC server 并阻塞，直到 ctx 取消。
func (d *Driver) Run(ctx context.Context) error {
	addr := strings.TrimPrefix(d.cfg.Endpoint, "unix://")
	if addr == d.cfg.Endpoint {
		return fmt.Errorf("only unix:// endpoints are supported, got %q", d.cfg.Endpoint)
	}
	if err := os.MkdirAll(filepath.Dir(addr), 0o750); err != nil {
		return fmt.Errorf("create socket dir: %w", err)
	}
	// 清掉上次异常退出残留的 socket 文件。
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
