package lifecycle

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/rehtt/runner_manager/internal/config"
	"github.com/rehtt/runner_manager/internal/manager"
	"github.com/rehtt/runner_manager/internal/store"
)

const createTimeout = 2 * time.Minute

type Worker struct {
	cfg         *config.Config
	mgr         *manager.Manager
	log         *slog.Logger
	kick        chan struct{}
	concurrency int
}

func NewWorker(cfg *config.Config, mgr *manager.Manager, log *slog.Logger) *Worker {
	if log == nil {
		log = slog.Default()
	}
	conc := cfg.Lifecycle.CreateConcurrency
	if conc < 1 {
		conc = 1
	}
	return &Worker{
		cfg:         cfg,
		mgr:         mgr,
		log:         log,
		kick:        make(chan struct{}, 1),
		concurrency: conc,
	}
}

func (w *Worker) Kick() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

func (w *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.cfg.Lifecycle.PollInterval.Duration())
	defer ticker.Stop()
	w.drain(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.kick:
			w.drain(ctx)
		case <-ticker.C:
			w.drain(ctx)
		}
	}
}

func (w *Worker) drain(ctx context.Context) {
	sem := make(chan struct{}, w.concurrency)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		// 先占并发额度再领 job：关停时若卡在等额度，不能已经把 job 领成 creating
		if !acquire(ctx, sem) {
			return
		}
		job, token, err := w.mgr.ClaimNext()
		if err != nil {
			w.log.Error("claim next job failed", "err", err)
			<-sem
			return
		}
		if job == nil {
			<-sem
			return
		}
		wg.Add(1)
		go func(job *store.Job, token string) {
			defer wg.Done()
			defer func() { <-sem }()
			createCtx, cancel := context.WithTimeout(context.Background(), createTimeout)
			defer cancel()
			out, err := w.mgr.ProvisionClaimed(createCtx, job, token)
			if err != nil {
				w.log.Error("create instance failed", "job_id", job.JobID, "store_id", job.ID, "err", err)
				return
			}
			w.log.Info("created instance", "id", out.ID, "provider", out.Provider, "job_id", job.JobID)
		}(job, token)
	}
}

func acquire(ctx context.Context, sem chan struct{}) bool {
	select {
	case sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}
