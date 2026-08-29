package gitea

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rehtt/runner_manager/internal/config"
)

type Client struct {
	baseURL string
	token   string
	scope   string
	org     string
	owner   string
	repo    string
	http    *http.Client
}

func New(cfg config.Gitea) *Client {
	return &Client{
		baseURL: strings.TrimRight(cfg.URL, "/"),
		token:   cfg.Token,
		scope:   cfg.Scope,
		org:     cfg.Org,
		owner:   cfg.Owner,
		repo:    cfg.Repo,
		http:    &http.Client{Timeout: 30 * time.Second},
	}
}

type registrationTokenResp struct {
	Token string `json:"token"`
}

func (c *Client) RegistrationToken(ctx context.Context) (string, error) {
	path, err := c.tokenPath()
	if err != nil {
		return "", err
	}
	var out registrationTokenResp
	if err := c.do(ctx, http.MethodPost, path, nil, &out); err != nil {
		return "", fmt.Errorf("gitea registration token: %w", err)
	}
	if out.Token == "" {
		return "", fmt.Errorf("gitea registration token: empty token")
	}
	return out.Token, nil
}

func (c *Client) RunnerNames(ctx context.Context) (map[string]struct{}, error) {
	path, err := c.runnersPath()
	if err != nil {
		return nil, err
	}
	names := map[string]struct{}{}
	for page := 1; page <= 20; page++ {
		q := url.Values{}
		q.Set("page", fmt.Sprintf("%d", page))
		q.Set("limit", "50")
		var list runnerList
		if err := c.do(ctx, http.MethodGet, path+"?"+q.Encode(), nil, &list); err != nil {
			return nil, fmt.Errorf("gitea list runners: %w", err)
		}
		for _, r := range list.Runners {
			if r.Name != "" {
				names[r.Name] = struct{}{}
			}
		}
		if len(list.Runners) == 0 || (list.TotalCount > 0 && page*50 >= list.TotalCount) {
			break
		}
		if list.TotalCount == 0 && len(list.Runners) < 50 {
			break
		}
	}
	return names, nil
}

type runnerList struct {
	Runners    []runner `json:"runners"`
	TotalCount int      `json:"total_count"`
}

type runner struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func (c *Client) tokenPath() (string, error) {
	switch c.scope {
	case config.ScopeInstance:
		return "/api/v1/admin/actions/runners/registration-token", nil
	case config.ScopeOrg:
		return "/api/v1/orgs/" + url.PathEscape(c.org) + "/actions/runners/registration-token", nil
	case config.ScopeRepo:
		return "/api/v1/repos/" + url.PathEscape(c.owner) + "/" + url.PathEscape(c.repo) + "/actions/runners/registration-token", nil
	default:
		return "", fmt.Errorf("unknown gitea scope %q", c.scope)
	}
}

func (c *Client) runnersPath() (string, error) {
	switch c.scope {
	case config.ScopeInstance:
		return "/api/v1/admin/actions/runners", nil
	case config.ScopeOrg:
		return "/api/v1/orgs/" + url.PathEscape(c.org) + "/actions/runners", nil
	case config.ScopeRepo:
		return "/api/v1/repos/" + url.PathEscape(c.owner) + "/" + url.PathEscape(c.repo) + "/actions/runners", nil
	default:
		return "", fmt.Errorf("unknown gitea scope %q", c.scope)
	}
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, dest any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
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
