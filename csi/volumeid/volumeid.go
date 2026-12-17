// Package volumeid provides the naming and path conventions for volume
// identities.
// The volumeID is the bucket name (PV.spec.csi.volumeHandle), globally unique.
package volumeid

import (
	"crypto/sha1" //nolint:gosec // only used to generate a stable pod name, not for security
	"encoding/hex"
)

// PodName returns the mount pod name for a volume on a node: stable, valid,
// and ≤63 characters.
func PodName(volumeID, nodeID string) string {
	sum := sha1.Sum([]byte(volumeID + "/" + nodeID))
	return "drycc-storage-csi-mount-" + hex.EncodeToString(sum[:])[:10]
}

// BucketFromVolumeID returns the bucket name for a volume. In this driver the
// volumeHandle is the bucket name.
func BucketFromVolumeID(volumeID string) string {
	return volumeID
}

// NodeLabelValue returns the node identity used for pod labels: ≤63
// characters (the label value limit).
// Short names are kept as-is; overly long names use a stable hash. The full
// node name always lives in the pod's spec.nodeName.
func NodeLabelValue(nodeID string) string {
	if len(nodeID) <= 63 {
		return nodeID
	}
	sum := sha1.Sum([]byte(nodeID))
	return hex.EncodeToString(sum[:])[:16]
}
