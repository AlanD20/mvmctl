package jailer

import (
	"context"
	"errors"
	"strings"

	"golang.org/x/sys/unix"
)

func guestControlStageVMID(name string) (string, bool) {
	vmID, suffix, ok := strings.Cut(name, ".")
	return vmID, ok && vmIDPattern.MatchString(vmID) && isInstanceTempName("."+suffix)
}

// CALLER MUST HOLD: the worker record lock for the VM encoded in the stage name.
func (store *guestControlWorkerStore) createStage(ctx context.Context) (string, int, error) {
	d := store.directories
	for range instanceTempAttempts {
		if err := ctx.Err(); err != nil {
			return "", -1, err
		}
		suffix, err := d.deps.randomName(ctx)
		if err != nil {
			return "", -1, instanceAtomicError("generate worker stage name", err)
		}
		name := store.vmID + suffix
		fd, err := d.deps.openAt(ctx, d.stateFD, name, instanceTempFlags, instanceStateFileMode)
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return "", -1, instanceAtomicError("create worker stage", err)
		}
		return name, fd, nil
	}
	return "", -1, instanceAtomicError("exclusive worker stage names exhausted", nil)
}

// CALLER MUST HOLD: the worker record lock for the selected VM. Legacy names are unspecific and can
// only be inspected under exclusive host admission. A canonical rename alone publishes authority.
func (store *guestControlWorkerStore) recoverStages(ctx context.Context) (returnErr error) {
	d := store.directories
	names, err := d.deps.readDirNames(ctx, d.stateFD)
	if err != nil {
		return instanceAtomicError("enumerate unpublished worker stages", err)
	}
	var attempted bool
	cleanup := context.WithoutCancel(ctx)
	defer func() {
		if attempted {
			returnErr = appendInstanceOperationError(
				returnErr,
				"sync worker stage directory",
				d.deps.fsync(cleanup, d.stateFD),
			)
		}
	}()
	for _, name := range names {
		if vmID, scoped := guestControlStageVMID(name); !scoped || vmID != store.vmID {
			continue
		}
		pinned, err := inspectGuestControlStage(ctx, d, name)
		if err != nil {
			return err
		}
		var current unix.Stat_t
		if err := unix.Fstatat(d.stateFD, name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
			!guestControlWorkerRecordStatEqual(pinned, current) {
			return instanceAtomicError("unpublished worker stage changed before cleanup", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		attempted = true
		if err := d.deps.unlinkAt(cleanup, d.stateFD, name, 0); err != nil {
			return instanceAtomicError("remove unpublished worker stage", err)
		}
	}
	return nil
}

func inspectGuestControlStage(
	ctx context.Context, d *instanceUIDDirectories, name string,
) (_ unix.Stat_t, returnErr error) {
	if err := ctx.Err(); err != nil {
		return unix.Stat_t{}, err
	}
	fd, err := unix.Openat2(d.stateFD, name, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return unix.Stat_t{}, instanceAtomicError("open unpublished worker stage", err)
	}
	defer func() {
		returnErr = appendInstanceOperationError(returnErr, "close unpublished worker stage",
			d.deps.close(context.WithoutCancel(ctx), fd))
	}()
	var stat unix.Stat_t
	if err := d.deps.fstat(ctx, fd, &stat); err != nil {
		return unix.Stat_t{}, instanceAtomicError("inspect unpublished worker stage", err)
	}
	// An interrupted create can retain permissions restricted by the process umask.
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&07777&^instanceStateFileMode != 0 ||
		stat.Uid != d.policy.expectedUID || stat.Gid != d.policy.expectedGID || stat.Nlink != 1 ||
		stat.Ino == 0 || stat.Size < 0 || stat.Size > maxInstanceRecordBytes {
		return unix.Stat_t{}, instanceValidationError("unpublished worker stage is unsafe")
	}
	return stat, nil
}
