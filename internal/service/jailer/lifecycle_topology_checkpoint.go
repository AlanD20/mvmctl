package jailer

import (
	"context"
	"errors"

	"mvmctl/internal/lib/instancerecord"
	"mvmctl/internal/service/network"
)

func captureLaunchTopologyCheckpoint(
	ctx context.Context, lock *vmAuthorityLease, record instanceRecord, existing *instanceRecord,
) (_ *instancerecord.TopologyCheckpoint, returnErr error) {
	hold, err := retainLifecyclePriorBootHold(ctx, lock)
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, hold.Release(context.WithoutCancel(ctx))) }()
	observed, err := network.ObserveVMTopology(ctx, hold, record.networkPlacement)
	if err != nil {
		return nil, err
	}
	if err := admitLaunchTopologyCheckpoint(record.vmID, existing, observed); err != nil {
		return nil, err
	}
	return &observed, nil
}

func admitLaunchTopologyCheckpoint(
	vmID string, existing *instanceRecord, observed instancerecord.TopologyCheckpoint,
) error {
	if existing == nil {
		if observed.Generation == 0 {
			return nil
		}
	} else if existing.topologyCheckpoint != nil {
		if observed == *existing.topologyCheckpoint {
			return nil
		}
	} else if observed.Generation == 0 ||
		(observed.Generation == existing.launchGeneration && observed.Digest != "") {
		// Previously written instance records bind only the exact current generation.
		return nil
	}
	return instanceStateError(vmID, "launch requires an exact cleaned topology checkpoint")
}

func finishLaunchTopologyCheckpoint(
	ctx context.Context, lock *vmAuthorityLease, record instanceRecord,
) (_ *instancerecord.TopologyCheckpoint, returnErr error) {
	if record.topologyCheckpoint == nil {
		return nil, nil
	}
	hold, err := retainLifecyclePriorBootHold(ctx, lock)
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, hold.Release(context.WithoutCancel(ctx))) }()
	observed, err := network.ObserveVMTopology(ctx, hold, record.networkPlacement)
	if err != nil {
		return nil, err
	}
	if observed.Generation == record.launchGeneration && observed.Digest != "" {
		return &observed, nil
	}
	if !record.hasUntouchedTopology(observed) {
		return nil, instanceStateError(record.vmID, "cleanup requires its cleaned topology or exact predecessor")
	}
	if err := network.VerifyUnusedVMTopology(ctx, hold); err != nil {
		return nil, err
	}
	return &observed, nil
}

func (record instanceRecord) hasUntouchedTopology(observed instancerecord.TopologyCheckpoint) bool {
	return record.active == nil && record.topologyCheckpoint != nil && observed == *record.topologyCheckpoint
}
