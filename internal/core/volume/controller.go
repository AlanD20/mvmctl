package volume

import (
	"context"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// Controller manages volume operations for a specific volume instance.
type Controller struct {
	volume *model.VolumeItem
	repo   Repository
}

// NewController creates a VolumeController bound to a resolved volume.
func NewController(volume *model.VolumeItem, repo Repository) *Controller {
	return &Controller{volume: volume, repo: repo}
}

// Attach attaches the volume to a VM by updating its status and vm_id.
// For shareable read-only volumes, the volume stays available and no VMID is set.
func (c *Controller) Attach(ctx context.Context, vmID string) error {
	if c.volume.IsShareable && c.volume.IsReadOnly {
		return nil
	}
	if c.volume.VMID != nil && *c.volume.VMID != vmID {
		return errs.New(errs.CodeVolumeError, "volume belongs to a different VM", errs.WithClass(errs.ClassConflict))
	}
	if err := c.repo.UpdateOwner(ctx, c.volume.ID, c.volume.VMID, &vmID, model.VolumeStatusAttached); err != nil {
		return err
	}
	updated := *c.volume
	updated.Status, updated.VMID = model.VolumeStatusAttached, &vmID
	c.volume = &updated
	return nil
}

// Detach detaches the volume from any VM by setting status to available and clearing vm_id.
// For shareable read-only volumes, detach is a no-op.
func (c *Controller) Detach(ctx context.Context) error {
	if c.volume.IsShareable && c.volume.IsReadOnly {
		return nil
	}
	if err := c.repo.UpdateOwner(ctx, c.volume.ID, c.volume.VMID, nil, model.VolumeStatusAvailable); err != nil {
		return err
	}
	updated := *c.volume
	updated.Status, updated.VMID = model.VolumeStatusAvailable, nil
	c.volume = &updated
	return nil
}
