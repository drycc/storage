// Package mounter 实现 mount pod 侧的后端参数解析、翻译与 exec（csi-driver mounter），
// 以及 driver 侧的 mount pod 命令组装。凭证只经环境变量传递，绝不进入 argv。
package mounter

import (
	"fmt"
	"strings"
	"syscall"
)

// Backend 是 FUSE 后端实现。后端在一次挂载生命周期内固定，切换需要卸载重挂。
type Backend string

const (
	// BackendMountpoint 使用 AWS Mountpoint for S3（默认）。
	BackendMountpoint Backend = "mountpoint"
	// BackendGeesefs 使用 GeeseFS。
	BackendGeesefs Backend = "geesefs"
)

const (
	mountpointBinary = "/opt/drycc/mountpoint-s3/bin/mount-s3"
	geesefsBinary    = "/opt/drycc/geesefs/bin/geesefs"
)

// Options 是 driver 与 mounter 之间的通用挂载参数。
type Options struct {
	Backend  Backend
	Bucket   string
	Target   string
	Endpoint string
	Region   string
	Prefix   string
	UID      string
	GID      string
	FileMode string
	DirMode  string
	// Extra 按原顺序保存未识别参数，透传给后端（由后端自行校验）。
	Extra []string
}

// knownFlags 是 mounter 自己解析的通用参数；其余参数进入 Extra 透传。
var knownFlags = map[string]bool{
	"bucket": true, "target": true, "backend": true,
	"endpoint": true, "endpoint-url": true,
	"uid": true, "gid": true, "file-mode": true, "dir-mode": true,
	"region": true, "prefix": true,
}

// Parse 解析通用挂载参数，支持 --flag=value 与 --flag value 两种形式。
func Parse(args []string) (*Options, error) {
	o := &Options{Backend: BackendMountpoint}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			o.Extra = append(o.Extra, arg)
			continue
		}
		name, value, hasValue := arg, "", false
		if eq := strings.Index(arg, "="); eq >= 0 {
			name, value, hasValue = arg[:eq], arg[eq+1:], true
		}
		key := strings.TrimLeft(name, "-")
		if !knownFlags[key] {
			o.Extra = append(o.Extra, arg)
			// 未知 flag 若后随非 dash 词元，视为其值一并透传。
			if !hasValue && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				o.Extra = append(o.Extra, args[i+1])
				i++
			}
			continue
		}
		if !hasValue {
			if i+1 >= len(args) {
				return nil, fmt.Errorf("flag %s requires a value", name)
			}
			value, i = args[i+1], i+1
		}
		switch key {
		case "bucket":
			o.Bucket = value
		case "target":
			o.Target = value
		case "backend":
			o.Backend = Backend(value)
		case "endpoint", "endpoint-url":
			o.Endpoint = value
		case "region":
			o.Region = value
		case "prefix":
			o.Prefix = value
		case "uid":
			o.UID = value
		case "gid":
			o.GID = value
		case "file-mode":
			o.FileMode = value
		case "dir-mode":
			o.DirMode = value
		}
	}
	if o.Bucket == "" {
		return nil, fmt.Errorf("--bucket is required")
	}
	if o.Target == "" {
		return nil, fmt.Errorf("--target is required")
	}
	switch o.Backend {
	case BackendMountpoint, BackendGeesefs:
	default:
		return nil, fmt.Errorf("unsupported backend %q (supported: mountpoint, geesefs)", o.Backend)
	}
	return o, nil
}

// BackendArgv 把通用参数翻译成后端二进制与 argv（纯函数）。
// argv[0] 为后端二进制路径，可直接用于 exec。
func (o *Options) BackendArgv() (string, []string, error) {
	switch o.Backend {
	case BackendMountpoint:
		return o.mountpointArgv()
	case BackendGeesefs:
		return o.geesefsArgv()
	// case BackendRclone: // 预留：rclone 后端在此扩展（需要独立的 VFS 语义评估）。
	default:
		return "", nil, fmt.Errorf("unsupported backend %q", o.Backend)
	}
}

func (o *Options) mountpointArgv() (string, []string, error) {
	argv := []string{mountpointBinary, o.Bucket, o.Target}
	argv = appendFlag(argv, "--endpoint-url", o.Endpoint)
	argv = appendFlag(argv, "--region", o.Region)
	argv = appendFlag(argv, "--prefix", o.Prefix)
	argv = appendOwnershipFlags(argv, o)
	// 默认允许其他用户访问（工作负载可能是任意 uid）；用户显式给出时不重复。
	if !containsArg(o.Extra, "--allow-other") {
		argv = append(argv, "--allow-other")
	}
	// mount-s3 默认 daemonize；mount pod 的 PID 1 必须是后端本体。
	if !hasForeground(o.Extra) {
		argv = append(argv, "--foreground")
	}
	// 默认允许覆盖已存在对象（S3 PUT 为原子替换，与 geesefs 行为一致）。
	if !containsArg(o.Extra, "--allow-overwrite") {
		argv = append(argv, "--allow-overwrite")
	}
	argv = append(argv, o.Extra...)
	return mountpointBinary, argv, nil
}

func (o *Options) geesefsArgv() (string, []string, error) {
	bucket := o.Bucket
	if o.Prefix != "" {
		bucket += ":" + o.Prefix
	}
	// geesefs（urfave/cli）要求 flag 在位置参数之前：先全部 flag，最后才是 bucket/target。
	argv := []string{geesefsBinary}
	argv = appendFlag(argv, "--endpoint", o.Endpoint)
	argv = appendFlag(argv, "--region", o.Region)
	argv = appendOwnershipFlags(argv, o)
	forcePathStyle, subdomain := false, false
	for _, extra := range o.Extra {
		switch extra {
		case "--force-path-style":
			// geesefs 默认即 path-style，消费掉即可；与 subdomain 冲突见下方校验。
			forcePathStyle = true
		case "--allow-delete":
			// geesefs 原生支持删除，消费掉。
		default:
			if extra == "--subdomain" {
				subdomain = true
			}
			argv = append(argv, extra)
		}
	}
	if forcePathStyle && subdomain {
		return "", nil, fmt.Errorf("force-path-style conflicts with subdomain for geesefs")
	}
	if !containsArg(o.Extra, "allow_other") {
		argv = append(argv, "-o", "allow_other")
	}
	// geesefs 默认后台运行；mount pod 的 PID 1 必须是后端本体。
	if !hasForeground(o.Extra) {
		argv = append(argv, "-f")
	}
	argv = append(argv, bucket, o.Target)
	return geesefsBinary, argv, nil
}

// hasForeground 判断 Extra 是否已含前台运行参数（两后端均为 -f/--foreground）。
func hasForeground(extra []string) bool {
	for _, arg := range extra {
		if arg == "-f" || arg == "--foreground" {
			return true
		}
	}
	return false
}

// containsArg 判断 Extra 中是否已有某参数（精确匹配或 key=value 前缀）。
func containsArg(extra []string, name string) bool {
	for _, arg := range extra {
		if arg == name || strings.HasPrefix(arg, name+"=") {
			return true
		}
	}
	return false
}

// appendOwnershipFlags 追加两后端语义一致的属主/权限参数。
func appendOwnershipFlags(argv []string, o *Options) []string {
	argv = appendFlag(argv, "--uid", o.UID)
	argv = appendFlag(argv, "--gid", o.GID)
	argv = appendFlag(argv, "--file-mode", o.FileMode)
	argv = appendFlag(argv, "--dir-mode", o.DirMode)
	return argv
}

func appendFlag(argv []string, name, value string) []string {
	if value == "" {
		return argv
	}
	return append(argv, name, value)
}

// Run 构造后端环境并 exec 后端二进制。
// execFn 为 nil 时使用 syscall.Exec——PID 1 直接替换为后端进程，
// 容器停止时的 SIGTERM 由后端原生处理（优雅卸载）。
func Run(opts *Options, environ []string, execFn func(argv0 string, argv, env []string) error) error {
	accessKey, ok := lookupEnv(environ, "ACCESS_KEY_ID")
	if !ok || accessKey == "" {
		return fmt.Errorf("ACCESS_KEY_ID is required")
	}
	secretKey, ok := lookupEnv(environ, "SECRET_ACCESS_KEY")
	if !ok || secretKey == "" {
		return fmt.Errorf("SECRET_ACCESS_KEY is required")
	}
	binary, argv, err := opts.BackendArgv()
	if err != nil {
		return err
	}
	env := withoutEnv(environ, "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY")
	env = append(env, "AWS_ACCESS_KEY_ID="+accessKey, "AWS_SECRET_ACCESS_KEY="+secretKey)
	if execFn == nil {
		execFn = syscall.Exec
	}
	return execFn(binary, argv, env)
}

func lookupEnv(environ []string, key string) (string, bool) {
	prefix := key + "="
	for _, entry := range environ {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix), true
		}
	}
	return "", false
}

func withoutEnv(environ []string, keys ...string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		drop := false
		for _, key := range keys {
			if strings.HasPrefix(entry, key+"=") {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, entry)
		}
	}
	return out
}
