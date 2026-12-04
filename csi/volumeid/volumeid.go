// Package volumeid 提供卷标识相关的命名与路径约定。
// volumeID 即桶名（PV.spec.csi.volumeHandle），全局唯一。
package volumeid

import (
	"crypto/sha1" //nolint:gosec // 仅用于生成稳定 pod 名，非安全用途
	"encoding/hex"
)

// PodName 返回某卷在某节点上的 mount pod 名：稳定、合法、≤63 字符。
func PodName(volumeID, nodeID string) string {
	sum := sha1.Sum([]byte(volumeID + "/" + nodeID))
	return "drycc-storage-csi-mount-" + hex.EncodeToString(sum[:])[:10]
}

// BucketFromVolumeID 返回卷对应的桶名。本 driver 的 volumeHandle 即桶名。
func BucketFromVolumeID(volumeID string) string {
	return volumeID
}
