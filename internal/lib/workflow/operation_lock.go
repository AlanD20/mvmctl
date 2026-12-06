package workflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/crypto"
)

// AcquireOperationLock serializes resource effects and state changes for one resolved workflow ID.
// The lock file lives beside the state directory and stays linked across destroy and reapply.
// The caller must release the lock after all state writes and teardown finish.
func AcquireOperationLock(ctx context.Context, wfID string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(infra.GetWorkflowsStateDir(), ".operation-lock-"+crypto.SHA256([]byte(wfID)))
	file, err := os.OpenFile(lockPath, os.O_RDONLY|os.O_CREATE|unix.O_NOFOLLOW, 0644)
	if err != nil {
		return nil, fmt.Errorf("open workflow %q operation lock: %w", wfID, err)
	}

	retry := time.NewTicker(25 * time.Millisecond)
	defer retry.Stop()
	for {
		err = ctx.Err()
		if err != nil {
			break
		}
		err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() {
				_ = file.Close() // Closing the descriptor releases the flock.
			}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			break
		}
		select {
		case <-ctx.Done():
		case <-retry.C:
		}
	}
	return nil, fmt.Errorf("acquire workflow %q operation lock: %w", wfID, errors.Join(err, file.Close()))
}
