package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/NotHriz/hriz-dash/internal/auth"
	"github.com/NotHriz/hriz-dash/internal/collector"
	"github.com/NotHriz/hriz-dash/internal/config"
	"github.com/NotHriz/hriz-dash/internal/server"
	"github.com/NotHriz/hriz-dash/web"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "hash-password" {
		if err := runHashPassword(); err != nil {
			log.Fatalf("hash-password: %v", err)
		}
		return
	}

	cfgPath := flag.String("config", envOrDefault("DASH_CONFIG", "/etc/hriz-dash/config.toml"), "path to TOML configuration file")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config %s: %v", *cfgPath, err)
	}

	authMgr, authErr := auth.NewManager(os.Getenv("DASH_PASSWORD_HASH"), os.Getenv("DASH_SESSION_SECRET"), auth.Options{})
	if authErr != nil {
		log.Printf("auth warning: %v", authErr)
	}
	if authMgr.ReadOnly() {
		log.Printf("auth: running in read-only mode (container controls disabled)")
	} else {
		log.Printf("auth: action controls protected by password hash")
	}

	hostCollector := collector.NewHostCollector(collector.HostOptions{
		ProcRoot:     cfg.Server.HostProc,
		SysRoot:      cfg.Server.HostSys,
		HostRoot:     cfg.Server.HostRoot,
		DisplayName:  cfg.Server.DisplayName,
		PrimaryIface: cfg.Network.PrimaryIface,
		VPNIface:     cfg.Network.VPNIface,
	})
	storageCollector := collector.NewStorageCollector(collector.StorageOptions{
		ProcRoot: cfg.Server.HostProc,
		HostRoot: cfg.Server.HostRoot,
		Mounts:   cfg.Mounts,
	})
	dockerClient := collector.NewDockerClient(collector.DockerOptions{
		SocketPath:    cfg.Server.DockerSocket,
		SelfContainer: cfg.Server.SelfContainer,
	})

	srv := server.New(server.Dependencies{
		Config:     cfg,
		ConfigPath: *cfgPath,
		Host:       hostCollector,
		Storage:    storageCollector,
		Docker:     dockerClient,
		Auth:       authMgr,
		StaticFS:   web.Assets(),
		Heartbeat:  15 * time.Second,
	})

	httpSrv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      0, // SSE streams must never hit a server-wide WriteTimeout.
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		log.Printf("hriz-dash listening on %s (config=%s)", cfg.Server.Listen, *cfgPath)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	sighupCh := make(chan os.Signal, 1)
	signal.Notify(sighupCh, syscall.SIGHUP)
	defer signal.Stop(sighupCh)

	for {
		select {
		case <-sighupCh:
			res, err := srv.ReloadConfig()
			if err != nil {
				log.Printf("SIGHUP config reload failed: %v", err)
			} else if len(res.RestartRequired) > 0 {
				log.Printf("SIGHUP config reloaded (changed=%t, restart required for: %s)", res.Changed, strings.Join(res.RestartRequired, ", "))
			} else {
				log.Printf("SIGHUP config reloaded (changed=%t)", res.Changed)
			}
		case <-sigCh:
			log.Printf("shutting down...")
			srv.Stop()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := httpSrv.Shutdown(ctx); err != nil {
				log.Printf("shutdown error: %v", err)
			}
			return
		}
	}
}

func runHashPassword() error {
	fi, err := os.Stdin.Stat()
	if err == nil && (fi.Mode()&os.ModeCharDevice) != 0 {
		fmt.Fprint(os.Stderr, "Enter password/PIN: ")
	}
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && err != io.EOF {
		return err
	}
	password := strings.TrimRight(line, "\r\n")
	if password == "" {
		return fmt.Errorf("password cannot be empty")
	}

	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	secret, err := auth.GenerateSessionSecret()
	if err != nil {
		return err
	}
	fmt.Printf("DASH_PASSWORD_HASH=%s\n", hash)
	fmt.Printf("DASH_SESSION_SECRET=%s\n", secret)
	return nil
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
