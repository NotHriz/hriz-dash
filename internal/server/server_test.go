package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/NotHriz/hriz-dash/internal/auth"
	"github.com/NotHriz/hriz-dash/internal/collector"
	"github.com/NotHriz/hriz-dash/internal/config"
)

type fakeDocker struct {
	mu            sync.Mutex
	containers    []collector.ContainerMetrics
	collectErr    error
	lastName      string
	lastAction    string
	actionErr     error
	selfContainer string
	streamLogsFn  func(ctx context.Context, name string, opts collector.LogOptions) (*collector.LogStream, error)
}

func (f *fakeDocker) SetSelfContainer(name string) {
	f.mu.Lock()
	f.selfContainer = name
	f.mu.Unlock()
}

func (f *fakeDocker) SelfContainer() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.selfContainer
}

func (f *fakeDocker) Collect(context.Context) ([]collector.ContainerMetrics, error) {
	if f.collectErr != nil {
		return nil, f.collectErr
	}
	return f.containers, nil
}

func (f *fakeDocker) Action(_ context.Context, name, action string) error {
	f.mu.Lock()
	f.lastName = name
	f.lastAction = action
	err := f.actionErr
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if name == "hriz-dash" {
		return collector.ErrSelfProtected
	}
	return nil
}

func (f *fakeDocker) StreamLogs(ctx context.Context, name string, opts collector.LogOptions) (*collector.LogStream, error) {
	f.mu.Lock()
	fn := f.streamLogsFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, name, opts)
	}
	return collector.NewLogStream(io.NopCloser(strings.NewReader("2026-01-01T00:00:00Z ok\n")), true), nil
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

func loginTestCookie(t *testing.T, tsURL, password string) *http.Cookie {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, tsURL+"/api/auth/login", strings.NewReader(`{"password":"`+password+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", tsURL)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("login request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d, want 200", resp.StatusCode)
	}
	for _, c := range resp.Cookies() {
		if c.Name == auth.CookieName {
			return c
		}
	}
	t.Fatal("missing session cookie")
	return nil
}

func TestServerContainerLogsAuthValidationAndErrors(t *testing.T) {
	// Read-only mode -> 503.
	_, tsRO := newTestServer(t, "", "", &fakeDocker{})
	reqRO, _ := http.NewRequest(http.MethodGet, tsRO.URL+"/api/containers/jellyfin/logs", nil)
	reqRO.Header.Set("Referer", tsRO.URL+"/")
	respRO, err := http.DefaultClient.Do(reqRO)
	if err != nil {
		t.Fatal(err)
	}
	respRO.Body.Close()
	if respRO.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("read-only logs = %d, want 503", respRO.StatusCode)
	}

	hash, err := auth.HashPassword("logs-pass")
	if err != nil {
		t.Fatal(err)
	}
	secret, err := auth.GenerateSessionSecret()
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var lastTail int
	var lastName string
	fd := &fakeDocker{
		streamLogsFn: func(ctx context.Context, name string, opts collector.LogOptions) (*collector.LogStream, error) {
			mu.Lock()
			lastName = name
			lastTail = opts.Tail
			mu.Unlock()
			switch name {
			case "missing-box":
				return nil, collector.ErrContainerNotFound
			case "none-driver":
				return nil, collector.ErrLogsUnsupported
			case "boom-box":
				return nil, errors.New("daemon broke")
			default:
				return collector.NewLogStream(io.NopCloser(strings.NewReader("2026-01-01T12:00:00Z hello from "+name+"\n")), true), nil
			}
		},
	}
	_, ts := newTestServer(t, hash, secret, fd)
	cookie := loginTestCookie(t, ts.URL, "logs-pass")

	doGet := func(path, origin, referer string, ck *http.Cookie) *http.Response {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if referer != "" {
			req.Header.Set("Referer", referer)
		}
		if ck != nil {
			req.AddCookie(ck)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		return resp
	}

	// Missing Origin/Referer -> 403.
	r := doGet("/api/containers/jellyfin/logs", "", "", cookie)
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("missing origin/referer = %d, want 403", r.StatusCode)
	}

	// Cross-origin Referer -> 403.
	r = doGet("/api/containers/jellyfin/logs", "", "http://evil.test/", cookie)
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin referer = %d, want 403", r.StatusCode)
	}

	// Unauthenticated with same-origin Referer -> 401.
	r = doGet("/api/containers/jellyfin/logs", "", ts.URL+"/", nil)
	r.Body.Close()
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthed logs = %d, want 401", r.StatusCode)
	}

	// Invalid container names -> 400.
	for _, bad := range []string{"%2Ffoo", "%2e%2e", "%2e"} {
		r = doGet("/api/containers/"+bad+"/logs", "", ts.URL+"/", cookie)
		r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Errorf("bad name %q = %d, want 400", bad, r.StatusCode)
		}
	}

	// Invalid tail params -> 400.
	for _, badTail := range []string{"abc", "0", "-5"} {
		r = doGet("/api/containers/jellyfin/logs?tail="+badTail, "", ts.URL+"/", cookie)
		r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Errorf("bad tail %q = %d, want 400", badTail, r.StatusCode)
		}
	}

	// Docker error mapping -> 404, 501, 502.
	for name, wantStatus := range map[string]int{
		"missing-box": http.StatusNotFound,
		"none-driver": http.StatusNotImplemented,
		"boom-box":    http.StatusBadGateway,
	} {
		r = doGet("/api/containers/"+name+"/logs", "", ts.URL+"/", cookie)
		r.Body.Close()
		if r.StatusCode != wantStatus {
			t.Errorf("container %q status = %d, want %d", name, r.StatusCode, wantStatus)
		}
	}

	// tail > 500 is clamped to 500; is_self (hriz-dash) and allow_actions=false (cloudflared) succeed with same-origin Referer.
	for _, target := range []string{"hriz-dash", "cloudflared"} {
		r = doGet("/api/containers/"+target+"/logs?tail=9999", "", ts.URL+"/", cookie)
		if r.StatusCode != http.StatusOK {
			r.Body.Close()
			t.Fatalf("%s logs = %d, want 200", target, r.StatusCode)
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/x-ndjson") {
			t.Errorf("%s Content-Type = %q, want application/x-ndjson", target, ct)
		}
		scanner := bufio.NewScanner(r.Body)
		if !scanner.Scan() {
			r.Body.Close()
			t.Fatalf("%s expected at least 1 NDJSON line", target)
		}
		var frame logLineFrame
		if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
			r.Body.Close()
			t.Fatalf("%s invalid NDJSON: %v", target, err)
		}
		r.Body.Close()
		if frame.Type != "log" || frame.Stream != "stdout" || frame.TS != "2026-01-01T12:00:00Z" || frame.Text != "hello from "+target {
			t.Errorf("%s frame = %+v", target, frame)
		}
		mu.Lock()
		gotName, gotTail := lastName, lastTail
		mu.Unlock()
		if gotName != target || gotTail != 500 {
			t.Errorf("StreamLogs got (%q, tail=%d), want (%q, 500)", gotName, gotTail, target)
		}
	}
}

func TestServerContainerLogsConcurrencyKeepaliveAndShutdown(t *testing.T) {
	hash, err := auth.HashPassword("logs-pass")
	if err != nil {
		t.Fatal(err)
	}
	secret, err := auth.GenerateSessionSecret()
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	procRoot := filepath.Join(dir, "proc")
	sysRoot := filepath.Join(dir, "sys")
	hostRoot := filepath.Join(dir, "root")
	_ = os.MkdirAll(procRoot, 0o755)
	_ = os.MkdirAll(sysRoot, 0o755)
	_ = os.MkdirAll(filepath.Join(hostRoot, "etc"), 0o755)

	mgr, err := auth.NewManager(hash, secret, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}

	canceledCh := make(chan struct{}, 4)
	fd := &fakeDocker{
		streamLogsFn: func(ctx context.Context, name string, opts collector.LogOptions) (*collector.LogStream, error) {
			pr, pw := io.Pipe()
			go func() {
				_, _ = pw.Write([]byte("2026-01-01T00:00:00Z live " + name + "\n"))
				<-ctx.Done()
				canceledCh <- struct{}{}
				_ = pw.Close()
			}()
			return collector.NewLogStream(pr, true), nil
		},
	}

	srv := New(Dependencies{
		Config:        &config.Config{Server: config.ServerConfig{PollIntervalMS: 2500}},
		Host:          collector.NewHostCollector(collector.HostOptions{ProcRoot: procRoot, SysRoot: sysRoot, HostRoot: hostRoot}),
		Storage:       collector.NewStorageCollector(collector.StorageOptions{ProcRoot: procRoot, HostRoot: hostRoot}),
		Docker:        fd,
		Auth:          mgr,
		Heartbeat:     30 * time.Millisecond,
		MaxLogStreams: 2,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Stop()
		ts.Close()
	})

	cookie := loginTestCookie(t, ts.URL, "logs-pass")

	openStream := func(ctx context.Context, name string) *http.Response {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/containers/"+name+"/logs", nil)
		req.Header.Set("Referer", ts.URL+"/")
		req.AddCookie(cookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("openStream %s: %v", name, err)
		}
		return resp
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	resp1 := openStream(ctx1, "app1")
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("stream 1 = %d, want 200", resp1.StatusCode)
	}
	sc1 := bufio.NewScanner(resp1.Body)
	// Confirm we receive both the initial log line and a keepalive ping.
	var gotLog, gotPing bool
	for i := 0; i < 4 && (!gotLog || !gotPing); i++ {
		if !sc1.Scan() {
			t.Fatalf("stream 1 ended early: %v", sc1.Err())
		}
		line := sc1.Text()
		if strings.Contains(line, `"type":"log"`) {
			gotLog = true
		}
		if strings.Contains(line, `"type":"ping"`) {
			gotPing = true
		}
	}
	if !gotLog || !gotPing {
		t.Fatalf("expected both log and ping frames, gotLog=%v gotPing=%v", gotLog, gotPing)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	resp2 := openStream(ctx2, "app2")
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("stream 2 = %d, want 200", resp2.StatusCode)
	}

	// 3rd concurrent stream hits MaxLogStreams=2 -> 429.
	resp3 := openStream(context.Background(), "app3")
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("stream 3 = %d, want 429", resp3.StatusCode)
	}

	// Disconnecting stream 1 cancels its Docker context and frees the slot.
	cancel1()
	resp1.Body.Close()
	select {
	case <-canceledCh:
	case <-time.After(time.Second):
		t.Fatal("stream 1 disconnect did not cancel Docker StreamLogs context")
	}

	// Wait briefly for deferred semaphore release, then verify a new stream succeeds.
	var resp4 *http.Response
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		ctx4, cancel4 := context.WithCancel(context.Background())
		r := openStream(ctx4, "app4")
		if r.StatusCode == http.StatusOK {
			resp4 = r
			defer cancel4()
			break
		}
		r.Body.Close()
		cancel4()
		time.Sleep(15 * time.Millisecond)
	}
	if resp4 == nil {
		t.Fatal("expected stream slot to be released after disconnect")
	}

	// srv.Stop() must close remaining active streams promptly.
	srv.Stop()
	done2 := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, resp2.Body)
		resp2.Body.Close()
		close(done2)
	}()
	done4 := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, resp4.Body)
		resp4.Body.Close()
		close(done4)
	}()
	for _, ch := range []chan struct{}{done2, done4} {
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal("active log stream did not close promptly on srv.Stop()")
		}
	}
}

func newReloadTestServer(t *testing.T, initialTOML, hash, secret string, fd *fakeDocker, logf func(string, ...any)) (*Server, *httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	procRoot := filepath.Join(dir, "proc")
	sysRoot := filepath.Join(dir, "sys")
	hostRoot := filepath.Join(dir, "root")
	_ = os.MkdirAll(procRoot, 0o755)
	_ = os.MkdirAll(sysRoot, 0o755)
	_ = os.MkdirAll(filepath.Join(hostRoot, "etc"), 0o755)
	_ = os.WriteFile(filepath.Join(hostRoot, "etc", "hostname"), []byte("fallback-host\n"), 0o644)

	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte(initialTOML), 0o644); err != nil {
		t.Fatalf("write initial config: %v", err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	mgr, err := auth.NewManager(hash, secret, auth.Options{})
	if err != nil {
		t.Fatalf("auth.NewManager: %v", err)
	}

	srv := New(Dependencies{
		Config:     cfg,
		ConfigPath: cfgPath,
		Logf:       logf,
		Host: collector.NewHostCollector(collector.HostOptions{
			ProcRoot:     procRoot,
			SysRoot:      sysRoot,
			HostRoot:     hostRoot,
			DisplayName:  cfg.Server.DisplayName,
			PrimaryIface: cfg.Network.PrimaryIface,
			VPNIface:     cfg.Network.VPNIface,
		}),
		Storage: collector.NewStorageCollector(collector.StorageOptions{
			ProcRoot: procRoot,
			HostRoot: hostRoot,
			Mounts:   cfg.Mounts,
			Statfs: func(string) (collector.FSStats, error) {
				return collector.FSStats{
					BlockSize:   4096,
					TotalBlocks: 1000,
					FreeBlocks:  500,
					AvailBlocks: 500,
				}, nil
			},
		}),
		Docker:    fd,
		Auth:      mgr,
		Heartbeat: 50 * time.Millisecond,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		srv.Stop()
		ts.Close()
	})
	return srv, ts, cfgPath
}

func TestServerConfigReloadEndpointAuthPartialApplyAndValidation(t *testing.T) {
	initialTOML := `
groups = ["Media"]

[server]
listen = ":8080"
display_name = "node-alpha"
poll_interval_ms = 5000
self_container = "hriz-dash"

[[mounts]]
name = "Root"
path = "/"

[[services]]
name = "Jellyfin"
group = "Media"
container = "jellyfin"
port = 8096
`
	// Read-only mode -> 503 on POST /api/config/reload.
	_, tsRO, _ := newReloadTestServer(t, initialTOML, "", "", &fakeDocker{}, nil)
	reqRO, _ := http.NewRequest(http.MethodPost, tsRO.URL+"/api/config/reload", nil)
	reqRO.Header.Set("Origin", tsRO.URL)
	respRO, err := http.DefaultClient.Do(reqRO)
	if err != nil {
		t.Fatal(err)
	}
	respRO.Body.Close()
	if respRO.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("read-only reload = %d, want 503", respRO.StatusCode)
	}

	hash, err := auth.HashPassword("reload-pass")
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
		},
	}
	var reloadLogMu sync.Mutex
	var reloadLogs []string
	srv, ts, cfgPath := newReloadTestServer(t, initialTOML, hash, secret, fd, func(format string, args ...any) {
		reloadLogMu.Lock()
		reloadLogs = append(reloadLogs, fmt.Sprintf(format, args...))
		reloadLogMu.Unlock()
	})
	cookie := loginTestCookie(t, ts.URL, "reload-pass")

	postReload := func(origin string, ck *http.Cookie) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/config/reload", nil)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if ck != nil {
			req.AddCookie(ck)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /api/config/reload: %v", err)
		}
		return resp
	}

	// Cross-origin -> 403.
	r := postReload("http://evil.test", cookie)
	r.Body.Close()
	if r.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin reload = %d, want 403", r.StatusCode)
	}

	// Unauthenticated -> 401.
	r = postReload(ts.URL, nil)
	r.Body.Close()
	if r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthed reload = %d, want 401", r.StatusCode)
	}

	// Subscribe to SSE (5s interval) to confirm POST /api/config/reload triggers immediate push.
	subCh, unsub := srv.Hub().Subscribe()
	defer unsub()
	select {
	case <-subCh:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("timed out waiting for initial SSE frame")
	}

	// Update hot-reloadable fields including allow_actions = false and self_container.
	updatedTOML := `
groups = ["Apps"]

[server]
listen = ":8080"
display_name = "node-beta"
poll_interval_ms = 600
self_container = "dash-v2"

[[mounts]]
name = "Root"
path = "/"

[[mounts]]
name = "Data"
path = "/mnt/data"

[[services]]
name = "Jellyfin"
group = "Apps"
container = "jellyfin"
port = 8096
allow_actions = false
`
	if err := os.WriteFile(cfgPath, []byte(updatedTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	r = postReload(ts.URL, cookie)
	var body reloadResponse
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		r.Body.Close()
		t.Fatalf("decode reload response: %v", err)
	}
	r.Body.Close()
	if r.StatusCode != http.StatusOK || body.Status != "ok" || !body.Changed || len(body.RestartRequired) != 0 {
		t.Fatalf("reload response = (status=%d, %+v), want 200 changed=true restart_required=empty", r.StatusCode, body)
	}
	if got := fd.SelfContainer(); got != "dash-v2" {
		t.Errorf("docker SelfContainer = %q, want dash-v2", got)
	}

	// Immediate SSE push must arrive well before the 5s initial interval.
	select {
	case msg := <-subCh:
		var snap Snapshot
		if err := json.Unmarshal(msg.Data, &snap); err != nil {
			t.Fatalf("unmarshal pushed snapshot: %v", err)
		}
		if snap.Host.Hostname != "node-beta" {
			t.Errorf("pushed Hostname = %q, want node-beta", snap.Host.Hostname)
		}
		if len(snap.Mounts) != 2 {
			t.Errorf("pushed Mounts len = %d, want 2", len(snap.Mounts))
		}
		if len(snap.Groups) != 1 || snap.Groups[0] != "Apps" {
			t.Errorf("pushed Groups = %v, want [Apps]", snap.Groups)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected immediate SSE snapshot push after POST /api/config/reload")
	}

	// Toggling allow_actions = false takes effect immediately on container action requests.
	actReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/containers/jellyfin/restart", nil)
	actReq.Header.Set("Origin", ts.URL)
	actReq.AddCookie(cookie)
	actResp, err := http.DefaultClient.Do(actReq)
	if err != nil {
		t.Fatal(err)
	}
	actResp.Body.Close()
	if actResp.StatusCode != http.StatusForbidden {
		t.Fatalf("action after allow_actions=false reload = %d, want 403", actResp.StatusCode)
	}

	// Partial apply: modifying restart-only server.listen + hot-reloadable display_name.
	partialTOML := strings.Replace(updatedTOML, `listen = ":8080"`, `listen = ":9999"`, 1)
	partialTOML = strings.Replace(partialTOML, `display_name = "node-beta"`, `display_name = "node-gamma"`, 1)
	if err := os.WriteFile(cfgPath, []byte(partialTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	r = postReload(ts.URL, cookie)
	var partialBody reloadResponse
	_ = json.NewDecoder(r.Body).Decode(&partialBody)
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("partial reload = %d, want 200", r.StatusCode)
	}
	if strings.Join(partialBody.RestartRequired, ",") != "server.listen" {
		t.Fatalf("RestartRequired = %v, want [server.listen]", partialBody.RestartRequired)
	}
	srv.cfgMu.RLock()
	activeListen := srv.cfg.Server.Listen
	activeDisplay := srv.cfg.Server.DisplayName
	srv.cfgMu.RUnlock()
	if activeListen != ":8080" || activeDisplay != "node-gamma" {
		t.Errorf("partial apply got listen=%q display=%q, want (:8080, node-gamma)", activeListen, activeDisplay)
	}

	// Invalid TOML -> 400, preserves last valid config, sets sanitized config_error.
	if err := os.WriteFile(cfgPath, []byte("[server]\nunknown_key = 123\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r = postReload(ts.URL, cookie)
	var errBody map[string]string
	_ = json.NewDecoder(r.Body).Decode(&errBody)
	r.Body.Close()
	if r.StatusCode != http.StatusBadRequest || !strings.Contains(errBody["error"], "unknown_key") {
		t.Fatalf("invalid reload = (%d, %+v), want 400 mentioning unknown_key", r.StatusCode, errBody)
	}

	// Status snapshot still reflects node-gamma and includes sanitized config_error.
	statusResp, err := http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	var snap Snapshot
	_ = json.NewDecoder(statusResp.Body).Decode(&snap)
	statusResp.Body.Close()
	if snap.Host.Hostname != "node-gamma" {
		t.Errorf("invalid reload mutated hostname to %q, want node-gamma", snap.Host.Hostname)
	}
	if snap.ConfigError != configReloadWarning {
		t.Errorf("ConfigError = %q, want %q", snap.ConfigError, configReloadWarning)
	}

	// Missing config file -> 500 with sanitized error and server-side log entry.
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	r = postReload(ts.URL, cookie)
	var readErrBody map[string]string
	_ = json.NewDecoder(r.Body).Decode(&readErrBody)
	r.Body.Close()
	if r.StatusCode != http.StatusInternalServerError {
		t.Fatalf("missing config reload = %d, want 500", r.StatusCode)
	}
	if strings.Contains(readErrBody["error"], cfgPath) {
		t.Errorf("HTTP 500 error leaked config path: %q", readErrBody["error"])
	}
	reloadLogMu.Lock()
	sawReloadErrLog := len(reloadLogs) > 0
	reloadLogMu.Unlock()
	if !sawReloadErrLog {
		t.Error("expected server-side log entry when POST /api/config/reload fails")
	}

	// Restoring valid config clears config_error.
	if err := os.WriteFile(cfgPath, []byte(updatedTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	r = postReload(ts.URL, cookie)
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("recovery reload = %d, want 200", r.StatusCode)
	}
	statusResp, err = http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	snap = Snapshot{}
	_ = json.NewDecoder(statusResp.Body).Decode(&snap)
	statusResp.Body.Close()
	if snap.ConfigError != "" {
		t.Errorf("expected ConfigError to clear after valid reload, got %q", snap.ConfigError)
	}
}

func TestServerLazyAutoReloadIdleActiveErrorsAndTransientMissing(t *testing.T) {
	initialTOML := `
[server]
display_name = "host-1"
poll_interval_ms = 500
`
	var logMu sync.Mutex
	var logs []string
	captureLog := func(format string, args ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	logCount := func(substr string) int {
		logMu.Lock()
		defer logMu.Unlock()
		n := 0
		for _, line := range logs {
			if strings.Contains(line, substr) {
				n++
			}
		}
		return n
	}

	srv, ts, cfgPath := newReloadTestServer(t, initialTOML, "", "", &fakeDocker{}, captureLog)
	// Speed up hub interval for fast test execution (bypasses 500ms TOML floor).
	srv.Hub().SetInterval(25 * time.Millisecond)

	// 1. Idle (0 subscribers): corrupting config.toml must produce zero logs and zero state change.
	if err := os.WriteFile(cfgPath, []byte("[server]\nbroken = [[\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	if n := logCount("config auto-reload"); n != 0 {
		t.Fatalf("expected 0 auto-reload logs while idle, got %d", n)
	}
	resp, err := http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	var idleSnap Snapshot
	_ = json.NewDecoder(resp.Body).Decode(&idleSnap)
	resp.Body.Close()
	if idleSnap.Host.Hostname != "host-1" || idleSnap.ConfigError != "" {
		t.Fatalf("idle edit should not affect state: hostname=%q config_error=%q", idleSnap.Host.Hostname, idleSnap.ConfigError)
	}

	// Restore valid file before subscribing.
	if err := os.WriteFile(cfgPath, []byte(initialTOML), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Active (1 subscriber): same-length, same-second edit detected via SHA-256 hash.
	subCh, unsub := srv.Hub().Subscribe()
	defer unsub()

	waitForSnap := func(pred func(Snapshot, []byte) bool, desc string) Snapshot {
		t.Helper()
		deadline := time.After(time.Second)
		for {
			select {
			case msg := <-subCh:
				if msg.Keepalive {
					continue
				}
				var s Snapshot
				if err := json.Unmarshal(msg.Data, &s); err == nil && pred(s, msg.Data) {
					return s
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", desc)
			}
		}
	}

	waitForSnap(func(s Snapshot, _ []byte) bool {
		return s.Host.Hostname == "host-1"
	}, "initial host-1 snapshot")

	// Same byte length as initialTOML ("host-1" -> "host-2").
	sameLenTOML := strings.Replace(initialTOML, "host-1", "host-2", 1)
	if len(sameLenTOML) != len(initialTOML) {
		t.Fatalf("test setup error: lengths differ (%d vs %d)", len(sameLenTOML), len(initialTOML))
	}
	if err := os.WriteFile(cfgPath, []byte(sameLenTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	// Keep fast test interval after reload resets to 500ms.
	waitForSnap(func(s Snapshot, _ []byte) bool {
		return s.Host.Hostname == "host-2"
	}, "same-length edit host-2")
	srv.Hub().SetInterval(25 * time.Millisecond)

	// 3. Invalid edit during active SSE: sanitized config_error, last valid config preserved, logged once.
	secretSnippet := "super_secret_bad_key"
	if err := os.WriteFile(cfgPath, []byte("[server]\n"+secretSnippet+" = 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForSnap(func(s Snapshot, raw []byte) bool {
		if s.ConfigError == "" {
			return false
		}
		if s.Host.Hostname != "host-2" {
			t.Errorf("expected last valid host-2 preserved, got %q", s.Host.Hostname)
		}
		rawStr := string(raw)
		if strings.Contains(rawStr, cfgPath) || strings.Contains(rawStr, secretSnippet) {
			t.Errorf("config_error leaked path or TOML content: %s", rawStr)
		}
		return s.ConfigError == configReloadWarning
	}, "sanitized config_error banner")

	// Wait across multiple ticks and verify validation failure was logged only once.
	time.Sleep(100 * time.Millisecond)
	if got := logCount("failed (validation)"); got != 1 {
		t.Errorf("expected validation failure logged once (deduplicated), got %d", got)
	}

	// Reverting to last valid bytes clears config_error automatically.
	if err := os.WriteFile(cfgPath, []byte(sameLenTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForSnap(func(s Snapshot, _ []byte) bool {
		return s.ConfigError == "" && s.Host.Hostname == "host-2"
	}, "config_error cleared on revert")

	// 4. Transient missing file: no panic, preserves last valid config, recovers when restored.
	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	waitForSnap(func(s Snapshot, _ []byte) bool {
		return s.ConfigError == configReloadWarning && s.Host.Hostname == "host-2"
	}, "transient missing file warning")

	recoveredTOML := strings.Replace(initialTOML, "host-1", "host-3", 1)
	if err := os.WriteFile(cfgPath, []byte(recoveredTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForSnap(func(s Snapshot, _ []byte) bool {
		return s.ConfigError == "" && s.Host.Hostname == "host-3"
	}, "recovery after transient missing file")
}

func TestServerConcurrentReloadTicksAndActionsRace(t *testing.T) {
	tomlA := `
[server]
display_name = "race-a"
poll_interval_ms = 500
[[services]]
name = "App"
container = "jellyfin"
allow_actions = true
`
	tomlB := `
[server]
display_name = "race-b"
poll_interval_ms = 500
[[services]]
name = "App"
container = "jellyfin"
allow_actions = false
`
	hash, err := auth.HashPassword("race-pass")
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
		},
	}
	srv, ts, cfgPath := newReloadTestServer(t, tomlA, hash, secret, fd, func(string, ...any) {})
	srv.Hub().SetInterval(15 * time.Millisecond)
	cookie := loginTestCookie(t, ts.URL, "race-pass")

	subCh, unsub := srv.Hub().Subscribe()
	defer unsub()

	stopDrain := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopDrain:
				return
			case _, ok := <-subCh:
				if !ok {
					return
				}
			}
		}
	}()
	defer close(stopDrain)

	var wg sync.WaitGroup
	// Writer + ReloadConfig goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if i%2 == 0 {
				_ = os.WriteFile(cfgPath, []byte(tomlB), 0o644)
			} else {
				_ = os.WriteFile(cfgPath, []byte(tomlA), 0o644)
			}
			_, _ = srv.ReloadConfig()
		}
	}()

	// Concurrent GET /api/status goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			resp, err := http.Get(ts.URL + "/api/status")
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}
	}()

	// Concurrent POST /api/containers/jellyfin/restart goroutine.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/containers/jellyfin/restart", nil)
			req.Header.Set("Origin", ts.URL)
			req.AddCookie(cookie)
			resp, err := http.DefaultClient.Do(req)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}
	}()

	wg.Wait()
}
