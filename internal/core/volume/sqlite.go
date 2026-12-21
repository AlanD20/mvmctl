package volume

import (
	"context"
	"database/sql"
	"errors"
	"os"

	"slices"
	"time"

	"github.com/jmoiron/sqlx"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/db"
	"mvmctl/internal/lib/launchlock"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

type sqliteRepo struct {
	db *sqlx.DB
}

func NewRepository(db *sqlx.DB) Repository {
	return &sqliteRepo{db: db}
}

func (r *sqliteRepo) Get(ctx context.Context, id string) (*model.VolumeItem, error) {
	var v model.VolumeItem
	err := r.db.GetContext(ctx, &v, `SELECT * FROM volumes WHERE id = ?`, id)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &v, err
}

func (r *sqliteRepo) FindByPrefix(ctx context.Context, prefix string) ([]*model.VolumeItem, error) {
	var items []*model.VolumeItem
	return items, r.db.SelectContext(ctx, &items,
		`SELECT * FROM volumes WHERE id LIKE ? ESCAPE '!'`, db.LikePrefix(prefix))
}

func (r *sqliteRepo) GetByName(ctx context.Context, name string) (*model.VolumeItem, error) {
	var v model.VolumeItem
	err := r.db.GetContext(ctx, &v, `SELECT * FROM volumes WHERE name = ?`, name)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &v, err
}

func (r *sqliteRepo) ListAll(ctx context.Context) ([]*model.VolumeItem, error) {
	var items []*model.VolumeItem
	return items, r.db.SelectContext(ctx, &items, `SELECT * FROM volumes ORDER BY created_at`)
}

const insertVolume = `INSERT INTO volumes (
			id, name, size_bytes, format, is_read_only, is_shareable, cache_type, path, status, vm_id, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

func (r *sqliteRepo) Create(ctx context.Context, v *model.VolumeItem) error {
	return r.writeVolume(ctx, insertVolume, v)
}

func (r *sqliteRepo) Upsert(ctx context.Context, v *model.VolumeItem) error {
	return r.writeVolume(ctx, insertVolume+`
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			size_bytes = excluded.size_bytes,
			format = excluded.format,
			is_read_only = excluded.is_read_only,
			is_shareable = excluded.is_shareable,
			cache_type = excluded.cache_type,
			path = excluded.path,
			status = excluded.status,
			vm_id = excluded.vm_id,
			updated_at = CURRENT_TIMESTAMP`, v)
}

func (r *sqliteRepo) writeVolume(ctx context.Context, query string, v *model.VolumeItem) error {
	_, err := r.db.ExecContext(ctx, query,
		v.ID, v.Name, v.SizeBytes, string(v.Format), infra.BoolToInt(v.IsReadOnly),
		infra.BoolToInt(v.IsShareable), v.CacheType,
		v.Path, string(v.Status), v.VMID, v.CreatedAt, v.UpdatedAt,
	)
	return err
}

func (r *sqliteRepo) UpdateSize(ctx context.Context, id string, size int64) error {
	result, err := r.db.ExecContext(ctx,
		`UPDATE volumes SET size_bytes = max(size_bytes, ?), updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND NOT EXISTS (SELECT 1 FROM volume_removals WHERE volume_id = volumes.id)`, size, id)
	return requireVolumeUpdate(result, err, id)
}

func requireVolumeUpdate(result sql.Result, err error, id string) error {
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "update exact volume", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "read volume update count", err)
	}
	if count != 1 {
		return errs.New(errs.CodeVolumeError, "volume was removed or its owner changed",
			errs.WithClass(errs.ClassConflict), errs.WithEntity(id))
	}
	return nil
}

func (r *sqliteRepo) Delete(ctx context.Context, id string) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM volumes WHERE id = ?`, id)
	return err
}

const configuredVolumeReference = `EXISTS (
	SELECT 1 FROM json_each(NULLIF(vm_instances.volume_ids, '')) WHERE type = 'text' AND value = ?
)`

func (r *sqliteRepo) RemoveConfiguredVolume(
	ctx context.Context, id string,
	admit func(context.Context, *model.VolumeItem, []*model.VMItem, bool) error,
	remove func(context.Context, string) error,
) error {
	if err := r.writeConfiguredVolume(ctx, func(tx *sqlx.Tx) error {
		if err := launchlock.CheckExclusive(ctx, tx, id); err != nil {
			return err
		}
		vol, err := lockedVolume(ctx, tx, id)
		if err != nil {
			return err
		}
		references, err := lockedVolumeReferences(ctx, tx, vol)
		if err != nil {
			return err
		}
		pending, err := volumeRemovalPending(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := admit(ctx, vol, references, pending); err != nil || pending {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO volume_removals (volume_id) VALUES (?)`, id); err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "record pending volume removal", err)
		}
		return nil
	}); err != nil {
		return err
	}

	return r.writeConfiguredVolume(ctx, func(tx *sqlx.Tx) error {
		vol, err := lockedVolume(ctx, tx, id)
		if err != nil {
			return err
		}
		pending, err := volumeRemovalPending(ctx, tx, id)
		if err != nil {
			return err
		}
		if !pending {
			return errs.New(errs.CodeDatabaseError, "prepared volume removal record is missing")
		}
		references, err := lockedVolumeReferences(ctx, tx, vol)
		if err != nil {
			return err
		}
		if err := remove(ctx, id); err != nil {
			return err
		}
		updated, err := tx.ExecContext(ctx, `UPDATE vm_instances SET volume_ids = (
			SELECT json_group_array(value ORDER BY key) FROM json_each(vm_instances.volume_ids)
			WHERE NOT (type = 'text' AND value = ?)
		), updated_at = CURRENT_TIMESTAMP WHERE `+configuredVolumeReference, id, id)
		if err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "clear configured volume references", err)
		}
		var expected int64
		for _, vm := range references {
			if slices.Contains(vm.VolumeIDs, id) {
				expected++
			}
		}
		count, err := updated.RowsAffected()
		if err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "read cleared volume reference count", err)
		}
		if count != expected {
			return errs.New(errs.CodeDatabaseError, "volume removal projection did not clear every observed reference")
		}
		cleared, err := tx.ExecContext(ctx, `DELETE FROM volume_removals WHERE volume_id = ?`, id)
		if err := requireVolumeUpdate(cleared, err, id); err != nil {
			return err
		}
		deleted, err := tx.ExecContext(ctx, `DELETE FROM volumes WHERE id = ?`, id)
		return requireVolumeUpdate(deleted, err, id)
	})
}

func lockedVolumeReferences(ctx context.Context, tx *sqlx.Tx, vol *model.VolumeItem) ([]*model.VMItem, error) {
	var references []*model.VMItem
	query := `SELECT vm_instances.* FROM vm_instances WHERE ` + configuredVolumeReference + ` OR id = ? ORDER BY id`
	if err := tx.SelectContext(ctx, &references, query, vol.ID, vol.VMID); err != nil {
		return nil, errs.WrapMsg(errs.CodeDatabaseError, "read configured volume references", err)
	}
	return references, nil
}

func volumeRemovalPending(ctx context.Context, reader sqlx.QueryerContext, id string) (bool, error) {
	var pending bool
	if err := sqlx.GetContext(ctx, reader, &pending,
		`SELECT EXISTS (SELECT 1 FROM volume_removals WHERE volume_id = ?)`, id); err != nil {
		return false, errs.WrapMsg(errs.CodeDatabaseError, "read pending volume removal", err)
	}
	return pending, nil
}

func requireNoPendingRemoval(ctx context.Context, reader sqlx.QueryerContext, id string) error {
	pending, err := volumeRemovalPending(ctx, reader, id)
	if err != nil {
		return err
	}
	if pending {
		return errs.New(errs.CodeVolumeError, "volume removal is pending. Retry removal for the same volume",
			errs.WithClass(errs.ClassRetryable), errs.WithEntity(id))
	}
	return nil
}

func (r *sqliteRepo) ClaimLiveMutation(ctx context.Context, vmID, id string) (func(), error) {
	var claim *os.File
	err := r.writeConfiguredVolume(ctx, func(tx *sqlx.Tx) error {
		if err := requireNoPendingRemoval(ctx, tx, id); err != nil {
			return err
		}
		vol, err := lockedVolume(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := launchlock.CheckOwner(ctx, tx, vol, vmID); err != nil {
			return err
		}
		claim, err = launchlock.Mutation(ctx, tx, vmID, []string{id})
		return err
	})
	if err != nil {
		if claim != nil {
			claim.Close()
		}
		return nil, err
	}
	return func() { claim.Close() }, nil
}

func (r *sqliteRepo) RequireNoPendingRemoval(ctx context.Context, id string) error {
	return requireNoPendingRemoval(ctx, r.db, id)
}

func (r *sqliteRepo) GrowConfiguredVolume(
	ctx context.Context,
	id string,
	grow func(context.Context, []*model.VMItem) (int64, error),
) error {
	return r.writeConfiguredVolume(ctx, func(tx *sqlx.Tx) error {
		if err := launchlock.CheckExclusive(ctx, tx, id); err != nil {
			return err
		}
		if err := requireNoPendingRemoval(ctx, tx, id); err != nil {
			return err
		}
		volume, err := lockedVolume(ctx, tx, id)
		if err != nil {
			return err
		}
		references, err := lockedVolumeReferences(ctx, tx, volume)
		if err != nil {
			return err
		}
		if volume.Status == model.VolumeStatusAttached &&
			(volume.VMID == nil || !slices.ContainsFunc(references, func(item *model.VMItem) bool {
				return item.ID == *volume.VMID
			})) {
			return errs.New(errs.CodeVolumeResizeFailed, "attached volume has no current VM identity",
				errs.WithClass(errs.ClassConflict), errs.WithEntity(id))
		}
		size, err := grow(ctx, references)
		if err != nil {
			return err
		}
		updated, err := tx.ExecContext(ctx, `UPDATE volumes SET size_bytes = max(size_bytes, ?),
			updated_at = CURRENT_TIMESTAMP WHERE id = ?`, size, id)
		return requireVolumeUpdate(updated, err, id)
	})
}

func (r *sqliteRepo) RelaunchConfiguredVM(
	ctx context.Context,
	vmID string,
	launch func(context.Context, model.VMStatus, []*model.VolumeItem) (*model.VMItem, error),
	verify func(context.Context) error,
) error {
	var claim *os.File
	var selected model.VMItem
	var volumes []*model.VolumeItem
	err := r.writeConfiguredVolume(ctx, func(tx *sqlx.Tx) error {
		if err := tx.GetContext(ctx, &selected,
			"SELECT status, runtime_revision, volume_ids FROM vm_instances WHERE id = ?", vmID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return errs.NotFound(errs.CodeVMNotFound, vmID)
			}
			return errs.WrapMsg(errs.CodeDatabaseError, "read configured VM", err)
		}
		var err error
		volumes, err = launchlock.Drives(ctx, tx, selected.VolumeIDs, vmID)
		if err != nil {
			return err
		}
		claim, err = launchlock.Acquire(ctx, tx, vmID, volumes)
		return err
	})
	if claim != nil {
		defer claim.Close()
	}
	if err != nil {
		return err
	}
	launched, err := launch(ctx, selected.Status, volumes)
	if err != nil || launched == nil {
		return err
	}
	if launched.ID != vmID {
		return errs.New(errs.CodeDatabaseError, "launched VM differs from configured VM", errs.WithEntity(vmID))
	}
	return r.writeConfiguredVolume(ctx, func(tx *sqlx.Tx) error {
		ids, err := lockedVMVolumes(ctx, tx, vmID)
		if err != nil {
			return err
		}
		if !slices.Equal(ids, selected.VolumeIDs) {
			return errs.New(errs.CodeVolumeError, "VM drive order changed during launch",
				errs.WithClass(errs.ClassConflict), errs.WithEntity(vmID))
		}
		if err := launchlock.Recheck(ctx, tx, ids, vmID, volumes); err != nil {
			return err
		}
		result, err := tx.ExecContext(
			ctx,
			`UPDATE vm_instances SET pid = ?, process_start_time = ?, status = ?,
			tap_device = ?, relay_socket_path = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND runtime_revision = ?`,
			launched.PID,
			launched.ProcessStartTime,
			launched.Status,
			launched.TapDevice,
			launched.RelaySocketPath,
			vmID, selected.RuntimeRevision,
		)
		if err := requireVolumeUpdate(result, err, vmID); err != nil {
			return err
		}
		return verify(ctx)
	})
}

func (r *sqliteRepo) AttachConfiguredVolumes(
	ctx context.Context, vmID string, volumeIDs []string, admit func(context.Context, *model.VolumeItem) error,
) error {
	return r.writeConfiguredVolume(ctx, func(tx *sqlx.Tx) error {
		if err := launchlock.CheckMutation(ctx, tx, vmID, volumeIDs); err != nil {
			return err
		}
		configured, err := lockedVMVolumes(ctx, tx, vmID)
		if err != nil {
			return err
		}
		before := len(configured)
		for _, volumeID := range volumeIDs {
			if err := requireNoPendingRemoval(ctx, tx, volumeID); err != nil {
				return err
			}
			vol, err := lockedVolume(ctx, tx, volumeID)
			if err != nil {
				return err
			}
			shared := vol.IsReadOnly && vol.IsShareable
			if err := launchlock.CheckOwner(ctx, tx, vol, vmID); err != nil {
				return err
			}
			if err := admit(ctx, vol); err != nil {
				return err
			}
			if !shared && vol.VMID == nil {
				updated, err := tx.ExecContext(
					ctx,
					`UPDATE volumes SET vm_id = ?, status = ?, updated_at = CURRENT_TIMESTAMP
					WHERE id = ?`,
					vmID,
					model.VolumeStatusAttached,
					volumeID,
				)
				if err := requireVolumeUpdate(updated, err, volumeID); err != nil {
					return err
				}
			}
			if !slices.Contains(configured, volumeID) {
				configured = append(configured, volumeID)
			}
		}
		if len(configured) == before {
			return nil
		}
		return updateLockedVMVolumes(ctx, tx, vmID, configured)
	})
}

func (r *sqliteRepo) DetachConfiguredVolume(
	ctx context.Context, vmID, volumeID string, confirmAbsent func(context.Context) error,
) error {
	return r.writeConfiguredVolume(ctx, func(tx *sqlx.Tx) error {
		if err := launchlock.CheckMutation(ctx, tx, vmID, []string{volumeID}); err != nil {
			return err
		}
		if err := requireNoPendingRemoval(ctx, tx, volumeID); err != nil {
			return err
		}
		vol, err := lockedVolume(ctx, tx, volumeID)
		if err != nil {
			return err
		}
		if vol.VMID != nil && *vol.VMID != vmID {
			return errs.New(
				errs.CodeVolumeError,
				"volume belongs to a different VM",
				errs.WithClass(errs.ClassConflict),
			)
		}
		volumeIDs, err := lockedVMVolumes(ctx, tx, vmID)
		if err != nil {
			return err
		}
		if confirmAbsent != nil {
			if err := confirmAbsent(ctx); err != nil {
				return err
			}
		}
		if vol.VMID != nil {
			updated, err := tx.ExecContext(
				ctx,
				`UPDATE volumes SET vm_id = NULL, status = ?, updated_at = CURRENT_TIMESTAMP
				WHERE id = ?`,
				model.VolumeStatusAvailable,
				volumeID,
			)
			if err := requireVolumeUpdate(updated, err, volumeID); err != nil {
				return err
			}
		}
		retained := volumeIDs[:0]
		for _, id := range volumeIDs {
			if id != volumeID {
				retained = append(retained, id)
			}
		}
		return updateLockedVMVolumes(ctx, tx, vmID, retained)
	})
}

func (r *sqliteRepo) writeConfiguredVolume(ctx context.Context, write func(*sqlx.Tx) error) (returnErr error) {
	acquireCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := r.db.Connx(acquireCtx)
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "acquire configured volume connection", err)
	}
	defer conn.Close()
	// Keep ownership until the root exchange has returned, including cancellation cleanup.
	tx, err := conn.BeginTxx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "begin configured volume transaction", err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			returnErr = errs.WrapMsg(errs.CodeDatabaseError, "roll back configured volume transaction",
				errors.Join(returnErr, err))
		}
	}()
	// Start SQLite's write transaction before reading either row. The predicate matches no rows
	// and leaves the projection unchanged before root admits the effect.
	if _, err := tx.ExecContext(acquireCtx, `UPDATE volumes SET id = id WHERE 0`); err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "acquire configured volume writer", err)
	}
	cancel()
	if err := write(tx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "commit configured volume transaction", err)
	}
	return nil
}

func lockedVolume(ctx context.Context, tx *sqlx.Tx, id string) (*model.VolumeItem, error) {
	var vol model.VolumeItem
	if err := tx.GetContext(ctx, &vol, `SELECT * FROM volumes WHERE id = ?`, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errs.NotFound(errs.CodeVolumeNotFound, id)
		}
		return nil, errs.WrapMsg(errs.CodeDatabaseError, "read configured volume", err)
	}
	return &vol, nil
}

func lockedVMVolumes(ctx context.Context, tx *sqlx.Tx, id string) (db.StringSlice, error) {
	var ids db.StringSlice
	if err := tx.GetContext(ctx, &ids, `SELECT volume_ids FROM vm_instances WHERE id = ?`, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errs.NotFound(errs.CodeVMNotFound, id)
		}
		return nil, errs.WrapMsg(errs.CodeDatabaseError, "read configured VM volumes", err)
	}
	return ids, nil
}

func updateLockedVMVolumes(ctx context.Context, tx *sqlx.Tx, id string, volumeIDs db.StringSlice) error {
	result, err := tx.ExecContext(ctx,
		`UPDATE vm_instances SET volume_ids = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, volumeIDs, id)
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "update configured VM volumes", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "read configured VM volumes update count", err)
	}
	if count != 1 {
		return errs.NotFound(errs.CodeVMNotFound, id)
	}
	return nil
}

func (r *sqliteRepo) FindByIDs(ctx context.Context, ids []string) ([]*model.VolumeItem, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	query, args, err := sqlx.In("SELECT * FROM volumes WHERE id IN (?)", ids)
	if err != nil {
		return nil, err
	}
	query = r.db.Rebind(query)
	var items []*model.VolumeItem
	return items, r.db.SelectContext(ctx, &items, query, args...)
}

func (r *sqliteRepo) Count(ctx context.Context) (int, error) {
	var count int
	return count, sqlx.GetContext(ctx, r.db, &count, `SELECT COUNT(*) FROM volumes`)
}
