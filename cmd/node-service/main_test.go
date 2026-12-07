package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestImageRootFSBootArgsIncludesEnvAndWorkdir(t *testing.T) {
	network := &firecrackerNetwork{
		GuestCIDR: "172.30.1.2/30",
		GatewayIP: "172.30.1.1",
		DNS:       "1.1.1.1",
	}
	args := imageRootFSBootArgs("env | sort", false, true, "/workspace", []string{
		"APP_ENV=prod",
		"PATH=/usr/local/bin:/usr/bin",
	}, "workspace-agent", network)

	if !strings.Contains(args, "orca.tty=1") {
		t.Fatalf("boot args missing tty flag: %s", args)
	}
	if !strings.Contains(args, "orca.workdir_b64="+base64.StdEncoding.EncodeToString([]byte("/workspace"))) {
		t.Fatalf("boot args missing encoded workdir: %s", args)
	}
	envText := "APP_ENV=prod\nPATH=/usr/local/bin:/usr/bin"
	if !strings.Contains(args, "orca.env_b64="+base64.StdEncoding.EncodeToString([]byte(envText))) {
		t.Fatalf("boot args missing encoded env: %s", args)
	}
	if !strings.Contains(args, "orca.user_b64="+base64.StdEncoding.EncodeToString([]byte("workspace-agent"))) {
		t.Fatalf("boot args missing encoded user: %s", args)
	}
	if !strings.Contains(args, "orca.net_ip=172.30.1.2/30") ||
		!strings.Contains(args, "orca.net_gateway=172.30.1.1") ||
		!strings.Contains(args, "orca.net_dns=1.1.1.1") {
		t.Fatalf("boot args missing network config: %s", args)
	}
}

func TestWriteFirecrackerConfigUsesVhostUserBlockSockets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "firecracker.json")
	err := writeFirecrackerConfig(
		path,
		"/assets/vmlinux",
		"/run/rootfs.sock",
		true,
		"/run/firecracker.log",
		"root=/dev/vda",
		2,
		512,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	raw := mustReadFile(t, path)
	var cfg struct {
		Drives []map[string]any `json:"drives"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if got, want := len(cfg.Drives), 1; got != want {
		t.Fatalf("drive count = %d, want %d: %s", got, want, raw)
	}
	if got, want := cfg.Drives[0]["socket"], "/run/rootfs.sock"; got != want {
		t.Fatalf("rootfs socket = %v, want %s", got, want)
	}
	if _, ok := cfg.Drives[0]["path_on_host"]; ok {
		t.Fatalf("rootfs vhost-user drive should not include path_on_host: %+v", cfg.Drives[0])
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
