package collector

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NotHriz/hriz-dash/internal/config"
)

func TestStorageCollectorMountedAndUnmountedGuard(t *testing.T) {
	dir := t.TempDir()
	procRoot := filepath.Join(dir, "proc")
	hostRoot := filepath.Join(dir, "hostroot")
	if err := os.MkdirAll(hostRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	writeFixture(t, procRoot, "1/mounts",
		"/dev/sda2 / ext4 rw,relatime 0 0\n"+
			"/dev/sdb1 /mnt/media ext4 rw,relatime 0 0\n"+
			"/dev/sdc1 /mnt/usb\\040drive exfat rw,relatime 0 0\n")

	var mu sync.Mutex
	calls := make(map[string]int)

	fakeStatfs := func(target string) (FSStats, error) {
		mu.Lock()
		calls[filepath.ToSlash(target)]++
		mu.Unlock()

		switch filepath.ToSlash(target) {
		case filepath.ToSlash(hostRoot):
			return FSStats{
				BlockSize:   4096,
				TotalBlocks: 55000000, // ~225 GB
				FreeBlocks:  50500000,
				AvailBlocks: 48000000,
			}, nil
		case filepath.ToSlash(filepath.Join(hostRoot, "mnt", "media")):
			return FSStats{
				BlockSize:   4096,
				TotalBlocks: 240000000, // ~983 GB
				FreeBlocks:  201500000,
				AvailBlocks: 189500000,
			}, nil
		case filepath.ToSlash(filepath.Join(hostRoot, "mnt", "usb drive")):
			return FSStats{
				BlockSize:   4096,
				TotalBlocks: 1000,
				FreeBlocks:  500,
				AvailBlocks: 500,
			}, nil
		default:
			t.Fatalf("unexpected statfs target: %s", target)
			return FSStats{}, nil
		}
	}

	mounts := []config.MountConfig{
		{Name: "Root", Path: "/", RequireMount: false},
		{Name: "Media", Path: "/mnt/media", RequireMount: true},
		{Name: "USB", Path: "/mnt/usb drive", RequireMount: true},
	}

	sc := NewStorageCollector(StorageOptions{
		ProcRoot: procRoot,
		HostRoot: hostRoot,
		Mounts:   mounts,
		Statfs:   fakeStatfs,
		Timeout:  200 * time.Millisecond,
	})

	// Case 1: All mounted
	got := sc.Collect()
	if len(got) != 3 {
		t.Fatalf("len(got) = %d, want 3", len(got))
	}
	if !got[0].Mounted || !got[1].Mounted || !got[2].Mounted {
		t.Fatalf("expected all 3 mounts to report Mounted=true, got: %+v", got)
	}
	if math.Abs(got[2].UsedPercent-50.0) > 0.1 {
		t.Errorf("USB UsedPercent = %.1f, want 50.0", got[2].UsedPercent)
	}

	// Case 2: Simulate /mnt/media USB drive unplug (absent from /proc/1/mounts).
	// Mount guard MUST flag Mounted=false without calling statfs on /mnt/media.
	mu.Lock()
	beforeMediaCalls := calls[filepath.ToSlash(filepath.Join(hostRoot, "mnt", "media"))]
	mu.Unlock()

	writeFixture(t, procRoot, "1/mounts", "/dev/sda2 / ext4 rw,relatime 0 0\n")

	gotUnmounted := sc.Collect()
	if !gotUnmounted[0].Mounted {
		t.Errorf("Root should remain Mounted=true when /mnt/media disconnects")
	}
	if gotUnmounted[1].Mounted {
		t.Fatalf("expected /mnt/media Mounted=false when absent from /proc/1/mounts")
	}
	if gotUnmounted[1].TotalBytes != 0 || gotUnmounted[1].FreeBytes != 0 {
		t.Errorf("expected zeroed byte metrics when unmounted, got %+v", gotUnmounted[1])
	}

	mu.Lock()
	afterMediaCalls := calls[filepath.ToSlash(filepath.Join(hostRoot, "mnt", "media"))]
	mu.Unlock()
	if afterMediaCalls != beforeMediaCalls {
		t.Fatalf("statfs must NOT be called when require_mount check fails (calls went %d -> %d)", beforeMediaCalls, afterMediaCalls)
	}
}

func TestStorageCollectorTimeoutOnHungDrive(t *testing.T) {
	dir := t.TempDir()
	procRoot := filepath.Join(dir, "proc")
	hostRoot := filepath.Join(dir, "hostroot")
	if err := os.MkdirAll(hostRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	writeFixture(t, procRoot, "1/mounts", "/dev/sdb1 /mnt/hung ext4 rw 0 0\n")

	blockCh := make(chan struct{})
	defer close(blockCh)

	sc := NewStorageCollector(StorageOptions{
		ProcRoot: procRoot,
		HostRoot: hostRoot,
		Mounts: []config.MountConfig{
			{Name: "Hung", Path: "/mnt/hung", RequireMount: true},
		},
		Statfs: func(string) (FSStats, error) {
			<-blockCh
			return FSStats{}, nil
		},
		Timeout: 40 * time.Millisecond,
	})

	start := time.Now()
	got := sc.Collect()
	elapsed := time.Since(start)

	if elapsed > 500*time.Millisecond {
		t.Fatalf("Collect took %v, expected prompt timeout", elapsed)
	}
	if len(got) != 1 || got[0].Mounted || got[0].Error == "" {
		t.Fatalf("expected Mounted=false with timeout error, got %+v", got)
	}
}

func TestStorageCollectorSetMountsPreservesInflightAndRaceSafe(t *testing.T) {
	dir := t.TempDir()
	procRoot := filepath.Join(dir, "proc")
	hostRoot := filepath.Join(dir, "hostroot")
	if err := os.MkdirAll(hostRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	writeFixture(t, procRoot, "1/mounts",
		"/dev/sda2 / ext4 rw 0 0\n"+
			"/dev/sdb1 /mnt/hung ext4 rw 0 0\n"+
			"/dev/sdc1 /mnt/extra ext4 rw 0 0\n")

	blockCh := make(chan struct{})
	defer close(blockCh)

	var mu sync.Mutex
	hungCalls := 0

	hungTarget := filepath.Join(hostRoot, "mnt", "hung")
	sc := NewStorageCollector(StorageOptions{
		ProcRoot: procRoot,
		HostRoot: hostRoot,
		Mounts: []config.MountConfig{
			{Name: "Hung", Path: "/mnt/hung", RequireMount: true},
		},
		Statfs: func(target string) (FSStats, error) {
			if target == hungTarget {
				mu.Lock()
				hungCalls++
				mu.Unlock()
				<-blockCh
				return FSStats{}, nil
			}
			return FSStats{
				BlockSize:   4096,
				TotalBlocks: 1000,
				FreeBlocks:  600,
				AvailBlocks: 600,
			}, nil
		},
		Timeout: 30 * time.Millisecond,
	})

	// First Collect triggers the hung statfs and marks hungTarget inflight.
	first := sc.Collect()
	if len(first) != 1 || first[0].Mounted || first[0].Error == "" {
		t.Fatalf("expected hung mount timeout, got %+v", first)
	}

	// Reload mounts to include /mnt/hung AND /mnt/extra.
	sc.SetMounts([]config.MountConfig{
		{Name: "Hung", Path: "/mnt/hung", RequireMount: true},
		{Name: "Extra", Path: "/mnt/extra", RequireMount: true},
	})

	// Second Collect must still see /mnt/hung guarded by inflight (no second statfs call)
	// while /mnt/extra succeeds immediately.
	second := sc.Collect()
	if len(second) != 2 {
		t.Fatalf("len(second) = %d, want 2", len(second))
	}
	if second[0].Mounted || !strings.Contains(second[0].Error, "still in progress") {
		t.Errorf("expected hung mount to remain inflight-guarded, got %+v", second[0])
	}
	if !second[1].Mounted || second[1].Name != "Extra" {
		t.Errorf("expected Extra mount to be active after SetMounts, got %+v", second[1])
	}

	mu.Lock()
	gotHungCalls := hungCalls
	mu.Unlock()
	if gotHungCalls != 1 {
		t.Errorf("hung mount statfs called %d times, want 1", gotHungCalls)
	}

	// Concurrent SetMounts + Collect under -race using non-blocking mounts.
	sc.SetMounts([]config.MountConfig{{Name: "Root", Path: "/", RequireMount: false}})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if j%2 == 0 {
					sc.SetMounts([]config.MountConfig{
						{Name: "Root", Path: "/", RequireMount: false},
						{Name: "Extra", Path: "/mnt/extra", RequireMount: true},
					})
				} else {
					sc.SetMounts([]config.MountConfig{
						{Name: "Root", Path: "/", RequireMount: false},
					})
				}
				_ = sc.Collect()
			}
		}()
	}
	wg.Wait()
}
