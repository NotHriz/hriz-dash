package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/NotHriz/hriz-dash/internal/config"
)

const configReloadWarning = "Config reload failed — using last valid config"

type selfContainerUpdater interface {
	SetSelfContainer(name string)
}

type configValidationError struct {
	err error
}

func (e *configValidationError) Error() string {
	return e.err.Error()
}

func (e *configValidationError) Unwrap() error {
	return e.err
}

// ReloadResult describes the outcome of an explicit configuration reload.
type ReloadResult struct {
	Changed         bool     `json:"changed"`
	RestartRequired []string `json:"restart_required,omitempty"`
}

type reloadResponse struct {
	Status          string   `json:"status"`
	Changed         bool     `json:"changed"`
	RestartRequired []string `json:"restart_required,omitempty"`
}

func buildServiceMap(services []config.ServiceConfig) map[string]config.ServiceConfig {
	svcMap := make(map[string]config.ServiceConfig, len(services))
	for _, svc := range services {
		if svc.Container != "" {
			svcMap[svc.Container] = svc
		}
	}
	return svcMap
}

func (s *Server) setConfigError(msg string) bool {
	s.cfgMu.Lock()
	changed := s.configError != msg
	s.configError = msg
	s.cfgMu.Unlock()
	return changed
}

func (s *Server) applyParsedConfig(nextCfg *config.Config, sum [32]byte) []string {
	restartRequired := nextCfg.ApplyRestartOnlyFrom(s.baseCfg)
	svcMap := buildServiceMap(nextCfg.Services)

	if s.host != nil {
		s.host.UpdateConfig(nextCfg.Server.DisplayName, nextCfg.Network.PrimaryIface, nextCfg.Network.VPNIface)
	}
	if s.storage != nil {
		s.storage.SetMounts(nextCfg.Mounts)
	}
	if updater, ok := s.docker.(selfContainerUpdater); ok {
		updater.SetSelfContainer(nextCfg.Server.SelfContainer)
	}
	if interval := time.Duration(nextCfg.Server.PollIntervalMS) * time.Millisecond; interval > 0 && s.hub != nil {
		s.hub.SetInterval(interval)
	}

	s.cfgMu.Lock()
	s.cfg = nextCfg
	s.serviceByContainer = svcMap
	s.configError = ""
	s.cfgMu.Unlock()

	s.lastValidHash = sum
	s.hasLastHash = true
	s.hasFailedHash = false
	s.lastErrSig = ""

	return restartRequired
}

// ReloadConfig explicitly re-reads, validates, and atomically applies the configuration file.
// Invalid or unreadable files never mutate live state and set a sanitized config warning banner.
func (s *Server) ReloadConfig() (ReloadResult, error) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	cfgPath := strings.TrimSpace(s.configPath)
	if cfgPath == "" {
		return ReloadResult{}, errors.New("config path is not configured")
	}

	data, err := os.ReadFile(cfgPath)
	if err != nil {
		s.hasFailedHash = false
		s.lastErrSig = "read:" + err.Error()
		if s.setConfigError(configReloadWarning) && s.hub != nil {
			s.hub.TriggerNow()
		}
		return ReloadResult{}, fmt.Errorf("read config: %w", err)
	}

	sum := sha256.Sum256(data)
	nextCfg, err := config.Parse(data)
	if err != nil {
		s.lastFailedHash = sum
		s.hasFailedHash = true
		s.lastErrSig = "parse:" + hex.EncodeToString(sum[:])
		if s.setConfigError(configReloadWarning) && s.hub != nil {
			s.hub.TriggerNow()
		}
		return ReloadResult{}, &configValidationError{err: err}
	}

	changed := !s.hasLastHash || sum != s.lastValidHash
	restartRequired := s.applyParsedConfig(nextCfg, sum)
	if s.hub != nil {
		s.hub.TriggerNow()
	}

	return ReloadResult{
		Changed:         changed,
		RestartRequired: restartRequired,
	}, nil
}

// maybeReloadOnTick checks configPath for changes on active SSE ticks only.
// Unchanged files skip TOML parsing; repeated identical failures are logged once.
func (s *Server) maybeReloadOnTick() {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	cfgPath := strings.TrimSpace(s.configPath)
	if cfgPath == "" {
		return
	}

	data, err := os.ReadFile(cfgPath)
	if err != nil {
		errSig := "read:" + err.Error()
		s.setConfigError(configReloadWarning)
		s.hasFailedHash = false
		if errSig != s.lastErrSig {
			s.logf("config auto-reload failed (read): %v", err)
			s.lastErrSig = errSig
		}
		return
	}

	sum := sha256.Sum256(data)
	if s.hasLastHash && sum == s.lastValidHash {
		s.cfgMu.RLock()
		hadErr := s.configError != ""
		s.cfgMu.RUnlock()
		if hadErr || s.lastErrSig != "" {
			s.setConfigError("")
			s.lastErrSig = ""
			s.hasFailedHash = false
			s.logf("config auto-reload recovered: reverted to last valid config")
		}
		return
	}

	if s.hasFailedHash && sum == s.lastFailedHash {
		return
	}

	nextCfg, err := config.Parse(data)
	if err != nil {
		errSig := "parse:" + hex.EncodeToString(sum[:])
		s.setConfigError(configReloadWarning)
		s.lastFailedHash = sum
		s.hasFailedHash = true
		if errSig != s.lastErrSig {
			s.logf("config auto-reload failed (validation): %v", err)
			s.lastErrSig = errSig
		}
		return
	}

	restartRequired := s.applyParsedConfig(nextCfg, sum)
	if len(restartRequired) > 0 {
		s.logf("config auto-reloaded (restart required for: %s)", strings.Join(restartRequired, ", "))
	} else {
		s.logf("config auto-reloaded")
	}
}

func (s *Server) handleConfigReload(w http.ResponseWriter, r *http.Request) {
	if !requireSameOrigin(w, r) || !s.requireWritable(w) {
		return
	}
	if !s.auth.IsAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "unlock controls to reload config")
		return
	}

	res, err := s.ReloadConfig()
	if err != nil {
		var valErr *configValidationError
		if errors.As(err, &valErr) {
			writeError(w, http.StatusBadRequest, valErr.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, reloadResponse{
		Status:          "ok",
		Changed:         res.Changed,
		RestartRequired: res.RestartRequired,
	})
}
