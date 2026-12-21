package jailer

import "context"

// recordStartupRelay runs before the relay receives its release byte. Its exact
// stopped-state authority survives even if Firecracker never reaches activation.
// CALLER MUST HOLD state.mu, processes.mu and the VM launch lock.
func (state *launchLeaseState) recordStartupRelay(ctx context.Context, processes *blockedLaunchProcessesState) error {
	record := state.record
	if processes.status == blockedLaunchProcessesRelayReleasedToJailer && record.launch.startupRelay != nil {
		return nil
	}
	if processes.status != blockedLaunchProcessesOpen || processes.relay == nil ||
		processes.relay.gate.isReleased() || processes.receiverExecutable == nil ||
		processes.relay.locator != record.launch.relay.locator {
		return processVerificationError(record.vmID, "startup relay is outside the blocked launch phase", nil)
	}
	deps := realProcessIdentityVerifierDeps()
	if err := requireLaunchRelayLocator(ctx, deps, record, processes.relay.pidfd); err != nil {
		return err
	}
	receiver, err := deps.pinnedReinspect(ctx, processes.receiverExecutable)
	if err != nil {
		return processVerificationError(record.vmID, "reinspect receiver for startup relay", err)
	}
	observed, err := verifyRelayObservation(ctx, deps, record, receiver)
	if err != nil {
		return err
	}
	receipt := relayActiveIdentity(record, observed, receiver)
	launch := *record.launch
	launch.startupRelay = &receipt
	record.launch = &launch
	if err := verifyLifecycleRelayIdentity(ctx, deps, record); err != nil {
		return err
	}
	if err := requireLaunchRelayLocator(ctx, deps, record, processes.relay.pidfd); err != nil {
		return err
	}
	err = state.directories.writeRecord(ctx, record)
	if err == nil || instanceRecordWasReplaced(err) {
		state.record = record
	}
	return err
}

func requireLaunchRelayLocator(
	ctx context.Context, deps processIdentityVerifierDeps, record instanceRecord, pidfd int,
) error {
	boot, err := deps.readBootID(ctx)
	if err != nil || boot != record.launch.hostBootID {
		return processVerificationError(record.vmID, "startup relay host boot differs", err)
	}
	if err := requireProcessAlive(ctx, deps.pidfdAlive, pidfd, record.vmID, "relay"); err != nil {
		return err
	}
	return requireExactPIDFDLocator(ctx, deps, pidfd, record.launch.relay.locator, record.vmID, "relay")
}
