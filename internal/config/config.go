package config

import (
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	ChargePostpaid  = "postpaid"
	ChargeSpot      = "spot"
	ModePrebaked    = "prebaked"
	ModeCloudInit   = "cloud_init"
	ScopeInstance   = "instance"
	ScopeOrg        = "org"
	ScopeRepo       = "repo"
	ProviderTencent = "tencent"
	ProviderRunpod  = "runpod"
	ComputeGPU      = "gpu"
	ComputeCPU      = "cpu"
	CloudSecure     = "SECURE"
	CloudCommunity  = "COMMUNITY"
)

type Config struct {
	Listen         string                   `yaml:"listen"`
	APIKey         string                   `yaml:"api_key"`
	Manager        Manager                  `yaml:"manager"`
	Store          Store                    `yaml:"store"`
	Limits         Limits                   `yaml:"limits"`
	Defaults       Defaults                 `yaml:"defaults"`
	LabelOverrides map[string]LabelOverride `yaml:"label_overrides"`
	Runner         Runner                   `yaml:"runner"`
	Gitea          Gitea                    `yaml:"gitea"`
	Tencent        Tencent                  `yaml:"tencent"`
	Runpod         Runpod                   `yaml:"runpod"`
	Lifecycle      Lifecycle                `yaml:"lifecycle"`
}

type Manager struct {
	ID           string   `yaml:"id"`
	PublicURL    string   `yaml:"public_url"`
	BootstrapTTL Duration `yaml:"bootstrap_ttl"`
}

type Store struct {
	Path string `yaml:"path"`
}

type Limits struct {
	MaxInstances int            `yaml:"max_instances"`
	Providers    map[string]int `yaml:"providers"`
	Labels       map[string]int `yaml:"labels"`
}

type Defaults struct {
	Provider   string `yaml:"provider"`
	Image      string `yaml:"image"`
	Region     string `yaml:"region"`
	ChargeType string `yaml:"charge_type"`
}

type LabelOverride struct {
	Provider   string `yaml:"provider"`
	Image      string `yaml:"image"`
	Region     string `yaml:"region"`
	ChargeType string `yaml:"charge_type"`
}

type Runner struct {
	Mode        string `yaml:"mode"`
	DownloadURL string `yaml:"download_url"`
}

type Gitea struct {
	URL           string   `yaml:"url"`
	Token         string   `yaml:"token"`
	WebhookSecret string   `yaml:"webhook_secret"`
	Scope         string   `yaml:"scope"`
	Org           string   `yaml:"org"`
	Owner         string   `yaml:"owner"`
	Repo          string   `yaml:"repo"`
	Labels        []string `yaml:"labels"`
}

type Tencent struct {
	SecretID          string               `yaml:"secret_id"`
	SecretKey         string               `yaml:"secret_key"`
	DefaultChargeType string               `yaml:"default_charge_type"`
	InstanceType      string               `yaml:"instance_type"`
	SpotPriceBuffer   float64              `yaml:"spot_price_buffer"`
	SpotMaxPrice      string               `yaml:"spot_max_price"`
	SystemDiskSizeGB  int64                `yaml:"system_disk_size_gb"`
	BandwidthMbps     int64                `yaml:"bandwidth_mbps"`
	KeyIDs            []string             `yaml:"key_ids"`
	Regions           map[string]RegionNet `yaml:"regions"`
}

type RegionNet struct {
	Zone             string   `yaml:"zone"`
	VpcID            string   `yaml:"vpc_id"`
	SubnetID         string   `yaml:"subnet_id"`
	SecurityGroupIDs []string `yaml:"security_group_ids"`
}

type Runpod struct {
	APIKey        string    `yaml:"api_key"`
	Cloud         string    `yaml:"cloud"`
	Compute       string    `yaml:"compute"`
	GPU           RunpodGPU `yaml:"gpu"`
	CPU           RunpodCPU `yaml:"cpu"`
	DiskGB        int       `yaml:"disk_gb"`
	Datacenters   []string  `yaml:"datacenters"`
	SpotBidPerGPU float64   `yaml:"spot_bid_per_gpu"`
}

type RunpodGPU struct {
	ID    string `yaml:"id"`
	Count int    `yaml:"count"`
}

type RunpodCPU struct {
	ID        string `yaml:"id"`
	VCPUCount int    `yaml:"vcpu_count"`
}

type Lifecycle struct {
	PollInterval         Duration `yaml:"poll_interval"`
	RegisterTimeout      Duration `yaml:"register_timeout"`
	MaxLifetime          Duration `yaml:"max_lifetime"`
	JobGCAfter           Duration `yaml:"job_gc_after"`
	CreateConcurrency    int      `yaml:"create_concurrency"`
	MaxAttempts          int      `yaml:"max_attempts"`
	RetryBackoff         Duration `yaml:"retry_backoff"`
	RetryBackoffMax      Duration `yaml:"retry_backoff_max"`
	DestroyRetryInterval Duration `yaml:"destroy_retry_interval"`
	ShutdownTimeout      Duration `yaml:"shutdown_timeout"`
}

type Duration time.Duration

func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a string")
	}
	parsed, err := time.ParseDuration(value.Value)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", value.Value, err)
	}
	*d = Duration(parsed)
	return nil
}

func (d Duration) Duration() time.Duration {
	return time.Duration(d)
}

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	cfg.applyEnv()
	cfg.applyDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyEnv() {
	if v := os.Getenv("API_KEY"); v != "" {
		c.APIKey = v
	}
	if v := os.Getenv("TENCENTCLOUD_SECRET_ID"); v != "" {
		c.Tencent.SecretID = v
	}
	if v := os.Getenv("TENCENTCLOUD_SECRET_KEY"); v != "" {
		c.Tencent.SecretKey = v
	}
	if v := os.Getenv("GITEA_TOKEN"); v != "" {
		c.Gitea.Token = v
	}
	if v := os.Getenv("GITEA_WEBHOOK_SECRET"); v != "" {
		c.Gitea.WebhookSecret = v
	}
	if v := os.Getenv("RUNPOD_API_KEY"); v != "" {
		c.Runpod.APIKey = v
	}
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.Runner.Mode == "" {
		c.Runner.Mode = ModePrebaked
	}
	if c.Gitea.Scope == "" {
		c.Gitea.Scope = ScopeInstance
	}
	if c.Tencent.SpotPriceBuffer <= 0 {
		c.Tencent.SpotPriceBuffer = 1.05
	}
	if c.Tencent.SystemDiskSizeGB <= 0 {
		c.Tencent.SystemDiskSizeGB = 50
	}
	if c.Tencent.BandwidthMbps <= 0 {
		c.Tencent.BandwidthMbps = 10
	}
	if c.Runpod.Cloud == "" {
		c.Runpod.Cloud = CloudSecure
	}
	if c.Runpod.DiskGB <= 0 {
		c.Runpod.DiskGB = 50
	}
	if c.Runpod.GPU.Count <= 0 {
		c.Runpod.GPU.Count = 1
	}
	if c.Lifecycle.PollInterval.Duration() <= 0 {
		c.Lifecycle.PollInterval = Duration(20 * time.Second)
	}
	if c.Lifecycle.RegisterTimeout.Duration() <= 0 {
		c.Lifecycle.RegisterTimeout = Duration(3 * time.Minute)
	}
	if c.Lifecycle.MaxLifetime.Duration() <= 0 {
		c.Lifecycle.MaxLifetime = Duration(3 * time.Hour)
	}
	if c.Lifecycle.JobGCAfter.Duration() <= 0 {
		c.Lifecycle.JobGCAfter = Duration(24 * time.Hour)
	}
	if c.Lifecycle.CreateConcurrency <= 0 {
		c.Lifecycle.CreateConcurrency = 3
	}
	if c.Lifecycle.MaxAttempts <= 0 {
		c.Lifecycle.MaxAttempts = 5
	}
	if c.Lifecycle.RetryBackoff.Duration() <= 0 {
		c.Lifecycle.RetryBackoff = Duration(30 * time.Second)
	}
	if c.Lifecycle.RetryBackoffMax.Duration() <= 0 {
		c.Lifecycle.RetryBackoffMax = Duration(10 * time.Minute)
	}
	if c.Lifecycle.DestroyRetryInterval.Duration() <= 0 {
		c.Lifecycle.DestroyRetryInterval = Duration(time.Minute)
	}
	if c.Lifecycle.ShutdownTimeout.Duration() <= 0 {
		c.Lifecycle.ShutdownTimeout = Duration(150 * time.Second)
	}
	if c.Manager.BootstrapTTL.Duration() <= 0 {
		c.Manager.BootstrapTTL = Duration(10 * time.Minute)
	}
	if c.Store.Path == "" {
		c.Store.Path = "runner_manager.db"
	}
	if c.Limits.Providers == nil {
		c.Limits.Providers = map[string]int{}
	}
	if c.Limits.Labels == nil {
		c.Limits.Labels = map[string]int{}
	}
	c.Gitea.URL = strings.TrimRight(c.Gitea.URL, "/")
	c.Manager.PublicURL = strings.TrimRight(c.Manager.PublicURL, "/")
	if c.LabelOverrides == nil {
		c.LabelOverrides = map[string]LabelOverride{}
	}
}

func (c *Config) TencentEnabled() bool {
	return strings.TrimSpace(c.Tencent.SecretID) != "" &&
		strings.TrimSpace(c.Tencent.SecretKey) != "" &&
		len(c.Tencent.Regions) > 0
}

func (c *Config) RunpodEnabled() bool {
	return strings.TrimSpace(c.Runpod.APIKey) != ""
}

func (c *Config) validate() error {
	if strings.TrimSpace(c.APIKey) == "" {
		return fmt.Errorf("api_key is required")
	}
	if err := validateManagerID(c.Manager.ID); err != nil {
		return err
	}
	if err := validatePublicURL(c.Manager.PublicURL); err != nil {
		return err
	}
	if strings.TrimSpace(c.Store.Path) == "" {
		return fmt.Errorf("store.path is required")
	}
	if c.Lifecycle.CreateConcurrency < 1 {
		return fmt.Errorf("lifecycle.create_concurrency must be >= 1")
	}
	if c.Lifecycle.MaxAttempts < 1 {
		return fmt.Errorf("lifecycle.max_attempts must be >= 1")
	}
	if c.Limits.MaxInstances < 0 {
		return fmt.Errorf("limits.max_instances must be >= 0")
	}
	for name, n := range c.Limits.Providers {
		if err := validateProviderName(name, "limits.providers."+name); err != nil {
			return err
		}
		if n < 0 {
			return fmt.Errorf("limits.providers.%s must be >= 0", name)
		}
	}
	for name, n := range c.Limits.Labels {
		if n < 0 {
			return fmt.Errorf("limits.labels.%s must be >= 0", name)
		}
	}
	if strings.TrimSpace(c.Gitea.URL) == "" {
		return fmt.Errorf("gitea.url is required")
	}
	if strings.TrimSpace(c.Gitea.Token) == "" {
		return fmt.Errorf("gitea.token is required")
	}
	if strings.TrimSpace(c.Gitea.WebhookSecret) == "" {
		return fmt.Errorf("gitea.webhook_secret is required")
	}
	switch c.Gitea.Scope {
	case ScopeInstance:
	case ScopeOrg:
		if c.Gitea.Org == "" {
			return fmt.Errorf("gitea.org is required when scope is org")
		}
	case ScopeRepo:
		if c.Gitea.Owner == "" || c.Gitea.Repo == "" {
			return fmt.Errorf("gitea.owner and gitea.repo are required when scope is repo")
		}
	default:
		return fmt.Errorf("gitea.scope must be instance, org, or repo")
	}
	switch c.Runner.Mode {
	case ModePrebaked, ModeCloudInit:
	default:
		return fmt.Errorf("runner.mode must be prebaked or cloud_init")
	}
	if err := validateCharge(c.Defaults.ChargeType, "defaults.charge_type"); err != nil {
		return err
	}
	if err := validateCharge(c.Tencent.DefaultChargeType, "tencent.default_charge_type"); err != nil {
		return err
	}
	for name, ov := range c.LabelOverrides {
		if err := validateCharge(ov.ChargeType, "label_overrides."+name+".charge_type"); err != nil {
			return err
		}
		if err := validateProviderName(ov.Provider, "label_overrides."+name+".provider"); err != nil {
			return err
		}
	}
	if err := validateProviderName(c.Defaults.Provider, "defaults.provider"); err != nil {
		return err
	}

	tencentOn := c.TencentEnabled()
	runpodOn := c.RunpodEnabled()
	if !tencentOn && !runpodOn {
		return fmt.Errorf("at least one cloud provider must be configured (tencent or runpod)")
	}
	if tencentOn {
		if err := c.validateTencent(); err != nil {
			return err
		}
	}
	if runpodOn {
		if err := c.validateRunpod(); err != nil {
			return err
		}
	}
	if c.Defaults.Provider == ProviderTencent && !tencentOn {
		return fmt.Errorf("defaults.provider is tencent but tencent is not configured")
	}
	if c.Defaults.Provider == ProviderRunpod && !runpodOn {
		return fmt.Errorf("defaults.provider is runpod but runpod is not configured")
	}
	if c.Defaults.Region != "" {
		switch c.Defaults.Provider {
		case ProviderTencent, "":
			if tencentOn {
				if _, ok := c.Tencent.Regions[c.Defaults.Region]; !ok {
					return fmt.Errorf("defaults.region %q is not in tencent.regions", c.Defaults.Region)
				}
			}
		case ProviderRunpod:
			if !c.RunpodAllowsDatacenter(c.Defaults.Region) {
				return fmt.Errorf("defaults.region %q is not in runpod.datacenters", c.Defaults.Region)
			}
		}
	}
	return nil
}

func (c *Config) validateTencent() error {
	if strings.TrimSpace(c.Tencent.InstanceType) == "" {
		return fmt.Errorf("tencent.instance_type is required")
	}
	for region, net := range c.Tencent.Regions {
		if net.Zone == "" || net.VpcID == "" || net.SubnetID == "" || len(net.SecurityGroupIDs) == 0 {
			return fmt.Errorf("tencent.regions.%s needs zone, vpc_id, subnet_id, security_group_ids", region)
		}
	}
	return nil
}

func (c *Config) validateRunpod() error {
	switch c.Runpod.Cloud {
	case CloudSecure, CloudCommunity:
	default:
		return fmt.Errorf("runpod.cloud must be SECURE or COMMUNITY")
	}
	switch c.Runpod.Compute {
	case ComputeGPU:
		if strings.TrimSpace(c.Runpod.GPU.ID) == "" {
			return fmt.Errorf("runpod.gpu.id is required when compute is gpu")
		}
	case ComputeCPU:
		if strings.TrimSpace(c.Runpod.CPU.ID) == "" || c.Runpod.CPU.VCPUCount < 2 {
			return fmt.Errorf("runpod.cpu.id and vcpu_count (>=2) are required when compute is cpu")
		}
	default:
		return fmt.Errorf("runpod.compute must be gpu or cpu")
	}
	return nil
}

func (c *Config) Warnings() []string {
	known := make(map[string]struct{}, len(c.Gitea.Labels)+len(c.LabelOverrides))
	for _, l := range c.Gitea.Labels {
		known[l] = struct{}{}
		known[bareLabel(l)] = struct{}{}
	}
	for k := range c.LabelOverrides {
		known[k] = struct{}{}
	}
	var out []string
	for k := range c.Limits.Labels {
		if _, ok := known[k]; !ok {
			out = append(out, fmt.Sprintf("limits.labels.%s will never match: not in gitea.labels or label_overrides", k))
		}
	}
	slices.Sort(out)
	return out
}

func validatePublicURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("manager.public_url is required")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("manager.public_url must be an http or https URL with a host")
	}
	return nil
}

func bareLabel(label string) string {
	if i := strings.IndexByte(label, ':'); i >= 0 {
		return label[:i]
	}
	return label
}

func validateManagerID(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("manager.id is required")
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
			continue
		}
		return fmt.Errorf("manager.id must match [a-zA-Z0-9-]")
	}
	return nil
}

func validateCharge(v, field string) error {
	if v == "" {
		return nil
	}
	if v != ChargePostpaid && v != ChargeSpot {
		return fmt.Errorf("%s must be postpaid or spot", field)
	}
	return nil
}

func validateProviderName(v, field string) error {
	if v == "" {
		return nil
	}
	if v != ProviderTencent && v != ProviderRunpod {
		return fmt.Errorf("%s must be tencent or runpod", field)
	}
	return nil
}

func (c *Config) ResolveProvider(explicit string) string {
	if explicit != "" {
		return explicit
	}
	return c.Defaults.Provider
}

func (c *Config) ResolveChargeType(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if c.Defaults.ChargeType != "" {
		return c.Defaults.ChargeType
	}
	if c.Tencent.DefaultChargeType != "" {
		return c.Tencent.DefaultChargeType
	}
	return ChargePostpaid
}

func (c *Config) RegionNet(region string) (RegionNet, bool) {
	net, ok := c.Tencent.Regions[region]
	return net, ok
}

func (c *Config) RunpodAllowsDatacenter(id string) bool {
	if id == "" {
		return len(c.Runpod.Datacenters) == 0
	}
	if len(c.Runpod.Datacenters) == 0 {
		return true
	}
	for _, dc := range c.Runpod.Datacenters {
		if dc == id {
			return true
		}
	}
	return false
}
