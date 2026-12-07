package jailer

import (
	"context"

	"mvmctl/internal/lib/model"
)

// removeLifecycleJailTree first consumes the existing pidfd termination/reap authority, then
// removes only the fixed stopped tree. Complete still owns cgroup/runtime cleanup and cleaned.
func (lease *cleanupLease) removeLifecycleJailTree(ctx context.Context) error {
	if ctx == nil || lease == nil || lease.state == nil {
		return instanceStateError("", "lifecycle cleanup authority and context are required")
	}
	if err := lease.admitFreshRecovery(ctx); err != nil {
		return err
	}
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.released || state.vmLock == nil || !state.vmLock.isActive() || state.directories == nil ||
		state.record.lifecycle != instanceLifecycleCleaning || state.freshRecoveryAdmission != nil || state.freshRecoveryAdmitting {
		return instanceStateError(state.record.vmID, "lifecycle cleanup authority is not ready")
	}
	if err := verifyRecoveredNetworklessProcessNamespace(ctx, state); err != nil {
		return err
	}
	if err := reapLifecycleProcesses(ctx, state); err != nil {
		return err
	}
	// A failed absence admission must never authorize deleting a pre-existing tree.
	// A retained handoff proves this operation passed the final fresh-tree check.
	removeTree := state.jailDestination != nil || state.recoveredProcesses != nil || state.record.active != nil
	if state.preparedJailDestination != nil {
		prepared := state.preparedJailDestination.state
		prepared.mu.Lock()
		removeTree = prepared.status == preparedJailDestinationHandoff ||
			prepared.status == preparedJailDestinationTransferred
		prepared.mu.Unlock()
	}
	// New launches verify their durable reservation even if the child never reached the handoff.
	if state.record.launch.jailTree != nil || removeTree {
		if err := removeStoppedJailTree(ctx, state.record); err != nil {
			return err
		}
	} else if state.priorBootAbsence != nil {
		// Boot mismatch proves no old process can be signaled. It grants no tree deletion authority.
		if err := requireStoppedJailTreeAbsent(ctx, state.record); err != nil {
			return err
		}
	}
	if state.topology != nil {
		if err := state.topology.Cleanup(ctx); err != nil {
			return err
		}
		state.topology = nil
		state.networkNamespace = nil
	}
	return nil
}

// reapLifecycleProcesses bounds only termination and reaping, before any jail tree, topology, or runtime teardown.
// CALLER MUST HOLD: state.mu and the VM cleanup lock.
func reapLifecycleProcesses(ctx context.Context, state *cleanupLeaseState) error {
	cleanupCtx, cancel := boundedProcessReapContext(ctx)
	defer cancel()
	if state.processes != nil {
		if err := state.processes.terminateAndReap(cleanupCtx); err != nil {
			return err
		}
	}
	if state.recoveredProcesses != nil {
		return state.recoveredProcesses.terminateAndReap(cleanupCtx)
	}
	return nil
}

func verifyRecoveredNetworklessProcessNamespace(ctx context.Context, state *cleanupLeaseState) error {
	if state.record.launch == nil || state.record.launch.networkPlacement != model.VMNetworkPlacementNetworkless ||
		state.record.active == nil || state.recoveredProcesses == nil {
		return nil
	}
	processes := state.recoveredProcesses.state
	processes.mu.Lock()
	defer processes.mu.Unlock()
	if processes.released || processes.verifying {
		return processVerificationError(state.record.vmID, "recovered process authority is unavailable", nil)
	}
	for index := range processes.retained {
		process := &processes.retained[index]
		if process.role != "Firecracker" || process.reaped {
			continue
		}
		// Graceful stop may have exited the task after recovery admission.
		// Only its retained pidfd and successful reap can retire the live namespace check.
		if err := refreshLifecycleProcess(ctx, processes, process); err != nil {
			return err
		}
		if process.reaped {
			continue
		}
		if state.networkless == nil {
			return instanceStateError(state.record.vmID, "live Firecracker has no networkless namespace authority")
		}
		handoff, err := state.networkless.JailerNamespace(ctx)
		if err != nil {
			return err
		}
		binding, err := handoff.Binding(ctx)
		if err != nil {
			return err
		}
		if binding.OwnerUID != state.record.ownerUID || binding.VMID != state.record.vmID {
			return instanceStateError(state.record.vmID, "recovered networkless namespace binding differs")
		}
		observed, observeErr := observeProcessIdentity(
			ctx, realProcessIdentityVerifierDeps(), state.record.vmID, "recovered Firecracker", process.locator,
		)
		if observeErr != nil {
			// Exit can also race the descriptor-bound /proc observation.
			if err := refreshLifecycleProcess(ctx, processes, process); err != nil {
				return appendProcessVerificationError(
					observeErr, "refresh recovered Firecracker after namespace observation", err, state.record.vmID,
				)
			}
			if process.reaped {
				continue
			}
			return observeErr
		}
		if observed.networkNamespace != (instanceObjectIdentity{
			device: binding.NamespaceDevice, inode: binding.NamespaceInode,
		}) {
			return processVerificationError(
				state.record.vmID,
				"recovered Firecracker namespace differs from networkless pin",
				nil,
			)
		}
		return handoff.VerifyJailerNamespace(ctx, observed.networkNamespace.device, observed.networkNamespace.inode)
	}
	return nil
}
