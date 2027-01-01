package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/NotHriz/hriz-dash/internal/auth"
	"github.com/NotHriz/hriz-dash/internal/collector"
	"github.com/NotHriz/hriz-dash/internal/config"
	"github.com/NotHriz/hriz-dash/internal/hub"
)

const (
	maxConcurrentLogStreams = 4
	defaultLogHeartbeat     = 15 * time.Second
	defaultLogTail          = 250
	maxLogTail              = 500
)

// DockerAPI abstracts DockerClient for server integration tests.
type DockerAPI interface {
	Collect(ctx context.Context) ([]collector.ContainerMetrics, error)
	Action(ctx context.Context, name, action string) error
	StreamLogs(ctx context.Context, name string, opts collector.LogOptions) (*collector.LogStream, error)
}

// Snapshot is the JSON payload served by GET /api/status and streamed over GET /api/events.
type Snapshot struct {
	Timestamp   string                       `json:"timestamp"`
	Host        collector.HostMetrics        `json:"host"`
	Mounts      []collector.MountMetrics     `json:"mounts"`
	Groups      []string                     `json:"groups"`
	Services    []ServiceView                `json:"services"`
	Other       []collector.ContainerMetrics `json:"other"`
	DockerError string                       `json:"docker_error,omitempty"`
	ConfigError string                       `json:"config_error,omitempty"`
	ReadOnly    bool                         `json:"read_only"`
}

// ServiceView combines a configured service definition with live Docker state.
type ServiceView struct {
	Name         string  `json:"name"`
	Group        string  `json:"group"`
	Container    string  `json:"container,omitempty"`
	Port         int     `json:"port,omitempty"`
	URL          string  `json:"url,omitempty"`
	Tag          string  `json:"tag,omitempty"`
	AllowActions bool    `json:"allow_actions"`
	State        string  `json:"state"`
	Status       string  `json:"status,omitempty"`
	CPUPercent   float64 `json:"cpu_percent"`
	MemBytes     uint64  `json:"mem_bytes"`
	IsSelf       bool    `json:"is_self"`
	StatsOK      bool    `json:"stats_ok"`
}

// Dependencies wires all backend components into the HTTP server.
type Dependencies struct {
	Config        *config.Config
	ConfigPath    string
	Logf          func(string, ...any)
	Host          *collector.HostCollector
	Storage       *collector.StorageCollector
	Docker        DockerAPI
	Auth          *auth.Manager
	StaticFS      fs.FS
	Heartbeat     time.Duration
	MaxLogStreams int
}

// Server serves the embedded dashboard UI, live SSE stream, and authenticated container API.
type Server struct {
	configPath string
	logf       func(string, ...any)
	baseCfg    *config.Config

	host      *collector.HostCollector
	storage   *collector.StorageCollector
	docker    DockerAPI
	auth      *auth.Manager
	staticFS  fs.FS
	hub       *hub.Hub
	mux       *http.ServeMux
	logSem    chan struct{}
	heartbeat time.Duration
	stopCh    chan struct{}
	stopOnce  sync.Once

	cfgMu              sync.RWMutex
	cfg                *config.Config
	serviceByContainer map[string]config.ServiceConfig
	configError        string

	reloadMu       sync.Mutex
	lastValidHash  [32]byte
	hasLastHash    bool
	lastFailedHash [32]byte
	hasFailedHash  bool
	lastErrSig     string
}

// New constructs a Server and registers all HTTP routes.
func New(deps Dependencies) *Server {
	svcMap := buildServiceMap(deps.Config.Services)

	maxLogStreams := deps.MaxLogStreams
	if maxLogStreams <= 0 {
		maxLogStreams = maxConcurrentLogStreams
	}
	heartbeat := deps.Heartbeat
	if heartbeat <= 0 {
		heartbeat = defaultLogHeartbeat
	}
	logf := deps.Logf
	if logf == nil {
		logf = log.Printf
	}

	s := &Server{
		configPath:         strings.TrimSpace(deps.ConfigPath),
		logf:               logf,
		baseCfg:            &config.Config{Server: deps.Config.Server},
		cfg:                deps.Config,
		host:               deps.Host,
		storage:            deps.Storage,
		docker:             deps.Docker,
		auth:               deps.Auth,
		staticFS:           deps.StaticFS,
		serviceByContainer: svcMap,
		mux:                http.NewServeMux(),
		logSem:             make(chan struct{}, maxLogStreams),
		heartbeat:          heartbeat,
		stopCh:             make(chan struct{}),
	}

	if s.configPath != "" {
		if data, err := os.ReadFile(s.configPath); err == nil {
			s.lastValidHash = sha256.Sum256(data)
			s.hasLastHash = true
		}
	}

	interval := time.Duration(deps.Config.Server.PollIntervalMS) * time.Millisecond
	if interval <= 0 {
		interval = 2500 * time.Millisecond
	}
	s.hub = hub.New(s.collectJSON, interval, deps.Heartbeat)

	s.routes()
	return s
}

// Handler returns the root http.Handler with common security headers.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		s.mux.ServeHTTP(w, r)
	})
}

// Stop halts the SSE hub polling loop and closes active log streams cleanly.
func (s *Server) Stop() {
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	s.hub.Stop()
}

// Hub exposes the SSE hub for lifecycle inspection in tests.
func (s *Server) Hub() *hub.Hub {
	return s.hub
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/status", s.handleStatus)
	s.mux.HandleFunc("GET /api/events", s.handleEvents)
	s.mux.HandleFunc("GET /api/auth/me", s.handleAuthMe)
	s.mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	s.mux.HandleFunc("POST /api/config/reload", s.handleConfigReload)
	s.mux.HandleFunc("GET /api/containers/{name}/logs", s.handleContainerLogs)
	s.mux.HandleFunc("POST /api/containers/{name}/{action}", s.handleContainerAction)

	if s.staticFS != nil {
		fileServer := http.FileServer(http.FS(s.staticFS))
		s.mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-cache")
			fileServer.ServeHTTP(w, r)
		})
	}
}

func (s *Server) buildSnapshot(ctx context.Context) Snapshot {
	s.cfgMu.RLock()
	cfg := s.cfg
	cfgErr := s.configError
	s.cfgMu.RUnlock()

	hostMetrics := s.host.Collect()
	mounts := s.storage.Collect()

	var containers []collector.ContainerMetrics
	var dockerErr string
	if s.docker != nil {
		list, err := s.docker.Collect(ctx)
		if err != nil {
			dockerErr = err.Error()
		} else {
			containers = list
		}
	}

	byName := make(map[string]collector.ContainerMetrics, len(containers))
	for _, c := range containers {
		byName[c.Name] = c
	}

	configured := make(map[string]bool, len(cfg.Services))
	services := make([]ServiceView, 0, len(cfg.Services))
	for _, svc := range cfg.Services {
		view := ServiceView{
			Name:         svc.Name,
			Group:        svc.Group,
			Container:    svc.Container,
			Port:         svc.Port,
			URL:          svc.URL,
			Tag:          svc.Tag,
			AllowActions: svc.ActionsAllowed(),
			State:        "unmapped",
		}
		if svc.Container != "" {
			configured[svc.Container] = true
			if c, ok := byName[svc.Container]; ok {
				view.State = c.State
				view.Status = c.Status
				view.CPUPercent = c.CPUPercent
				view.MemBytes = c.MemBytes
				view.IsSelf = c.IsSelf
				view.StatsOK = c.StatsOK
			} else if dockerErr != "" {
				view.State = "unknown"
			} else {
				view.State = "missing"
			}
		}
		services = append(services, view)
	}

	other := make([]collector.ContainerMetrics, 0)
	for _, c := range containers {
		if !configured[c.Name] {
			other = append(other, c)
		}
	}

	return Snapshot{
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
		Host:        hostMetrics,
		Mounts:      mounts,
		Groups:      cfg.OrderedGroups(),
		Services:    services,
		Other:       other,
		DockerError: dockerErr,
		ConfigError: cfgErr,
		ReadOnly:    s.auth.ReadOnly(),
	}
}

func (s *Server) collectJSON(ctx context.Context) []byte {
	s.maybeReloadOnTick()
	snap := s.buildSnapshot(ctx)
	b, err := json.Marshal(snap)
	if err != nil {
		return nil
	}
	return b
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	snap := s.buildSnapshot(r.Context())
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	// Ensure no inherited server write deadline interrupts long-lived SSE streams.
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsub := s.hub.Subscribe()
	defer unsub()

	for {
		select {
		case <-r.Context().Done():
			return
		case msg, open := <-ch:
			if !open {
				return
			}
			if msg.Keepalive {
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
			} else {
				if _, err := fmt.Fprintf(w, "data: %s\n\n", msg.Data); err != nil {
					return
				}
			}
			flusher.Flush()
		}
	}
}

func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{
		"authenticated": s.auth.IsAuthenticated(r),
		"read_only":     s.auth.ReadOnly(),
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !requireSameOrigin(w, r) || !s.requireWritable(w) {
		return
	}

	var body struct {
		Password string `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON request body")
		return
	}

	cookie, err := s.auth.Login(r, body.Password)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrReadOnly):
			writeError(w, http.StatusServiceUnavailable, err.Error())
		case errors.Is(err, auth.ErrRateLimited):
			writeError(w, http.StatusTooManyRequests, err.Error())
		default:
			writeError(w, http.StatusUnauthorized, "invalid password")
		}
		return
	}

	http.SetCookie(w, cookie)
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !requireSameOrigin(w, r) {
		return
	}
	http.SetCookie(w, s.auth.LogoutCookie())
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": false})
}

func (s *Server) handleContainerAction(w http.ResponseWriter, r *http.Request) {
	if !requireSameOrigin(w, r) || !s.requireWritable(w) {
		return
	}
	if !s.auth.IsAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "unlock controls to manage containers")
		return
	}

	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" || strings.Contains(name, "/") {
		writeError(w, http.StatusBadRequest, "invalid container name")
		return
	}
	action := strings.TrimSpace(r.PathValue("action"))
	switch action {
	case "start", "stop", "restart":
	default:
		writeError(w, http.StatusBadRequest, "unsupported action")
		return
	}

	s.cfgMu.RLock()
	svc, ok := s.serviceByContainer[name]
	s.cfgMu.RUnlock()
	if ok && !svc.ActionsAllowed() {
		writeError(w, http.StatusForbidden, "actions are disabled for this container")
		return
	}
	if s.docker == nil {
		writeError(w, http.StatusServiceUnavailable, "docker client unavailable")
		return
	}

	if err := s.docker.Action(r.Context(), name, action); err != nil {
		switch {
		case errors.Is(err, collector.ErrSelfProtected):
			writeError(w, http.StatusForbidden, err.Error())
		case errors.Is(err, collector.ErrContainerNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		default:
			writeError(w, http.StatusBadGateway, err.Error())
		}
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"status":    "ok",
		"container": name,
		"action":    action,
	})
}

type logLineFrame struct {
	Type   string `json:"type"`
	Stream string `json:"stream"`
	TS     string `json:"ts,omitempty"`
	Text   string `json:"text"`
}

type logErrorFrame struct {
	Type  string `json:"type"`
	Error string `json:"error"`
}

var logPingFrame = []byte("{\"type\":\"ping\"}\n")

func (s *Server) handleContainerLogs(w http.ResponseWriter, r *http.Request) {
	if !requireSameOrigin(w, r) || !s.requireWritable(w) {
		return
	}
	if !s.auth.IsAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "unlock controls to view container logs")
		return
	}

	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		writeError(w, http.StatusBadRequest, "invalid container name")
		return
	}

	tail := defaultLogTail
	if rawTail := strings.TrimSpace(r.URL.Query().Get("tail")); rawTail != "" {
		n, err := strconv.Atoi(rawTail)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "invalid tail parameter")
			return
		}
		if n > maxLogTail {
			n = maxLogTail
		}
		tail = n
	}

	if s.docker == nil {
		writeError(w, http.StatusServiceUnavailable, "docker client unavailable")
		return
	}

	select {
	case s.logSem <- struct{}{}:
		defer func() { <-s.logSem }()
	default:
		writeError(w, http.StatusTooManyRequests, "too many active log streams")
		return
	}

	streamCtx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		select {
		case <-s.stopCh:
			cancel()
		case <-streamCtx.Done():
		}
	}()

	stream, err := s.docker.StreamLogs(streamCtx, name, collector.LogOptions{
		Tail:       tail,
		Follow:     true,
		Timestamps: true,
	})
	if err != nil {
		switch {
		case errors.Is(err, collector.ErrContainerNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, collector.ErrLogsUnsupported):
			writeError(w, http.StatusNotImplemented, err.Error())
		default:
			writeError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	defer func() {
		cancel()
		_ = stream.Close()
	}()

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	type readResult struct {
		entry collector.LogEntry
		err   error
	}
	results := make(chan readResult, 16)
	go func() {
		defer close(results)
		for {
			entry, err := stream.Next()
			select {
			case results <- readResult{entry: entry, err: err}:
			case <-streamCtx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()

	ticker := time.NewTicker(s.heartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-streamCtx.Done():
			return
		case <-ticker.C:
			if _, err := w.Write(logPingFrame); err != nil {
				return
			}
			flusher.Flush()
		case res, ok := <-results:
			if !ok {
				return
			}
			if res.err != nil {
				if errors.Is(res.err, io.EOF) || streamCtx.Err() != nil {
					return
				}
				b, err := json.Marshal(logErrorFrame{Type: "error", Error: res.err.Error()})
				if err == nil {
					_, _ = w.Write(append(b, '\n'))
					flusher.Flush()
				}
				return
			}
			b, err := json.Marshal(logLineFrame{
				Type:   "log",
				Stream: res.entry.Stream,
				TS:     res.entry.Timestamp,
				Text:   res.entry.Text,
			})
			if err != nil {
				continue
			}
			if _, err := w.Write(append(b, '\n')); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func requireSameOrigin(w http.ResponseWriter, r *http.Request) bool {
	if !auth.CheckSameOrigin(r) {
		writeError(w, http.StatusForbidden, "cross-origin request rejected")
		return false
	}
	return true
}

func (s *Server) requireWritable(w http.ResponseWriter) bool {
	if s.auth.ReadOnly() {
		writeError(w, http.StatusServiceUnavailable, "controls are disabled (read-only mode)")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
