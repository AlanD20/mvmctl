package jailer

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"
)

// The caller holds the VM lock for both publication and recovery. Each preparation
// lives behind a trusted directory so the eventual owner cannot reach it before publication.
const (
	managedVMRuntimePreparationPrefix = ".prepare-"
	managedVMRuntimeStagedLeaf        = "directory"
)

func publishManagedVMRuntimeLeaf(
	ctx context.Context,
	deps managedVMRuntimeDeps,
	policy managedVMRuntimePolicy,
	caller instanceCaller,
	vmID string,
	retained []int,
) (_ *managedVMRuntimeLease, returnErr error) {
	if err := ctx.Err(); err != nil {
		return nil, instanceAtomicError("create managed VM runtime directory", err)
	}
	parent := retained[len(retained)-1]
	how := unix.OpenHow{Flags: unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC, Resolve: managedVMRuntimeResolveManaged}
	existing, err := deps.openAt2(ctx, parent, vmID, &how)
	if err == nil {
		return nil, closeRejectedManagedVMRuntimeFD(
			ctx, deps, existing, instanceStateError(vmID, "managed VM runtime directory already exists"),
		)
	}
	if !errors.Is(err, unix.ENOENT) {
		return nil, instanceAtomicError("check managed VM runtime destination", err)
	}

	preparationName := managedVMRuntimePreparationPrefix + vmID
	if err := deps.mkdirAt(ctx, parent, preparationName, managedVMRuntimeVMMode); err != nil {
		return nil, instanceAtomicError("reserve managed VM runtime preparation", err)
	}
	state := &managedVMRuntimeLeaseState{
		deps:           deps,
		caller:         caller,
		vmID:           vmID,
		uidDirectoryFD: parent,
		vmDirectoryFD:  -1,
		retained:       retained,
		preparation:    &policy,
	}
	lease := &managedVMRuntimeLease{state: state}
	if err := deps.fsync(ctx, parent); err != nil {
		return lease, instanceAtomicError("sync managed VM runtime preparation reservation", err)
	}
	preparation, err := openManagedVMRuntimePreparation(ctx, deps, policy, parent, preparationName)
	if err != nil {
		return lease, err
	}
	if preparation < 0 {
		return lease, instanceAtomicError("managed VM runtime preparation disappeared", nil)
	}
	defer func() {
		returnErr = appendInstanceOperationError(
			returnErr, "close managed VM runtime preparation", deps.close(context.WithoutCancel(ctx), preparation),
		)
	}()
	if err := deps.mkdirAt(ctx, preparation, managedVMRuntimeStagedLeaf, managedVMRuntimeVMMode); err != nil {
		return lease, instanceAtomicError("create staged managed VM runtime directory", err)
	}
	how.Flags = managedVMRuntimeDirectoryFlags
	fd, err := deps.openAt2(ctx, preparation, managedVMRuntimeStagedLeaf, &how)
	if err != nil {
		return lease, instanceAtomicError("open staged managed VM runtime directory", err)
	}
	state.retained = append(state.retained, fd)
	if err := deps.fchown(ctx, fd, int(caller.uid), int(caller.gid)); err != nil {
		return lease, instanceAtomicError("set managed VM runtime owner", err)
	}
	if err := ctx.Err(); err != nil {
		return lease, instanceAtomicError("prepare managed VM runtime directory", err)
	}
	if err := deps.fchmod(ctx, fd, managedVMRuntimeVMMode); err != nil {
		return lease, instanceAtomicError("set managed VM runtime mode", err)
	}
	identity, err := inspectManagedVMRuntimeDirectory(
		ctx, deps, fd, "staged VM runtime", caller.uid, caller.gid, managedVMRuntimeVMMode, true,
	)
	if err != nil {
		return lease, err
	}
	if err := deps.fsync(ctx, fd); err != nil {
		return lease, instanceAtomicError("sync staged managed VM runtime directory", err)
	}
	if err := deps.fsync(ctx, preparation); err != nil {
		return lease, instanceAtomicError("sync parent of staged managed VM runtime directory", err)
	}
	if err := ctx.Err(); err != nil {
		return lease, instanceAtomicError("publish managed VM runtime directory", err)
	}
	if err := deps.renameAt(ctx, preparation, managedVMRuntimeStagedLeaf, parent, vmID); err != nil {
		return lease, instanceAtomicError("publish managed VM runtime directory", err)
	}
	state.vmDirectoryFD = fd
	state.identity = identity
	state.leafCreated = true
	if err := deps.fsync(ctx, parent); err != nil {
		return lease, instanceAtomicError("sync published managed VM runtime directory", err)
	}
	if err := discardManagedVMRuntimePreparation(ctx, deps, policy, parent, vmID); err != nil {
		return lease, err
	}
	state.preparation = nil
	return lease, nil
}

func reopenManagedVMRuntimeLeaf(
	ctx context.Context,
	deps managedVMRuntimeDeps,
	policy managedVMRuntimePolicy,
	caller instanceCaller,
	vmID string,
	retained []int,
) (*managedVMRuntimeLease, error) {
	parent := retained[len(retained)-1]
	how := unix.OpenHow{Flags: managedVMRuntimeDirectoryFlags, Resolve: managedVMRuntimeResolveManaged}
	fd, err := deps.openAt2(ctx, parent, vmID, &how)
	if errors.Is(err, unix.ENOENT) {
		return nil, discardManagedVMRuntimePreparation(ctx, deps, policy, parent, vmID)
	}
	if err != nil {
		return nil, instanceAtomicError("open existing managed VM runtime directory", err)
	}
	identity, err := inspectManagedVMRuntimeDirectory(
		ctx, deps, fd, "reopened VM runtime", caller.uid, caller.gid, managedVMRuntimeVMMode, true,
	)
	if err != nil {
		return nil, closeRejectedManagedVMRuntimeFD(ctx, deps, fd, err)
	}
	if err := discardManagedVMRuntimePreparation(ctx, deps, policy, parent, vmID); err != nil {
		return nil, closeRejectedManagedVMRuntimeFD(ctx, deps, fd, err)
	}
	return &managedVMRuntimeLease{state: &managedVMRuntimeLeaseState{
		deps:           deps,
		caller:         caller,
		vmID:           vmID,
		uidDirectoryFD: parent,
		vmDirectoryFD:  fd,
		identity:       identity,
		retained:       append(retained, fd),
		leafCreated:    true,
	}}, nil
}

func openManagedVMRuntimePreparation(
	ctx context.Context, deps managedVMRuntimeDeps, policy managedVMRuntimePolicy, parent int, name string,
) (int, error) {
	how := unix.OpenHow{Flags: managedVMRuntimeDirectoryFlags, Resolve: managedVMRuntimeResolveManaged}
	fd, err := deps.openAt2(ctx, parent, name, &how)
	if errors.Is(err, unix.ENOENT) {
		return -1, nil
	}
	if err != nil {
		return -1, instanceAtomicError("open managed VM runtime preparation", err)
	}
	var stat unix.Stat_t
	if err := deps.fstat(ctx, fd, &stat); err != nil {
		return -1, closeRejectedManagedVMRuntimeFD(
			ctx,
			deps,
			fd,
			instanceAtomicError("inspect runtime preparation", err),
		)
	}
	// The umask may restrict the creation mode. No other access or special bits are permitted.
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Dev == 0 || stat.Ino == 0 ||
		stat.Uid != policy.trustedUID || stat.Gid != policy.trustedGID ||
		stat.Mode&0o7777&^managedVMRuntimeVMMode != 0 {
		return -1, closeRejectedManagedVMRuntimeFD(
			ctx, deps, fd, instanceAtomicError("managed VM runtime preparation has unsafe identity", nil),
		)
	}
	return fd, nil
}

func discardManagedVMRuntimePreparation(
	ctx context.Context, deps managedVMRuntimeDeps, policy managedVMRuntimePolicy, parent int, vmID string,
) error {
	name := managedVMRuntimePreparationPrefix + vmID
	fd, err := openManagedVMRuntimePreparation(ctx, deps, policy, parent, name)
	if err != nil {
		return err
	}
	if fd >= 0 {
		if err := removeManagedVMRuntimePreparation(ctx, deps, parent, name, fd); err != nil {
			return err
		}
	}
	// Absence can follow a successful rmdir whose parent sync was interrupted.
	if err := deps.fsync(ctx, parent); err != nil {
		return instanceAtomicError("sync discarded managed VM runtime preparation", err)
	}
	return nil
}

func removeManagedVMRuntimePreparation(
	ctx context.Context, deps managedVMRuntimeDeps, parent int, name string, fd int,
) (returnErr error) {
	defer func() {
		returnErr = appendInstanceOperationError(
			returnErr, "close discarded managed VM runtime preparation", deps.close(context.WithoutCancel(ctx), fd),
		)
	}()
	// An unpublished child has no valid contents. rmdir never follows an entry or deletes children.
	err := deps.unlinkAt(ctx, fd, managedVMRuntimeStagedLeaf, unix.AT_REMOVEDIR)
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return instanceAtomicError("discard staged managed VM runtime directory", err)
	}
	if err := deps.unlinkAt(ctx, parent, name, unix.AT_REMOVEDIR); err != nil {
		return instanceAtomicError("discard managed VM runtime preparation", err)
	}
	return nil
}
