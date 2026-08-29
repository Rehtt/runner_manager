package manager

import (
	"context"
	"fmt"

	"github.com/rehtt/runner_manager/internal/config"
	"github.com/rehtt/runner_manager/internal/gitea"
	"github.com/rehtt/runner_manager/internal/lifecycle"
	"github.com/rehtt/runner_manager/internal/provider"
	"github.com/rehtt/runner_manager/internal/provider/tencent"
	"github.com/rehtt/runner_manager/internal/userdata"
)

type Manager struct {
	cfg       *config.Config
	providers map[string]provider.Provider
	gitea     *gitea.Client
	tracker   *lifecycle.Tracker
}

func New(cfg *config.Config, providers map[string]provider.Provider, g *gitea.Client, t *lifecycle.Tracker) *Manager {
	return &Manager{cfg: cfg, providers: providers, gitea: g, tracker: t}
}

type CreateInput struct {
	Provider   string
	Image      string
	Region     string
	ChargeType string
	JobID      int64
}

type CreateResult struct {
	ID         string `json:"id"`
	Provider   string `json:"provider"`
	Region     string `json:"region"`
	ChargeType string `json:"charge_type"`
	Status     string `json:"status"`
}

func (m *Manager) Create(ctx context.Context, in CreateInput) (*CreateResult, error) {
	provName := m.cfg.ResolveProvider(in.Provider)
	if provName == "" {
		return nil, badRequest("provider is required")
	}
	p, ok := m.providers[provName]
	if !ok {
		return nil, badRequest(fmt.Sprintf("provider %q is not configured", provName))
	}

	image := firstNonEmpty(in.Image, m.cfg.Defaults.Image)
	region := firstNonEmpty(in.Region, m.cfg.Defaults.Region)
	charge := m.cfg.ResolveChargeType(in.ChargeType)

	if image == "" {
		return nil, badRequest("image is required")
	}
	if charge != config.ChargePostpaid && charge != config.ChargeSpot {
		return nil, badRequest("charge_type must be postpaid or spot")
	}
	if err := m.validateRegion(provName, region); err != nil {
		return nil, err
	}

	token, err := m.gitea.RegistrationToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("gitea token: %w", err)
	}
	params := userdata.Params{
		Mode:        m.cfg.Runner.Mode,
		GiteaURL:    m.cfg.Gitea.URL,
		Token:       token,
		Labels:      m.cfg.Gitea.Labels,
		DownloadURL: m.cfg.Runner.DownloadURL,
	}
	var script string
	if provName == config.ProviderRunpod {
		script, err = userdata.RenderRunPod(params)
	} else {
		script, err = userdata.Render(params)
	}
	if err != nil {
		return nil, err
	}

	req := provider.CreateRequest{
		Image:      image,
		Region:     region,
		ChargeType: provider.ChargeType(charge),
		UserData:   script,
	}
	if provName == config.ProviderTencent && charge == config.ChargeSpot {
		net, _ := m.cfg.RegionNet(region)
		maxPrice, err := m.spotMaxPrice(ctx, p, region, net.Zone)
		if err != nil {
			return nil, err
		}
		req.MaxPrice = maxPrice
	}

	inst, err := p.Create(ctx, req)
	if err != nil {
		return nil, err
	}
	inst.Provider = provName
	m.tracker.Add(*inst, in.JobID)
	return &CreateResult{
		ID:         inst.ID,
		Provider:   provName,
		Region:     inst.Region,
		ChargeType: string(inst.ChargeType),
		Status:     lifecycle.StatusPending,
	}, nil
}

func (m *Manager) Destroy(ctx context.Context, id, region, providerName string) error {
	if id == "" {
		return badRequest("instance id is required")
	}
	if tracked, ok := m.tracker.Get(id); ok {
		if providerName == "" {
			providerName = tracked.Provider
		}
		if region == "" {
			region = tracked.Region
		}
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
	if err := p.Destroy(ctx, id, region); err != nil {
		return err
	}
	m.tracker.Remove(id)
	return nil
}

func (m *Manager) ReserveJob(jobID int64) bool {
	return m.tracker.ReserveJob(jobID)
}

func (m *Manager) ReleaseJob(jobID int64) {
	m.tracker.ReleaseJob(jobID)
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
