package network

import (
	"context"

	"mvmctl/internal/lib/authorityfs"
)

// StoppedSnapshotSource binds an admitted VM device archive to its exact cleaned topology.
type StoppedSnapshotSource struct {
	NetworkID        string
	BootID           string
	LaunchGeneration uint64
	GuestIPv4        string
	GuestMAC         string
}

// StoppedSnapshotNetwork retains logical network admission through snapshot publication.
type StoppedSnapshotNetwork struct{ lease *managedNetworkLease }

// RetainStoppedSnapshotNetwork serializes snapshot publication with network removal.
// CALLER MUST HOLD: the source VM authority until the returned network lease is released.
func RetainStoppedSnapshotNetwork(
	ctx context.Context, hold *authorityfs.TopologyHold, source StoppedSnapshotSource,
) (result *StoppedSnapshotNetwork, returnErr error) {
	owner, vm, err := hold.Binding()
	if err != nil {
		return nil, err
	}
	key, err := newTopologyKey(owner, vm.String(), source.NetworkID)
	if err != nil {
		return nil, err
	}
	journal, err := openOwnedTopologyJournal(ctx, owner, key.vmID)
	if err != nil {
		return nil, err
	}
	var lease *managedNetworkLease
	defer func() {
		returnErr = appendNetworkAuthorityError(
			returnErr, "release stopped snapshot topology", journal.store.Release(context.WithoutCancel(ctx)),
		)
		if returnErr != nil && lease != nil {
			returnErr = appendNetworkAuthorityError(
				returnErr, "release rejected stopped snapshot network", lease.Release(context.WithoutCancel(ctx)),
			)
			result = nil
		}
	}()
	record, found, err := journal.read(ctx)
	if err != nil || !found {
		return nil, networkAuthorityCorruptError("stopped snapshot requires its cleaned topology", err)
	}
	if err := verifyStoppedSnapshotTopology(record, source); err != nil {
		return nil, err
	}
	boot, err := readCurrentBootID(ctx)
	if err != nil {
		return nil, err
	}
	lease, err = lockLogicalManagedNetwork(ctx, key.Network(), record, boot)
	if err != nil {
		return nil, err
	}
	retirement, err := readManagedNetworkRetirement(ctx, lease.store, lease.record)
	if err != nil {
		return nil, err
	}
	if retirement != nil {
		return nil, pendingManagedNetworkRetirement(key.networkID)
	}
	return &StoppedSnapshotNetwork{lease: lease}, nil
}

func verifyStoppedSnapshotTopology(record topologyJournalRecord, source StoppedSnapshotSource) error {
	if record.Lifecycle != topologyCleaned || record.NetworkID != source.NetworkID ||
		record.BootID != source.BootID || record.LaunchGeneration != source.LaunchGeneration ||
		record.GuestIPv4 != source.GuestIPv4 || record.GuestMAC != source.GuestMAC {
		return networkAuthorityCorruptError("stopped snapshot differs from its cleaned topology generation", nil)
	}
	return nil
}

// Release drops network admission before the caller drops VM authority.
func (network *StoppedSnapshotNetwork) Release(ctx context.Context) error {
	return network.lease.Release(ctx)
}
