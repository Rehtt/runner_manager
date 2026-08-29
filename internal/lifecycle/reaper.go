package lifecycle

import (
	"context"
	"log/slog"
	"time"

	"github.com/rehtt/runner_manager/internal/config"
	"github.com/rehtt/runner_manager/internal/gitea"
	"github.com/rehtt/runner_manager/internal/provider"
)

type Reaper struct {
	cfg       *config.Config
	tracker   *Tracker
	providers map[string]provider.Provider
	gitea     *gitea.Client
	log       *slog.Logger
}

func NewReaper(cfg *config.Config, tracker *Tracker, providers map[string]provider.Provider, g *gitea.Client, log *slog.Logger) *Reaper {
	if log == nil {
		log = slog.Default()
	}
	return &Reaper{cfg: cfg, tracker: tracker, providers: providers, gitea: g, log: log}
}

func (r *Reaper) Recover(ctx context.Context) {
	for name, p := range r.providers {
		switch name {
		case config.ProviderTencent:
			for region := range r.cfg.Tencent.Regions {
				r.adoptList(ctx, p, region)
			}
		default:
			r.adoptList(ctx, p, "")
		}
	}
}

func (r *Reaper) adoptList(ctx context.Context, p provider.Provider, region string) {
	list, err := p.ListManaged(ctx, region)
	if err != nil {
		r.log.Error("list managed instances failed", "region", region, "err", err)
		return
	}
	for _, inst := range list {
		r.tracker.Adopt(inst)
		r.log.Info("adopted managed instance", "id", inst.ID, "provider", inst.Provider, "region", inst.Region)
	}
}

func (r *Reaper) Run(ctx context.Context) {
	ticker := time.NewTicker(r.cfg.Lifecycle.PollInterval.Duration())
	defer ticker.Stop()
	r.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.tick(ctx)
		}
	}
}

func (r *Reaper) tick(ctx context.Context) {
	now := time.Now()
	registerTimeout := r.cfg.Lifecycle.RegisterTimeout.Duration()
	maxLifetime := r.cfg.Lifecycle.MaxLifetime.Duration()
	for _, item := range r.tracker.Snapshot() {
		age := now.Sub(item.CreatedAt)
		if age > maxLifetime {
			r.log.Info("destroying instance: max lifetime", "id", item.ID, "age", age)
			r.destroy(ctx, item)
			continue
		}
		exists, err := r.gitea.HasRunner(ctx, item.ID)
		if err != nil {
			r.log.Error("check gitea runner failed", "id", item.ID, "err", err)
			continue
		}
		if exists {
			r.tracker.MarkSeen(item.ID)
			continue
		}
		if item.SeenRunner {
			r.log.Info("destroying instance: runner gone", "id", item.ID)
			r.destroy(ctx, item)
			continue
		}
		if age > registerTimeout {
			r.log.Info("destroying instance: register timeout", "id", item.ID, "age", age)
			r.destroy(ctx, item)
		}
	}
}

func (r *Reaper) destroy(ctx context.Context, item Tracked) {
	p, ok := r.providers[item.Provider]
	if !ok {
		r.log.Error("destroy skipped: unknown provider", "id", item.ID, "provider", item.Provider)
		return
	}
	if err := p.Destroy(ctx, item.ID, item.Region); err != nil {
		r.log.Error("destroy instance failed", "id", item.ID, "provider", item.Provider, "region", item.Region, "err", err)
		return
	}
	r.tracker.Remove(item.ID)
}
