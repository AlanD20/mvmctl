package api

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/crypto"
	"mvmctl/pkg/errs"
)

// lockTrafficPolicyProjection orders operator and workflow mutations of the same policy across processes.
// Keep the lock through the root exchange and its local projection. Root independently admits every mutation.
func (op *Operation) lockTrafficPolicyProjection(ctx context.Context, policyID string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir := op.CacheDir
	if op.Connection != nil {
		dir = filepath.Dir(op.Connection.Path())
	}
	if dir == "" {
		return nil, errs.New(errs.CodeDatabaseError, "traffic policy projection has no database directory")
	}
	path := filepath.Join(dir, ".traffic-policy-"+crypto.SHA256([]byte(policyID)))
	file, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, trafficPolicyProjectionLockError(policyID, err)
	}
	defer func() {
		if err != nil {
			_ = file.Close()
		}
	}()

	var stat unix.Stat_t
	fd := int(file.Fd())
	if err = unix.Fstat(fd, &stat); err != nil {
		return nil, trafficPolicyProjectionLockError(policyID, err)
	}
	if stat.Uid != uint32(os.Geteuid()) || stat.Mode != unix.S_IFREG|0600 || stat.Nlink != 1 {
		err = errors.New("unexpected traffic policy projection lock metadata")
		return nil, trafficPolicyProjectionLockError(policyID, err)
	}

	retry := time.NewTicker(25 * time.Millisecond)
	defer retry.Stop()
	for {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			// Keep the name linked so retries use the same lock inode.
			return func() { _ = file.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return nil, trafficPolicyProjectionLockError(policyID, err)
		}
		select {
		case <-ctx.Done():
		case <-retry.C:
		}
	}
}

func trafficPolicyProjectionLockError(policyID string, err error) error {
	return errs.WrapMsg(
		errs.CodeDatabaseError, "acquire traffic policy projection lock", err, errs.WithEntity(policyID),
	)
}
