package testutil

import (
	"context"
	"sort"
	"sync"

	"mvmctl/internal/core/volume"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// VolumeRepo is an in-memory volume repository for testing.
type VolumeRepo struct {
	mu      sync.RWMutex
	volumes map[string]*model.VolumeItem
}

func NewVolumeRepo() *VolumeRepo {
	return &VolumeRepo{volumes: make(map[string]*model.VolumeItem)}
}

func (r *VolumeRepo) Get(_ context.Context, id string) (*model.VolumeItem, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	v, ok := r.volumes[id]
	if !ok {
		return nil, nil
	}
	return v, nil
}

func (r *VolumeRepo) FindByPrefix(_ context.Context, prefix string) ([]*model.VolumeItem, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var result []*model.VolumeItem
	for _, v := range r.volumes {
		if len(v.ID) >= len(prefix) && v.ID[:len(prefix)] == prefix {
			result = append(result, v)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].CreatedAt < result[j].CreatedAt
	})
	return result, nil
}

func (r *VolumeRepo) GetByName(_ context.Context, name string) (*model.VolumeItem, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, v := range r.volumes {
		if v.Name == name {
			return v, nil
		}
	}
	return nil, nil
}

// ListAll returns all volumes ordered by created_at.
func (r *VolumeRepo) ListAll(_ context.Context) ([]*model.VolumeItem, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	result := make([]*model.VolumeItem, 0, len(r.volumes))
	for _, v := range r.volumes {
		result = append(result, v)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].CreatedAt < result[j].CreatedAt
	})
	return result, nil
}

func (r *VolumeRepo) Upsert(_ context.Context, v *model.VolumeItem) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.volumes[v.ID] = v
	return nil
}

func (r *VolumeRepo) Create(ctx context.Context, v *model.VolumeItem) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, current := range r.volumes {
		if current.ID == v.ID || current.Name == v.Name {
			return errs.AlreadyExists(errs.CodeVolumeAlreadyExists, v.Name)
		}
	}
	r.volumes[v.ID] = v
	return nil
}

func (r *VolumeRepo) UpdateSize(ctx context.Context, id string, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	current := r.volumes[id]
	if current == nil {
		return errs.NotFound(errs.CodeVolumeNotFound, id)
	}
	updated := *current
	updated.SizeBytes = max(current.SizeBytes, size)
	r.volumes[id] = &updated
	return nil
}

func (r *VolumeRepo) UpdateOwner(
	ctx context.Context, id string, expected *string, owner *string, status model.VolumeStatus,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	current := r.volumes[id]
	if current == nil || (current.VMID == nil) != (expected == nil) ||
		(expected != nil && *current.VMID != *expected) {
		return errs.New(
			errs.CodeVolumeError,
			"volume was removed or its owner changed",
			errs.WithClass(errs.ClassConflict),
		)
	}
	updated := *current
	updated.VMID, updated.Status = owner, status
	r.volumes[id] = &updated
	return nil
}

func (r *VolumeRepo) Delete(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.volumes, id)
	return nil
}

func (r *VolumeRepo) RemoveConfiguredVolume(
	context.Context, string, func(context.Context, *model.VolumeItem, []*model.VMItem, bool) error,
	func(context.Context, string) error,
) error {
	return errs.New(errs.CodeDatabaseError, "volume-only test repository cannot remove VM references")
}

func (r *VolumeRepo) RequireNoPendingRemoval(ctx context.Context, _ string) error { return ctx.Err() }

func (r *VolumeRepo) GrowConfiguredVolume(
	ctx context.Context,
	id string,
	grow func(context.Context) (int64, error),
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	size, err := grow(ctx)
	if err != nil {
		return err
	}
	return r.UpdateSize(ctx, id, size)
}

func (r *VolumeRepo) AttachConfiguredVolumes(
	context.Context, string, []string, func(context.Context, *model.VolumeItem) error,
) error {
	return errs.New(errs.CodeDatabaseError, "volume-only test repository cannot attach VM references")
}

func (r *VolumeRepo) DetachConfiguredVolume(context.Context, string, string) error {
	return errs.New(errs.CodeDatabaseError, "volume-only test repository cannot detach VM references")
}

func (r *VolumeRepo) FindByIDs(_ context.Context, ids []string) ([]*model.VolumeItem, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	set := make(map[string]bool)
	for _, id := range ids {
		set[id] = true
	}
	var result []*model.VolumeItem
	for _, v := range r.volumes {
		if set[v.ID] {
			result = append(result, v)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].CreatedAt < result[j].CreatedAt
	})
	return result, nil
}

func (r *VolumeRepo) Count(_ context.Context) (int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.volumes), nil
}

// Ensure VolumeRepo implements volume.Repository.
var _ volume.Repository = (*VolumeRepo)(nil)
