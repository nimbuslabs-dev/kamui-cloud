package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/config"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/connect"
	httpapi "github.com/nimbuslabs-dev/kamui-cloud/api/internal/http"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/registry"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/scheduler"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s\n", err)
		os.Exit(1)
	}

	reg := registry.NewRegistry()
	queue := scheduler.NewQueue(time.Now)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	engine, idStore, connStore, workerStore, runtimeStore, deployStore, services, closeCore, err := openCore(ctx, cfg)
	if err != nil {
		slog.Error("initialize core", "error", err)
		os.Exit(1)
	}
	defer closeCore()
	router, err := httpapi.NewRouterWithServices(cfg, reg, queue, engine, idStore, connStore, workerStore, runtimeStore, deployStore, services, ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "initialize API: %v\n", err)
		os.Exit(1)
	}
	if cfg.MDNSEnabled {
		hostname, _ := os.Hostname()
		if hostname == "" {
			hostname = "kamui-cloud"
		}
		endpoints := connect.DiscoverLocalEndpoints(cfg.CLIGatewayPort, "https")
		for _, ep := range endpoints {
			if ep.Kind == "lan" && ep.Address != "" {
				_ = connect.StartMDNSResponder(ctx, connect.MDNSService{
					Instance: "kamui-" + hostname,
					Host:     hostname,
					Address:  ep.Address,
					Port:     cfg.CLIGatewayPort,
					TXT:      map[string]string{"version": "1", "tls": "1"},
				})
				break
			}
		}
	}

	host := "127.0.0.1"
	if os.Getenv("KAMUI_CORE_EXECUTOR") == "manager" {
		host = ""
	}
	srv := &http.Server{
		Addr:              net.JoinHostPort(host, cfg.Port),
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      160 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	cleanupDone := make(chan struct{})
	go func() { defer close(cleanupDone); services.Backups.RunCleanup(ctx) }()
	defer func() { stop(); <-cleanupDone }()
	engineDone := make(chan struct{})
	go func() { defer close(engineDone); engine.Run(ctx) }()
	defer func() { stop(); <-engineDone }()

	deployDone := make(chan struct{})
	go func() { defer close(deployDone); deployStore.RunReconciliation(ctx) }()
	defer func() { stop(); <-deployDone }()

	alertsDone := make(chan struct{})
	go func() { defer close(alertsDone); services.Ops.RunHealthAlerts(ctx) }()
	defer func() { stop(); <-alertsDone }()

	serverErr := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case err := <-serverErr:
		fmt.Fprintf(os.Stderr, "server error: %s\n", err)
		os.Exit(1)
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			fmt.Fprintf(os.Stderr, "shutdown error: %s\n", err)
			os.Exit(1)
		}
	}
}
