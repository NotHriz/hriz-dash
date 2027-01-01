package collector

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func startMockDockerServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	sockDir := t.TempDir()
	sockPath := filepath.Join(sockDir, "docker.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix %s: %v", sockPath, err)
	}
	srv := &http.Server{Handler: handler}
	go func() {
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return sockPath
}

func TestDockerClientCollectDeltaStatsAndUnlisted(t *testing.T) {
	var mu sync.Mutex
	sample := 0
	var lastStatsQuery string

	idMedia := "1111111111112222222222223333333333334444444444445555555555556666"
	idExtra := "abcdefabcdef1234567890abcdef1234567890abcdef1234567890abcdef1234"
	idStopped := "9999999999998888888888887777777777776666666666665555555555554444"

	mux := http.NewServeMux()
	mux.HandleFunc("/v1.44/containers/json", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("all") != "1" {
			t.Errorf("expected all=1 query param, got %q", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode([]dockerContainerJSON{
			{ID: idMedia, Names: []string{"/jellyfin"}, Image: "jellyfin/jellyfin", State: "running", Status: "Up 3 days"},
			{ID: idExtra, Names: []string{"/extra-app"}, Image: "busybox", State: "running", Status: "Up 1 hour"},
			{ID: idStopped, Names: []string{"/old-box"}, Image: "alpine", State: "exited", Status: "Exited (0) 2 hours ago"},
		})
	})
	mux.HandleFunc("/v1.44/containers/"+idMedia+"/stats", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastStatsQuery = r.URL.RawQuery
		s := sample
		mu.Unlock()
		var st dockerStatsJSON
		st.CPUStats.OnlineCPUs = 2
		st.MemoryStats.Usage = 500 * 1024 * 1024
		st.MemoryStats.Stats.InactiveFile = 100 * 1024 * 1024 // expected RAM = 400 MiB
		st.MemoryStats.Limit = 2 * 1024 * 1024 * 1024
		if s == 0 {
			st.CPUStats.CPUUsage.TotalUsage = 1000
			st.CPUStats.SystemCPUUsage = 10000
		} else {
			// delta CPU = 250, delta system = 2000, onlineCPUs = 2 => (250/2000)*2*100 = 25.0%
			st.CPUStats.CPUUsage.TotalUsage = 1250
			st.CPUStats.SystemCPUUsage = 12000
		}
		_ = json.NewEncoder(w).Encode(st)
	})
	mux.HandleFunc("/v1.44/containers/"+idExtra+"/stats", func(w http.ResponseWriter, r *http.Request) {
		var st dockerStatsJSON
		st.CPUStats.OnlineCPUs = 2
		st.MemoryStats.Usage = 64 * 1024 * 1024
		st.MemoryStats.Stats.InactiveFile = 80 * 1024 * 1024 // clamped to 0
		_ = json.NewEncoder(w).Encode(st)
	})

	sock := startMockDockerServer(t, mux)
	dc := NewDockerClient(DockerOptions{
		SocketPath:    sock,
		Hostname:      "abcdefabcdef", // layer 1 matches idExtra
		MountInfoPath: filepath.Join(t.TempDir(), "missing"),
	})

	// First tick primes delta cache (CPU = 0%).
	first, err := dc.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect #1 error: %v", err)
	}
	if len(first) != 3 {
		t.Fatalf("len = %d, want 3", len(first))
	}
	mu.Lock()
	q := lastStatsQuery
	sample = 1
	mu.Unlock()
	if !strings.Contains(q, "stream=false") || !strings.Contains(q, "one-shot=true") {
		t.Errorf("stats query = %q, want stream=false&one-shot=true", q)
	}

	// Second tick computes delta CPU %.
	second, err := dc.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect #2 error: %v", err)
	}
	byName := make(map[string]ContainerMetrics)
	for _, c := range second {
		byName[c.Name] = c
	}

	jf := byName["jellyfin"]
	if math.Abs(jf.CPUPercent-25.0) > 0.01 {
		t.Errorf("jellyfin CPUPercent = %.2f, want 25.0", jf.CPUPercent)
	}
	if jf.MemBytes != 400*1024*1024 {
		t.Errorf("jellyfin MemBytes = %d, want %d", jf.MemBytes, 400*1024*1024)
	}
	if jf.IsSelf {
		t.Errorf("jellyfin should not be marked IsSelf")
	}

	ex := byName["extra-app"]
	if !ex.IsSelf {
		t.Errorf("extra-app should be marked IsSelf via hostname prefix")
	}
	if ex.MemBytes != 0 {
		t.Errorf("extra-app MemBytes should clamp to 0 when inactive_file > usage, got %d", ex.MemBytes)
	}

	old := byName["old-box"]
	if old.State != "exited" || old.StatsOK {
		t.Errorf("old-box expected exited with StatsOK=false, got %+v", old)
	}
}

func TestDockerClientSelfDetectionAllThreeLayers(t *testing.T) {
	idMount := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	idHost := "cafebabecafecafebabecafecafebabecafecafebabecafecafebabecafebabe"
	idName := "1234567890abcdef1234567890abcdef1234567890abcdef1234567890abcdef"
	idOther := "0000000000000000000000000000000000000000000000000000000000000001"

	mountInfo := filepath.Join(t.TempDir(), "mountinfo")
	content := "123 45 8:1 /var/lib/docker/containers/" + idMount + "/hostname /etc/hostname rw - ext4 /dev/sda1 rw\n"
	if err := os.WriteFile(mountInfo, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	dc := NewDockerClient(DockerOptions{
		Hostname:      "cafebabecafe",
		SelfContainer: "my-dash",
		MountInfoPath: mountInfo,
	})

	if !dc.IsSelf(idHost, "foo") {
		t.Error("Layer 1 (hostname prefix) failed to detect self")
	}
	if !dc.IsSelf(idMount, "bar") {
		t.Error("Layer 2 (mountinfo container ID) failed to detect self")
	}
	if !dc.IsSelf(idName, "my-dash") {
		t.Error("Layer 3 (configured name) failed to detect self")
	}
	if dc.IsSelf(idOther, "jellyfin") {
		t.Error("unrelated container wrongly flagged as self")
	}
}

func TestDockerClientActionDispatchAndSelfBlock(t *testing.T) {
	idSelf := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	idApp := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	var gotAction string
	mux := http.NewServeMux()
	mux.HandleFunc("/v1.44/containers/json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]dockerContainerJSON{
			{ID: idSelf, Names: []string{"/hriz-dash"}, State: "running"},
			{ID: idApp, Names: []string{"/flaresolverr"}, State: "running"},
		})
	})
	mux.HandleFunc("/v1.44/containers/"+idApp+"/restart", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		gotAction = "restart"
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/v1.44/containers/"+idApp+"/stop", func(w http.ResponseWriter, r *http.Request) {
		gotAction = "stop"
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/v1.44/containers/"+idApp+"/start", func(w http.ResponseWriter, r *http.Request) {
		gotAction = "start"
		w.WriteHeader(http.StatusNoContent)
	})

	sock := startMockDockerServer(t, mux)
	dc := NewDockerClient(DockerOptions{
		SocketPath:    sock,
		SelfContainer: "hriz-dash",
		Hostname:      "not-a-hex-id",
		MountInfoPath: filepath.Join(t.TempDir(), "missing"),
	})

	if err := dc.Action(context.Background(), "hriz-dash", "stop"); !errors.Is(err, ErrSelfProtected) {
		t.Fatalf("expected ErrSelfProtected, got %v", err)
	}
	if err := dc.Action(context.Background(), "missing", "restart"); !errors.Is(err, ErrContainerNotFound) {
		t.Fatalf("expected ErrContainerNotFound, got %v", err)
	}
	for _, act := range []string{"start", "stop", "restart"} {
		if err := dc.Action(context.Background(), "flaresolverr", act); err != nil {
			t.Fatalf("Action %s failed: %v", act, err)
		}
		if gotAction != act {
			t.Errorf("gotAction = %q, want %q", gotAction, act)
		}
	}
}

func TestDockerClientDegradedOnUnreachableSocketAndSlowStats(t *testing.T) {
	dcMissing := NewDockerClient(DockerOptions{
		SocketPath:    filepath.Join(t.TempDir(), "nonexistent.sock"),
		MountInfoPath: filepath.Join(t.TempDir(), "missing"),
	})
	if _, err := dcMissing.Collect(context.Background()); err == nil {
		t.Fatal("expected error when docker socket does not exist")
	}

	idSlow := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	block := make(chan struct{})
	defer close(block)

	mux := http.NewServeMux()
	mux.HandleFunc("/v1.44/containers/json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]dockerContainerJSON{
			{ID: idSlow, Names: []string{"/slow-app"}, State: "running"},
		})
	})
	mux.HandleFunc("/v1.44/containers/"+idSlow+"/stats", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	})

	sock := startMockDockerServer(t, mux)
	dcSlow := NewDockerClient(DockerOptions{
		SocketPath:    sock,
		Hostname:      "nonhex",
		MountInfoPath: filepath.Join(t.TempDir(), "missing"),
		StatsTimeout:  50 * time.Millisecond,
	})

	start := time.Now()
	list, err := dcSlow.Collect(context.Background())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("slow stats should not fail whole Collect: %v", err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("Collect waited too long on slow stats: %v", elapsed)
	}
	if len(list) != 1 || list[0].StatsOK {
		t.Fatalf("expected slow container with StatsOK=false, got %+v", list)
	}
}

func TestDockerClientSetSelfContainerAndRaceSafe(t *testing.T) {
	t.Setenv("DASH_SELF_CONTAINER", "env-self")

	dc := NewDockerClient(DockerOptions{
		Hostname:      "nonhex-host",
		SelfContainer: "initial-self",
		MountInfoPath: filepath.Join(t.TempDir(), "missing"),
	})

	const otherID = "0000000000000000000000000000000000000000000000000000000000000001"
	if !dc.IsSelf(otherID, "initial-self") {
		t.Fatal("expected initial-self to match Layer 3")
	}
	if dc.IsSelf(otherID, "new-self") {
		t.Fatal("did not expect new-self to match before SetSelfContainer")
	}

	// Update Layer 3 name (with leading slash & whitespace).
	dc.SetSelfContainer(" /new-self ")
	if dc.IsSelf(otherID, "initial-self") {
		t.Error("old self_container name should no longer match")
	}
	if !dc.IsSelf(otherID, "new-self") {
		t.Error("expected new-self to match after SetSelfContainer")
	}

	// Clearing self_container falls back to DASH_SELF_CONTAINER env.
	dc.SetSelfContainer("")
	if dc.IsSelf(otherID, "new-self") {
		t.Error("new-self should no longer match after clearing")
	}
	if !dc.IsSelf(otherID, "env-self") {
		t.Error("expected fallback to DASH_SELF_CONTAINER when SetSelfContainer(\"\") is called")
	}

	// Concurrent SetSelfContainer + IsSelf under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if j%2 == 0 {
					dc.SetSelfContainer("self-a")
				} else {
					dc.SetSelfContainer("")
				}
				_ = dc.IsSelf(otherID, "self-a")
				_ = dc.IsSelf(otherID, "env-self")
			}
		}()
	}
	wg.Wait()
}
