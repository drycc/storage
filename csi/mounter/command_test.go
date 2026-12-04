package mounter

import (
	"reflect"
	"strings"
	"testing"
)

func TestMountCommand(t *testing.T) {
	command, env, err := MountCommand(
		"b", "/staging/globalmount",
		[]string{"backend geesefs", "endpoint http://e", "allow-delete"},
		"1001",
		map[string]string{"accessKeyID": "AK", "secretAccessKey": "SK"},
	)
	if err != nil {
		t.Fatalf("MountCommand: %v", err)
	}
	want := []string{
		"/usr/bin/csi-driver", "mounter", "--bucket", "b", "--target", "/staging/globalmount",
		"--backend", "geesefs", "--endpoint", "http://e", "--allow-delete",
		"--gid", "1001",
	}
	if !reflect.DeepEqual(command, want) {
		t.Errorf("command = %v\nwant    %v", command, want)
	}
	if len(env) != 2 || env[0].Name != "ACCESS_KEY_ID" || env[0].Value != "AK" ||
		env[1].Name != "SECRET_ACCESS_KEY" || env[1].Value != "SK" {
		t.Errorf("env = %v", env)
	}
}

func TestMountCommandSecretFallbackKeys(t *testing.T) {
	_, env, err := MountCommand("b", "/t", nil, "",
		map[string]string{"accesskey": "AK2", "secretkey": "SK2"})
	if err != nil {
		t.Fatalf("MountCommand: %v", err)
	}
	if env[0].Value != "AK2" || env[1].Value != "SK2" {
		t.Errorf("env = %v, want chart storage-creds key fallback", env)
	}
}

func TestMountCommandMissingSecrets(t *testing.T) {
	if _, _, err := MountCommand("b", "/t", nil, "", map[string]string{}); err == nil {
		t.Fatal("empty secrets = nil error, want error")
	}
}

func TestMountCommandNeverContainsSecretValues(t *testing.T) {
	command, _, err := MountCommand("b", "/t", []string{"backend mountpoint"}, "1001",
		map[string]string{"accessKeyID": "AK-SECRET", "secretAccessKey": "SK-SECRET"})
	if err != nil {
		t.Fatalf("MountCommand: %v", err)
	}
	for _, arg := range command {
		if strings.Contains(arg, "AK-SECRET") || strings.Contains(arg, "SK-SECRET") {
			t.Errorf("command leaks credential: %v", command)
		}
	}
}

func TestMountCommandFlagForms(t *testing.T) {
	command, _, err := MountCommand("b", "/t",
		[]string{"--endpoint-url=http://e", "region r"}, "",
		map[string]string{"accessKeyID": "AK", "secretAccessKey": "SK"})
	if err != nil {
		t.Fatalf("MountCommand: %v", err)
	}
	joined := strings.Join(command, " ")
	if !strings.Contains(joined, "--endpoint-url=http://e") || !strings.Contains(joined, "--region r") {
		t.Errorf("command = %v", command)
	}
	if strings.Contains(joined, "--gid") {
		t.Errorf("empty mountGroup must not add --gid: %v", command)
	}
}
