package driver

import (
	"context"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// IdentityServer implements the CSI Identity service (GetPluginInfo /
// GetPluginCapabilities / Probe).
// This driver has only a node component, so GetPluginCapabilities returns an
// empty list.
type IdentityServer struct {
	csi.UnimplementedIdentityServer
	name    string
	version string
}

// NewIdentityServer creates the Identity service; name/version come from the
// driver configuration and build injection.
func NewIdentityServer(name, version string) *IdentityServer {
	return &IdentityServer{name: name, version: version}
}

// GetPluginInfo returns the driver name and version.
func (s *IdentityServer) GetPluginInfo(_ context.Context, _ *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{
		Name:          s.name,
		VendorVersion: s.version,
	}, nil
}

// GetPluginCapabilities returns an empty list: this driver has no controller
// service.
func (s *IdentityServer) GetPluginCapabilities(_ context.Context, _ *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	// No controller service (static PV scenario); declare no plugin
	// capabilities.
	return &csi.GetPluginCapabilitiesResponse{}, nil
}

// Probe reports that the driver is ready.
func (s *IdentityServer) Probe(_ context.Context, _ *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	return &csi.ProbeResponse{Ready: wrapperspb.Bool(true)}, nil
}
