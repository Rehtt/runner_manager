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
	cfg      *config.Config
	tracker  *Tracker
	provider provider.Provider
	gitea    *gitea.Client
	log      *slog.Logger
}

func NewReaper(cfg *config.Config, tracker *Tracker, p provider.Provider, g *gitea.Client, log *slog.Logger) *Reaper {
	if log == nil {
		log = slog.Default()
	}
	return &Reaper{cfg: cfg, tracker: tracker, provider: p, gitea: g, log: log}
}

func (r *Reaper) Recover(ctx context.Context) {
	for region := range r.cfg.Tencent.Regions {
		list, err := r.provider.ListManaged(ctx, region)
		if err != nil {
			r.log.Error("list managed instances failed", "region", region, "err", err)
			continue
		}
		for _, inst := range list {
			r.tracker.Adopt(inst)
			r.log.Info("adopted managed instance", "id", inst.ID, "region", region)
		}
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
	if err := r.provider.Destroy(ctx, item.ID, item.Region); err != nil {
		r.log.Error("destroy instance failed", "id", item.ID, "region", item.Region, "err", err)
		return
	}
	r.tracker.Remove(item.ID)
}
