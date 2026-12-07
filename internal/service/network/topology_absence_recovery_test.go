package network

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAbsentNamespaceCheckpointAdmission(t *testing.T) {
	active, network, _ := floatingVMAdmissionRecord(t)
	key, err := newTopologyKey(active.OwnerUID, active.VMID, active.NetworkID)
	require.NoError(t, err)
	preparing := active
	preparing.Lifecycle = topologyPreparing
	preparing.Progress = topologyProgress{}
	preparing.Topology = TopologyRecord{
		OwnerUID: active.OwnerUID, NetworkID: active.NetworkID, VMID: active.VMID,
		TAPExecutionUID: active.Topology.TAPExecutionUID,
	}
	creating := preparing
	creating.Pending = "create_namespace"
	creating.Topology.ManagedBridge = active.Topology.ManagedBridge
	terminal := active
	terminal.Lifecycle = topologyCleaning
	terminal.Progress = topologyProgress{Attached: true, L3: true}
	terminal.NamespaceTarget = topologyNamespaceTarget{
		DirectoryDevice: 1, DirectoryInode: 2, DirectoryMountKind: uint8(namespaceTargetMountIdentityUnique),
		DirectoryMount: 3, PlaceholderDevice: 1, PlaceholderInode: 4,
		PlaceholderMountKind: uint8(namespaceTargetMountIdentityUnique), PlaceholderMount: 3,
	}

	for _, tc := range []struct {
		name   string
		record topologyJournalRecord
		change func(*topologyJournalRecord)
		reject bool
	}{
		{name: "before first effect", record: preparing},
		{name: "before namespace creation", record: creating},
		{name: "cleanup began before namespace creation", record: preparing, change: func(r *topologyJournalRecord) {
			r.Lifecycle, r.Pending = topologyCleaning, "begin_cleanup"
		}},
		{name: "after namespace removal", record: terminal},
		{name: "retry after namespace removal", record: terminal, change: func(r *topologyJournalRecord) {
			r.Pending = "begin_cleanup"
		}},
		{name: "partial preparation removed", record: terminal, change: func(r *topologyJournalRecord) {
			r.Topology.VethPair = VethPairIdentity{}
			r.Progress = topologyProgress{}
		}},
		{name: "unknown preparing stage", record: preparing, reject: true, change: func(r *topologyJournalRecord) {
			r.Pending = "create_local_bridge"
		}},
		{name: "unknown teardown stage", record: terminal, reject: true, change: func(r *topologyJournalRecord) {
			r.Pending = "delete_namespace"
		}},
		{name: "active topology without namespace progress", record: terminal, reject: true,
			change: func(r *topologyJournalRecord) {
				r.Lifecycle = topologyActive
			}},
		{name: "links still recorded live", record: terminal, reject: true, change: func(r *topologyJournalRecord) {
			r.Progress.Veth = true
		}},
		{name: "activation flag persists", record: terminal, reject: true, change: func(r *topologyJournalRecord) {
			r.Progress.HostUp = true
		}},
		{name: "partial target evidence", record: terminal, reject: true, change: func(r *topologyJournalRecord) {
			r.NamespaceTarget.PlaceholderInode = 0
		}},
		{name: "managed bridge mismatch", record: creating, reject: true, change: func(r *topologyJournalRecord) {
			r.Topology.ManagedBridge.IfIndex++
		}},
		{name: "historical link mismatch", record: terminal, reject: true, change: func(r *topologyJournalRecord) {
			r.Topology.TAP.Namespace = r.Topology.ManagedBridge.Namespace
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.change != nil {
				tc.change(&tc.record)
			}
			err := admitAbsentNamespaceCheckpoint(key, network.managedBridge, tc.record)
			if tc.reject {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
