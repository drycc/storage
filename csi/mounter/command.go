package mounter

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// DriverBinary 是镜像内 csi-driver 的路径；mount pod 以其 mounter 子命令为入口。
const DriverBinary = "/usr/bin/csi-driver"

// MountCommand 组装 mount pod 的 command 与 env。
// command 形如 /usr/bin/csi-driver mounter --bucket B --target T <mountOptions> [--gid fsGroup]；
// 凭证只进 env（ACCESS_KEY_ID/SECRET_ACCESS_KEY），永不出现在 command 中。
//
// mountFlags 来自 PV.mountOptions（dashless 条目，"k v" 与 "k=v" 与 "k" 三种形态）。
// mountGroup 非空时追加 --gid（kubelet 在 CSIDriver fsGroupPolicy=File 下注入的 fsGroup）。
// secrets 支持标准键 accessKeyID/secretAccessKey，回退 chart storage-creds 的 accesskey/secretkey。
func MountCommand(bucket, targetPath string, mountFlags []string, mountGroup string, secrets map[string]string) (command []string, env []corev1.EnvVar, err error) {
	accessKey := firstNonEmpty(secrets["accessKeyID"], secrets["accesskey"])
	secretKey := firstNonEmpty(secrets["secretAccessKey"], secrets["secretkey"])
	if accessKey == "" || secretKey == "" {
		return nil, nil, fmt.Errorf("credentials missing: secret must contain accessKeyID/secretAccessKey (or accesskey/secretkey)")
	}
	command = []string{DriverBinary, "mounter", "--bucket", bucket, "--target", targetPath}
	for _, raw := range mountFlags {
		fields := strings.Fields(raw)
		if len(fields) == 0 {
			continue
		}
		if !strings.HasPrefix(fields[0], "-") {
			fields[0] = "--" + fields[0]
		}
		command = append(command, fields...)
	}
	if mountGroup != "" {
		command = append(command, "--gid", mountGroup)
	}
	env = []corev1.EnvVar{
		{Name: "ACCESS_KEY_ID", Value: accessKey},
		{Name: "SECRET_ACCESS_KEY", Value: secretKey},
	}
	return command, env, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
