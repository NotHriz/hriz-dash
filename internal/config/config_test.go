package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExampleConfigParses(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "config.example.toml"))
	if err != nil {
		t.Fatalf("expected config.example.toml to parse cleanly, got error: %v", err)
	}
	if cfg.Server.Listen != ":8080" {
		t.Errorf("Listen = %q, want :8080", cfg.Server.Listen)
	}
	if cfg.Server.PollIntervalMS != 2500 {
		t.Errorf("PollIntervalMS = %d, want 2500", cfg.Server.PollIntervalMS)
	}
	if len(cfg.Mounts) != 2 {
		t.Fatalf("len(Mounts) = %d, want 2", len(cfg.Mounts))
	}
	if !cfg.Mounts[1].RequireMount {
		t.Errorf("expected second mount to have RequireMount = true")
	}
	if len(cfg.Services) < 4 {
		t.Fatalf("expected at least 4 services in example config, got %d", len(cfg.Services))
	}
	// Default allow_actions = true unless explicitly false.
	if !cfg.Services[0].ActionsAllowed() {
		t.Errorf("expected Jellyfin ActionsAllowed() = true by default")
	}
	var sawLocked bool
	for _, svc := range cfg.Services {
		if svc.Container == "cloudflared" {
			sawLocked = true
			if svc.ActionsAllowed() {
				t.Errorf("expected cloudflared ActionsAllowed() = false")
			}
		}
	}
	if !sawLocked {
		t.Errorf("expected cloudflared example service with allow_actions = false")
	}
}

func TestDefaultsAndGroupOrdering(t *testing.T) {
	raw := `
groups = ["Media", "Web"]

[[mounts]]
name = "Root"
path = "/"

[[services]]
name = "App A"
group = "Extra"
port = 3000

[[services]]
name = "App B"
group = "Media"
url = "https://app.example.com"

[[services]]
name = "App C"
`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if cfg.Server.Listen != ":8080" {
		t.Errorf("default Listen = %q, want :8080", cfg.Server.Listen)
	}
	if cfg.Server.PollIntervalMS != 2500 {
		t.Errorf("default PollIntervalMS = %d, want 2500", cfg.Server.PollIntervalMS)
	}
	if cfg.Server.HostProc != "/host/proc" || cfg.Server.HostSys != "/host/sys" || cfg.Server.HostRoot != "/host/root" {
		t.Errorf("unexpected default host paths: %+v", cfg.Server)
	}
	if cfg.Server.DockerSocket != "/var/run/docker.sock" {
		t.Errorf("default DockerSocket = %q", cfg.Server.DockerSocket)
	}
	if cfg.Services[2].Group != "Services" {
		t.Errorf("default service Group = %q, want Services", cfg.Services[2].Group)
	}
	gotOrder := cfg.OrderedGroups()
	wantOrder := []string{"Media", "Web", "Extra", "Services"}
	if strings.Join(gotOrder, ",") != strings.Join(wantOrder, ",") {
		t.Errorf("OrderedGroups() = %v, want %v", gotOrder, wantOrder)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := []struct {
		name    string
		toml    string
		wantSub string
	}{
		{
			name:    "unknown key rejected",
			toml:    "[server]\nunknown_key = 123\n",
			wantSub: "unknown configuration key",
		},
		{
			name:    "poll interval too small",
			toml:    "[server]\npoll_interval_ms = 100\n",
			wantSub: "poll_interval_ms",
		},
		{
			name:    "mount missing name",
			toml:    "[[mounts]]\npath = \"/\"\n",
			wantSub: "mount name",
		},
		{
			name:    "mount relative path",
			toml:    "[[mounts]]\nname = \"Bad\"\npath = \"mnt/media\"\n",
			wantSub: "must be an absolute path",
		},
		{
			name:    "duplicate mount path",
			toml:    "[[mounts]]\nname = \"A\"\npath = \"/mnt/a\"\n[[mounts]]\nname = \"B\"\npath = \"/mnt/a/\"\n",
			wantSub: "duplicate mount path",
		},
		{
			name:    "service missing name",
			toml:    "[[services]]\nport = 8080\n",
			wantSub: "service name",
		},
		{
			name:    "service port out of range",
			toml:    "[[services]]\nname = \"Bad\"\nport = 70000\n",
			wantSub: "invalid port",
		},
		{
			name:    "service both port and url",
			toml:    "[[services]]\nname = \"Both\"\nport = 8080\nurl = \"https://example.com\"\n",
			wantSub: "cannot specify both port and url",
		},
		{
			name:    "service bad url scheme",
			toml:    "[[services]]\nname = \"JS\"\nurl = \"javascript:alert(1)\"\n",
			wantSub: "http or https",
		},
		{
			name:    "duplicate service container",
			toml:    "[[services]]\nname = \"A\"\ncontainer = \"same\"\n[[services]]\nname = \"B\"\ncontainer = \"same\"\n",
			wantSub: "duplicate container",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.toml))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSub)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.wantSub)) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "does-not-exist.toml"))
	if err == nil || !os.IsNotExist(err) && !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("expected missing file error, got: %v", err)
	}
}

func TestNormalizeTrimmedFields(t *testing.T) {
	raw := `
[server]
listen = " :9090 "
display_name = "  nas-box  "
host_proc = " /custom/proc "
host_sys = " /custom/sys "
host_root = " /custom/root "
docker_socket = " /run/docker.sock "
self_container = " /my-dash "

[network]
primary_iface = " eth0 "
vpn_iface = " tailscale0 "
`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if cfg.Server.Listen != ":9090" {
		t.Errorf("Listen = %q, want :9090", cfg.Server.Listen)
	}
	if cfg.Server.DisplayName != "nas-box" {
		t.Errorf("DisplayName = %q, want nas-box", cfg.Server.DisplayName)
	}
	if cfg.Server.HostProc != "/custom/proc" || cfg.Server.HostSys != "/custom/sys" || cfg.Server.HostRoot != "/custom/root" {
		t.Errorf("unexpected host paths: %+v", cfg.Server)
	}
	if cfg.Server.DockerSocket != "/run/docker.sock" {
		t.Errorf("DockerSocket = %q, want /run/docker.sock", cfg.Server.DockerSocket)
	}
	if cfg.Server.SelfContainer != "my-dash" {
		t.Errorf("SelfContainer = %q, want my-dash", cfg.Server.SelfContainer)
	}
	if cfg.Network.PrimaryIface != "eth0" || cfg.Network.VPNIface != "tailscale0" {
		t.Errorf("unexpected network config: %+v", cfg.Network)
	}
}

func TestApplyRestartOnlyFrom(t *testing.T) {
	// Zero-value base struct should normalize to defaults without false-positive diffs.
	zeroBase := &Config{Server: ServerConfig{PollIntervalMS: 2500}}
	nextDefault, err := Parse([]byte("[server]\ndisplay_name = \"fresh\"\n"))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if changed := nextDefault.ApplyRestartOnlyFrom(zeroBase); len(changed) != 0 {
		t.Fatalf("expected no restart_required diffs against zero-value base, got %v", changed)
	}
	if nextDefault.Server.DisplayName != "fresh" {
		t.Errorf("DisplayName = %q, want fresh", nextDefault.Server.DisplayName)
	}

	// Nil base is a no-op.
	if changed := nextDefault.ApplyRestartOnlyFrom(nil); changed != nil {
		t.Fatalf("expected nil for nil base, got %v", changed)
	}

	// Whitespace-only edits on restart-only fields must not trigger restart_required.
	base, err := Parse([]byte(`
[server]
listen = ":8080"
host_proc = "/host/proc"
host_sys = "/host/sys"
host_root = "/host/root"
docker_socket = "/var/run/docker.sock"
`))
	if err != nil {
		t.Fatalf("Parse base: %v", err)
	}
	sameWithSpaces, err := Parse([]byte(`
[server]
listen = " :8080 "
host_proc = " /host/proc "
host_sys = " /host/sys "
host_root = " /host/root "
docker_socket = " /var/run/docker.sock "
display_name = "updated"
poll_interval_ms = 1500
self_container = "custom-self"
`))
	if err != nil {
		t.Fatalf("Parse sameWithSpaces: %v", err)
	}
	if changed := sameWithSpaces.ApplyRestartOnlyFrom(base); len(changed) != 0 {
		t.Fatalf("whitespace-only edits should not trigger restart_required, got %v", changed)
	}

	// Changing restart-only fields reverts them to base while preserving all hot-reloadable fields.
	modified, err := Parse([]byte(`
groups = ["Ops"]

[server]
listen = ":9999"
display_name = "new-host"
poll_interval_ms = 1200
host_proc = "/alt/proc"
host_sys = "/alt/sys"
host_root = "/alt/root"
docker_socket = "/alt/docker.sock"
self_container = "new-self"

[network]
primary_iface = "enp2s0"
vpn_iface = "wg0"

[[mounts]]
name = "Data"
path = "/mnt/data"

[[services]]
name = "Grafana"
group = "Ops"
container = "grafana"
port = 3000
`))
	if err != nil {
		t.Fatalf("Parse modified: %v", err)
	}

	got := modified.ApplyRestartOnlyFrom(base)
	want := []string{
		"server.listen",
		"server.host_proc",
		"server.host_sys",
		"server.host_root",
		"server.docker_socket",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("ApplyRestartOnlyFrom() = %v, want %v", got, want)
	}

	// Restart-only fields reverted to base.
	if modified.Server.Listen != ":8080" ||
		modified.Server.HostProc != "/host/proc" ||
		modified.Server.HostSys != "/host/sys" ||
		modified.Server.HostRoot != "/host/root" ||
		modified.Server.DockerSocket != "/var/run/docker.sock" {
		t.Errorf("restart-only fields were not reverted: %+v", modified.Server)
	}

	// Hot-reloadable fields preserved.
	if modified.Server.DisplayName != "new-host" ||
		modified.Server.PollIntervalMS != 1200 ||
		modified.Server.SelfContainer != "new-self" ||
		modified.Network.PrimaryIface != "enp2s0" ||
		modified.Network.VPNIface != "wg0" ||
		len(modified.Groups) != 1 || modified.Groups[0] != "Ops" ||
		len(modified.Mounts) != 1 || modified.Mounts[0].Path != "/mnt/data" ||
		len(modified.Services) != 1 || modified.Services[0].Container != "grafana" {
		t.Errorf("hot-reloadable fields were unexpectedly altered: %+v", modified)
	}
}
