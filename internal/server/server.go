package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/NotHriz/hriz-dash/internal/auth"
	"github.com/NotHriz/hriz-dash/internal/collector"
	"github.com/NotHriz/hriz-dash/internal/config"
	"github.com/NotHriz/hriz-dash/internal/hub"
)

// DockerAPI abstracts DockerClient for server integration tests.
type DockerAPI interface {
	Collect(ctx context.Context) ([]collector.ContainerMetrics, error)
	Action(ctx context.Context, name, action string) error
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
	Config    *config.Config
	Host      *collector.HostCollector
	Storage   *collector.StorageCollector
	Docker    DockerAPI
	Auth      *auth.Manager
	StaticFS  fs.FS
	Heartbeat time.Duration
}

// Server serves the embedded dashboard UI, live SSE stream, and authenticated container API.
type Server struct {
	cfg      *config.Config
	host     *collector.HostCollector
	storage  *collector.StorageCollector
	docker   DockerAPI
	auth     *auth.Manager
	staticFS fs.FS
	hub      *hub.Hub
	mux      *http.ServeMux

	serviceByContainer map[string]config.ServiceConfig
}

// New constructs a Server and registers all HTTP routes.
func New(deps Dependencies) *Server {
	svcMap := make(map[string]config.ServiceConfig, len(deps.Config.Services))
	for _, svc := range deps.Config.Services {
		if svc.Container != "" {
			svcMap[svc.Container] = svc
		}
	}

	s := &Server{
		cfg:                deps.Config,
		host:               deps.Host,
		storage:            deps.Storage,
		docker:             deps.Docker,
		auth:               deps.Auth,
		staticFS:           deps.StaticFS,
		serviceByContainer: svcMap,
		mux:                http.NewServeMux(),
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

// Stop halts the SSE hub polling loop cleanly.
func (s *Server) Stop() {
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
	s.mux.HandleFunc("POST /api/containers/{name}/{action}", s.handleContainerAction)

	if s.staticFS != nil {
		fileServer := http.FileServer(http.FS(s.staticFS))
		s.mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" || strings.HasSuffix(r.URL.Path, ".html") {
				w.Header().Set("Cache-Control", "no-cache")
			} else {
				w.Header().Set("Cache-Control", "public, max-age=300")
			}
			fileServer.ServeHTTP(w, r)
		})
	}
}

func (s *Server) buildSnapshot(ctx context.Context) Snapshot {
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

	configured := make(map[string]bool, len(s.cfg.Services))
	services := make([]ServiceView, 0, len(s.cfg.Services))
	for _, svc := range s.cfg.Services {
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
		Groups:      s.cfg.OrderedGroups(),
		Services:    services,
		Other:       other,
		DockerError: dockerErr,
		ReadOnly:    s.auth.ReadOnly(),
	}
}

func (s *Server) collectJSON(ctx context.Context) []byte {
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
	if !auth.CheckSameOrigin(r) {
		writeError(w, http.StatusForbidden, "cross-origin request rejected")
		return
	}
	if s.auth.ReadOnly() {
		writeError(w, http.StatusServiceUnavailable, "controls are disabled (read-only mode)")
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
	if !auth.CheckSameOrigin(r) {
		writeError(w, http.StatusForbidden, "cross-origin request rejected")
		return
	}
	http.SetCookie(w, s.auth.LogoutCookie())
	writeJSON(w, http.StatusOK, map[string]bool{"authenticated": false})
}

func (s *Server) handleContainerAction(w http.ResponseWriter, r *http.Request) {
	if !auth.CheckSameOrigin(r) {
		writeError(w, http.StatusForbidden, "cross-origin request rejected")
		return
	}
	if s.auth.ReadOnly() {
		writeError(w, http.StatusServiceUnavailable, "controls are disabled (read-only mode)")
		return
	}
	if !s.auth.IsAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "unlock controls to manage containers")
		return
	}

	name := strings.TrimSpace(r.PathValue("name"))
	action := strings.TrimSpace(r.PathValue("action"))
	switch action {
	case "start", "stop", "restart":
	default:
		writeError(w, http.StatusBadRequest, "unsupported action")
		return
	}

	if svc, ok := s.serviceByContainer[name]; ok && !svc.ActionsAllowed() {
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

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
