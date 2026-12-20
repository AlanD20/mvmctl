package image

import (
	"context"
	"database/sql"
	"path/filepath"
	"time"

	"github.com/jmoiron/sqlx"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/db"
	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

func (r *sqliteRepo) RetireForPrune(
	ctx context.Context, selected *model.ImageItem, force bool,
	retireFiles func(context.Context, *model.ImageItem) error,
) (hardRemoved, filesRetired bool, err error) {
	lock, err := r.lockPrune(ctx, selected.ID)
	if err != nil {
		return false, false, errs.WrapMsg(errs.CodeImageError, "lock image for prune", err)
	}
	defer unix.Close(lock)

	var current *model.ImageItem
	err = db.WithDurableConnection(ctx, r.db, func(conn *sqlx.Conn) error {
		var claimErr error
		current, claimErr = claimPrune(ctx, conn, selected, force)
		return claimErr
	})
	if err != nil {
		return false, false, errs.WrapMsg(errs.CodeDatabaseError, "claim image for prune", err)
	}
	if current == nil {
		return false, false, nil
	}
	// Export release and unlink may partially succeed. Keep the claim on any failure
	// so the next eligible prune can replay them before admitting new references.
	if err := retireFiles(ctx, current); err != nil {
		return false, false, err
	}
	hardRemoved, err = r.finishPrune(ctx, selected.ID)
	if err != nil {
		return false, true, errs.WrapMsg(errs.CodeDatabaseError, "commit image retirement", err)
	}
	return hardRemoved, true, nil
}

// The lock dies with the process. Its next holder can safely resume a durable claim
// without expiring a live operation that is still waiting for the warm-image lock.
func (r *sqliteRepo) lockPrune(ctx context.Context, id string) (int, error) {
	if id == "." || !filepath.IsLocal(id) || filepath.Base(id) != id {
		return -1, errs.New(errs.CodeImageError, "invalid image id")
	}
	var database string
	if err := r.db.GetContext(ctx, &database, `SELECT file FROM pragma_database_list WHERE name = 'main'`); err != nil {
		return -1, err
	}
	if !filepath.IsAbs(database) {
		return -1, errs.New(errs.CodeDatabaseError, "image prune requires a file-backed database")
	}
	dir, err := openImageRemovalDirectory(ctx, filepath.Join(filepath.Dir(database), "images"))
	if err != nil {
		return -1, err
	}
	defer unix.Close(dir)
	const flags = unix.O_RDWR | unix.O_CREAT | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	fd, err := unix.Openat(dir, id+".prune.lock", flags, 0600)
	if err != nil {
		return -1, err
	}
	var stat unix.Stat_t
	if err = unix.Fstat(fd, &stat); err == nil {
		if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Nlink != 1 {
			err = errs.New(errs.CodeImageError, "invalid image prune lock")
		} else {
			err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		}
	}
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func claimPrune(
	ctx context.Context, conn *sqlx.Conn, selected *model.ImageItem, force bool,
) (*model.ImageItem, error) {
	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Reserve the writer before checking eligibility, including on interrupted retries.
	if _, err := tx.ExecContext(ctx, `UPDATE images SET id = id WHERE 0`); err != nil {
		return nil, err
	}
	var current model.ImageItem
	err = tx.GetContext(ctx, &current, `SELECT * FROM images WHERE id = ?`, selected.ID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if current.CreatedAt != selected.CreatedAt || current.PulledAt != selected.PulledAt ||
		current.Path != selected.Path || current.FSType != selected.FSType ||
		(current.DeletedAt == nil) != (selected.DeletedAt == nil) ||
		(current.DeletedAt != nil && *current.DeletedAt != *selected.DeletedAt) ||
		(!force && current.IsDefault && current.DeletedAt == nil) {
		return nil, nil
	}
	var vmRef, snapshotRef bool
	query := `SELECT EXISTS (SELECT 1 FROM vm_instances WHERE image_id = ?),
		EXISTS (SELECT 1 FROM snapshots WHERE image_id = ?)`
	if err := tx.QueryRowxContext(ctx, query, current.ID, current.ID).Scan(&vmRef, &snapshotRef); err != nil {
		return nil, err
	}
	if snapshotRef || (vmRef && !force) {
		return nil, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO image_prune_claims(image_id) VALUES (?)
		ON CONFLICT(image_id) DO NOTHING`, current.ID); err != nil {
		return nil, err
	}
	return &current, tx.Commit()
}

func (r *sqliteRepo) finishPrune(ctx context.Context, id string) (bool, error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var claimed string
	if err := tx.GetContext(ctx, &claimed,
		`DELETE FROM image_prune_claims WHERE image_id = ? RETURNING image_id`, id); err != nil {
		return false, err
	}
	// Previously admitted VMs can disappear while the files are being retired.
	var vmRef bool
	if err := tx.GetContext(ctx, &vmRef, `SELECT EXISTS (SELECT 1 FROM vm_instances WHERE image_id = ?)`, id); err != nil {
		return false, err
	}
	if vmRef {
		now := time.Now().Format(time.RFC3339)
		_, err = tx.ExecContext(ctx, `UPDATE images SET deleted_at = ?, is_present = 0 WHERE id = ?`, now, id)
	} else {
		_, err = tx.ExecContext(ctx, `DELETE FROM images WHERE id = ?`, id)
	}
	if err != nil {
		return false, err
	}
	return !vmRef, tx.Commit()
}
