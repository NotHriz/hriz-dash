package config

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config represents the root TOML configuration for hriz-dash.
type Config struct {
	Groups   []string        `toml:"groups"`
	Server   ServerConfig    `toml:"server"`
	Network  NetworkConfig   `toml:"network"`
	Mounts   []MountConfig   `toml:"mounts"`
	Services []ServiceConfig `toml:"services"`
}

// ServerConfig holds HTTP server and host filesystem mount roots.
type ServerConfig struct {
	Listen         string `toml:"listen"`
	DisplayName    string `toml:"display_name"`
	PollIntervalMS int    `toml:"poll_interval_ms"`
	HostProc       string `toml:"host_proc"`
	HostSys        string `toml:"host_sys"`
	HostRoot       string `toml:"host_root"`
	DockerSocket   string `toml:"docker_socket"`
	SelfContainer  string `toml:"self_container"`
}

// NetworkConfig specifies primary LAN/Wi-Fi and VPN interfaces to monitor.
type NetworkConfig struct {
	PrimaryIface string `toml:"primary_iface"`
	VPNIface     string `toml:"vpn_iface"`
}

// MountConfig defines a filesystem mount point to inspect and guard.
type MountConfig struct {
	Name         string `toml:"name"`
	Path         string `toml:"path"`
	RequireMount bool   `toml:"require_mount"`
}

// ServiceConfig defines a dashboard service tile and optional Docker container binding.
type ServiceConfig struct {
	Name         string `toml:"name"`
	Group        string `toml:"group"`
	Container    string `toml:"container"`
	Port         int    `toml:"port"`
	URL          string `toml:"url"`
	Tag          string `toml:"tag"`
	AllowActions *bool  `toml:"allow_actions"`
}

// ActionsAllowed returns whether Start/Stop/Restart controls are permitted (default true).
func (s ServiceConfig) ActionsAllowed() bool {
	if s.AllowActions == nil {
		return true
	}
	return *s.AllowActions
}

// OrderedGroups returns explicit groups followed by any implicit groups referenced by services.
func (c *Config) OrderedGroups() []string {
	seen := make(map[string]bool, len(c.Groups)+len(c.Services))
	out := make([]string, 0, len(c.Groups)+2)
	for _, g := range c.Groups {
		g = strings.TrimSpace(g)
		if g != "" && !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	for _, svc := range c.Services {
		g := svc.Group
		if g != "" && !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	return out
}

// Load reads and validates a TOML configuration file from disk.
func Load(filePath string) (*Config, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, err
	}
	return Parse(data)
}

const (
	defaultListen       = ":8080"
	defaultHostProc     = "/host/proc"
	defaultHostSys      = "/host/sys"
	defaultHostRoot     = "/host/root"
	defaultDockerSocket = "/var/run/docker.sock"
)

// Parse decodes and validates TOML configuration bytes.
func Parse(data []byte) (*Config, error) {
	cfg := &Config{
		Server: ServerConfig{
			Listen:         defaultListen,
			PollIntervalMS: 2500,
			HostProc:       defaultHostProc,
			HostSys:        defaultHostSys,
			HostRoot:       defaultHostRoot,
			DockerSocket:   defaultDockerSocket,
		},
	}

	meta, err := toml.Decode(string(data), cfg)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		return nil, fmt.Errorf("unknown configuration key %q", undecoded[0].String())
	}

	if err := cfg.validateAndNormalize(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func normalizeOrDefault(val, fallback string) string {
	val = strings.TrimSpace(val)
	if val == "" {
		return fallback
	}
	return val
}

// ApplyRestartOnlyFrom enforces immutability of restart-only server settings by reverting any
// modified restart-only fields on c back to base's normalized values. It returns the changed
// dotted TOML key names in deterministic order (or nil if none changed or base is nil).
func (c *Config) ApplyRestartOnlyFrom(base *Config) []string {
	if c == nil || base == nil {
		return nil
	}

	type fieldCheck struct {
		key      string
		cur      *string
		baseVal  string
		fallback string
	}

	checks := []fieldCheck{
		{key: "server.listen", cur: &c.Server.Listen, baseVal: base.Server.Listen, fallback: defaultListen},
		{key: "server.host_proc", cur: &c.Server.HostProc, baseVal: base.Server.HostProc, fallback: defaultHostProc},
		{key: "server.host_sys", cur: &c.Server.HostSys, baseVal: base.Server.HostSys, fallback: defaultHostSys},
		{key: "server.host_root", cur: &c.Server.HostRoot, baseVal: base.Server.HostRoot, fallback: defaultHostRoot},
		{key: "server.docker_socket", cur: &c.Server.DockerSocket, baseVal: base.Server.DockerSocket, fallback: defaultDockerSocket},
	}

	var changed []string
	for _, fc := range checks {
		want := normalizeOrDefault(fc.baseVal, fc.fallback)
		got := normalizeOrDefault(*fc.cur, fc.fallback)
		if got != want {
			*fc.cur = want
			changed = append(changed, fc.key)
		} else {
			*fc.cur = want
		}
	}
	return changed
}

func (c *Config) validateAndNormalize() error {
	c.Server.Listen = normalizeOrDefault(c.Server.Listen, defaultListen)
	c.Server.DisplayName = strings.TrimSpace(c.Server.DisplayName)
	c.Server.SelfContainer = strings.TrimPrefix(strings.TrimSpace(c.Server.SelfContainer), "/")
	if c.Server.PollIntervalMS < 500 {
		return fmt.Errorf("server.poll_interval_ms must be >= 500 (got %d)", c.Server.PollIntervalMS)
	}
	c.Server.HostProc = normalizeOrDefault(c.Server.HostProc, defaultHostProc)
	c.Server.HostSys = normalizeOrDefault(c.Server.HostSys, defaultHostSys)
	c.Server.HostRoot = normalizeOrDefault(c.Server.HostRoot, defaultHostRoot)
	c.Server.DockerSocket = normalizeOrDefault(c.Server.DockerSocket, defaultDockerSocket)
	c.Network.PrimaryIface = strings.TrimSpace(c.Network.PrimaryIface)
	c.Network.VPNIface = strings.TrimSpace(c.Network.VPNIface)

	mountPaths := make(map[string]bool, len(c.Mounts))
	for i := range c.Mounts {
		m := &c.Mounts[i]
		m.Name = strings.TrimSpace(m.Name)
		m.Path = strings.TrimSpace(m.Path)
		if m.Name == "" {
			return fmt.Errorf("mounts[%d]: mount name is required", i)
		}
		if !strings.HasPrefix(m.Path, "/") {
			return fmt.Errorf("mounts[%d] (%s): path %q must be an absolute path", i, m.Name, m.Path)
		}
		m.Path = path.Clean(m.Path)
		if mountPaths[m.Path] {
			return fmt.Errorf("mounts[%d] (%s): duplicate mount path %q", i, m.Name, m.Path)
		}
		mountPaths[m.Path] = true
	}

	containers := make(map[string]bool, len(c.Services))
	for i := range c.Services {
		s := &c.Services[i]
		s.Name = strings.TrimSpace(s.Name)
		s.Group = strings.TrimSpace(s.Group)
		s.Container = strings.TrimPrefix(strings.TrimSpace(s.Container), "/")
		s.URL = strings.TrimSpace(s.URL)
		s.Tag = strings.TrimSpace(s.Tag)

		if s.Name == "" {
			return fmt.Errorf("services[%d]: service name is required", i)
		}
		if s.Group == "" {
			s.Group = "Services"
		}
		if s.Port < 0 || s.Port > 65535 {
			return fmt.Errorf("services[%d] (%s): invalid port %d", i, s.Name, s.Port)
		}
		if s.Port > 0 && s.URL != "" {
			return fmt.Errorf("services[%d] (%s): cannot specify both port and url", i, s.Name)
		}
		if s.URL != "" {
			u, err := url.Parse(s.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("services[%d] (%s): url %q must use http or https with a valid host", i, s.Name, s.URL)
			}
		}
		if s.Container != "" {
			if containers[s.Container] {
				return fmt.Errorf("services[%d] (%s): duplicate container %q", i, s.Name, s.Container)
			}
			containers[s.Container] = true
		}
	}

	return nil
}
