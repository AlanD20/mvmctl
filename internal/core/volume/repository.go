package volume

import (
	"context"

	"mvmctl/internal/lib/model"
)

// Repository defines all database operations for volumes.
type Repository interface {
	// Get returns a volume by its full 64-char ID, or nil if not found.
	Get(ctx context.Context, id string) (*model.VolumeItem, error)

	// FindByPrefix returns all volumes whose ID starts with prefix.
	FindByPrefix(ctx context.Context, prefix string) ([]*model.VolumeItem, error)

	// GetByName returns a volume by its name, or nil if not found.
	GetByName(ctx context.Context, name string) (*model.VolumeItem, error)

	// ListAll returns all volumes ordered by created_at.
	ListAll(ctx context.Context) ([]*model.VolumeItem, error)

	// Upsert inserts or replaces a volume record using INSERT ... ON CONFLICT(id) DO UPDATE.
	Upsert(ctx context.Context, volume *model.VolumeItem) error

	// Create publishes a new immutable volume ID without replacing an existing row.
	Create(ctx context.Context, volume *model.VolumeItem) error
	UpdateSize(ctx context.Context, id string, size int64) error

	// Delete removes a volume by ID. No-op if not found.
	Delete(ctx context.Context, id string) error

	// RemoveConfiguredVolume commits admission before dispatch and clears it with the final projection.
	RemoveConfiguredVolume(ctx context.Context, id string,
		admit func(context.Context, *model.VolumeItem, []*model.VMItem, bool) error,
		remove func(context.Context, string) error) error
	ClaimLiveMutation(ctx context.Context, vmID, volumeID string) (release func(), err error)
	RequireNoPendingRemoval(ctx context.Context, id string) error
	GrowConfiguredVolume(ctx context.Context, id string,
		grow func(context.Context, []*model.VMItem) (int64, error)) error
	// RelaunchConfiguredVM claims the VM and drives through root launch and projection.
	RelaunchConfiguredVM(ctx context.Context, vmID string,
		launch func(context.Context, model.VMStatus, []*model.VolumeItem) (*model.VMItem, error),
		verify func(context.Context) error) error
	// AttachConfiguredVolumes admits backing and commits both parts of the configured binding under one writer.
	AttachConfiguredVolumes(ctx context.Context, vmID string, volumeIDs []string,
		admit func(context.Context, *model.VolumeItem) error) error
	// DetachConfiguredVolume optionally confirms live absence under the same writer as the binding update.
	DetachConfiguredVolume(ctx context.Context, vmID, volumeID string, confirmAbsent func(context.Context) error) error

	// FindByIDs returns all volumes matching the given IDs.
	FindByIDs(ctx context.Context, ids []string) ([]*model.VolumeItem, error)

	// Count returns the total number of volumes.
	Count(ctx context.Context) (int, error)
}
