package provider

import (
	"context"
	"time"
)

type ChargeType string

const (
	ChargePostpaid ChargeType = "postpaid"
	ChargeSpot     ChargeType = "spot"
)

type CreateRequest struct {
	Image      string
	Region     string
	ChargeType ChargeType
	UserData   string
	MaxPrice   string
	ManagerID  string
	JobID      int64
}

type Instance struct {
	ID         string
	Provider   string
	Region     string
	ChargeType ChargeType
	CreatedAt  time.Time
	JobID      int64
	HasJobID   bool
}

type Provider interface {
	Create(ctx context.Context, req CreateRequest) (*Instance, error)
	Destroy(ctx context.Context, id, region string) error
	ListManaged(ctx context.Context, region string) ([]Instance, error)
	SpotPrice(ctx context.Context, region, zone, instanceType string) (float64, error)
}
