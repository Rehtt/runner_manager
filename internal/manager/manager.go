package manager

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/rehtt/runner_manager/internal/config"
	"github.com/rehtt/runner_manager/internal/gitea"
	"github.com/rehtt/runner_manager/internal/provider"
	"github.com/rehtt/runner_manager/internal/provider/tencent"
	"github.com/rehtt/runner_manager/internal/store"
	"github.com/rehtt/runner_manager/internal/userdata"
)

type Manager struct {
	cfg       *config.Config
	providers map[string]provider.Provider
	gitea     *gitea.Client
	store     *store.Store
}

func New(cfg *config.Config, providers map[string]provider.Provider, g *gitea.Client, st *store.Store) *Manager {
	return &Manager{cfg: cfg, providers: providers, gitea: g, store: st}
}

type CreateInput struct {
	Provider   string
	Image      string
	Region     string
	ChargeType string
	JobID      int64
	LimitLabel string
	DeliveryID string
}

type CreateResult struct {
	ID         string `json:"id"`
	Provider   string `json:"provider"`
	Region     string `json:"region"`
	ChargeType string `json:"charge_type"`
	Status     string `json:"status"`
}

type BootstrapResult struct {
	URL    string `json:"url"`
	Token  string `json:"token"`
	Labels string `json:"labels"`
}

func (m *Manager) Enqueue(in CreateInput) (already bool, err error) {
	in, err = m.normalize(in)
	if err != nil {
		return false, err
	}
	return m.store.Enqueue(store.EnqueueInput{
		JobID:      in.JobID,
		DeliveryID: in.DeliveryID,
		Provider:   in.Provider,
		Image:      in.Image,
		Region:     in.Region,
		ChargeType: in.ChargeType,
		LimitLabel: in.LimitLabel,
	})
}

func (m *Manager) Create(ctx context.Context, in CreateInput) (*CreateResult, error) {
	in, err := m.normalize(in)
	if err != nil {
		return nil, err
	}
	job, token, err := m.store.TryInsertManual(store.EnqueueInput{
		DeliveryID: in.DeliveryID,
		Provider:   in.Provider,
		Image:      in.Image,
		Region:     in.Region,
		ChargeType: in.ChargeType,
		LimitLabel: in.LimitLabel,
	}, m.cfg.Limits)
	if err != nil {
		if errors.Is(err, store.ErrLimit) {
			return nil, &Error{Status: 429, Message: "instance limit reached"}
		}
		return nil, err
	}
	return m.provision(ctx, job, token)
}

func (m *Manager) ProvisionClaimed(ctx context.Context, job *store.Job, token string) (*CreateResult, error) {
	return m.provision(ctx, job, token)
}

func (m *Manager) provision(ctx context.Context, job *store.Job, token string) (*CreateResult, error) {
	p, ok := m.providers[job.Provider]
	if !ok {
		_ = m.markAttemptFailed(job.ID)
		return nil, badRequest(fmt.Sprintf("provider %q is not configured", job.Provider))
	}
	params := userdata.Params{
		Mode:           m.cfg.Runner.Mode,
		ManagerURL:     m.cfg.Manager.PublicURL,
		BootstrapToken: token,
		DownloadURL:    m.cfg.Runner.DownloadURL,
	}
	var (
		script string
		err    error
	)
	if job.Provider == config.ProviderRunpod {
		script, err = userdata.RenderRunPod(params)
	} else {
		script, err = userdata.Render(params)
	}
	if err != nil {
		_ = m.markAttemptFailed(job.ID)
		return nil, err
	}
	req := provider.CreateRequest{
		Image:      job.Image,
		Region:     job.Region,
		ChargeType: provider.ChargeType(job.ChargeType),
		UserData:   script,
		ManagerID:  m.cfg.Manager.ID,
		JobID:      job.JobID,
	}
	if job.Provider == config.ProviderTencent && job.ChargeType == config.ChargeSpot {
		net, _ := m.cfg.RegionNet(job.Region)
		maxPrice, err := m.spotMaxPrice(ctx, p, job.Region, net.Zone)
		if err != nil {
			_ = m.markAttemptFailed(job.ID)
			return nil, err
		}
		req.MaxPrice = maxPrice
	}
	inst, err := p.Create(ctx, req)
	if err != nil {
		if job.JobID != 0 {
			lookupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			found := m.findCreatedInstance(lookupCtx, p, job)
			cancel()
			if found != nil {
				return m.markCreated(job, found)
			}
		}
		_ = m.markAttemptFailed(job.ID)
		return nil, err
	}
	return m.markCreated(job, inst)
}

func (m *Manager) markCreated(job *store.Job, inst *provider.Instance) (*CreateResult, error) {
	if job.InstanceID != "" && job.InstanceID != inst.ID {
		slog.Warn("instance id mismatch", "store_id", job.ID, "existing", job.InstanceID, "created", inst.ID)
	}
	if err := m.store.MarkCreated(job.ID, inst.ID); err != nil {
		return nil, err
	}
	return &CreateResult{
		ID:         inst.ID,
		Provider:   job.Provider,
		Region:     job.Region,
		ChargeType: job.ChargeType,
		Status:     store.StateCreated,
	}, nil
}

func (m *Manager) findCreatedInstance(ctx context.Context, p provider.Provider, job *store.Job) *provider.Instance {
	list, err := p.ListManaged(ctx, job.Region)
	if err != nil {
		slog.Warn("list managed after create failure", "job_id", job.JobID, "err", err)
		return nil
	}
	for i := range list {
		if list[i].HasJobID && list[i].JobID == job.JobID {
			return &list[i]
		}
	}
	return nil
}

func (m *Manager) markAttemptFailed(id int64) error {
	adopted, err := m.store.MarkAttemptFailed(
		id,
		m.cfg.Lifecycle.MaxAttempts,
		m.cfg.Lifecycle.RetryBackoff.Duration(),
		m.cfg.Lifecycle.RetryBackoffMax.Duration(),
	)
	if adopted {
		slog.Warn("create reported failure but instance exists, keeping it for reaper", "store_id", id)
	}
	return err
}

func (m *Manager) Destroy(ctx context.Context, id, region, providerName string) error {
	if id == "" {
		return badRequest("instance id is required")
	}
	var job *store.Job
	if tracked, err := m.store.GetByInstanceID(id); err == nil {
		job = tracked
		if providerName == "" {
			providerName = tracked.Provider
		}
		if region == "" {
			region = tracked.Region
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if providerName == "" {
		return badRequest("provider is required")
	}
	p, ok := m.providers[providerName]
	if !ok {
		return badRequest(fmt.Sprintf("provider %q is not configured", providerName))
	}
	if providerName == config.ProviderTencent {
		if region == "" {
			return badRequest("region is required")
		}
		if _, ok := m.cfg.RegionNet(region); !ok {
			return badRequest(fmt.Sprintf("region %q is not configured", region))
		}
	}
	if job != nil {
		_ = m.store.MarkDestroying(job.ID)
	}
	if err := p.Destroy(ctx, id, region); err != nil {
		return err
	}
	if job != nil {
		_ = m.store.MarkDestroyed(job.ID)
	}
	return nil
}

func (m *Manager) DestroyJob(ctx context.Context, job *store.Job) error {
	if job.InstanceID == "" {
		return m.store.MarkDestroyed(job.ID)
	}
	return m.Destroy(ctx, job.InstanceID, job.Region, job.Provider)
}

func (m *Manager) FinishWorkflowJob(ctx context.Context, jobID int64, runnerName string) error {
	job, err := m.store.GetByJobID(jobID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if job.State == store.StateDestroyed || job.State == store.StateDestroying || job.State == store.StateAbandoned {
		return nil
	}
	if job.InstanceID == "" {
		return m.store.CancelQueued(jobID)
	}
	if runnerName != "" && runnerName != job.InstanceID {
		return nil
	}
	return m.DestroyJob(ctx, job)
}

func (m *Manager) Bootstrap(ctx context.Context, token, instanceID string) (*BootstrapResult, error) {
	job, err := m.store.ClaimBootstrap(token, instanceID)
	if err != nil {
		return nil, &Error{Status: 401, Message: "unauthorized"}
	}
	reg, err := m.gitea.RegistrationToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("gitea token: %w", err)
	}
	if err := m.store.InvalidateBootstrap(job.ID); err != nil {
		return nil, err
	}
	return &BootstrapResult{
		URL:    m.cfg.Gitea.URL,
		Token:  reg,
		Labels: strings.Join(m.cfg.Gitea.Labels, ","),
	}, nil
}

func (m *Manager) ClaimNext() (*store.Job, string, error) {
	return m.store.ClaimNext(m.cfg.Limits)
}

func (m *Manager) ListLifecycle() ([]store.Job, error) {
	return m.store.ListLifecycle()
}

func (m *Manager) ListReconcile() ([]store.Job, error) {
	return m.store.ListReconcile()
}

func (m *Manager) ListDestroying() ([]store.Job, error) {
	return m.store.ListDestroying()
}

func (m *Manager) ListAll(states ...string) ([]store.Job, error) {
	return m.store.ListAll(states...)
}

func (m *Manager) CountActive(provider, label string) (int, error) {
	return m.store.CountActive(provider, label)
}

func (m *Manager) MarkRegistered(id int64) error {
	return m.store.MarkRegistered(id)
}

func (m *Manager) MarkAttemptFailed(id int64) error {
	return m.markAttemptFailed(id)
}

func (m *Manager) RequeueCreating(id int64) error {
	return m.store.RequeueCreating(id)
}

func (m *Manager) AdoptExisting(id int64) error {
	return m.store.AdoptExisting(id)
}

func (m *Manager) TouchDestroying(id int64) error {
	return m.store.MarkDestroying(id)
}

func (m *Manager) MarkDestroyed(id int64) error {
	return m.store.MarkDestroyed(id)
}

func (m *Manager) Adopt(in store.AdoptInput) error {
	return m.store.Adopt(in)
}

func (m *Manager) GC() error {
	return m.store.GC()
}

func (m *Manager) RunnerNames(ctx context.Context) (map[string]struct{}, error) {
	return m.gitea.RunnerNames(ctx)
}

func (m *Manager) Provider(name string) (provider.Provider, bool) {
	p, ok := m.providers[name]
	return p, ok
}

func (m *Manager) Providers() map[string]provider.Provider {
	return m.providers
}

func (m *Manager) normalize(in CreateInput) (CreateInput, error) {
	in.Provider = m.cfg.ResolveProvider(in.Provider)
	if in.Provider == "" {
		return in, badRequest("provider is required")
	}
	if _, ok := m.providers[in.Provider]; !ok {
		return in, badRequest(fmt.Sprintf("provider %q is not configured", in.Provider))
	}
	in.Image = firstNonEmpty(in.Image, m.cfg.Defaults.Image)
	in.Region = firstNonEmpty(in.Region, m.cfg.Defaults.Region)
	in.ChargeType = m.cfg.ResolveChargeType(in.ChargeType)
	if in.Image == "" {
		return in, badRequest("image is required")
	}
	if in.ChargeType != config.ChargePostpaid && in.ChargeType != config.ChargeSpot {
		return in, badRequest("charge_type must be postpaid or spot")
	}
	if err := m.validateRegion(in.Provider, in.Region); err != nil {
		return in, err
	}
	return in, nil
}

func (m *Manager) validateRegion(provName, region string) error {
	switch provName {
	case config.ProviderTencent:
		if region == "" {
			return badRequest("region is required")
		}
		if _, ok := m.cfg.RegionNet(region); !ok {
			return badRequest(fmt.Sprintf("region %q is not configured", region))
		}
	case config.ProviderRunpod:
		if !m.cfg.RunpodAllowsDatacenter(region) {
			return badRequest(fmt.Sprintf("region %q is not in runpod.datacenters", region))
		}
	}
	return nil
}

func (m *Manager) spotMaxPrice(ctx context.Context, p provider.Provider, region, zone string) (string, error) {
	capValue, hasCap := tencent.ParseMaxPrice(m.cfg.Tencent.SpotMaxPrice)
	unit, err := p.SpotPrice(ctx, region, zone, m.cfg.Tencent.InstanceType)
	if err != nil {
		if hasCap {
			return tencent.FormatMaxPrice(capValue, 1, 0, false), nil
		}
		return "", fmt.Errorf("spot price: %w", err)
	}
	return tencent.FormatMaxPrice(unit, m.cfg.Tencent.SpotPriceBuffer, capValue, hasCap), nil
}

type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return e.Message }

func badRequest(msg string) error {
	return &Error{Status: 400, Message: msg}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
