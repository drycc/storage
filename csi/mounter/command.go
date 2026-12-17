package mounter

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// DriverBinary is the path of csi-driver inside the image; mount pods use its
// mounter subcommand as the entrypoint.
const DriverBinary = "/usr/bin/csi-driver"

// MountCommand assembles the mount pod's command and env.
// The command looks like
// /usr/bin/csi-driver mounter --bucket B --target T <mountOptions> [--gid fsGroup];
// credentials go into env only (ACCESS_KEY_ID/SECRET_ACCESS_KEY) and never
// appear in the command.
//
// mountFlags come from PV.mountOptions (dashless entries, in all three forms:
// "k v", "k=v", and "k").
// When mountGroup is non-empty, --gid is appended (the fsGroup injected by
// kubelet under CSIDriver fsGroupPolicy=File).
// secrets supports the standard keys accessKeyID/secretAccessKey, falling back
// to chart storage-creds' accesskey/secretkey.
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
