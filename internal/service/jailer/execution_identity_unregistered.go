package jailer

import (
	"context"
	"errors"
	"os"

	"mvmctl/internal/lib/authorityfs"
)

// retireUnregisteredVMExecution handles a confirmed allocation left before the first
// instance publication. The retained global index excludes a first launch across all
// operators, and the per-VM and allocator locks retain the exact account reservation.
func (locked *lockedInstance) retireUnregisteredVMExecution(
	ctx context.Context, caller instanceCaller, vmID string, cgroups managedVMCgroupReadDeps,
) (returnErr error) {
	if locked == nil || locked.indexLock == nil || !locked.indexLock.isActive() ||
		locked.vmLock == nil || locked.vmLock.state == nil || locked.record.vmID != "" ||
		os.Geteuid() != 0 || os.Getegid() != 0 {
		return instanceStateError(vmID, "unregistered execution retirement requires retained VM absence")
	}
	state := locked.vmLock.state
	state.mu.Lock()
	defer state.mu.Unlock()
	key, err := authorityfs.NewVMKey(vmID)
	if err != nil || state.released || !state.active || state.value == nil ||
		state.ownerUID != caller.uid || state.key != key {
		return instanceStateError(vmID, "unregistered execution retirement does not match held VM authority")
	}
	store, err := openExecutionIdentityStoreWithPolicy(ctx, state.policy, false)
	if err != nil {
		return err
	}
	if store == nil {
		return missingInstanceError(vmID)
	}
	defer func() { returnErr = errors.Join(returnErr, store.close(context.WithoutCancel(ctx))) }()
	record, found, err := store.read(ctx, vmID)
	if err != nil {
		return err
	}
	if !found {
		return missingInstanceError(vmID)
	}
	if record.OwnerUID != caller.uid {
		return unauthorizedInstanceError(vmID)
	}
	if record.Phase == executionIdentityRetired {
		return nil
	}
	if record.Phase != executionIdentityReady && record.Phase != executionIdentityRetiring {
		return instanceStateError(vmID, "unregistered execution allocation outcome is ambiguous")
	}
	if record.Phase == executionIdentityReady {
		if err := state.accounts.require(ctx, record, caller); err != nil {
			return err
		}
	}
	if err := store.requireDistinct(ctx, record); err != nil {
		return err
	}
	if err := requireExecutionRetirementTreesAbsent(ctx, state.policy, caller.uid, vmID); err != nil {
		return err
	}
	if err := requireFreshRecoveryManagedVMCgroupAbsent(ctx, cgroups, vmID); err != nil {
		return err
	}
	backings, err := inventoryProtectedVMBackingsMode(ctx, state.policy, caller.uid, vmID, *record.UID, true)
	if err != nil {
		return err
	}
	if len(backings) != 0 {
		return instanceStateError(vmID, "unregistered execution identity still has protected backing authority")
	}
	identity := vmExecutionIdentity{uid: *record.UID, gid: *record.GID}
	return retireExecutionIdentityRecord(ctx, store, state.accounts, record, identity)
}
