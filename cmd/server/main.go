package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rehtt/runner_manager/internal/api"
	"github.com/rehtt/runner_manager/internal/config"
	"github.com/rehtt/runner_manager/internal/gitea"
	"github.com/rehtt/runner_manager/internal/lifecycle"
	"github.com/rehtt/runner_manager/internal/manager"
	"github.com/rehtt/runner_manager/internal/provider"
	"github.com/rehtt/runner_manager/internal/provider/runpod"
	"github.com/rehtt/runner_manager/internal/provider/tencent"
	"github.com/rehtt/runner_manager/internal/store"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to config file")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(log)

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Error("load config failed", "err", err)
		os.Exit(1)
	}

	for _, w := range cfg.Warnings() {
		log.Warn(w)
	}

	st, err := store.Open(cfg)
	if err != nil {
		log.Error("open store failed", "err", err)
		os.Exit(1)
	}
	defer st.Close()

	providers := map[string]provider.Provider{}
	if cfg.TencentEnabled() {
		providers[config.ProviderTencent] = tencent.New(cfg.Tencent, cfg.Manager.ID)
	}
	if cfg.RunpodEnabled() {
		providers[config.ProviderRunpod] = runpod.New(cfg.Runpod, cfg.Manager.ID)
	}

	giteaClient := gitea.New(cfg.Gitea)
	mgr := manager.New(cfg, providers, giteaClient, st)
	worker := lifecycle.NewWorker(cfg, mgr, log)
	reaper := lifecycle.NewReaper(cfg, mgr, worker, log)
	srvAPI := api.New(cfg, mgr, worker.Kick, log)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	reaper.Recover(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		worker.Run(ctx)
	}()
	go reaper.Run(ctx)

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srvAPI.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      3 * time.Minute,
		IdleTimeout:       60 * time.Second,
	}
	go func() {
		log.Info("listening", "addr", cfg.Listen, "manager_id", cfg.Manager.ID)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("http server failed", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	timeout := cfg.Lifecycle.ShutdownTimeout.Duration()
	if timeout <= 0 {
		timeout = 150 * time.Second
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Error("http shutdown failed", "err", err)
	}
	waitUntil(shutdownCtx, srvAPI.Wait)
	waitUntil(shutdownCtx, func() { <-workerDone })
}

func waitUntil(ctx context.Context, fn func()) {
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
