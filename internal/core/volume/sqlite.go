package volume

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/jmoiron/sqlx"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/db"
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

func (r *sqliteRepo) Upsert(ctx context.Context, v *model.VolumeItem) error {
	_, err := r.db.ExecContext(ctx,
		`INSERT INTO volumes (
			id, name, size_bytes, format, is_read_only, is_shareable, cache_type, path, status, vm_id, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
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
			updated_at = CURRENT_TIMESTAMP`,
		v.ID, v.Name, v.SizeBytes, string(v.Format), infra.BoolToInt(v.IsReadOnly),
		infra.BoolToInt(v.IsShareable), v.CacheType,
		v.Path, string(v.Status), v.VMID, v.CreatedAt, v.UpdatedAt,
	)
	return err
}

func (r *sqliteRepo) Delete(ctx context.Context, id string) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM volumes WHERE id = ?`, id)
	return err
}

func (r *sqliteRepo) RemoveProjection(
	ctx context.Context,
	volumeID string,
	expectedOwner *string,
	expectedVMIDs []string,
) (returnErr error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "begin volume removal projection", err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			returnErr = errs.WrapMsg(errs.CodeDatabaseError, "roll back volume removal projection",
				errors.Join(returnErr, err))
		}
	}()

	// Acquire the SQLite writer with an exact owner check before reading the current membership.
	deleted, err := tx.ExecContext(ctx, `DELETE FROM volumes WHERE id = ? AND vm_id IS ?`, volumeID, expectedOwner)
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "delete exact volume projection", err)
	}
	count, err := deleted.RowsAffected()
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "read volume removal count", err)
	}

	const reference = `EXISTS (
		SELECT 1 FROM json_each(NULLIF(vm_instances.volume_ids, '')) WHERE type = 'text' AND value = ?
	)`
	var currentVMIDs []string
	if err := tx.SelectContext(ctx, &currentVMIDs,
		`SELECT id FROM vm_instances WHERE `+reference+` ORDER BY id`, volumeID); err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "verify configured volume references", err)
	}
	if count == 0 && len(currentVMIDs) == 0 {
		var present bool
		if err := tx.GetContext(
			ctx,
			&present,
			`SELECT EXISTS (SELECT 1 FROM volumes WHERE id = ?)`,
			volumeID,
		); err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "verify absent volume projection", err)
		}
		if !present {
			// Another removal already committed the same exact projection.
			return nil
		}
	}
	if count != 1 || !slices.Equal(currentVMIDs, expectedVMIDs) {
		return errs.New(errs.CodeDatabaseError, "volume ownership or configured VM references changed")
	}

	if len(currentVMIDs) > 0 {
		updated, err := tx.ExecContext(ctx, `UPDATE vm_instances SET volume_ids = (
			SELECT json_group_array(value ORDER BY key) FROM json_each(vm_instances.volume_ids)
			WHERE NOT (type = 'text' AND value = ?)
		), updated_at = CURRENT_TIMESTAMP WHERE `+reference, volumeID, volumeID)
		if err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "clear configured volume references", err)
		}
		count, err := updated.RowsAffected()
		if err != nil {
			return errs.WrapMsg(errs.CodeDatabaseError, "read cleared volume reference count", err)
		}
		if count != int64(len(currentVMIDs)) {
			return errs.New(errs.CodeDatabaseError, "volume removal projection did not clear every observed reference")
		}
	}
	if err := tx.Commit(); err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "commit volume removal projection", err)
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
