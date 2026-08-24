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
	cfg      *config.Config
	provider provider.Provider
	gitea    *gitea.Client
	tracker  *lifecycle.Tracker
}

func New(cfg *config.Config, p provider.Provider, g *gitea.Client, t *lifecycle.Tracker) *Manager {
	return &Manager{cfg: cfg, provider: p, gitea: g, tracker: t}
}

type CreateInput struct {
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
	image := firstNonEmpty(in.Image, m.cfg.Defaults.Image)
	region := firstNonEmpty(in.Region, m.cfg.Defaults.Region)
	charge := m.cfg.ResolveChargeType(in.ChargeType)

	if image == "" {
		return nil, badRequest("image is required")
	}
	if region == "" {
		return nil, badRequest("region is required")
	}
	if charge != config.ChargePostpaid && charge != config.ChargeSpot {
		return nil, badRequest("charge_type must be postpaid or spot")
	}
	net, ok := m.cfg.RegionNet(region)
	if !ok {
		return nil, badRequest(fmt.Sprintf("region %q is not configured", region))
	}

	token, err := m.gitea.RegistrationToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("gitea token: %w", err)
	}
	script, err := userdata.Render(userdata.Params{
		Mode:        m.cfg.Runner.Mode,
		GiteaURL:    m.cfg.Gitea.URL,
		Token:       token,
		Labels:      m.cfg.Gitea.Labels,
		DownloadURL: m.cfg.Runner.DownloadURL,
	})
	if err != nil {
		return nil, err
	}

	req := provider.CreateRequest{
		Image:      image,
		Region:     region,
		ChargeType: provider.ChargeType(charge),
		UserData:   script,
	}
	if charge == config.ChargeSpot {
		maxPrice, err := m.spotMaxPrice(ctx, region, net.Zone)
		if err != nil {
			return nil, err
		}
		req.MaxPrice = maxPrice
	}

	inst, err := m.provider.Create(ctx, req)
	if err != nil {
		return nil, err
	}
	m.tracker.Add(*inst, in.JobID)
	return &CreateResult{
		ID:         inst.ID,
		Provider:   "tencent",
		Region:     inst.Region,
		ChargeType: string(inst.ChargeType),
		Status:     lifecycle.StatusPending,
	}, nil
}

func (m *Manager) Destroy(ctx context.Context, id, region string) error {
	if id == "" {
		return badRequest("instance id is required")
	}
	if region == "" {
		return badRequest("region is required")
	}
	if _, ok := m.cfg.RegionNet(region); !ok {
		return badRequest(fmt.Sprintf("region %q is not configured", region))
	}
	if err := m.provider.Destroy(ctx, id, region); err != nil {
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

func (m *Manager) spotMaxPrice(ctx context.Context, region, zone string) (string, error) {
	capValue, hasCap := tencent.ParseMaxPrice(m.cfg.Tencent.SpotMaxPrice)
	unit, err := m.provider.SpotPrice(ctx, region, zone, m.cfg.Tencent.InstanceType)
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
