package firewall

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Rationale: A down or absent bridge cannot substitute for proving the firewall was never published.
func TestPristineNetworkRemovalRequiresAbsentMetadataAndTables(t *testing.T) {
	tests := []struct {
		name        string
		createDir   bool
		metadata    string
		observation kernelObservation
		wantErr     string
	}{
		{name: "missing store", observation: kernelObservation{empty: true}},
		{name: "existing empty store", createDir: true, observation: kernelObservation{empty: true}},
		{name: "intent survives", createDir: true, metadata: "intent.json",
			observation: kernelObservation{empty: true}, wantErr: "found existing authority metadata"},
		{name: "unpublished authority", createDir: true, metadata: ".generation-stage.tmp",
			observation: kernelObservation{empty: true}, wantErr: "found existing authority metadata"},
		{name: "reserved table survives", observation: kernelObservation{
			tables: []kernelObservedTable{{name: "mvmctl"}},
		}, wantErr: "managed nftables state exists for an empty generation"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := prepareGenerationRecordTestRoot(t)
			directory := filepath.Dir(generationRecordTestPath(root))
			if tt.createDir {
				require.NoError(t, os.MkdirAll(directory, 0700))
			}
			if tt.metadata != "" {
				require.NoError(t, os.WriteFile(filepath.Join(directory, tt.metadata), []byte("retained"), 0600))
			}
			ctx := t.Context()
			store, err := openPristineNetworkRemovalStore(ctx, realGenerationRecordStoreDeps(),
				testGenerationRecordStorePolicy(root))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, store.Release(ctx)) })
			kernel := &fakeKernelGenerationApplication{
				observations: []kernelObservation{tt.observation, tt.observation},
			}
			for range 2 {
				_, err = inspectPristineNetworkRemoval(ctx, kernel, store)
				if tt.wantErr != "" {
					require.ErrorContains(t, err, tt.wantErr)
				} else {
					require.NoError(t, err)
				}
			}
			if !tt.createDir {
				assert.NoDirExists(t, directory)
				return
			}
			entries, err := os.ReadDir(directory)
			require.NoError(t, err)
			if tt.metadata == "" {
				assert.Empty(t, entries)
				return
			}
			require.Len(t, entries, 1)
			assert.Equal(t, tt.metadata, entries[0].Name())
			data, err := os.ReadFile(filepath.Join(directory, tt.metadata))
			require.NoError(t, err)
			assert.Equal(t, "retained", string(data))
		})
	}
}

func TestNetworkRemovalAdmissionRejectsDurableReferences(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name        string
		retire      func(*Intent)
		wantBlocked string
	}{
		{name: "floating IP before endpoint removal", retire: func(*Intent) {},
			wantBlocked: "network removal requires floating-IP retirement"},
		{name: "live VM endpoint", retire: func(intent *Intent) { intent.FloatingIPs = nil },
			wantBlocked: "firewall network still has VM endpoints"},
		{name: "stopped VM reservation", retire: func(intent *Intent) {
			intent.FloatingIPs = nil
			intent.Endpoints = nil
		}, wantBlocked: "firewall network still has durable VM reservations"},
		{name: "no remaining references", retire: func(intent *Intent) {
			intent.FloatingIPs = nil
			intent.Endpoints = nil
			intent.Reservations = nil
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			intent := secondaryDurableIntent()
			binding := intent.Endpoints[0]
			test.retire(&intent)
			state := mutationLeaseState{binding: binding, intent: intent}
			err := state.requireRemovableNetwork(intent.Networks[0])
			if test.wantBlocked != "" {
				assert.ErrorContains(t, err, test.wantBlocked)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestNetworkRemovalRetryRejectsUnrelatedApplyingIntent(t *testing.T) {
	before := secondaryDurableIntent()
	before.Endpoints, before.Reservations = nil, nil
	network := before.Networks[0]
	before.FloatingIPs[0] = ownerlessFloatingLease(before.FloatingIPs[0])
	binding := before.FloatingIPs[0]
	target := cloneIntent(before)
	target.FloatingIPs = nil
	state := mutationLeaseState{
		intent: before, binding: EndpointBinding{OwnerUID: network.OwnerUID, NetworkID: network.NetworkID},
		pendingRemoval: &intentJournal{Before: before, Target: target},
	}

	require.NoError(t, state.verifyCascadeFloatingIPBindings(network, []FloatingIPBinding{binding}))
	require.NoError(t, state.verifyPendingNetworkRemoval(network, []FloatingIPBinding{binding}))
	require.Error(t, state.verifyCascadeFloatingIPBindings(network, nil))
	require.Error(t, state.verifyPendingNetworkRemoval(network, nil))

	rebound := binding
	rebound.Generation++
	require.Error(t, state.verifyCascadeFloatingIPBindings(network, []FloatingIPBinding{rebound}))
	target.Networks[0].Masquerade = !target.Networks[0].Masquerade
	state.pendingRemoval.Target = target
	require.Error(t, state.verifyPendingNetworkRemoval(network, []FloatingIPBinding{binding}))
}
