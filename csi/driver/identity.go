package driver

import (
	"context"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// IdentityServer 实现 CSI Identity service（GetPluginInfo / GetPluginCapabilities / Probe）。
// 本 driver 只有 node 组件，因此 GetPluginCapabilities 返回空列表。
type IdentityServer struct {
	csi.UnimplementedIdentityServer
	name    string
	version string
}

// NewIdentityServer 创建 Identity service，name/version 来自 driver 配置与构建注入。
func NewIdentityServer(name, version string) *IdentityServer {
	return &IdentityServer{name: name, version: version}
}

// GetPluginInfo 返回 driver 名与版本。
func (s *IdentityServer) GetPluginInfo(_ context.Context, _ *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{
		Name:          s.name,
		VendorVersion: s.version,
	}, nil
}

// GetPluginCapabilities 返回空列表：本 driver 无 controller service。
func (s *IdentityServer) GetPluginCapabilities(_ context.Context, _ *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	// 无 controller service（静态 PV 场景），不声明任何插件能力。
	return &csi.GetPluginCapabilitiesResponse{}, nil
}

// Probe 报告 driver 就绪。
func (s *IdentityServer) Probe(_ context.Context, _ *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{Ready: wrapperspb.Bool(true)}, nil
}
