package network

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Rationale: A stale device archive cannot claim a different VM launch or endpoint during capture.
func TestStoppedSnapshotRequiresExactCleanedTopology(t *testing.T) {
	cleaned := topologyJournalRecord{
		Lifecycle: topologyCleaned, NetworkID: testNetworkID, BootID: testBootID, LaunchGeneration: 3,
		GuestIPv4: "10.44.5.2", GuestMAC: "02:00:00:00:00:01",
	}
	source := StoppedSnapshotSource{
		NetworkID: testNetworkID, BootID: testBootID, LaunchGeneration: 3,
		GuestIPv4: "10.44.5.2", GuestMAC: "02:00:00:00:00:01",
	}
	for _, tt := range []struct {
		name   string
		change func(*topologyJournalRecord)
	}{
		{name: "active topology", change: func(r *topologyJournalRecord) { r.Lifecycle = topologyActive }},
		{name: "different network", change: func(r *topologyJournalRecord) { r.NetworkID = "another-network" }},
		{name: "different boot", change: func(r *topologyJournalRecord) { r.BootID = "another-boot" }},
		{name: "different generation", change: func(r *topologyJournalRecord) { r.LaunchGeneration++ }},
		{name: "different IPv4", change: func(r *topologyJournalRecord) { r.GuestIPv4 = "10.44.5.3" }},
		{name: "different MAC", change: func(r *topologyJournalRecord) { r.GuestMAC = "02:00:00:00:00:02" }},
		{name: "exact archive"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			record := cleaned
			if tt.change != nil {
				tt.change(&record)
				require.ErrorContains(t, verifyStoppedSnapshotTopology(record, source), "cleaned topology generation")
				return
			}
			require.NoError(t, verifyStoppedSnapshotTopology(record, source))
		})
	}
}

func TestPriorBootNetworkRemovalTopologyClaims(t *testing.T) {
	fixture := newNetworkStoreFixture(t)
	record := fixture.record
	record.schemaVersion = managedNetworkSchemaVersion
	record.configuration = &managedNetworkConfiguration{
		l3: contractManagedNetworkL3("10.44.5.0/24", "10.44.5.1"),
	}
	raw, err := encodeNetworkAuthorityRecord(record)
	require.NoError(t, err)
	digest := sha256.Sum256(raw)
	// Represent a network rebootstrap after the VM's last boot. On the third boot,
	// removal sees this replacement, while the VM journal still names the original.
	rebootstrapped := record
	rebootstrapped.bootID = "00000000-0000-0000-0000-000000000002"
	rebootstrapped.managedBridge.ifIndex++
	rebootstrapped.managedBridge.namespace.inode++
	foreignOwner := testNetworkAuthorityRecord(t, testOwnerUID+1, testNetworkID, rebootstrapped.bootID)
	foreignOwner.schemaVersion = managedNetworkSchemaVersion
	foreignOwner.configuration = record.configuration

	topologyDir := filepath.Join(filepath.Dir(fixture.recordPath), "topologies")
	require.NoError(t, os.Mkdir(topologyDir, 0700))
	path := filepath.Join(topologyDir, testVMID+".json")
	cleaned := topologyJournalRecord{
		Schema: topologyJournalSchema, Lifecycle: topologyCleaned,
		OwnerUID: testOwnerUID, NetworkID: testNetworkID, VMID: testVMID,
		BootID: testBootID, LaunchGeneration: 1, NetworkDigest: hex.EncodeToString(digest[:]),
		Prefix: "10.44.5.0/24", Gateway: "10.44.5.1", GuestIPv4: "10.44.5.2",
		GuestMAC: "02:00:00:00:00:01", EndpointID: testVMID,
		Topology: TopologyRecord{
			OwnerUID: testOwnerUID, TAPExecutionUID: testExecutionUID,
			VMID: testVMID, NetworkID: testNetworkID,
		},
	}

	for _, tc := range []struct {
		name    string
		network networkAuthorityRecord
		change  func(*topologyJournalRecord)
		removed bool
		wantErr string
	}{
		{name: "active topology in an earlier boot", network: rebootstrapped,
			change:  func(r *topologyJournalRecord) { r.Lifecycle = topologyActive },
			wantErr: "network absence conflicts"},
		{name: "different owner in an earlier boot", network: foreignOwner,
			wantErr: "logical authority differs"},
		{name: "different prefix in an earlier boot", network: rebootstrapped,
			change: func(r *topologyJournalRecord) {
				r.Prefix, r.Gateway, r.GuestIPv4 = "10.44.6.0/24", "10.44.6.1", "10.44.6.2"
			}, wantErr: "logical authority differs"},
		{name: "different gateway in an earlier boot", network: rebootstrapped,
			change:  func(r *topologyJournalRecord) { r.Gateway = "10.44.5.254" },
			wantErr: "logical authority differs"},
		{name: "different digest in the same boot", network: rebootstrapped,
			change:  func(r *topologyJournalRecord) { r.BootID = rebootstrapped.bootID },
			wantErr: "record digest differs"},
		{name: "different digest in a removal receipt from the same boot", network: rebootstrapped,
			change:  func(r *topologyJournalRecord) { r.BootID = rebootstrapped.bootID },
			removed: true, wantErr: "record digest differs"},
		{name: "exact cleaned history", network: record},
		{name: "cleaned history from before the intervening network sync", network: rebootstrapped},
		{name: "retry after publication of the replacement network removal receipt", network: rebootstrapped,
			removed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			journal := cleaned
			if tc.change != nil {
				tc.change(&journal)
			}
			encoded, err := json.Marshal(journal)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, encoded, 0600))
			tx := managedNetworkTransaction{
				key:       networkKey{ownerUID: OwnerUID(tc.network.ownerUID), networkID: tc.network.networkID},
				storeRoot: fixture.storeRoot,
				record:    tc.network,
				priorBoot: &tc.network,
				removed:   tc.removed,
			}
			err = tx.requireNoLiveTopologyClaims(t.Context())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}
