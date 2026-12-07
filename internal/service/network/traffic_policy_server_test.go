package network

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
)

// A synced network has fresh physical identity while a stopped endpoint retains its last launch receipt.
func TestTrafficPolicyTopologyBindingAcrossBoots(t *testing.T) {
	firstBoot := testNetworkAuthorityRecord(t, testOwnerUID, testNetworkID, testBootID)
	firstBoot.schemaVersion = managedNetworkSchemaVersion
	firstBoot.configuration = &managedNetworkConfiguration{
		l3: contractManagedNetworkL3("10.44.5.0/24", "10.44.5.1"),
	}
	raw, err := encodeNetworkAuthorityRecord(firstBoot)
	require.NoError(t, err)
	digest := sha256.Sum256(raw)
	cleaned := topologyJournalRecord{
		Lifecycle: topologyCleaned, OwnerUID: testOwnerUID, VMID: testVMID,
		NetworkID: testNetworkID, BootID: testBootID, NetworkDigest: hex.EncodeToString(digest[:]),
		Prefix: "10.44.5.0/24", Gateway: "10.44.5.1",
	}

	synced := firstBoot
	synced.bootID = "00000000-0000-0000-0000-000000000002"
	synced.managedBridge.ifIndex++
	synced.managedBridge.namespace.inode++
	replaced := firstBoot
	replaced.managedBridge.ifIndex++

	for _, tc := range []struct {
		name    string
		network networkAuthorityRecord
		change  func(*topologyJournalRecord)
		wantErr string
	}{
		{name: "cleaned in current boot", network: firstBoot},
		{name: "cleaned before network sync", network: synced},
		{name: "active in current boot", network: firstBoot,
			change: func(r *topologyJournalRecord) { r.Lifecycle = topologyActive }},
		{name: "active before network sync", network: synced,
			change:  func(r *topologyJournalRecord) { r.Lifecycle = topologyActive },
			wantErr: "requires current-boot recovery"},
		{name: "uncompleted cleanup before network sync", network: synced,
			change:  func(r *topologyJournalRecord) { r.Lifecycle = topologyCleaning },
			wantErr: "requires completed topology cleanup or activation"},
		{name: "pending effect in cleaned journal", network: synced,
			change:  func(r *topologyJournalRecord) { r.Pending = "remove_firewall" },
			wantErr: "requires completed topology cleanup or activation"},
		{name: "replaced bridge in current boot", network: replaced, wantErr: "record digest differs"},
		{name: "different owner before network sync", network: synced,
			change:  func(r *topologyJournalRecord) { r.OwnerUID++ },
			wantErr: "logical authority differs"},
		{name: "different network before network sync", network: synced,
			change:  func(r *topologyJournalRecord) { r.NetworkID = "different-network" },
			wantErr: "logical authority differs"},
		{name: "different prefix before network sync", network: synced,
			change:  func(r *topologyJournalRecord) { r.Prefix = "10.44.6.0/24" },
			wantErr: "logical authority differs"},
		{name: "different gateway before network sync", network: synced,
			change:  func(r *topologyJournalRecord) { r.Gateway = "10.44.5.254" },
			wantErr: "logical authority differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			record := cleaned
			if tc.change != nil {
				tc.change(&record)
			}
			err := verifyTrafficPolicyTopologyBinding(record, tc.network)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}
