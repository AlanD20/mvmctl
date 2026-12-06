package jailer

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/kernelprojection"
)

type kernelProjectionPeer struct {
	fd  int
	pid int32
}

type kernelProjectionAdmission struct {
	peer  kernelProjectionPeer
	cache *managedCacheLease
}

func (peer kernelProjectionPeer) bind(cache *managedCacheLease) *kernelProjectionAdmission {
	return &kernelProjectionAdmission{peer: peer, cache: cache}
}

// Require a live transport for this projection owner while holding the root
// logical lock. Once admitted, root serializes ahead of the next root effect
// even if this caller dies or gives up waiting for its reply.
func (admission *kernelProjectionAdmission) requireCurrent(ctx context.Context, id string) error {
	if admission == nil {
		return nil // Internal root producers have no caller projection.
	}
	if err := kernelprojection.RequireOwner(ctx, admission.cache.cacheFD, id,
		admission.cache.ownerUID, admission.peer.pid); err != nil {
		return managedVMResourceAtomicError("admit caller kernel projection", err)
	}
	// The request protocol normally shuts down only its write side. Ignore the
	// resulting RDHUP. Closing, or interrupting both directions, yields HUP.
	poll := []unix.PollFd{{Fd: int32(admission.peer.fd)}}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ready, err := unix.Poll(poll, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || ready != 0 {
			return managedVMResourceAtomicError("kernel projection caller cannot receive a response", err)
		}
		return nil
	}
}
