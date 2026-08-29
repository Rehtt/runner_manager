package lifecycle

import (
	"context"
	"log/slog"
	"time"

	"github.com/rehtt/runner_manager/internal/config"
	"github.com/rehtt/runner_manager/internal/manager"
	"github.com/rehtt/runner_manager/internal/provider"
	"github.com/rehtt/runner_manager/internal/store"
)

type Reaper struct {
	cfg    *config.Config
	mgr    *manager.Manager
	log    *slog.Logger
	worker *Worker
}

func NewReaper(cfg *config.Config, mgr *manager.Manager, worker *Worker, log *slog.Logger) *Reaper {
	if log == nil {
		log = slog.Default()
	}
	return &Reaper{cfg: cfg, mgr: mgr, log: log, worker: worker}
}

func (r *Reaper) Recover(ctx context.Context) {
	cloud := map[string]struct{}{}
	for name, p := range r.mgr.Providers() {
		switch name {
		case config.ProviderTencent:
			for region := range r.cfg.Tencent.Regions {
				r.adoptList(ctx, p, region, cloud)
			}
		default:
			r.adoptList(ctx, p, "", cloud)
		}
	}

	jobs, err := r.mgr.ListReconcile()
	if err != nil {
		r.log.Error("list jobs for recover failed", "err", err)
		return
	}
	for _, job := range jobs {
		switch job.State {
		case store.StateDestroying:
			r.log.Info("retry destroy after restart", "id", job.InstanceID, "store_id", job.ID)
			if err := r.mgr.DestroyJob(ctx, &job); err != nil {
				r.log.Error("retry destroy failed", "id", job.InstanceID, "err", err)
			}
		case store.StateCreating:
			if job.InstanceID == "" {
				_ = r.mgr.RequeueCreating(job.ID)
				continue
			}
			// bootstrap 回填过 instance_id：实例真实存在过，别当没创建重来
			if _, ok := cloud[job.InstanceID]; ok {
				r.log.Info("adopting instance left in creating", "id", job.InstanceID, "store_id", job.ID)
				_ = r.mgr.AdoptExisting(job.ID)
			} else {
				_ = r.mgr.MarkDestroyed(job.ID)
			}
		case store.StateCreated, store.StateRegistered:
			if job.InstanceID == "" {
				_ = r.mgr.RequeueCreating(job.ID)
				continue
			}
			if _, ok := cloud[job.InstanceID]; !ok {
				r.log.Info("instance missing on cloud, mark destroyed", "id", job.InstanceID)
				_ = r.mgr.MarkDestroyed(job.ID)
			}
		}
	}
	if r.worker != nil {
		r.worker.Kick()
	}
}

func (r *Reaper) adoptList(ctx context.Context, p provider.Provider, region string, cloud map[string]struct{}) {
	list, err := p.ListManaged(ctx, region)
	if err != nil {
		r.log.Error("list managed instances failed", "region", region, "err", err)
		return
	}
	for _, inst := range list {
		cloud[inst.ID] = struct{}{}
		in := store.AdoptInput{
			Provider:   inst.Provider,
			Region:     inst.Region,
			ChargeType: string(inst.ChargeType),
			InstanceID: inst.ID,
			CreatedAt:  inst.CreatedAt,
			JobID:      inst.JobID,
			HasJobID:   inst.HasJobID,
		}
		if err := r.mgr.Adopt(in); err != nil {
			r.log.Error("adopt managed instance failed", "id", inst.ID, "err", err)
			continue
		}
		r.log.Info("adopted managed instance", "id", inst.ID, "provider", inst.Provider, "region", inst.Region, "job_id", inst.JobID)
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
	if err := r.mgr.GC(); err != nil {
		r.log.Error("job gc failed", "err", err)
	}
	r.retryDestroying(ctx)
	now := time.Now()
	registerTimeout := r.cfg.Lifecycle.RegisterTimeout.Duration()
	maxLifetime := r.cfg.Lifecycle.MaxLifetime.Duration()
	items, err := r.mgr.ListLifecycle()
	if err != nil {
		r.log.Error("list lifecycle jobs failed", "err", err)
		return
	}
	names, namesErr := r.mgr.RunnerNames(ctx)
	if namesErr != nil {
		r.log.Error("list gitea runners failed", "err", namesErr)
	}
	for _, item := range items {
		if item.InstanceID == "" {
			continue
		}
		born := item.InstanceCreatedAt
		if born <= 0 {
			born = item.CreatedAt
		}
		age := now.Sub(time.Unix(born, 0))
		if age > maxLifetime {
			r.log.Info("destroying instance: max lifetime", "id", item.InstanceID, "age", age)
			r.destroy(ctx, item)
			continue
		}
		if namesErr != nil {
			continue
		}
		if _, exists := names[item.InstanceID]; exists {
			if item.State != store.StateRegistered {
				_ = r.mgr.MarkRegistered(item.ID)
			}
			continue
		}
		if item.State == store.StateRegistered {
			r.log.Info("destroying instance: runner gone", "id", item.InstanceID)
			r.destroy(ctx, item)
			continue
		}
		if age > registerTimeout {
			r.log.Info("destroying instance: register timeout", "id", item.InstanceID, "age", age)
			r.destroy(ctx, item)
		}
	}
}

func (r *Reaper) retryDestroying(ctx context.Context) {
	jobs, err := r.mgr.ListDestroying()
	if err != nil {
		r.log.Error("list destroying jobs failed", "err", err)
		return
	}
	interval := r.cfg.Lifecycle.DestroyRetryInterval.Duration()
	now := time.Now().Unix()
	for _, job := range jobs {
		if interval > 0 && now-job.UpdatedAt < int64(interval.Seconds()) {
			continue
		}
		r.log.Info("retry destroy", "id", job.InstanceID, "store_id", job.ID)
		if err := r.mgr.DestroyJob(ctx, &job); err != nil {
			r.log.Error("retry destroy failed", "id", job.InstanceID, "store_id", job.ID, "err", err)
			// Destroy 在 provider/region 校验失败时不会刷新 updated_at，这里补一次，
			// 否则节流失效会变成每个 tick 重试并刷日志
			_ = r.mgr.TouchDestroying(job.ID)
			continue
		}
		if r.worker != nil {
			r.worker.Kick()
		}
	}
}

func (r *Reaper) destroy(ctx context.Context, item store.Job) {
	if err := r.mgr.DestroyJob(ctx, &item); err != nil {
		r.log.Error("destroy instance failed", "id", item.InstanceID, "provider", item.Provider, "region", item.Region, "err", err)
		return
	}
	if r.worker != nil {
		r.worker.Kick()
	}
}
