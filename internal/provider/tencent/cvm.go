package tencent

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	sdkerrors "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/errors"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
	cvm "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/cvm/v20170312"

	"github.com/rehtt/runner_manager/internal/config"
	"github.com/rehtt/runner_manager/internal/provider"
)

const (
	managedTagKey   = "ManagedBy"
	managedTagValue = "runner-manager"
	managerIDTagKey = "ManagerID"
	jobIDTagKey     = "JobID"
)

type Provider struct {
	cfg       config.Tencent
	managerID string
	clients   map[string]*cvm.Client
	mu        sync.Mutex
}

func New(cfg config.Tencent, managerID string) *Provider {
	return &Provider{
		cfg:       cfg,
		managerID: managerID,
		clients:   map[string]*cvm.Client{},
	}
}

func (p *Provider) client(region string) (*cvm.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.clients[region]; ok {
		return c, nil
	}
	cpf := profile.NewClientProfile()
	cpf.HttpProfile.ReqMethod = "POST"
	cpf.HttpProfile.ReqTimeout = 30
	cli, err := cvm.NewClient(common.NewCredential(p.cfg.SecretID, p.cfg.SecretKey), region, cpf)
	if err != nil {
		return nil, fmt.Errorf("tencent cvm client: %w", err)
	}
	p.clients[region] = cli
	return cli, nil
}

func (p *Provider) Create(ctx context.Context, req provider.CreateRequest) (*provider.Instance, error) {
	net, ok := p.cfg.Regions[req.Region]
	if !ok {
		return nil, fmt.Errorf("region %q is not configured", req.Region)
	}
	cli, err := p.client(req.Region)
	if err != nil {
		return nil, err
	}

	request := cvm.NewRunInstancesRequest()
	request.ImageId = common.StringPtr(req.Image)
	request.Placement = &cvm.Placement{Zone: common.StringPtr(net.Zone)}
	request.InstanceType = common.StringPtr(p.cfg.InstanceType)
	request.InstanceCount = common.Int64Ptr(1)
	request.SystemDisk = &cvm.SystemDisk{
		DiskType: common.StringPtr("CLOUD_PREMIUM"),
		DiskSize: common.Int64Ptr(p.cfg.SystemDiskSizeGB),
	}
	request.VirtualPrivateCloud = &cvm.VirtualPrivateCloud{
		VpcId:    common.StringPtr(net.VpcID),
		SubnetId: common.StringPtr(net.SubnetID),
	}
	request.SecurityGroupIds = common.StringPtrs(net.SecurityGroupIDs)
	request.InternetAccessible = &cvm.InternetAccessible{
		InternetChargeType:      common.StringPtr("BANDWIDTH_POSTPAID_BY_HOUR"),
		InternetMaxBandwidthOut: common.Int64Ptr(p.cfg.BandwidthMbps),
		PublicIpAssigned:        common.BoolPtr(true),
	}
	request.UserData = common.StringPtr(base64.StdEncoding.EncodeToString([]byte(req.UserData)))
	request.TagSpecification = []*cvm.TagSpecification{{
		ResourceType: common.StringPtr("instance"),
		Tags: []*cvm.Tag{
			{Key: common.StringPtr(managedTagKey), Value: common.StringPtr(managedTagValue)},
			{Key: common.StringPtr(managerIDTagKey), Value: common.StringPtr(p.managerID)},
			{Key: common.StringPtr(jobIDTagKey), Value: common.StringPtr(fmt.Sprintf("%d", req.JobID))},
		},
	}}

	if err := p.applyLogin(request); err != nil {
		return nil, err
	}

	switch req.ChargeType {
	case provider.ChargeSpot:
		if req.MaxPrice == "" {
			return nil, fmt.Errorf("spot max price is required")
		}
		request.InstanceChargeType = common.StringPtr("SPOTPAID")
		request.InstanceMarketOptions = &cvm.InstanceMarketOptionsRequest{
			MarketType: common.StringPtr("spot"),
			SpotOptions: &cvm.SpotMarketOptions{
				MaxPrice:         common.StringPtr(req.MaxPrice),
				SpotInstanceType: common.StringPtr("one-time"),
			},
		}
	default:
		request.InstanceChargeType = common.StringPtr("POSTPAID_BY_HOUR")
	}

	resp, err := cli.RunInstancesWithContext(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("RunInstances: %w", err)
	}
	if resp.Response == nil || len(resp.Response.InstanceIdSet) == 0 || resp.Response.InstanceIdSet[0] == nil {
		return nil, fmt.Errorf("RunInstances returned no instance id")
	}
	id := *resp.Response.InstanceIdSet[0]
	return &provider.Instance{
		ID:         id,
		Provider:   config.ProviderTencent,
		Region:     req.Region,
		ChargeType: req.ChargeType,
		CreatedAt:  time.Now(),
	}, nil
}

func (p *Provider) applyLogin(request *cvm.RunInstancesRequest) error {
	if len(p.cfg.KeyIDs) > 0 {
		request.LoginSettings = &cvm.LoginSettings{
			KeyIds: common.StringPtrs(p.cfg.KeyIDs),
		}
		return nil
	}
	pw, err := randomPassword()
	if err != nil {
		return err
	}
	request.LoginSettings = &cvm.LoginSettings{
		Password: common.StringPtr(pw),
	}
	return nil
}

func (p *Provider) Destroy(ctx context.Context, id, region string) error {
	cli, err := p.client(region)
	if err != nil {
		return err
	}
	req := cvm.NewTerminateInstancesRequest()
	req.InstanceIds = common.StringPtrs([]string{id})
	_, err = cli.TerminateInstancesWithContext(ctx, req)
	if err == nil {
		return nil
	}
	if isNotFound(err) {
		return nil
	}
	return fmt.Errorf("TerminateInstances: %w", err)
}

func (p *Provider) ListManaged(ctx context.Context, region string) ([]provider.Instance, error) {
	cli, err := p.client(region)
	if err != nil {
		return nil, err
	}
	req := cvm.NewDescribeInstancesRequest()
	req.Filters = []*cvm.Filter{
		{Name: common.StringPtr("tag:" + managedTagKey), Values: common.StringPtrs([]string{managedTagValue})},
		{Name: common.StringPtr("tag:" + managerIDTagKey), Values: common.StringPtrs([]string{p.managerID})},
	}
	req.Offset = common.Int64Ptr(0)
	req.Limit = common.Int64Ptr(100)

	var (
		out      []provider.Instance
		received int64
	)
	for {
		resp, err := cli.DescribeInstancesWithContext(ctx, req)
		if err != nil {
			return nil, fmt.Errorf("DescribeInstances: %w", err)
		}
		if resp.Response == nil {
			break
		}
		received += int64(len(resp.Response.InstanceSet))
		for _, inst := range resp.Response.InstanceSet {
			if inst == nil || inst.InstanceId == nil {
				continue
			}
			if inst.InstanceState != nil && isTerminalState(*inst.InstanceState) {
				continue
			}
			item := provider.Instance{
				ID:         *inst.InstanceId,
				Provider:   config.ProviderTencent,
				Region:     region,
				CreatedAt:  parseCreated(inst.CreatedTime),
				ChargeType: provider.ChargePostpaid,
			}
			if inst.InstanceChargeType != nil && *inst.InstanceChargeType == "SPOTPAID" {
				item.ChargeType = provider.ChargeSpot
			}
			if jobID, ok := tagValue(inst.Tags, jobIDTagKey); ok {
				if n, err := strconv.ParseInt(jobID, 10, 64); err == nil && n != 0 {
					item.JobID = n
					item.HasJobID = true
				}
			}
			out = append(out, item)
		}
		if len(resp.Response.InstanceSet) == 0 {
			break
		}
		if resp.Response.TotalCount != nil && received >= *resp.Response.TotalCount {
			break
		}
		*req.Offset += *req.Limit
	}
	return out, nil
}

func (p *Provider) SpotPrice(ctx context.Context, region, zone, instanceType string) (float64, error) {
	cli, err := p.client(region)
	if err != nil {
		return 0, err
	}
	req := cvm.NewDescribeZoneInstanceConfigInfosRequest()
	req.Filters = []*cvm.Filter{
		{Name: common.StringPtr("zone"), Values: common.StringPtrs([]string{zone})},
		{Name: common.StringPtr("instance-type"), Values: common.StringPtrs([]string{instanceType})},
		{Name: common.StringPtr("instance-charge-type"), Values: common.StringPtrs([]string{"SPOTPAID"})},
	}
	resp, err := cli.DescribeZoneInstanceConfigInfosWithContext(ctx, req)
	if err != nil {
		return 0, fmt.Errorf("DescribeZoneInstanceConfigInfos: %w", err)
	}
	if resp.Response == nil {
		return 0, fmt.Errorf("empty spot price response")
	}
	for _, item := range resp.Response.InstanceTypeQuotaSet {
		if item == nil || item.Price == nil {
			continue
		}
		if price := pickUnitPrice(item.Price); price > 0 {
			return price, nil
		}
	}
	return 0, fmt.Errorf("no spot unit price for %s in %s", instanceType, zone)
}

func pickUnitPrice(price *cvm.ItemPrice) float64 {
	if price.UnitPriceDiscount != nil && *price.UnitPriceDiscount > 0 {
		return *price.UnitPriceDiscount
	}
	if price.UnitPrice != nil && *price.UnitPrice > 0 {
		return *price.UnitPrice
	}
	return 0
}

func FormatMaxPrice(unit, buffer, capValue float64, hasCap bool) string {
	v := unit * buffer
	if hasCap && capValue > 0 {
		v = math.Min(v, capValue)
	}
	return strconv.FormatFloat(v, 'f', 4, 64)
}

func ParseMaxPrice(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

func isNotFound(err error) bool {
	var sdkErr *sdkerrors.TencentCloudSDKError
	if !asSDKError(err, &sdkErr) {
		msg := strings.ToLower(err.Error())
		return strings.Contains(msg, "invalidinstanceid") ||
			strings.Contains(msg, "resourcenotfound") ||
			strings.Contains(msg, "not found")
	}
	code := strings.ToLower(sdkErr.GetCode())
	return strings.Contains(code, "invalidinstanceid") ||
		strings.Contains(code, "resourcenotfound") ||
		strings.Contains(code, "invalidparameter.value.instancenotfound")
}

func asSDKError(err error, target **sdkerrors.TencentCloudSDKError) bool {
	if err == nil {
		return false
	}
	if e, ok := err.(*sdkerrors.TencentCloudSDKError); ok {
		*target = e
		return true
	}
	if unwrapped := unwrapOnce(err); unwrapped != nil && unwrapped != err {
		return asSDKError(unwrapped, target)
	}
	return false
}

func unwrapOnce(err error) error {
	type unwraper interface{ Unwrap() error }
	if u, ok := err.(unwraper); ok {
		return u.Unwrap()
	}
	return nil
}

func isTerminalState(state string) bool {
	switch strings.ToUpper(state) {
	case "SHUTDOWN", "TERMINATING", "TERMINATED":
		return true
	default:
		return false
	}
}

func tagValue(tags []*cvm.Tag, key string) (string, bool) {
	for _, t := range tags {
		if t != nil && t.Key != nil && *t.Key == key && t.Value != nil {
			return *t.Value, true
		}
	}
	return "", false
}

func parseCreated(s *string) time.Time {
	if s == nil || *s == "" {
		return time.Now()
	}
	layouts := []string{
		time.RFC3339,
		"2006-01-02T15:04:05Z",
		"2006-01-02T15:04:05+08:00",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, *s); err == nil {
			return t
		}
	}
	return time.Now()
}

func randomPassword() (string, error) {
	const (
		lower   = "abcdefghijkmnopqrstuvwxyz"
		upper   = "ABCDEFGHJKLMNPQRSTUVWXYZ"
		digits  = "23456789"
		special = "!@#$%^*-_=+"
		all     = lower + upper + digits + special
	)
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate password: %w", err)
	}
	// guarantee each class, then fill
	classes := []string{lower, upper, digits, special}
	out := make([]byte, 16)
	for i, set := range classes {
		out[i] = set[int(buf[i])%len(set)]
	}
	for i := 4; i < 16; i++ {
		out[i] = all[int(buf[i])%len(all)]
	}
	return string(out), nil
}
