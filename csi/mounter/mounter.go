// Package mounter implements backend argument parsing, translation, and exec
// on the mount pod side (the csi-driver mounter subcommand),
// plus the mount pod command assembly on the driver side. Credentials are
// passed only via environment variables and never enter argv.
package mounter

import (
	"fmt"
	"strings"
	"syscall"
)

// Backend is a FUSE backend implementation. The backend is fixed for the
// lifetime of one mount; switching requires unmounting and remounting.
type Backend string

const (
	// BackendMountpoint uses AWS Mountpoint for S3 (default).
	BackendMountpoint Backend = "mountpoint"
	// BackendGeesefs uses GeeseFS.
	BackendGeesefs Backend = "geesefs"
)

const (
	mountpointBinary = "/opt/drycc/mountpoint-s3/bin/mount-s3"
	geesefsBinary    = "/opt/drycc/geesefs/bin/geesefs"
)

// Options is the set of generic mount arguments shared between the driver
// and the mounter.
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
	// Extra keeps unrecognized arguments in their original order and passes
	// them through to the backend (which validates them itself).
	Extra []string
}

// knownFlags are the generic arguments parsed by the mounter itself; all
// other arguments go into Extra and are passed through.
var knownFlags = map[string]bool{
	"bucket": true, "target": true, "backend": true,
	"endpoint": true, "endpoint-url": true,
	"uid": true, "gid": true, "file-mode": true, "dir-mode": true,
	"region": true, "prefix": true,
}

// Parse parses the generic mount arguments, supporting both --flag=value and
// --flag value forms.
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
			// An unknown flag followed by a non-dash token: treat that token as
			// its value and pass both through together.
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

// BackendArgv translates the generic arguments into the backend binary and
// argv (pure function).
// argv[0] is the backend binary path and can be used for exec directly.
func (o *Options) BackendArgv() (string, []string, error) {
	switch o.Backend {
	case BackendMountpoint:
		return o.mountpointArgv()
	case BackendGeesefs:
		return o.geesefsArgv()
	// case BackendRclone: // reserved: the rclone backend would be added here
	// (requires its own VFS semantics evaluation).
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
	// Allow other users by default (the workload may be any uid); skip when
	// the user already supplied it.
	if !containsArg(o.Extra, "--allow-other") {
		argv = append(argv, "--allow-other")
	}
	// mount-s3 daemonizes by default; PID 1 of the mount pod must be the
	// backend itself.
	if !hasForeground(o.Extra) {
		argv = append(argv, "--foreground")
	}
	// Allow overwriting existing objects by default (S3 PUT is an atomic
	// replacement, matching geesefs behavior).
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
	// geesefs (urfave/cli) requires flags before positional arguments: all
	// flags first, then bucket/target last.
	argv := []string{geesefsBinary}
	argv = appendFlag(argv, "--endpoint", o.Endpoint)
	argv = appendFlag(argv, "--region", o.Region)
	argv = appendOwnershipFlags(argv, o)
	forcePathStyle, subdomain := false, false
	for _, extra := range o.Extra {
		switch extra {
		case "--force-path-style":
			// geesefs uses path-style by default, so just consume it; see the
			// conflict validation below for subdomain.
			forcePathStyle = true
		case "--allow-delete":
			// geesefs supports deletion natively; consume it.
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
	// geesefs runs in the background by default; PID 1 of the mount pod must
	// be the backend itself.
	if !hasForeground(o.Extra) {
		argv = append(argv, "-f")
	}
	argv = append(argv, bucket, o.Target)
	return geesefsBinary, argv, nil
}

// hasForeground reports whether Extra already contains a run-in-foreground
// argument (both backends use -f/--foreground).
func hasForeground(extra []string) bool {
	for _, arg := range extra {
		if arg == "-f" || arg == "--foreground" {
			return true
		}
	}
	return false
}

// containsArg reports whether Extra already contains an argument (exact match
// or key=value prefix).
func containsArg(extra []string, name string) bool {
	for _, arg := range extra {
		if arg == name || strings.HasPrefix(arg, name+"=") {
			return true
		}
	}
	return false
}

// appendOwnershipFlags appends ownership/permission arguments that share the
// same semantics across both backends.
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

// Run builds the backend environment and execs the backend binary.
// When execFn is nil, syscall.Exec is used — PID 1 is replaced by the backend
// process directly, and SIGTERM on container stop is handled natively by the
// backend (graceful unmount).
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
