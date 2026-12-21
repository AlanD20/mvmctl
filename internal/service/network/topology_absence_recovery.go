package network

import (
	"bytes"
	"context"
	"errors"

	"mvmctl/internal/service/firewall"
)

func (lease *VMTopologyLease) recoverAbsentNamespace(
	ctx context.Context, record topologyJournalRecord, admittedRaw []byte,
) error {
	if err := admitAbsentNamespaceCheckpoint(lease.key, lease.network.record.managedBridge, record); err != nil {
		return err
	}
	evidence := lease.journal.evidence
	if err := requireVMTopologyAbsent(ctx, lease.hold, lease.network, lease.key); err != nil {
		return err
	}
	host := lease.network.record.managedBridge.namespace
	var err error
	lease.mutation, err = firewall.BeginEndpointAbsenceCheck(ctx, lease.network.mutation, firewall.PolicyBinding{
		OwnerUID: record.OwnerUID, NetworkID: record.NetworkID, BootID: record.BootID,
		HostNamespace: firewall.NamespaceIdentity{Device: host.device, Inode: host.inode},
	})
	if err != nil {
		return err
	}
	if record.Topology.Namespace != (NamespaceHandle{}) {
		// Reopen the exact historical directory and check the recorded leaf under the VM lock.
		// An unmounted placeholder cannot pass the independent absence check.
		namespaceKey, err := newNamespaceKey(record.OwnerUID, record.VMID)
		if err != nil {
			return err
		}
		topology, err := recoverTopologyValue(lease.key, record.Topology, topologyProgress{Namespace: true})
		if err != nil {
			return err
		}
		pin, err := lease.effects.namespace.(*namespaceEffect).recoverNamespace(ctx, namespaceKey,
			topology.handle, namespaceTargetFromJournal(record.NamespaceTarget), lease.hold)
		if err != nil {
			return err
		}
		mounted := pin.Handle() != (namespaceHandle{})
		discardErr := pin.discardRecovery(context.WithoutCancel(ctx))
		if mounted {
			return errors.Join(networkAuthorityCorruptError("topology namespace reappeared during recovery", nil),
				discardErr)
		}
		if discardErr != nil {
			return discardErr
		}
	}
	if err := lease.mutation.VerifyRetiredEndpoint(ctx, firewall.EndpointReservation{
		OwnerUID: record.OwnerUID, VMID: record.VMID, NetworkID: record.NetworkID,
		Prefix: lease.l3.network.prefix.value, Gateway: lease.l3.network.gateway.value,
		IPv4: lease.l3.guestAddress.value, MAC: [6]byte(lease.l3.mac),
	}); err != nil {
		return err
	}
	if err := requireVMTopologyAbsent(ctx, lease.hold, lease.network, lease.key); err != nil {
		return err
	}
	_, found, err := lease.journal.read(ctx)
	if err != nil || !found || !bytes.Equal(lease.journal.raw, admittedRaw) ||
		!sameNetworkAuthorityRecordStat(lease.journal.evidence, evidence) {
		return networkAuthorityCorruptError("topology journal changed before absent namespace recovery", err)
	}
	record.Lifecycle, record.Pending, record.Progress = topologyCleaned, "", topologyProgress{}
	// No preparation was admitted. Cleanup only releases the retained authority after publication.
	return lease.journal.persist(ctx, record)
}

func admitAbsentNamespaceCheckpoint(key topologyKey, bridge linkIdentity, record topologyJournalRecord) error {
	invalid := networkAuthorityCorruptError("topology checkpoint does not prove an absent namespace", nil)
	switch record.Lifecycle {
	case topologyPreparing:
		if record.Pending != "" && record.Pending != "create_namespace" {
			return invalid
		}
	case topologyCleaning:
		if record.Pending != "" && record.Pending != "begin_cleanup" {
			return invalid
		}
	default:
		return invalid
	}

	topology := record.Topology
	if topology.ManagedBridge != (LinkIdentity{}) && topology.ManagedBridge != exportLinkIdentity(bridge) {
		return networkAuthorityCorruptError("topology checkpoint managed bridge binding changed", nil)
	}
	local := topology.LocalBridge != (LinkIdentity{})
	tap := topology.TAP != (LinkIdentity{})
	veth := topology.VethPair != (VethPairIdentity{})
	if topology.Namespace == (NamespaceHandle{}) {
		if record.Progress != (topologyProgress{}) || record.NamespaceTarget != (topologyNamespaceTarget{}) ||
			local || tap || veth || record.Pending == "create_namespace" && topology.ManagedBridge == (LinkIdentity{}) {
			return invalid
		}
		return nil
	}

	// Teardown leaves identities and the attachment/L3 markers as historical evidence.
	// Namespace, links and administrative-up progress must all have cleared.
	progress := record.Progress
	historicalProgress := topologyProgress{Attached: progress.Attached, L3: progress.L3}
	target := namespaceTargetFromJournal(record.NamespaceTarget)
	if record.Lifecycle != topologyCleaning || progress != historicalProgress ||
		target.directoryDevice == 0 || target.directoryInode == 0 ||
		target.placeholderDevice == 0 || target.placeholderInode == 0 ||
		!validNamespaceTargetMountIdentity(target.directoryMount) ||
		!validNamespaceTargetMountIdentity(target.placeholderMount) ||
		tap && !local || veth && !tap || progress.Attached && !veth || progress.L3 && !progress.Attached {
		return invalid
	}
	history, err := recoverTopologyValue(key, topology, topologyProgress{
		Namespace: true, LocalBridge: local, TAP: tap, Veth: veth,
	})
	if err != nil {
		return err
	}
	if history.handle.identity == bridge.namespace || tap && history.tap.ifIndex == history.localBridge.ifIndex {
		return invalid
	}
	if veth {
		return validateTopologyIdentities(history, deriveTopologyNames(key))
	}
	return nil
}
