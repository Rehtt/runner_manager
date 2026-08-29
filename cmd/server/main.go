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

	providers := map[string]provider.Provider{}
	if cfg.TencentEnabled() {
		providers[config.ProviderTencent] = tencent.New(cfg.Tencent)
	}
	if cfg.RunpodEnabled() {
		providers[config.ProviderRunpod] = runpod.New(cfg.Runpod)
	}

	giteaClient := gitea.New(cfg.Gitea)
	tracker := lifecycle.NewTracker()
	mgr := manager.New(cfg, providers, giteaClient, tracker)
	reaper := lifecycle.NewReaper(cfg, tracker, providers, giteaClient, log)
	srvAPI := api.New(cfg, mgr, log)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	reaper.Recover(ctx)
	go reaper.Run(ctx)

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srvAPI.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		log.Info("listening", "addr", cfg.Listen)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error("http server failed", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Error("http shutdown failed", "err", err)
	}
}
