package runpod

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rehtt/runner_manager/internal/config"
	"github.com/rehtt/runner_manager/internal/provider"
)

const (
	baseURL    = "https://api.runpod.io/v2"
	graphqlURL = "https://api.runpod.io/graphql"
	namePrefix = "runner-manager-"
	errNoSpot  = "runpod does not use spot price inquiry"
)

type Provider struct {
	cfg       config.Runpod
	managerID string
	http      *http.Client
}

func New(cfg config.Runpod, managerID string) *Provider {
	return &Provider{
		cfg:       cfg,
		managerID: managerID,
		http:      &http.Client{Timeout: 45 * time.Second},
	}
}

func (p *Provider) prefix() string {
	return namePrefix + p.managerID + "-"
}

func (p *Provider) podName(jobID int64) string {
	kind := "manual"
	if jobID != 0 {
		kind = "job-" + strconv.FormatInt(jobID, 10)
	}
	return p.prefix() + kind + "-" + randomSuffix()
}

func (p *Provider) Create(ctx context.Context, req provider.CreateRequest) (*provider.Instance, error) {
	if req.ChargeType == provider.ChargeSpot {
		return p.createSpot(ctx, req)
	}
	return p.createOnDemand(ctx, req)
}

func (p *Provider) createOnDemand(ctx context.Context, req provider.CreateRequest) (*provider.Instance, error) {
	name := p.podName(req.JobID)
	body := map[string]any{
		"name":  name,
		"image": req.Image,
		"cloud": p.cfg.Cloud,
		"disk":  p.cfg.DiskGB,
		"env": map[string]string{
			"RUNNER_MANAGER_INIT": req.UserData,
		},
		"args": `bash -lc 'eval "$RUNNER_MANAGER_INIT"'`,
	}
	if req.Region != "" {
		body["dataCenterIds"] = []string{req.Region}
	}
	switch p.cfg.Compute {
	case config.ComputeGPU:
		body["gpu"] = map[string]any{"id": p.cfg.GPU.ID, "count": p.cfg.GPU.Count}
	case config.ComputeCPU:
		body["cpu"] = map[string]any{"id": p.cfg.CPU.ID, "vcpuCount": p.cfg.CPU.VCPUCount}
	default:
		return nil, fmt.Errorf("runpod.compute must be gpu or cpu")
	}

	var out struct {
		ID        string `json:"id"`
		CreatedAt string `json:"createdAt"`
	}
	if err := p.doJSON(ctx, http.MethodPost, baseURL+"/pods", body, &out); err != nil {
		return nil, fmt.Errorf("runpod create pod: %w", err)
	}
	if out.ID == "" {
		return nil, fmt.Errorf("runpod create pod: empty id")
	}
	return &provider.Instance{
		ID:         out.ID,
		Provider:   config.ProviderRunpod,
		Region:     req.Region,
		ChargeType: provider.ChargePostpaid,
		CreatedAt:  time.Now(),
	}, nil
}

func (p *Provider) createSpot(ctx context.Context, req provider.CreateRequest) (*provider.Instance, error) {
	if p.cfg.Compute != config.ComputeGPU {
		return nil, fmt.Errorf("runpod spot is only supported for gpu pods")
	}
	if p.cfg.SpotBidPerGPU <= 0 {
		return nil, fmt.Errorf("runpod.spot_bid_per_gpu is required for spot (v2 has no interruptible field)")
	}
	name := p.podName(req.JobID)
	input := map[string]any{
		"bidPerGpu":         p.cfg.SpotBidPerGPU,
		"cloudType":         p.cfg.Cloud,
		"gpuCount":          p.cfg.GPU.Count,
		"gpuTypeId":         p.cfg.GPU.ID,
		"imageName":         req.Image,
		"name":              name,
		"containerDiskInGb": p.cfg.DiskGB,
		"dockerStartCmd":    []string{"bash", "-lc", `eval "$RUNNER_MANAGER_INIT"`},
		"env": []map[string]string{{
			"key":   "RUNNER_MANAGER_INIT",
			"value": req.UserData,
		}},
	}
	if req.Region != "" {
		input["dataCenterId"] = req.Region
	}

	query := `mutation Rent($input: PodRentInterruptableInput!) {
  podRentInterruptable(input: $input) { id }
}`
	var resp struct {
		Data struct {
			Pod struct {
				ID string `json:"id"`
			} `json:"podRentInterruptable"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := p.doJSON(ctx, http.MethodPost, graphqlURL, map[string]any{
		"query":     query,
		"variables": map[string]any{"input": input},
	}, &resp); err != nil {
		return nil, fmt.Errorf("runpod spot graphql: %w", err)
	}
	if len(resp.Errors) > 0 {
		return nil, fmt.Errorf("runpod spot graphql: %s", resp.Errors[0].Message)
	}
	if resp.Data.Pod.ID == "" {
		return nil, fmt.Errorf("runpod spot graphql: empty id")
	}
	return &provider.Instance{
		ID:         resp.Data.Pod.ID,
		Provider:   config.ProviderRunpod,
		Region:     req.Region,
		ChargeType: provider.ChargeSpot,
		CreatedAt:  time.Now(),
	}, nil
}

func (p *Provider) Destroy(ctx context.Context, id, _ string) error {
	err := p.doJSON(ctx, http.MethodDelete, baseURL+"/pods/"+id, nil, nil)
	if err == nil {
		return nil
	}
	if isNotFound(err) {
		return nil
	}
	return fmt.Errorf("runpod delete pod: %w", err)
}

func (p *Provider) ListManaged(ctx context.Context, _ string) ([]provider.Instance, error) {
	var out struct {
		Pods []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			DataCenterID string `json:"dataCenterId"`
			CreatedAt    string `json:"createdAt"`
			Status       string `json:"status"`
		} `json:"pods"`
	}
	if err := p.doJSON(ctx, http.MethodGet, baseURL+"/pods", nil, &out); err != nil {
		return nil, fmt.Errorf("runpod list pods: %w", err)
	}
	var list []provider.Instance
	for _, pod := range out.Pods {
		if !strings.HasPrefix(pod.Name, p.prefix()) {
			continue
		}
		if strings.EqualFold(pod.Status, "TERMINATED") {
			continue
		}
		item := provider.Instance{
			ID:         pod.ID,
			Provider:   config.ProviderRunpod,
			Region:     pod.DataCenterID,
			ChargeType: provider.ChargePostpaid,
			CreatedAt:  time.Now(),
		}
		if jobID, ok := parseJobIDFromName(pod.Name, p.prefix()); ok {
			item.JobID = jobID
			item.HasJobID = true
		}
		if t, err := time.Parse(time.RFC3339, pod.CreatedAt); err == nil {
			item.CreatedAt = t
		}
		list = append(list, item)
	}
	return list, nil
}

func (p *Provider) SpotPrice(context.Context, string, string, string) (float64, error) {
	return 0, fmt.Errorf(errNoSpot)
}

func (p *Provider) doJSON(ctx context.Context, method, url string, body any, dest any) error {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("not found: %s", strings.TrimSpace(string(raw)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if dest == nil || len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dest); err != nil {
		return fmt.Errorf("decode: %w", err)
	}
	return nil
}

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "status 404")
}

func parseJobIDFromName(name, prefix string) (int64, bool) {
	rest := strings.TrimPrefix(name, prefix)
	if !strings.HasPrefix(rest, "job-") {
		return 0, false
	}
	rest = strings.TrimPrefix(rest, "job-")
	idStr, _, _ := strings.Cut(rest, "-")
	n, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || n == 0 {
		return 0, false
	}
	return n, true
}

func randomSuffix() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
