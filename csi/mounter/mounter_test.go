package mounter

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseBackendSelection(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want Backend
	}{
		{"default is mountpoint", []string{"--bucket", "b", "--target", "/t"}, BackendMountpoint},
		{"explicit mountpoint", []string{"--bucket", "b", "--target", "/t", "--backend", "mountpoint"}, BackendMountpoint},
		{"geesefs space form", []string{"--bucket", "b", "--target", "/t", "--backend", "geesefs"}, BackendGeesefs},
		{"geesefs equals form", []string{"--bucket", "b", "--target", "/t", "--backend=geesefs"}, BackendGeesefs},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o, err := Parse(tt.args)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if o.Backend != tt.want {
				t.Errorf("backend = %q, want %q", o.Backend, tt.want)
			}
			if o.Bucket != "b" || o.Target != "/t" {
				t.Errorf("bucket/target = %q/%q, want b//t", o.Bucket, o.Target)
			}
		})
	}
}

func TestParseEndpointForms(t *testing.T) {
	for _, args := range [][]string{
		{"--bucket", "b", "--target", "/t", "--endpoint", "http://e"},
		{"--bucket", "b", "--target", "/t", "--endpoint=http://e"},
		{"--bucket", "b", "--target", "/t", "--endpoint-url", "http://e"},
		{"--bucket", "b", "--target", "/t", "--endpoint-url=http://e"},
	} {
		o, err := Parse(args)
		if err != nil {
			t.Fatalf("Parse(%v): %v", args, err)
		}
		if o.Endpoint != "http://e" {
			t.Errorf("Parse(%v): endpoint = %q, want http://e", args, o.Endpoint)
		}
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"missing bucket", []string{"--target", "/t"}},
		{"missing target", []string{"--bucket", "b"}},
		{"bucket without value", []string{"--bucket"}},
		{"unknown backend", []string{"--bucket", "b", "--target", "/t", "--backend", "s3fs"}},
		{"empty backend", []string{"--bucket", "b", "--target", "/t", "--backend", ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Parse(tt.args); err == nil {
				t.Fatalf("Parse(%v) = nil error, want error", tt.args)
			}
		})
	}
}

func TestParseExtraPreservesOrder(t *testing.T) {
	o, err := Parse([]string{
		"--bucket", "b", "--target", "/t",
		"--allow-other", "--debug", "on", "--max-read=1M",
	})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	want := []string{"--allow-other", "--debug", "on", "--max-read=1M"}
	if !reflect.DeepEqual(o.Extra, want) {
		t.Errorf("extra = %v, want %v", o.Extra, want)
	}
}

func TestBackendArgvMountpoint(t *testing.T) {
	o := &Options{
		Backend: BackendMountpoint, Bucket: "b", Target: "/t",
		Endpoint: "http://e", Region: "r", Prefix: "p",
		UID: "1000", GID: "1001", FileMode: "0644", DirMode: "0755",
		Extra: []string{"--allow-other"},
	}
	binary, argv, err := o.BackendArgv()
	if err != nil {
		t.Fatalf("BackendArgv: %v", err)
	}
	if binary != "/opt/drycc/mountpoint-s3/bin/mount-s3" {
		t.Errorf("binary = %q, want /opt/drycc/mountpoint-s3/bin/mount-s3", binary)
	}
	want := []string{
		"/opt/drycc/mountpoint-s3/bin/mount-s3", "b", "/t",
		"--endpoint-url", "http://e", "--region", "r", "--prefix", "p",
		"--uid", "1000", "--gid", "1001", "--file-mode", "0644", "--dir-mode", "0755",
		"--foreground", "--allow-overwrite", "--allow-other",
	}
	if !reflect.DeepEqual(argv, want) {
		t.Errorf("argv = %v\nwant   %v", argv, want)
	}
}

func TestBackendArgvNoDuplicateAllowOther(t *testing.T) {
	// Extra already containing allow-other must not be duplicated (mount-s3
	// errors on repeated flags).
	o := &Options{Backend: BackendMountpoint, Bucket: "b", Target: "/t", Extra: []string{"--allow-other"}}
	_, argv, err := o.BackendArgv()
	if err != nil {
		t.Fatalf("BackendArgv: %v", err)
	}
	count := 0
	for _, a := range argv {
		if a == "--allow-other" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("--allow-other appears %d times, want 1: %v", count, argv)
	}
}

func TestBackendArgvGeesefs(t *testing.T) {
	o := &Options{
		Backend: BackendGeesefs, Bucket: "b", Target: "/t",
		Endpoint: "http://e", Region: "r", Prefix: "p",
		UID: "1000", GID: "1001", FileMode: "0644", DirMode: "0755",
		// force-path-style and allow-delete are consumed; --debug is passed through.
		Extra: []string{"--force-path-style", "--allow-delete", "--debug"},
	}
	binary, argv, err := o.BackendArgv()
	if err != nil {
		t.Fatalf("BackendArgv: %v", err)
	}
	if binary != "/opt/drycc/geesefs/bin/geesefs" {
		t.Errorf("binary = %q, want /opt/drycc/geesefs/bin/geesefs", binary)
	}
	want := []string{
		"/opt/drycc/geesefs/bin/geesefs",
		"--endpoint", "http://e", "--region", "r",
		"--uid", "1000", "--gid", "1001", "--file-mode", "0644", "--dir-mode", "0755",
		"--debug", "-o", "allow_other", "-f",
		"b:p", "/t",
	}
	if !reflect.DeepEqual(argv, want) {
		t.Errorf("argv = %v\nwant   %v", argv, want)
	}
}

func TestBackendArgvGeesefsPathStyleConflict(t *testing.T) {
	o := &Options{
		Backend: BackendGeesefs, Bucket: "b", Target: "/t",
		Extra: []string{"--force-path-style", "--subdomain"},
	}
	if _, _, err := o.BackendArgv(); err == nil {
		t.Fatal("force-path-style + subdomain = nil error, want conflict error")
	}
}

func TestRunCredentialsViaEnvOnly(t *testing.T) {
	o := &Options{Backend: BackendMountpoint, Bucket: "b", Target: "/t"}
	var gotArgv, gotEnv []string
	execFn := func(_ string, argv, env []string) error {
		gotArgv, gotEnv = argv, env
		return nil
	}
	err := Run(o, []string{"ACCESS_KEY_ID=AK-SECRET", "SECRET_ACCESS_KEY=SK-SECRET", "PATH=/usr/bin"}, execFn)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, a := range gotArgv {
		if strings.Contains(a, "AK-SECRET") || strings.Contains(a, "SK-SECRET") {
			t.Errorf("argv leaks credential: %v", gotArgv)
		}
	}
	env := strings.Join(gotEnv, "\n")
	if !strings.Contains(env, "AWS_ACCESS_KEY_ID=AK-SECRET") || !strings.Contains(env, "AWS_SECRET_ACCESS_KEY=SK-SECRET") {
		t.Errorf("env missing AWS credentials: %v", gotEnv)
	}
}

func TestRunMissingCredentials(t *testing.T) {
	o := &Options{Backend: BackendMountpoint, Bucket: "b", Target: "/t"}
	execFn := func(_ string, _, _ []string) error { return nil }
	if err := Run(o, []string{"PATH=/usr/bin"}, execFn); err == nil {
		t.Fatal("Run without credentials = nil error, want error")
	}
}

func TestBackendArgvDefaultAllowOther(t *testing.T) {
	mp := &Options{Backend: BackendMountpoint, Bucket: "b", Target: "/t"}
	_, argv, err := mp.BackendArgv()
	if err != nil {
		t.Fatalf("BackendArgv: %v", err)
	}
	found := false
	for _, a := range argv {
		if a == "--allow-other" {
			found = true
		}
	}
	if !found {
		t.Errorf("mountpoint should inject --allow-other by default (otherwise non-root workloads cannot access it): %v", argv)
	}
	gf := &Options{Backend: BackendGeesefs, Bucket: "b", Target: "/t"}
	_, gargv, err := gf.BackendArgv()
	if err != nil {
		t.Fatalf("BackendArgv: %v", err)
	}
	found = false
	for i := range gargv {
		if gargv[i] == "-o" && i+1 < len(gargv) && gargv[i+1] == "allow_other" {
			found = true
		}
	}
	if !found {
		t.Errorf("geesefs should inject -o allow_other by default: %v", gargv)
	}
}

func TestBackendArgvNoDuplicateForeground(t *testing.T) {
	for _, backend := range []Backend{BackendMountpoint, BackendGeesefs} {
		o := &Options{Backend: backend, Bucket: "b", Target: "/t", Extra: []string{"-f"}}
		_, argv, err := o.BackendArgv()
		if err != nil {
			t.Fatalf("BackendArgv: %v", err)
		}
		count := 0
		for _, a := range argv {
			if a == "-f" || a == "--foreground" {
				count++
			}
		}
		if count != 1 {
			t.Errorf("%s: foreground appears %d times, want 1: %v", backend, count, argv)
		}
	}
}

func TestBackendArgvMountpointDefaults(t *testing.T) {
	o := &Options{Backend: BackendMountpoint, Bucket: "b", Target: "/t"}
	_, argv, err := o.BackendArgv()
	if err != nil {
		t.Fatalf("BackendArgv: %v", err)
	}
	joined := strings.Join(argv, " ")
	for _, want := range []string{"--allow-other", "--foreground", "--allow-overwrite"} {
		if !strings.Contains(joined, want) {
			t.Errorf("mountpoint default arguments missing %s: %v", want, argv)
		}
	}
}
