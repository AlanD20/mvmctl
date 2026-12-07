package network

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"

	"mvmctl/pkg/errs"
)

func (r *sqliteRepo) RequireManagedNetworkAvailable(ctx context.Context, networkID string) error {
	var fenced bool
	err := r.db.GetContext(ctx, &fenced,
		`SELECT EXISTS (SELECT 1 FROM managed_network_retirements WHERE network_id = ?)`, networkID)
	if err != nil {
		return errs.WrapMsg(errs.CodeDatabaseError, "read managed network retirement fence", err)
	}
	if fenced {
		return managedNetworkUnavailable(networkID)
	}
	return nil
}

func managedNetworkUnavailable(networkID string) error {
	return errs.New(errs.CodeNetworkCreateFailed, "network retirement is pending or complete; retry removal if needed",
		errs.WithClass(errs.ClassConflict), errs.WithEntity(networkID))
}

// ReserveManagedNetworkRemoval commits before root is called. Each attempt owns only its own reservation.
func (r *sqliteRepo) ReserveManagedNetworkRemoval(ctx context.Context, networkID, attemptID string) error {
	return r.writeManagedNetworkRetirement(ctx, func(conn *sqlx.Conn) error {
		_, err := conn.ExecContext(ctx,
			`INSERT INTO managed_network_retirements (network_id, attempt_id) VALUES (?, ?)`, networkID, attemptID)
		return err
	})
}

// ReleaseManagedNetworkRemoval consumes one proved no-effect attempt without releasing older uncertain attempts.
func (r *sqliteRepo) ReleaseManagedNetworkRemoval(ctx context.Context, networkID, attemptID string) error {
	return r.writeManagedNetworkRetirement(ctx, func(conn *sqlx.Conn) error {
		_, err := conn.ExecContext(ctx,
			`DELETE FROM managed_network_retirements WHERE network_id = ? AND attempt_id = ? AND attempt_id <> ''`,
			networkID, attemptID)
		return err
	})
}

// CompleteManagedNetworkRemoval retires the identity and finalizes the row in one SQLite transaction.
func (r *sqliteRepo) CompleteManagedNetworkRemoval(ctx context.Context, networkID string, retainReferences bool) error {
	return r.writeManagedNetworkRetirement(ctx, func(conn *sqlx.Conn) error {
		tx, err := conn.BeginTxx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO managed_network_retirements (network_id, attempt_id) VALUES (?, '')
			ON CONFLICT (network_id, attempt_id) DO NOTHING`, networkID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM managed_network_retirements WHERE network_id = ? AND attempt_id <> ''`, networkID); err != nil {
			return err
		}
		if retainReferences {
			now := time.Now().UTC().Format(time.RFC3339)
			_, err = tx.ExecContext(ctx,
				`UPDATE networks SET deleted_at = COALESCE(deleted_at, ?), is_present = 0, bridge_active = 0,
				is_default = 0, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, now, networkID)
		} else {
			_, err = tx.ExecContext(ctx, `DELETE FROM networks WHERE id = ?`, networkID)
		}
		if err != nil {
			return err
		}
		return tx.Commit()
	})
}

func (r *sqliteRepo) writeManagedNetworkRetirement(
	ctx context.Context, write func(*sqlx.Conn) error,
) (returnErr error) {
	conn, err := r.db.Connx(ctx)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, conn.Close()) }()

	var synchronous int
	if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
		return err
	}
	// SQLite's default WAL writer can lose a recent commit on power failure.
	if synchronous < 2 {
		if _, err := conn.ExecContext(ctx, "PRAGMA synchronous = FULL"); err != nil {
			return err
		}
		defer func() {
			_, err := conn.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf("PRAGMA synchronous = %d", synchronous))
			returnErr = errors.Join(returnErr, err)
		}()
	}
	return write(conn)
}
