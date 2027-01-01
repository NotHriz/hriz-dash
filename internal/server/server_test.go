package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	mu           sync.Mutex
	containers   []collector.ContainerMetrics
	collectErr   error
	lastName     string
	lastAction   string
	actionErr    error
	streamLogsFn func(ctx context.Context, name string, opts collector.LogOptions) (*collector.LogStream, error)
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
