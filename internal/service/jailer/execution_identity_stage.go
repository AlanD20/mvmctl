package jailer

import (
	"context"

	"golang.org/x/sys/unix"
)

// CALLER MUST HOLD: the global allocator lock for this private directory. Only the canonical
// rename publishes authority, so an exact abandoned stage can be empty or partially written.
func (store *executionIdentityStore) recoverStages(ctx context.Context) error {
	names, err := store.deps.readDirNames(ctx, store.directory)
	if err != nil {
		return instanceAtomicError("enumerate execution identity stages", err)
	}
	for _, name := range names {
		if !isInstanceTempName(name) {
			continue
		}
		if err := store.removeStage(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

func (store *executionIdentityStore) removeStage(ctx context.Context, name string) (returnErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	fd, err := unix.Openat2(store.directory, name, &unix.OpenHow{
		Flags:   instanceInspectFlags,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return instanceAtomicError("open unpublished execution identity stage", err)
	}
	defer func() {
		returnErr = appendInstanceOperationError(
			returnErr, "close execution identity stage", store.deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	var pinned, current unix.Stat_t
	if err := store.deps.fstat(ctx, fd, &pinned); err != nil {
		return instanceAtomicError("inspect unpublished execution identity stage", err)
	}
	// A crash can leave the restricted permissions imposed by the writer's umask.
	if pinned.Mode&unix.S_IFMT != unix.S_IFREG || pinned.Mode&07777&^instanceStateFileMode != 0 ||
		pinned.Uid != store.policy.expectedUID || pinned.Gid != store.policy.expectedGID || pinned.Nlink != 1 ||
		pinned.Ino == 0 || pinned.Size < 0 || pinned.Size > executionIdentityRecordLimit {
		return instanceAtomicError("unpublished execution identity stage metadata is unsafe", nil)
	}
	if err := unix.Fstatat(store.directory, name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
		pinned.Dev != current.Dev || pinned.Ino != current.Ino || pinned.Mode != current.Mode ||
		pinned.Uid != current.Uid || pinned.Gid != current.Gid || pinned.Nlink != current.Nlink ||
		pinned.Size != current.Size || pinned.Mtim != current.Mtim || pinned.Ctim != current.Ctim {
		return instanceAtomicError("unpublished execution identity stage changed", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := store.deps.unlinkAt(ctx, store.directory, name, 0); err != nil {
		return instanceAtomicError("remove unpublished execution identity stage", err)
	}
	return nil
}
