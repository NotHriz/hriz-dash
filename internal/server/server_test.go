package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/NotHriz/hriz-dash/internal/auth"
	"github.com/NotHriz/hriz-dash/internal/collector"
	"github.com/NotHriz/hriz-dash/internal/config"
)

type fakeDocker struct {
	containers []collector.ContainerMetrics
	collectErr error
	lastName   string
	lastAction string
	actionErr  error
}

func (f *fakeDocker) Collect(context.Context) ([]collector.ContainerMetrics, error) {
	if f.collectErr != nil {
		return nil, f.collectErr
	}
	return f.containers, nil
}

func (f *fakeDocker) Action(_ context.Context, name, action string) error {
	f.lastName = name
	f.lastAction = action
	if f.actionErr != nil {
		return f.actionErr
	}
	if name == "hriz-dash" {
		return collector.ErrSelfProtected
	}
	return nil
}

func newTestServer(t *testing.T, hash, secret string, fd *fakeDocker) (*Server, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	procRoot := filepath.Join(dir, "proc")
	sysRoot := filepath.Join(dir, "sys")
	hostRoot := filepath.Join(dir, "root")
	_ = os.MkdirAll(procRoot, 0o755)
	_ = os.MkdirAll(sysRoot, 0o755)
	_ = os.MkdirAll(filepath.Join(hostRoot, "etc"), 0o755)
	_ = os.WriteFile(filepath.Join(hostRoot, "etc", "hostname"), []byte("test-host\n"), 0o644)

	allowFalse := false
	cfg := &config.Config{
		Groups: []string{"Media", "Web"},
		Server: config.ServerConfig{PollIntervalMS: 2500},
		Services: []config.ServiceConfig{
			{Name: "Jellyfin", Group: "Media", Container: "jellyfin", Port: 8096},
			{Name: "Tunnel", Group: "Web", Container: "cloudflared", Tag: "Tunnel", AllowActions: &allowFalse},
			{Name: "Missing", Group: "Media", Container: "gone-app", Port: 9000},
		},
	}

	mgr, err := auth.NewManager(hash, secret, auth.Options{})
	if err != nil {
		t.Fatalf("auth.NewManager: %v", err)
	}

	srv := New(Dependencies{
		Config:  cfg,
		Host:    collector.NewHostCollector(collector.HostOptions{ProcRoot: procRoot, SysRoot: sysRoot, HostRoot: hostRoot}),
		Storage: collector.NewStorageCollector(collector.StorageOptions{ProcRoot: procRoot, HostRoot: hostRoot}),
		Docker:  fd,
		Auth:    mgr,
		StaticFS: fstest.MapFS{
			"index.html": {Data: []byte("<!doctype html><html><body>ok</body></html>")},
		},
		Heartbeat: 50 * time.Millisecond,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Stop()
		ts.Close()
	})
	return srv, ts
}

func TestServerStatusAndStaticIndexWithoutPolling(t *testing.T) {
	fd := &fakeDocker{
		containers: []collector.ContainerMetrics{
			{Name: "jellyfin", State: "running", Status: "Up 2d", MemBytes: 1234, StatsOK: true},
			{Name: "cloudflared", State: "running", Status: "Up 2d"},
			{Name: "hriz-dash", State: "running", IsSelf: true},
			{Name: "bonus-app", State: "running"},
		},
	}
	srv, ts := newTestServer(t, "", "", fd)

	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d", resp.StatusCode)
	}

	resp, err = http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/status status = %d", resp.StatusCode)
	}

	var snap Snapshot
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		t.Fatal(err)
	}
	if !snap.ReadOnly {
		t.Error("expected ReadOnly=true when hash unset")
	}
	if snap.Host.Hostname != "test-host" {
		t.Errorf("Hostname = %q, want test-host", snap.Host.Hostname)
	}
	if len(snap.Other) != 2 {
		t.Errorf("expected 2 unlisted containers (bonus-app + hriz-dash), got %+v", snap.Other)
	}
	if snap.Services[2].State != "missing" {
		t.Errorf("expected gone-app state=missing, got %q", snap.Services[2].State)
	}
	if srv.Hub().SubscriberCount() != 0 {
		t.Error("GET /api/status must not start SSE hub subscribers")
	}
}

func TestServerAuthCSRFAndActionGuards(t *testing.T) {
	hash, err := auth.HashPassword("pin-9999")
	if err != nil {
		t.Fatal(err)
	}
	secret, err := auth.GenerateSessionSecret()
	if err != nil {
		t.Fatal(err)
	}
	fd := &fakeDocker{
		containers: []collector.ContainerMetrics{
			{Name: "jellyfin", State: "running"},
			{Name: "cloudflared", State: "running"},
			{Name: "hriz-dash", State: "running", IsSelf: true},
		},
	}
	_, ts := newTestServer(t, hash, secret, fd)

	post := func(path, origin, body string, cookie *http.Cookie) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Cross-origin login rejected with 403.
	r := post("/api/auth/login", "http://evil.test", `{"password":"pin-9999"}`, nil)
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin login = %d, want 403", r.StatusCode)
	}

	// Unauthenticated container action rejected with 401.
	r = post("/api/containers/jellyfin/restart", ts.URL, "", nil)
	r.Body.Close()
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthed action = %d, want 401", r.StatusCode)
	}

	// Valid login succeeds and returns HttpOnly cookie.
	r = post("/api/auth/login", ts.URL, `{"password":"pin-9999"}`, nil)
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("valid login = %d, want 200", r.StatusCode)
	}
	var sessionCookie *http.Cookie
	for _, c := range r.Cookies() {
		if c.Name == auth.CookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil {
		t.Fatal("missing session cookie on login")
	}

	// Cross-origin action rejected with 403 even with valid cookie.
	r = post("/api/containers/jellyfin/restart", "http://evil.test", "", sessionCookie)
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin action = %d, want 403", r.StatusCode)
	}

	// Self-protected container rejected with 403.
	r = post("/api/containers/hriz-dash/stop", ts.URL, "", sessionCookie)
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("self stop = %d, want 403", r.StatusCode)
	}

	// allow_actions = false rejected with 403.
	r = post("/api/containers/cloudflared/stop", ts.URL, "", sessionCookie)
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("allow_actions=false stop = %d, want 403", r.StatusCode)
	}

	// URL-encoded leading slash (%2F) must not bypass allow_actions = false.
	fd.lastName = ""
	fd.lastAction = ""
	r = post("/api/containers/%2Fcloudflared/stop", ts.URL, "", sessionCookie)
	r.Body.Close()
	if r.StatusCode != http.StatusBadRequest && r.StatusCode != http.StatusForbidden {
		t.Fatalf("encoded slash bypass = %d, want 400 or 403", r.StatusCode)
	}
	if fd.lastName != "" {
		t.Fatalf("docker Action should not have been called, got (%q, %q)", fd.lastName, fd.lastAction)
	}

	// Happy-path restart dispatches to Docker.
	r = post("/api/containers/jellyfin/restart", ts.URL, "", sessionCookie)
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("valid restart = %d, want 200", r.StatusCode)
	}
	if fd.lastName != "jellyfin" || fd.lastAction != "restart" {
		t.Errorf("docker Action got (%q, %q), want (jellyfin, restart)", fd.lastName, fd.lastAction)
	}

	// Logout cross-origin rejected.
	r = post("/api/auth/logout", "http://evil.test", "", sessionCookie)
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin logout = %d, want 403", r.StatusCode)
	}

	// Logout same-origin clears cookie.
	r = post("/api/auth/logout", ts.URL, "", sessionCookie)
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("valid logout = %d, want 200", r.StatusCode)
	}
	cleared := false
	for _, c := range r.Cookies() {
		if c.Name == auth.CookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("logout did not expire session cookie")
	}
}

func TestServerReadOnlyReturns503(t *testing.T) {
	_, ts := newTestServer(t, "", "", &fakeDocker{})

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/auth/login", strings.NewReader(`{"password":"x"}`))
	req.Header.Set("Origin", ts.URL)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("read-only login = %d, want 503", resp.StatusCode)
	}
}

func TestServerSSEEventsStream(t *testing.T) {
	fd := &fakeDocker{
		containers: []collector.ContainerMetrics{
			{Name: "jellyfin", State: "running", Status: "Up 1h", StatsOK: true},
		},
	}
	srv, ts := newTestServer(t, "", "", fd)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	scanner := bufio.NewScanner(resp.Body)
	var dataLine string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data: ") {
			dataLine = strings.TrimPrefix(line, "data: ")
			break
		}
	}
	if dataLine == "" {
		t.Fatalf("did not receive SSE data frame (err=%v)", scanner.Err())
	}

	var snap Snapshot
	if err := json.Unmarshal([]byte(dataLine), &snap); err != nil {
		t.Fatalf("invalid SSE snapshot JSON: %v", err)
	}
	if snap.Host.Hostname != "test-host" {
		t.Errorf("SSE Hostname = %q, want test-host", snap.Host.Hostname)
	}

	// Stopping the server hub closes active SSE streams promptly.
	srv.Stop()
	done := make(chan struct{})
	go func() {
		for scanner.Scan() {
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("SSE stream did not close promptly on hub.Stop()")
	}
}
