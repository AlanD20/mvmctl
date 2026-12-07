package jailer

import (
	"context"

	"golang.org/x/sys/unix"
)

// VMCgroupObserveServer reads only the fixed cgroup leaf of an authenticated owner's active VM.
type VMCgroupObserveServer struct {
	authority *instanceAuthority
	recovery  processRecoveryDeps
	identity  processIdentityVerifierDeps
	deps      managedVMCgroupDeps
}

func NewVMCgroupObserveServer() *VMCgroupObserveServer {
	return &VMCgroupObserveServer{
		authority: newInstanceAuthority(), recovery: realProcessRecoveryDeps(),
		identity: realProcessIdentityVerifierDeps(), deps: realManagedVMCgroupDeps(),
	}
}

func (server *VMCgroupObserveServer) Observe(
	ctx context.Context,
	caller RuntimeStatusCaller,
	request VMCgroupObserveRequest,
) (result VMCgroupObserveResult, returnErr error) {
	if err := request.Validate(); err != nil {
		return result, err
	}
	if ctx == nil || server == nil || server.authority == nil {
		return result, instanceAtomicError("VM cgroup observer is not active", nil)
	}
	locked, err := server.authority.lockObservedInstance(
		ctx, instanceCaller{uid: caller.UID, gid: caller.GID}, request.VMID,
	)
	if err != nil {
		return result, err
	}
	// Keep the admitted launch generation locked until the exact process and sample have been verified.
	defer func() {
		returnErr = appendInstanceOperationError(returnErr, "release VM cgroup observation authority",
			locked.Release(context.WithoutCancel(ctx)))
		if returnErr != nil {
			result = VMCgroupObserveResult{}
		}
	}()
	record := locked.record
	if record.lifecycle != instanceLifecycleActive || record.launch == nil || record.active == nil {
		return result, runtimeStatusUnavailableError(record.vmID, "VM has no active cgroup observation authority", nil)
	}
	if err := server.verifyBoot(ctx, record); err != nil {
		return result, err
	}
	locator := record.launch.process
	fd, err := server.recovery.pidfdOpen(ctx, locator.pid)
	if err != nil {
		return result, runtimeStatusUnavailableError(record.vmID, "open VM cgroup observation pidfd", err)
	}
	defer func() {
		returnErr = appendProcessVerificationError(returnErr, "close VM cgroup observation pidfd",
			server.recovery.close(context.WithoutCancel(ctx), fd), record.vmID)
	}()
	flags, err := server.recovery.descriptorFlags(ctx, fd)
	if err != nil || flags&unix.FD_CLOEXEC == 0 {
		return result, runtimeStatusUnavailableError(record.vmID, "verify VM cgroup observation pidfd flags", err)
	}
	process := runtimeStatusProcess{locator: locator, pidfd: fd}
	before, err := server.observeProcess(ctx, record, process)
	if err != nil {
		return result, err
	}
	observed, err := observeManagedVMCgroup(ctx, server.deps, record.vmID, locator.pid, request.Requested)
	if err != nil {
		return result, err
	}
	after, err := server.observeProcess(ctx, record, process)
	if err != nil {
		return result, err
	}
	if !observedProcessIdentitiesEqual(before, after) {
		return result, runtimeStatusUnavailableError(
			record.vmID, "VM process identity changed during cgroup observation", nil,
		)
	}
	if err := server.verifyBoot(ctx, record); err != nil {
		return result, err
	}
	result.State = observed
	return result, result.Validate(request)
}

func (server *VMCgroupObserveServer) observeProcess(
	ctx context.Context, record instanceRecord, process runtimeStatusProcess,
) (observedProcessIdentity, error) {
	status, err := checkRuntimeStatusPIDFD(ctx, server.recovery, process)
	if err != nil || status != runtimeStatusRunning {
		return observedProcessIdentity{}, runtimeStatusUnavailableError(
			record.vmID, "verify VM cgroup observation process locator", err,
		)
	}
	observed, matches, err := observeRuntimeStatusProcess(ctx, server.identity, record, process)
	if err != nil || !matches {
		return observedProcessIdentity{}, runtimeStatusUnavailableError(
			record.vmID, "verify VM cgroup observation process identity", err,
		)
	}
	status, err = checkRuntimeStatusPIDFD(ctx, server.recovery, process)
	if err != nil || status != runtimeStatusRunning {
		return observedProcessIdentity{}, runtimeStatusUnavailableError(
			record.vmID, "recheck VM cgroup observation process locator", err,
		)
	}
	return observed, nil
}

func (server *VMCgroupObserveServer) verifyBoot(ctx context.Context, record instanceRecord) error {
	bootID, err := server.identity.readBootID(ctx)
	if err != nil || bootID != record.launch.hostBootID {
		return runtimeStatusUnavailableError(record.vmID, "verify VM cgroup observation host boot", err)
	}
	return nil
}
