package driver

import (
	"context"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

func TestGetPluginInfo(t *testing.T) {
	s := NewIdentityServer("s3.csi.drycc.dev", "v4.1.0")
	resp, err := s.GetPluginInfo(context.Background(), &csi.GetPluginInfoRequest{})
	if err != nil {
		t.Fatalf("GetPluginInfo: %v", err)
	}
	if resp.Name != "s3.csi.drycc.dev" {
		t.Errorf("name = %q, want s3.csi.drycc.dev", resp.Name)
	}
	if resp.VendorVersion != "v4.1.0" {
		t.Errorf("vendorVersion = %q, want v4.1.0", resp.VendorVersion)
	}
}

func TestGetPluginCapabilities(t *testing.T) {
	s := NewIdentityServer("s3.csi.drycc.dev", "v4.1.0")
	resp, err := s.GetPluginCapabilities(context.Background(), &csi.GetPluginCapabilitiesRequest{})
	if err != nil {
		t.Fatalf("GetPluginCapabilities: %v", err)
	}
	if len(resp.Capabilities) != 0 {
		t.Errorf("capabilities = %v, want empty (node-only driver)", resp.Capabilities)
	}
}

func TestProbe(t *testing.T) {
	s := NewIdentityServer("s3.csi.drycc.dev", "v4.1.0")
	resp, err := s.Probe(context.Background(), &csi.ProbeRequest{})
	if err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if resp.GetReady() == nil || !resp.GetReady().GetValue() {
		t.Errorf("ready = %v, want true", resp.GetReady())
	}
}
