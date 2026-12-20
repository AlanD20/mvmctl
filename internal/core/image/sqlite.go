package image

import (
	"context"
	"database/sql"
	"time"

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

func (r *sqliteRepo) Get(ctx context.Context, imageID string) (*model.ImageItem, error) {
	var img model.ImageItem
	err := r.db.GetContext(ctx, &img, `SELECT * FROM images WHERE id = ?`, imageID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &img, err
}

func (r *sqliteRepo) FindByPrefix(
	ctx context.Context,
	prefix string,
	includeDeleted ...bool,
) ([]*model.ImageItem, error) {
	query := `SELECT * FROM images WHERE id LIKE ? ESCAPE '!'`
	if len(includeDeleted) == 0 || !includeDeleted[0] {
		query += ` AND deleted_at IS NULL`
	}
	var items []*model.ImageItem
	return items, r.db.SelectContext(ctx, &items, query, db.LikePrefix(prefix))
}

func (r *sqliteRepo) GetByType(ctx context.Context, imgType string) (*model.ImageItem, error) {
	var img model.ImageItem
	err := r.db.GetContext(
		ctx,
		&img,
		`SELECT * FROM images WHERE type = ? AND deleted_at IS NULL  ORDER BY is_default DESC, created_at DESC`,
		imgType,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &img, err
}

func (r *sqliteRepo) GetByVersionAndType(ctx context.Context, version, imgType string) (*model.ImageItem, error) {
	var img model.ImageItem
	err := r.db.GetContext(
		ctx,
		&img,
		`SELECT * FROM images WHERE version = ? AND type = ? AND deleted_at IS NULL `,
		version,
		imgType,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &img, err
}

func (r *sqliteRepo) GetByName(ctx context.Context, name string, includeDeleted ...bool) (*model.ImageItem, error) {
	query := `SELECT * FROM images WHERE name = ?`
	if len(includeDeleted) == 0 || !includeDeleted[0] {
		query += ` AND deleted_at IS NULL`
	}
	var img model.ImageItem
	err := r.db.GetContext(ctx, &img, query, name)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &img, err
}

func (r *sqliteRepo) Count(ctx context.Context) (int, error) {
	var count int
	return count, sqlx.GetContext(ctx, r.db, &count, `SELECT COUNT(*) FROM images WHERE deleted_at IS NULL`)
}

func (r *sqliteRepo) ListAll(ctx context.Context) ([]*model.ImageItem, error) {
	var items []*model.ImageItem
	return items, r.db.SelectContext(ctx, &items,
		`SELECT * FROM images ORDER BY created_at`)
}

func (r *sqliteRepo) Upsert(ctx context.Context, img *model.ImageItem) error {
	return saveImage(ctx, r.db, img)
}

func (r *sqliteRepo) SaveImported(ctx context.Context, img *model.ImageItem) (bool, error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback() // Commit closes the transaction; rollback protects every early return.
	var count int
	if err := tx.GetContext(ctx, &count, `SELECT COUNT(*) FROM images WHERE id = ?`, img.ID); err != nil {
		return false, err
	}
	if err := saveImage(ctx, tx, img); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return count == 0, nil
}

func (r *sqliteRepo) SaveResumedImport(ctx context.Context, img *model.ImageItem, priorID string) error {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // Commit closes the transaction.
	var ids []string
	if err := tx.SelectContext(ctx, &ids, `SELECT id FROM images
		WHERE id = ? OR (type = ? AND version = ? AND deleted_at IS NULL)`, img.ID, img.Type, img.Version); err != nil {
		return err
	}
	if !((priorID == "" && len(ids) == 0) ||
		(priorID != "" && priorID != img.ID && len(ids) == 1 && ids[0] == priorID)) {
		return errs.New(errs.CodeImageImportFailed, "image registration changed during resume")
	}
	if err := saveImage(ctx, tx, img); err != nil {
		return err
	}
	return tx.Commit()
}

func (r *sqliteRepo) SavePulled(ctx context.Context, img *model.ImageItem) (bool, error) {
	return r.SaveImported(ctx, img)
}

func saveImage(ctx context.Context, db sqlx.ExtContext, img *model.ImageItem) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO images (
			id, type, version, name, distro, arch, path, fs_type, fs_uuid,
			compressed_size, original_size, compression_ratio,
			compressed_format, minimum_rootfs_size_mib, pulled_at, is_default,
			is_present, is_imported, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			type = excluded.type,
			version = excluded.version,
			name = excluded.name,
			distro = excluded.distro,
			arch = excluded.arch,
			path = excluded.path,
			fs_type = excluded.fs_type,
			fs_uuid = excluded.fs_uuid,
			compressed_size = excluded.compressed_size,
			original_size = excluded.original_size,
			compression_ratio = excluded.compression_ratio,
			compressed_format = excluded.compressed_format,
			minimum_rootfs_size_mib = excluded.minimum_rootfs_size_mib,
			pulled_at = excluded.pulled_at,
			is_default = excluded.is_default,
			is_present = excluded.is_present,
			is_imported = excluded.is_imported,
			updated_at = CURRENT_TIMESTAMP`,
		img.ID, img.Type, img.Version, img.Name, img.Distro, img.Arch,
		img.Path, img.FSType, img.FSUUID,
		img.CompressedSize, img.OriginalSize, img.CompressionRatio,
		img.CompressedFormat, img.MinRootfsSizeMiB, img.PulledAt,
		infra.BoolToInt(img.IsDefault), infra.BoolToInt(img.IsPresent),
		infra.BoolToInt(img.IsImported),
		img.CreatedAt, img.UpdatedAt,
	)
	return err
}

func (r *sqliteRepo) SoftDelete(ctx context.Context, imageID string) error {
	now := time.Now().Format(time.RFC3339)
	_, err := r.db.ExecContext(ctx,
		`UPDATE images SET deleted_at = ?, is_present = 0 WHERE id = ?`, now, imageID)
	return err
}

func (r *sqliteRepo) GetDefault(ctx context.Context) (*model.ImageItem, error) {
	var img model.ImageItem
	err := r.db.GetContext(ctx, &img,
		`SELECT * FROM images WHERE is_default = 1 AND deleted_at IS NULL  LIMIT 1`)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &img, err
}

func (r *sqliteRepo) UpdateManyIsPresent(ctx context.Context, ids []string, present bool) error {
	if len(ids) == 0 {
		return nil
	}
	query, args, err := sqlx.In("UPDATE images SET is_present = ?, updated_at = CURRENT_TIMESTAMP WHERE id IN (?)",
		infra.BoolToInt(present), ids)
	if err != nil {
		return err
	}
	query = r.db.Rebind(query)
	_, err = r.db.ExecContext(ctx, query, args...)
	return err
}

func (r *sqliteRepo) Delete(ctx context.Context, imageID string) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM images WHERE id = ?`, imageID)
	return err
}

func (r *sqliteRepo) RetireForPrune(
	ctx context.Context, selected *model.ImageItem, force bool,
	retireFiles func(context.Context, *model.ImageItem) error,
) (hardRemoved, filesRetired bool, err error) {
	// Keep the writer reservation until file retirement returns, even if its caller cancels.
	tx, err := r.db.BeginTxx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return false, false, errs.WrapMsg(errs.CodeDatabaseError, "begin image retirement", err)
	}
	defer tx.Rollback()
	// A no-row update takes the writer reservation before reading default and reference eligibility.
	if _, err := tx.ExecContext(ctx, `UPDATE images SET id = id WHERE 0`); err != nil {
		return false, false, errs.WrapMsg(errs.CodeDatabaseError, "lock image retirement", err)
	}
	var current model.ImageItem
	err = tx.GetContext(ctx, &current, `SELECT * FROM images WHERE id = ?`, selected.ID)
	if err == sql.ErrNoRows {
		return false, false, nil
	}
	if err != nil {
		return false, false, errs.WrapMsg(errs.CodeDatabaseError, "read selected image for retirement", err)
	}
	if current.CreatedAt != selected.CreatedAt || current.PulledAt != selected.PulledAt ||
		(!force && current.IsDefault && current.DeletedAt == nil) {
		return false, false, nil
	}
	var vmRef, snapshotRef bool
	query := `SELECT EXISTS (SELECT 1 FROM vm_instances WHERE image_id = ?),
		EXISTS (SELECT 1 FROM snapshots WHERE image_id = ?)`
	if err := tx.QueryRowxContext(ctx, query, current.ID, current.ID).Scan(&vmRef, &snapshotRef); err != nil {
		return false, false, errs.WrapMsg(errs.CodeDatabaseError, "check image retirement references", err)
	}
	if snapshotRef || (vmRef && !force) {
		return false, false, nil
	}
	if err := retireFiles(ctx, &current); err != nil {
		return false, false, err
	}
	if vmRef {
		now := time.Now().Format(time.RFC3339)
		_, err = tx.ExecContext(ctx, `UPDATE images SET deleted_at = ?, is_present = 0 WHERE id = ?`, now, current.ID)
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM images WHERE id = ?`, current.ID)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return false, true, errs.WrapMsg(errs.CodeDatabaseError, "commit image retirement", err)
	}
	return !vmRef, true, nil
}

func (r *sqliteRepo) SetDefault(ctx context.Context, imageID string) error {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx,
		`UPDATE images SET is_default = 0 WHERE deleted_at IS NULL AND is_default = 1`)
	if err != nil {
		return err
	}

	result, err := tx.ExecContext(ctx,
		`UPDATE images SET is_default = 1, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND deleted_at IS NULL AND is_present = 1`, imageID)
	if err != nil {
		return err
	}

	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errs.NotFound(errs.CodeImageNotFound, "default image target unavailable: "+imageID)
	}
	return tx.Commit()
}

func (r *sqliteRepo) ListAllByIDs(ctx context.Context, ids []string) ([]*model.ImageItem, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	query, args, err := sqlx.In("SELECT * FROM images WHERE id IN (?) AND deleted_at IS NULL ORDER BY created_at", ids)
	if err != nil {
		return nil, err
	}
	query = r.db.Rebind(query)
	var items []*model.ImageItem
	return items, r.db.SelectContext(ctx, &items, query, args...)
}
