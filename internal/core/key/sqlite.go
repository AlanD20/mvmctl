package key

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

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

func (r *sqliteRepo) Get(ctx context.Context, id string) (*model.SSHKeyItem, error) {
	var k model.SSHKeyItem
	err := r.db.GetContext(ctx, &k, `SELECT * FROM ssh_keys WHERE id = ?`, id)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &k, err
}

func (r *sqliteRepo) ListAll(ctx context.Context) ([]*model.SSHKeyItem, error) {
	var items []*model.SSHKeyItem
	return items, r.db.SelectContext(ctx, &items, `SELECT * FROM ssh_keys ORDER BY name`)
}

func (r *sqliteRepo) GetByName(ctx context.Context, name string) (*model.SSHKeyItem, error) {
	var k model.SSHKeyItem
	err := r.db.GetContext(ctx, &k, `SELECT * FROM ssh_keys WHERE name = ?`, name)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &k, err
}

func (r *sqliteRepo) GetDefault(ctx context.Context) (*model.SSHKeyItem, error) {
	var k model.SSHKeyItem
	err := r.db.GetContext(ctx, &k, `SELECT * FROM ssh_keys WHERE is_default = 1 LIMIT 1`)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &k, err
}

const keyInsert = `INSERT INTO ssh_keys (
	id, name, fingerprint, algorithm, comment,
	private_key_path, public_key_path, managed_key_identity,
	is_default, is_present, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

const keyUpdateByID = ` ON CONFLICT(id) DO UPDATE SET
	name = excluded.name,
	fingerprint = excluded.fingerprint,
	algorithm = excluded.algorithm,
	comment = excluded.comment,
	private_key_path = excluded.private_key_path,
	public_key_path = excluded.public_key_path,
	managed_key_identity = excluded.managed_key_identity,
	is_default = excluded.is_default,
	is_present = excluded.is_present,
	updated_at = CURRENT_TIMESTAMP`

func keyFields(k *model.SSHKeyItem) []any {
	return []any{
		k.ID, k.Name, k.Fingerprint, k.Algorithm, k.Comment,
		k.PrivateKeyPath, k.PublicKeyPath, k.ManagedKeyIdentity,
		infra.BoolToInt(k.IsDefault), infra.BoolToInt(k.IsPresent),
		k.CreatedAt, k.UpdatedAt,
	}
}

func (r *sqliteRepo) Upsert(ctx context.Context, k *model.SSHKeyItem) error {
	_, err := r.db.ExecContext(ctx, keyInsert+keyUpdateByID, keyFields(k)...)
	return err
}

func (r *sqliteRepo) Replace(ctx context.Context, previous, next *model.SSHKeyItem) (returnErr error) {
	conn, err := r.db.Connx(ctx)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, conn.Close()) }()
	var synchronous int
	if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
		return err
	}
	// The catalog must survive a power failure before retiring durable key files.
	if synchronous < 2 {
		if _, err := conn.ExecContext(ctx, "PRAGMA synchronous = FULL"); err != nil {
			return err
		}
		defer func() {
			_, err := conn.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf("PRAGMA synchronous = %d", synchronous))
			returnErr = errors.Join(returnErr, err)
		}()
	}

	tx, err := conn.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			returnErr = errors.Join(returnErr, err)
		}
	}()
	// Acquire SQLite's writer before reading the owner or VM references.
	if _, err := tx.ExecContext(ctx, `UPDATE ssh_keys SET is_default = is_default WHERE 0`); err != nil {
		return err
	}
	var row model.SSHKeyItem
	var current *model.SSHKeyItem
	err = tx.GetContext(ctx, &row, `SELECT * FROM ssh_keys WHERE name = ?`, next.Name)
	switch {
	case err == nil:
		current = &row
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	if !sameCatalogKeyOwner(current, previous) {
		return errs.New(
			errs.CodeKeyError,
			"key catalog owner changed before replacement",
			errs.WithClass(errs.ClassConflict),
		)
	}

	replacement := *next
	query := keyInsert
	if current != nil {
		if keyReplacementRetiresReference(current, next) {
			if err := guardKeyReferences(ctx, tx, current); err != nil {
				return err
			}
		}
		replacement.IsDefault = replacement.IsDefault || current.IsDefault
		if current.ID == next.ID {
			query += keyUpdateByID
		} else if _, err := tx.ExecContext(ctx, `DELETE FROM ssh_keys WHERE id = ?`, current.ID); err != nil {
			return err
		}
	}
	// A different row with the candidate fingerprint causes a uniqueness error and rolls back retirement.
	if _, err := tx.ExecContext(ctx, query, keyFields(&replacement)...); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	next.IsDefault = replacement.IsDefault
	return nil
}

func guardKeyReferences(ctx context.Context, tx *sqlx.Tx, key *model.SSHKeyItem) error {
	var names []string
	err := tx.SelectContext(ctx, &names, `SELECT name FROM vm_instances WHERE EXISTS (
		SELECT 1 FROM json_each(vm_instances.ssh_keys) WHERE type = 'text' AND value IN (?, ?)
	) ORDER BY name`, key.Name, key.ID)
	if err != nil {
		return fmt.Errorf("check retained VM key references: %w", err)
	}
	if len(names) != 0 {
		return errs.New(errs.CodeKeyError, "key is used by VM(s): "+strings.Join(names, ", "),
			errs.WithClass(errs.ClassConflict))
	}
	return nil
}

func (r *sqliteRepo) Retire(
	ctx context.Context, expected *model.SSHKeyItem, removeFiles func(context.Context) error,
) (returnErr error) {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			returnErr = errors.Join(returnErr, err)
		}
	}()
	if _, err := tx.ExecContext(ctx, `UPDATE ssh_keys SET is_default = is_default WHERE 0`); err != nil {
		return err
	}
	var current model.SSHKeyItem
	err = tx.GetContext(ctx, &current, `SELECT * FROM ssh_keys WHERE name = ?`, expected.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !sameCatalogKeyOwner(&current, expected) {
		return errs.New(
			errs.CodeKeyError,
			"key catalog owner changed before removal",
			errs.WithClass(errs.ClassConflict),
		)
	}
	if err := guardKeyReferences(ctx, tx, &current); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM ssh_keys WHERE id = ?`, current.ID); err != nil {
		return err
	}
	if removeFiles != nil {
		if err := removeFiles(ctx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *sqliteRepo) SetDefault(ctx context.Context, id string) error {
	result, err := r.db.ExecContext(
		ctx,
		`UPDATE ssh_keys SET is_default = 1, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND is_present = 1`,
		id,
	)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errs.NotFound(errs.CodeKeyNotFound, "default key target unavailable: "+id)
	}
	return nil
}

func (r *sqliteRepo) List(ctx context.Context) ([]*model.SSHKeyItem, error) {
	var items []*model.SSHKeyItem
	return items, r.db.SelectContext(ctx, &items, `SELECT * FROM ssh_keys ORDER BY name`)
}

func (r *sqliteRepo) FindByPrefix(ctx context.Context, prefix string) ([]*model.SSHKeyItem, error) {
	var items []*model.SSHKeyItem
	return items, r.db.SelectContext(ctx, &items,
		`SELECT * FROM ssh_keys WHERE id LIKE ? ESCAPE '!'`, db.LikePrefix(prefix))
}

func (r *sqliteRepo) GetDefaults(ctx context.Context) ([]*model.SSHKeyItem, error) {
	var items []*model.SSHKeyItem
	return items, r.db.SelectContext(ctx, &items,
		`SELECT * FROM ssh_keys WHERE is_default = 1`)
}

func (r *sqliteRepo) ClearDefaults(ctx context.Context) error {
	_, err := r.db.ExecContext(ctx, `UPDATE ssh_keys SET is_default = 0`)
	return err
}

func (r *sqliteRepo) UpdateManyIsPresent(ctx context.Context, ids []string, present bool) error {
	if len(ids) == 0 {
		return nil
	}
	query, args, err := sqlx.In("UPDATE ssh_keys SET is_present = ?, updated_at = CURRENT_TIMESTAMP WHERE id IN (?)",
		infra.BoolToInt(present), ids)
	if err != nil {
		return err
	}
	query = r.db.Rebind(query)
	_, err = r.db.ExecContext(ctx, query, args...)
	return err
}

func (r *sqliteRepo) Count(ctx context.Context) (int, error) {
	var count int
	return count, sqlx.GetContext(ctx, r.db, &count, `SELECT COUNT(*) FROM ssh_keys`)
}
