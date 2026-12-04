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

func TestNodeLabelValue(t *testing.T) {
	if got := NodeLabelValue("node-1"); got != "node-1" {
		t.Errorf("短节点名应原样保留，实际 %q", got)
	}
	long := strings.Repeat("a", 100)
	got := NodeLabelValue(long)
	if len(got) > 63 {
		t.Errorf("长节点名的标签值超限: %d", len(got))
	}
	if got != NodeLabelValue(long) {
		t.Error("同一名称应得到同一哈希")
	}
	if got == NodeLabelValue(strings.Repeat("b", 100)) {
		t.Error("不同名称应得到不同哈希")
	}
}
