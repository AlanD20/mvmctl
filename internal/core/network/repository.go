// Package network provides TAP/bridge network interface management.
// Layer: Core domain — never imports other core/* packages.
package network

import (
	"context"

	"mvmctl/internal/lib/model"
)

// Repository — database operations for networks.
type Repository interface {
	Get(ctx context.Context, networkID string, includeDeleted ...bool) (*model.NetworkItem, error)
	GetByName(ctx context.Context, name string, includeDeleted ...bool) (*model.NetworkItem, error)
	FindByPrefix(ctx context.Context, prefix string, includeDeleted ...bool) ([]*model.NetworkItem, error)
	Count(ctx context.Context) (int, error)
	ListAll(ctx context.Context) ([]*model.NetworkItem, error)
	Upsert(ctx context.Context, network *model.NetworkItem) error
	RequireManagedNetworkAvailable(ctx context.Context, networkID string) error
	ReserveManagedNetworkRemoval(ctx context.Context, networkID, attemptID string) error
	ReleaseManagedNetworkRemoval(ctx context.Context, networkID, attemptID string) error
	CompleteManagedNetworkRemoval(ctx context.Context, networkID string, retainReferences bool) error
	// ProjectManagedNetworkReady returns the updated row, or nil if no unfenced active row matches the expected intent.
	ProjectManagedNetworkReady(
		ctx context.Context,
		expected *model.NetworkItem,
		bridge string,
	) (*model.NetworkItem, error)
	UpdateBridgeActive(ctx context.Context, networkID string, active bool) error
	SetDefault(ctx context.Context, networkID string) error
	GetDefault(ctx context.Context) (*model.NetworkItem, error)
	UpdateManyIsPresent(ctx context.Context, networkIDs []string, isPresent bool) error
	SoftDelete(ctx context.Context, networkID string) error
	Delete(ctx context.Context, networkID string) error
}
