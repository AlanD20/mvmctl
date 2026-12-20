package launchlock

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jmoiron/sqlx"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// CheckOwner also checks the VM side of the binding. Older configurations
// may have a drive list without a corresponding volumes.vm_id.
func CheckOwner(ctx context.Context, tx *sqlx.Tx, volume *model.VolumeItem, allowedVM string) error {
	if volume.IsReadOnly && volume.IsShareable {
		return nil
	}
	var conflict bool
	err := tx.GetContext(ctx, &conflict, `SELECT EXISTS (
		SELECT 1 FROM vm_instances AS vm, json_each(NULLIF(vm.volume_ids, '')) AS drive
		WHERE vm.id <> ? AND drive.type = 'text' AND drive.value = ?)`, allowedVM, volume.ID)
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "check VM drive references", err)
	}
	if conflict || (volume.VMID != nil && (allowedVM == "" || *volume.VMID != allowedVM)) {
		return errs.New(errs.CodeVolumeError, "volume belongs to a different VM",
			errs.WithClass(errs.ClassConflict), errs.WithEntity(volume.ID))
	}
	if volume.VMID == nil && volume.Status != model.VolumeStatusAvailable {
		return errs.New(errs.CodeVolumeError, "volume is unavailable",
			errs.WithClass(errs.ClassConflict), errs.WithEntity(volume.ID))
	}
	return nil
}

// Drives reads the ordered selection at admission and again before publication.
// An empty allowedVM requires unowned drives for a new VM.
func Drives(ctx context.Context, tx *sqlx.Tx, ids []string, allowedVM string) ([]*model.VolumeItem, error) {
	volumes := make([]*model.VolumeItem, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		var volume model.VolumeItem
		err := tx.GetContext(ctx, &volume, `SELECT * FROM volumes WHERE id = ?
			AND NOT EXISTS (SELECT 1 FROM volume_removals WHERE volume_id = volumes.id)`, id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errs.New(errs.CodeVolumeError, "launch volume is missing or pending removal",
				errs.WithClass(errs.ClassConflict), errs.WithEntity(id))
		}
		if err != nil {
			return nil, errs.WrapMsg(errs.CodeDatabaseError, "read configured volume", err)
		}
		if seen[id] || volume.Format != model.VolumeFormatRaw || volume.SizeBytes <= 0 {
			return nil, errs.New(errs.CodeValidationFailed,
				"configured launch volume is duplicated or not a valid raw volume", errs.WithEntity(id))
		}
		if err := CheckOwner(ctx, tx, &volume, allowedVM); err != nil {
			return nil, err
		}
		seen[id] = true
		volumes = append(volumes, &volume)
	}
	return volumes, nil
}

// Recheck rejects changes to any persisted drive field since admission.
func Recheck(ctx context.Context, tx *sqlx.Tx, ids []string, allowedVM string, before []*model.VolumeItem) error {
	current, err := Drives(ctx, tx, ids, allowedVM)
	if err != nil {
		return err
	}
	for i, v := range current {
		old := before[i]
		// CheckOwner requires both non-nil owners to match allowedVM for exclusive drives.
		if v.ID != old.ID || v.Name != old.Name || v.Path != old.Path || v.SizeBytes != old.SizeBytes ||
			v.Format != old.Format || v.Status != old.Status || v.IsReadOnly != old.IsReadOnly ||
			v.IsShareable != old.IsShareable || v.CacheType != old.CacheType || v.CreatedAt != old.CreatedAt ||
			v.UpdatedAt != old.UpdatedAt || (v.VMID == nil) != (old.VMID == nil) ||
			(v.VMID != nil && *v.VMID != *old.VMID) {
			return errs.New(errs.CodeVolumeError, "configured drive changed during launch",
				errs.WithClass(errs.ClassConflict), errs.WithEntity(v.ID))
		}
	}
	return nil
}
