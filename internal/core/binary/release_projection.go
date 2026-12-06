package binary

import (
	"context"

	"github.com/jmoiron/sqlx"

	"mvmctl/internal/lib/model"
)

type sqliteReleaseProjection struct {
	tx *sqlx.Tx
}

func (r *sqliteRepo) WriteReleaseProjection(ctx context.Context, write func(ReleaseProjectionWriter) error) error {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Acquire SQLite's process-wide writer reservation before consulting the root release store.
	// This updates no row and prevents a delayed observation from overtaking another cache writer.
	if _, err := tx.ExecContext(ctx, "UPDATE binaries SET is_present = is_present WHERE 0"); err != nil {
		return err
	}
	if err := write(sqliteReleaseProjection{tx: tx}); err != nil {
		return err
	}
	return tx.Commit()
}

func (writer sqliteReleaseProjection) ListAll(ctx context.Context, architecture string) ([]*model.BinaryItem, error) {
	return listAll(ctx, writer.tx, architecture)
}

func (writer sqliteReleaseProjection) GetDefault(
	ctx context.Context,
	typ, architecture string,
) (*model.BinaryItem, error) {
	return getDefault(ctx, writer.tx, typ, architecture)
}

func (writer sqliteReleaseProjection) ReplaceReleaseProjection(
	ctx context.Context,
	architecture, version string,
	pair *model.BinaryPair,
	setDefault bool,
) error {
	return replaceReleaseProjection(ctx, writer.tx, architecture, version, pair, setDefault)
}

func (writer sqliteReleaseProjection) RemoveReleaseProjection(ctx context.Context, architecture, version string) error {
	return removeReleaseProjection(ctx, writer.tx, architecture, version)
}

func (writer sqliteReleaseProjection) MarkReleaseProjectionAbsent(
	ctx context.Context,
	architecture, version string,
) error {
	_, err := writer.tx.ExecContext(ctx, `UPDATE binaries SET is_present = 0, updated_at = CURRENT_TIMESTAMP
		WHERE architecture = ? AND version = ? AND deleted_at IS NULL AND is_present = 1`, architecture, version)
	return err
}
