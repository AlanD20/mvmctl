package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"
)

// WithDurableConnection makes the catalog commit durable before a caller
// retires files or delegates a destructive operation to the root broker.
func WithDurableConnection(ctx context.Context, database *sqlx.DB, write func(*sqlx.Conn) error) (returnErr error) {
	conn, err := database.Connx(ctx)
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
