package network

import (
	"context"
	"database/sql"
	"strings"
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

func (r *sqliteRepo) Get(ctx context.Context, id string, includeDeleted ...bool) (*model.NetworkItem, error) {
	query := `SELECT * FROM networks WHERE id = ?`
	if len(includeDeleted) == 0 || !includeDeleted[0] {
		query += ` AND deleted_at IS NULL`
	}
	var n model.NetworkItem
	err := r.db.GetContext(ctx, &n, query, id)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &n, err
}

func (r *sqliteRepo) GetByName(ctx context.Context, name string, includeDeleted ...bool) (*model.NetworkItem, error) {
	query := `SELECT * FROM networks WHERE name = ?`
	if len(includeDeleted) == 0 || !includeDeleted[0] {
		query += ` AND deleted_at IS NULL`
	}
	var n model.NetworkItem
	err := r.db.GetContext(ctx, &n, query, name)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &n, err
}

func (r *sqliteRepo) FindByPrefix(
	ctx context.Context,
	prefix string,
	includeDeleted ...bool,
) ([]*model.NetworkItem, error) {
	query := `SELECT * FROM networks WHERE id LIKE ? ESCAPE '!'`
	if len(includeDeleted) == 0 || !includeDeleted[0] {
		query += ` AND deleted_at IS NULL`
	}
	var items []*model.NetworkItem
	return items, r.db.SelectContext(ctx, &items, query, db.LikePrefix(prefix))
}

func (r *sqliteRepo) ListAll(ctx context.Context) ([]*model.NetworkItem, error) {
	var items []*model.NetworkItem
	return items, r.db.SelectContext(ctx, &items,
		`SELECT * FROM networks ORDER BY created_at`)
}

func (r *sqliteRepo) Upsert(ctx context.Context, n *model.NetworkItem) error {
	result, err := r.db.ExecContext(ctx,
		`INSERT INTO networks (
			id, name, subnet, bridge, ipv4_gateway,
			bridge_active, nat_enabled, nat_uplink, nat_uplink_gateway,
			is_default, is_present, created_at, updated_at, deleted_at
		) SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		WHERE NOT EXISTS (SELECT 1 FROM managed_network_retirements WHERE network_id = ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			subnet = excluded.subnet,
			bridge = excluded.bridge,
			ipv4_gateway = excluded.ipv4_gateway,
			bridge_active = excluded.bridge_active,
			nat_enabled = excluded.nat_enabled,
			nat_uplink = excluded.nat_uplink,
			nat_uplink_gateway = excluded.nat_uplink_gateway,
			is_default = excluded.is_default,
			is_present = excluded.is_present,
			updated_at = CURRENT_TIMESTAMP,
			deleted_at = excluded.deleted_at`,
		n.ID, n.Name, n.Subnet, n.Bridge, n.IPv4Gateway,
		infra.BoolToInt(n.BridgeActive), infra.BoolToInt(n.NATEnabled), n.NATUplink, n.NATUplinkGateway,
		infra.BoolToInt(n.IsDefault), infra.BoolToInt(n.IsPresent),
		n.CreatedAt, n.UpdatedAt, n.DeletedAt, n.ID,
	)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return managedNetworkUnavailable(n.ID)
	}
	return nil
}

func (r *sqliteRepo) ProjectManagedNetworkReady(
	ctx context.Context, expected *model.NetworkItem, bridge string,
) (*model.NetworkItem, error) {
	var current model.NetworkItem
	err := r.db.GetContext(ctx, &current,
		`UPDATE networks SET bridge = ?, bridge_active = 1, is_present = 1
		WHERE id = ? AND deleted_at IS NULL
			AND subnet = ? AND ipv4_gateway = ? AND nat_enabled = ?
			AND nat_uplink = ? AND nat_uplink_gateway = ?
			AND NOT EXISTS (SELECT 1 FROM managed_network_retirements WHERE network_id = networks.id)
		RETURNING *`,
		bridge, expected.ID, expected.Subnet, expected.IPv4Gateway, infra.BoolToInt(expected.NATEnabled),
		expected.NATUplink, expected.NATUplinkGateway,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &current, nil
}

func (r *sqliteRepo) Delete(ctx context.Context, id string) error {
	_, err := r.db.ExecContext(ctx, `DELETE FROM networks WHERE id = ?`, id)
	return err
}

func (r *sqliteRepo) SoftDelete(ctx context.Context, id string) error {
	now := time.Now().Format(time.RFC3339)
	_, err := r.db.ExecContext(ctx,
		`UPDATE networks SET deleted_at = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, now, id)
	return err
}

func (r *sqliteRepo) UpdateManyIsPresent(ctx context.Context, ids []string, present bool) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := strings.Repeat("?,", len(ids))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, len(ids)+1)
	args = append(args, infra.BoolToInt(present))
	for _, id := range ids {
		args = append(args, id)
	}
	_, err := r.db.ExecContext(ctx,
		`UPDATE networks SET is_present = ?, updated_at = CURRENT_TIMESTAMP WHERE id IN (`+placeholders+`)`,
		args...)
	return err
}

func (r *sqliteRepo) UpdateBridgeActive(ctx context.Context, networkID string, active bool) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE networks SET bridge_active = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		infra.BoolToInt(active), networkID)
	return err
}

func (r *sqliteRepo) SetDefault(ctx context.Context, networkID string) error {
	tx, err := r.db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx,
		`UPDATE networks SET is_default = 0 WHERE deleted_at IS NULL AND is_default = 1`)
	if err != nil {
		return err
	}

	result, err := tx.ExecContext(
		ctx,
		`UPDATE networks SET is_default = 1, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND deleted_at IS NULL AND is_present = 1
			AND NOT EXISTS (SELECT 1 FROM managed_network_retirements WHERE network_id = networks.id)`,
		networkID,
	)
	if err != nil {
		return err
	}

	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errs.NotFound(errs.CodeNetworkNotFound, "default network target unavailable: "+networkID)
	}
	return tx.Commit()
}

func (r *sqliteRepo) GetDefault(ctx context.Context) (*model.NetworkItem, error) {
	var n model.NetworkItem
	err := r.db.GetContext(ctx, &n,
		`SELECT * FROM networks WHERE is_default = 1 AND deleted_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM managed_network_retirements WHERE network_id = networks.id) LIMIT 1`)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return &n, err
}

func (r *sqliteRepo) Count(ctx context.Context) (int, error) {
	var count int
	err := sqlx.GetContext(ctx, r.db, &count, `SELECT COUNT(*) FROM networks WHERE deleted_at IS NULL`)
	return count, err
}
