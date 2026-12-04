package volumeid

import (
	"strings"
	"testing"
)

func TestPodName(t *testing.T) {
	a := PodName("bucket-a", "node-1")
	if a != PodName("bucket-a", "node-1") {
		t.Error("same inputs must produce the same name")
	}
	if a == PodName("bucket-a", "node-2") {
		t.Error("different nodes must produce different names")
	}
	if a == PodName("bucket-b", "node-1") {
		t.Error("different volumes must produce different names")
	}
	if len(a) > 63 {
		t.Errorf("name length %d exceeds 63: %s", len(a), a)
	}
	if !strings.HasPrefix(a, "drycc-storage-csi-mount-") {
		t.Errorf("unexpected prefix: %s", a)
	}
}

func TestBucketFromVolumeID(t *testing.T) {
	if got := BucketFromVolumeID("my-bucket"); got != "my-bucket" {
		t.Errorf("BucketFromVolumeID = %q, want my-bucket", got)
	}
}
