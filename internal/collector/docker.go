package collector

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	dockerAPIVersion  = "v1.44"
	statsConcurrency  = 8
	defaultReqTimeout = 2 * time.Second
	actionReqTimeout  = 15 * time.Second
)

var mountinfoContainerIDRe = regexp.MustCompile(`/docker/containers/([0-9a-f]{64})/`)

// ContainerMetrics represents a single Docker container's state and resource usage.
type ContainerMetrics struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Image      string  `json:"image"`
	State      string  `json:"state"`
	Status     string  `json:"status"`
	CPUPercent float64 `json:"cpu_percent"`
	MemBytes   uint64  `json:"mem_bytes"`
	MemLimit   uint64  `json:"mem_limit_bytes"`
	IsSelf     bool    `json:"is_self"`
	StatsOK    bool    `json:"stats_ok"`
}

// DockerOptions configures the Unix-socket Docker Engine client and self-detection.
type DockerOptions struct {
	SocketPath    string
	SelfContainer string
	Hostname      string
	MountInfoPath string
	StatsTimeout  time.Duration
	ActionTimeout time.Duration
}

type cpuSample struct {
	totalUsage  uint64
	systemUsage uint64
}

// DockerClient communicates with the Docker Engine API over a Unix domain socket.
type DockerClient struct {
	selfContainer string
	hostname      string
	selfID        string
	statsTimeout  time.Duration
	actionTimeout time.Duration
	httpClient    *http.Client

	mu      sync.Mutex
	prevCPU map[string]cpuSample
}

// NewDockerClient creates a DockerClient using raw HTTP over a Unix socket.
func NewDockerClient(opts DockerOptions) *DockerClient {
	socketPath := strings.TrimSpace(opts.SocketPath)
	if socketPath == "" {
		socketPath = "/var/run/docker.sock"
	}
	hostname := strings.TrimSpace(opts.Hostname)
	if hostname == "" {
		if h, err := os.Hostname(); err == nil {
			hostname = strings.TrimSpace(h)
		}
	}
	mountInfoPath := strings.TrimSpace(opts.MountInfoPath)
	if mountInfoPath == "" {
		mountInfoPath = "/proc/self/mountinfo"
	}
	selfName := strings.TrimSpace(opts.SelfContainer)
	if selfName == "" {
		selfName = strings.TrimSpace(os.Getenv("DASH_SELF_CONTAINER"))
	}
	statsTimeout := opts.StatsTimeout
	if statsTimeout <= 0 {
		statsTimeout = defaultReqTimeout
	}
	actionTimeout := opts.ActionTimeout
	if actionTimeout <= 0 {
		actionTimeout = actionReqTimeout
	}

	dialer := &net.Dialer{Timeout: statsTimeout}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     30 * time.Second,
	}

	return &DockerClient{
		selfContainer: strings.TrimPrefix(selfName, "/"),
		hostname:      strings.ToLower(hostname),
		selfID:        detectSelfIDFromMountInfo(mountInfoPath),
		statsTimeout:  statsTimeout,
		actionTimeout: actionTimeout,
		httpClient:    &http.Client{Transport: transport},
		prevCPU:       make(map[string]cpuSample),
	}
}

type dockerContainerJSON struct {
	ID     string   `json:"Id"`
	Names  []string `json:"Names"`
	Image  string   `json:"Image"`
	State  string   `json:"State"`
	Status string   `json:"Status"`
}

type dockerStatsJSON struct {
	CPUStats struct {
		CPUUsage struct {
			TotalUsage  uint64   `json:"total_usage"`
			PercpuUsage []uint64 `json:"percpu_usage"`
		} `json:"cpu_usage"`
		SystemCPUUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs     uint32 `json:"online_cpus"`
	} `json:"cpu_stats"`
	MemoryStats struct {
		Usage uint64 `json:"usage"`
		Limit uint64 `json:"limit"`
		Stats struct {
			InactiveFile uint64 `json:"inactive_file"`
		} `json:"stats"`
	} `json:"memory_stats"`
}

// SetSelfContainer updates Layer-3 self-container protection live.
// When name is empty, it falls back to the DASH_SELF_CONTAINER environment variable.
func (dc *DockerClient) SetSelfContainer(name string) {
	selfName := strings.TrimSpace(name)
	if selfName == "" {
		selfName = strings.TrimSpace(os.Getenv("DASH_SELF_CONTAINER"))
	}
	selfName = strings.TrimPrefix(selfName, "/")

	dc.mu.Lock()
	dc.selfContainer = selfName
	dc.mu.Unlock()
}

// IsSelf reports whether a container matches any of the 3 self-protection layers:
// (1) container ID prefix matches os.Hostname(),
// (2) /proc/self/mountinfo exposes /docker/containers/<64-hex-id>/,
// (3) container name matches self_container config or DASH_SELF_CONTAINER env.
func (dc *DockerClient) IsSelf(id, name string) bool {
	idLower := strings.ToLower(id)
	cleanName := strings.TrimPrefix(strings.TrimSpace(name), "/")

	// Layer 1: hostname prefix match (require >= 12 hex chars to avoid false positives).
	if len(dc.hostname) >= 12 && isHex(dc.hostname) && strings.HasPrefix(idLower, dc.hostname) {
		return true
	}
	// Layer 2: full container ID extracted from /proc/self/mountinfo.
	if dc.selfID != "" && strings.HasPrefix(idLower, dc.selfID) {
		return true
	}
	// Layer 3: explicit configured self container name.
	dc.mu.Lock()
	selfContainer := dc.selfContainer
	dc.mu.Unlock()
	if selfContainer != "" && cleanName == selfContainer {
		return true
	}
	return false
}

// Collect lists all containers and fetches one-shot stats concurrently for running containers.
func (dc *DockerClient) Collect(ctx context.Context) ([]ContainerMetrics, error) {
	list, err := dc.listContainers(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]ContainerMetrics, len(list))
	runningIdx := make([]int, 0, len(list))
	aliveIDs := make(map[string]bool, len(list))

	for i, c := range list {
		name := primaryContainerName(c.Names, c.ID)
		state := strings.ToLower(c.State)
		shortID := c.ID
		if len(shortID) > 12 {
			shortID = shortID[:12]
		}
		out[i] = ContainerMetrics{
			ID:     shortID,
			Name:   name,
			Image:  c.Image,
			State:  state,
			Status: c.Status,
			IsSelf: dc.IsSelf(c.ID, name),
		}
		if state == "running" {
			runningIdx = append(runningIdx, i)
			aliveIDs[c.ID] = true
		}
	}

	// Fetch stats in parallel with a bounded worker pool and per-request timeout.
	if len(runningIdx) > 0 {
		sem := make(chan struct{}, statsConcurrency)
		var wg sync.WaitGroup
		for _, idx := range runningIdx {
			wg.Add(1)
			go func(pos int, fullID string) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				cpuPct, memUsed, memLimit, ok := dc.fetchOneShotStats(ctx, fullID)
				if ok {
					out[pos].CPUPercent = cpuPct
					out[pos].MemBytes = memUsed
					out[pos].MemLimit = memLimit
					out[pos].StatsOK = true
				}
			}(idx, list[idx].ID)
		}
		wg.Wait()
	}

	// Prune delta cache for stopped or removed containers so memory stays bounded.
	dc.mu.Lock()
	for id := range dc.prevCPU {
		if !aliveIDs[id] {
			delete(dc.prevCPU, id)
		}
	}
	dc.mu.Unlock()

	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// ErrSelfProtected is returned when an action targets the dashboard's own container.
var ErrSelfProtected = fmt.Errorf("cannot control the dashboard container itself")

// ErrContainerNotFound is returned when no Docker container matches the requested name.
var ErrContainerNotFound = fmt.Errorf("container not found")

// Action performs start, stop, or restart on a named Docker container.
func (dc *DockerClient) Action(ctx context.Context, name, action string) error {
	switch action {
	case "start", "stop", "restart":
	default:
		return fmt.Errorf("unsupported action %q", action)
	}

	cleanName := strings.TrimPrefix(strings.TrimSpace(name), "/")
	if cleanName == "" {
		return ErrContainerNotFound
	}

	list, err := dc.listContainers(ctx)
	if err != nil {
		return err
	}

	var match *dockerContainerJSON
	for i := range list {
		if primaryContainerName(list[i].Names, list[i].ID) == cleanName {
			match = &list[i]
			break
		}
	}
	if match == nil {
		return ErrContainerNotFound
	}
	if dc.IsSelf(match.ID, cleanName) {
		return ErrSelfProtected
	}

	reqCtx, cancel := context.WithTimeout(ctx, dc.actionTimeout)
	defer cancel()

	endpoint := fmt.Sprintf("http://docker/%s/containers/%s/%s", dockerAPIVersion, url.PathEscape(match.ID), action)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := dc.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("docker %s %s: %w", action, cleanName, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	// Docker returns 204 No Content on success and 304 Not Modified when already in desired state.
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotModified {
		return nil
	}
	return fmt.Errorf("docker %s %s returned HTTP %d", action, cleanName, resp.StatusCode)
}

func (dc *DockerClient) listContainers(ctx context.Context) ([]dockerContainerJSON, error) {
	reqCtx, cancel := context.WithTimeout(ctx, dc.statsTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, fmt.Sprintf("http://docker/%s/containers/json?all=1", dockerAPIVersion), nil)
	if err != nil {
		return nil, err
	}
	resp, err := dc.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker unavailable: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("docker list returned HTTP %d", resp.StatusCode)
	}
	var list []dockerContainerJSON
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, fmt.Errorf("decode docker container list: %w", err)
	}
	return list, nil
}

func (dc *DockerClient) fetchOneShotStats(ctx context.Context, id string) (cpuPct float64, memUsed, memLimit uint64, ok bool) {
	reqCtx, cancel := context.WithTimeout(ctx, dc.statsTimeout)
	defer cancel()

	endpoint := fmt.Sprintf("http://docker/%s/containers/%s/stats?stream=false&one-shot=true", dockerAPIVersion, url.PathEscape(id))
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, 0, 0, false
	}
	resp, err := dc.httpClient.Do(req)
	if err != nil {
		return 0, 0, 0, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, 0, 0, false
	}

	var st dockerStatsJSON
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return 0, 0, 0, false
	}

	// cgroup v2 formula matching `docker stats`: usage - inactive_file
	usage := st.MemoryStats.Usage
	inactive := st.MemoryStats.Stats.InactiveFile
	if usage > inactive {
		memUsed = usage - inactive
	}
	memLimit = st.MemoryStats.Limit

	onlineCPUs := float64(st.CPUStats.OnlineCPUs)
	if onlineCPUs == 0 {
		onlineCPUs = float64(len(st.CPUStats.CPUUsage.PercpuUsage))
	}
	if onlineCPUs == 0 {
		onlineCPUs = 1
	}

	cur := cpuSample{
		totalUsage:  st.CPUStats.CPUUsage.TotalUsage,
		systemUsage: st.CPUStats.SystemCPUUsage,
	}

	dc.mu.Lock()
	prev, hasPrev := dc.prevCPU[id]
	dc.prevCPU[id] = cur
	dc.mu.Unlock()

	if hasPrev && cur.totalUsage >= prev.totalUsage && cur.systemUsage > prev.systemUsage {
		cpuDelta := float64(cur.totalUsage - prev.totalUsage)
		sysDelta := float64(cur.systemUsage - prev.systemUsage)
		cpuPct = round1(math.Min(100.0*onlineCPUs, (cpuDelta/sysDelta)*onlineCPUs*100.0))
	}

	return cpuPct, memUsed, memLimit, true
}

func primaryContainerName(names []string, fallbackID string) string {
	for _, n := range names {
		trimmed := strings.TrimPrefix(strings.TrimSpace(n), "/")
		if trimmed != "" {
			return trimmed
		}
	}
	if len(fallbackID) > 12 {
		return fallbackID[:12]
	}
	return fallbackID
}

func detectSelfIDFromMountInfo(mountInfoPath string) string {
	f, err := os.Open(mountInfoPath)
	if err != nil {
		return ""
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if m := mountinfoContainerIDRe.FindStringSubmatch(scanner.Text()); len(m) == 2 {
			return strings.ToLower(m[1])
		}
	}
	return ""
}

func isHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}
