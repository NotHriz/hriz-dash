package collector

import (
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/NotHriz/hriz-dash/internal/config"
)

// MountMetrics describes usage and mount-guard state for a configured path.
type MountMetrics struct {
	Name         string  `json:"name"`
	Path         string  `json:"path"`
	RequireMount bool    `json:"require_mount"`
	Mounted      bool    `json:"mounted"`
	TotalBytes   uint64  `json:"total_bytes"`
	UsedBytes    uint64  `json:"used_bytes"`
	FreeBytes    uint64  `json:"free_bytes"`
	UsedPercent  float64 `json:"used_percent"`
	Error        string  `json:"error,omitempty"`
}

// FSStats holds raw filesystem block counts returned by statfs.
type FSStats struct {
	BlockSize   uint64
	TotalBlocks uint64
	FreeBlocks  uint64
	AvailBlocks uint64
}

// StatfsFunc abstracts syscall.Statfs for deterministic unit and timeout tests.
type StatfsFunc func(targetPath string) (FSStats, error)

// StorageOptions configures watched mounts, host roots, and timeout bounds.
type StorageOptions struct {
	ProcRoot string
	HostRoot string
	Mounts   []config.MountConfig
	Statfs   StatfsFunc
	Timeout  time.Duration
}

// StorageCollector inspects /proc/1/mounts and filesystem capacity with a timeout guard.
type StorageCollector struct {
	procRoot string
	hostRoot string
	mounts   []config.MountConfig
	statfs   StatfsFunc
	timeout  time.Duration

	mu       sync.Mutex
	inflight map[string]bool
}

// NewStorageCollector initializes a StorageCollector with safe defaults.
func NewStorageCollector(opts StorageOptions) *StorageCollector {
	procRoot := resolveRoot(opts.ProcRoot, "/proc")
	hostRoot := resolveRoot(opts.HostRoot, "/")
	fn := opts.Statfs
	if fn == nil {
		fn = linuxStatfs
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	return &StorageCollector{
		procRoot: procRoot,
		hostRoot: hostRoot,
		mounts:   slices.Clone(opts.Mounts),
		statfs:   fn,
		timeout:  timeout,
		inflight: make(map[string]bool),
	}
}

// SetMounts atomically replaces the configured mount list without disturbing any
// in-flight hung-mount guards.
func (sc *StorageCollector) SetMounts(mounts []config.MountConfig) {
	cloned := slices.Clone(mounts)
	sc.mu.Lock()
	sc.mounts = cloned
	sc.mu.Unlock()
}

func linuxStatfs(targetPath string) (FSStats, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(targetPath, &st); err != nil {
		return FSStats{}, err
	}
	bsize := uint64(st.Bsize)
	if st.Bsize < 0 {
		bsize = 4096
	}
	return FSStats{
		BlockSize:   bsize,
		TotalBlocks: st.Blocks,
		FreeBlocks:  st.Bfree,
		AvailBlocks: st.Bavail,
	}, nil
}

// Collect checks mount presence and samples disk usage for each configured mount.
func (sc *StorageCollector) Collect() []MountMetrics {
	sc.mu.Lock()
	mounts := sc.mounts
	sc.mu.Unlock()

	if len(mounts) == 0 {
		return nil
	}
	mountSet, mountsErr := sc.readMountPoints()

	out := make([]MountMetrics, 0, len(mounts))
	for _, m := range mounts {
		cleanHostPath := path.Clean(m.Path)
		item := MountMetrics{
			Name:         m.Name,
			Path:         cleanHostPath,
			RequireMount: m.RequireMount,
		}

		if m.RequireMount {
			if mountsErr != nil {
				item.Mounted = false
				item.Error = "unable to read mount table"
				out = append(out, item)
				continue
			}
			if !mountSet[cleanHostPath] {
				item.Mounted = false
				out = append(out, item)
				continue
			}
		}

		target := filepath.Join(sc.hostRoot, filepath.FromSlash(cleanHostPath))
		fs, err := sc.statfsWithTimeout(target)
		if err != nil {
			item.Mounted = false
			item.Error = err.Error()
			out = append(out, item)
			continue
		}

		total := fs.TotalBlocks * fs.BlockSize
		free := fs.AvailBlocks * fs.BlockSize
		var usedBlocks uint64
		if fs.TotalBlocks >= fs.FreeBlocks {
			usedBlocks = fs.TotalBlocks - fs.FreeBlocks
		}
		used := usedBlocks * fs.BlockSize

		var pct float64
		denom := used + free
		if denom > 0 {
			pct = round1((float64(used) / float64(denom)) * 100.0)
		}

		item.Mounted = true
		item.TotalBytes = total
		item.UsedBytes = used
		item.FreeBytes = free
		item.UsedPercent = pct
		out = append(out, item)
	}
	return out
}

func (sc *StorageCollector) statfsWithTimeout(target string) (FSStats, error) {
	sc.mu.Lock()
	if sc.inflight[target] {
		sc.mu.Unlock()
		return FSStats{}, errors.New("statfs still in progress (mount hung)")
	}
	sc.inflight[target] = true
	sc.mu.Unlock()

	type res struct {
		fs  FSStats
		err error
	}
	ch := make(chan res, 1)
	go func() {
		fs, err := sc.statfs(target)
		sc.mu.Lock()
		delete(sc.inflight, target)
		sc.mu.Unlock()
		ch <- res{fs: fs, err: err}
	}()

	timer := time.NewTimer(sc.timeout)
	defer timer.Stop()

	select {
	case r := <-ch:
		return r.fs, r.err
	case <-timer.C:
		return FSStats{}, errors.New("statfs timed out")
	}
}

func (sc *StorageCollector) readMountPoints() (map[string]bool, error) {
	p := filepath.Join(sc.procRoot, "1", "mounts")
	b, err := os.ReadFile(p)
	if err != nil {
		b, err = os.ReadFile(filepath.Join(sc.procRoot, "mounts"))
		if err != nil {
			return nil, err
		}
	}
	set := make(map[string]bool)
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		mp := unescapeMountPath(fields[1])
		set[path.Clean(mp)] = true
	}
	return set, nil
}

var mountUnescaper = strings.NewReplacer(
	`\040`, " ",
	`\011`, "\t",
	`\012`, "\n",
	`\134`, `\`,
)

func unescapeMountPath(s string) string {
	return mountUnescaper.Replace(s)
}
