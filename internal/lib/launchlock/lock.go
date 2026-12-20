// Package launchlock coordinates configured drive mutations across CLI processes.
package launchlock

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"os"

	"github.com/jmoiron/sqlx"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// Acquire claims a VM and its drives without holding SQLite during boot.
// Open-file-description locks are independent even within one process and
// disappear on close or process exit. A hash collision only denies admission.
func Acquire(ctx context.Context, tx *sqlx.Tx, vmID string, drives []*model.VolumeItem) (*os.File, error) {
	claims := []reservation{{"vm:", vmID, unix.F_WRLCK}}
	for _, drive := range drives {
		mode := int16(unix.F_WRLCK)
		if drive.IsReadOnly && drive.IsShareable {
			mode = unix.F_RDLCK
		}
		claims = append(claims, reservation{"volume:", drive.ID, mode})
	}
	return acquire(ctx, tx, claims)
}

// Mutation excludes launches while allowing live effects and their nested
// SQLite projections to share a claim. Root serializes live effects.
func Mutation(ctx context.Context, tx *sqlx.Tx, vmID string, ids []string) (*os.File, error) {
	claims := []reservation{{"vm:", vmID, unix.F_RDLCK}}
	for _, id := range ids {
		claims = append(claims, reservation{"volume:", id, unix.F_RDLCK})
	}
	return acquire(ctx, tx, claims)
}

type reservation struct {
	kind, id string
	mode     int16
}

func acquire(ctx context.Context, tx *sqlx.Tx, claims []reservation) (*os.File, error) {
	var path string
	err := sqlx.GetContext(ctx, tx, &path, "SELECT file FROM pragma_database_list WHERE name = 'main'")
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeDatabaseError, "locate launch lock", err)
	}
	if path == "" {
		return nil, errs.New(errs.CodeDatabaseError, "launch requires a file-backed database")
	}
	file, err := os.OpenFile(path+".launch-lock", os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeDatabaseError, "open launch lock", err)
	}
	var stat unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &stat); err != nil {
		file.Close()
		return nil, errs.WrapMsg(errs.CodeDatabaseError, "inspect launch lock", err)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		file.Close()
		return nil, errs.New(errs.CodeDatabaseError, "invalid launch lock identity")
	}
	for _, claim := range claims {
		digest := sha256.Sum256([]byte(claim.kind + claim.id))
		offset := int64(binary.BigEndian.Uint64(digest[:8]) & math.MaxInt64)
		lock := unix.Flock_t{Type: claim.mode, Start: offset, Len: 1}
		if err := unix.FcntlFlock(file.Fd(), unix.F_OFD_SETLK, &lock); err != nil {
			file.Close()
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EACCES) {
				return nil, errs.New(errs.CodeVolumeError, "VM launch is in progress. Retry after launch",
					errs.WithClass(errs.ClassRetryable), errs.WithEntity(claim.id))
			}
			return nil, errs.WrapMsg(errs.CodeDatabaseError, "claim configured launch", err)
		}
	}
	return file, nil
}

// CheckMutation rejects a competing launch. The caller retains SQLite's
// writer so no launch can enter admission between the probe and commit.
func CheckMutation(ctx context.Context, tx *sqlx.Tx, vmID string, ids []string) error {
	file, err := Mutation(ctx, tx, vmID, ids)
	if err != nil {
		return err
	}
	return file.Close()
}

// CheckExclusive prevents growth or removal even during a shared read-only launch.
func CheckExclusive(ctx context.Context, tx *sqlx.Tx, id string) error {
	file, err := acquire(ctx, tx, []reservation{{"volume:", id, unix.F_WRLCK}})
	if err != nil {
		return err
	}
	return file.Close()
}
