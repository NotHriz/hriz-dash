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

// Parse decodes and validates TOML configuration bytes.
func Parse(data []byte) (*Config, error) {
	cfg := &Config{
		Server: ServerConfig{
			Listen:         ":8080",
			PollIntervalMS: 2500,
			HostProc:       "/host/proc",
			HostSys:        "/host/sys",
			HostRoot:       "/host/root",
			DockerSocket:   "/var/run/docker.sock",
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

func (c *Config) validateAndNormalize() error {
	c.Server.Listen = strings.TrimSpace(c.Server.Listen)
	if c.Server.Listen == "" {
		c.Server.Listen = ":8080"
	}
	if c.Server.PollIntervalMS < 500 {
		return fmt.Errorf("server.poll_interval_ms must be >= 500 (got %d)", c.Server.PollIntervalMS)
	}
	if strings.TrimSpace(c.Server.HostProc) == "" {
		c.Server.HostProc = "/host/proc"
	}
	if strings.TrimSpace(c.Server.HostSys) == "" {
		c.Server.HostSys = "/host/sys"
	}
	if strings.TrimSpace(c.Server.HostRoot) == "" {
		c.Server.HostRoot = "/host/root"
	}
	if strings.TrimSpace(c.Server.DockerSocket) == "" {
		c.Server.DockerSocket = "/var/run/docker.sock"
	}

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
