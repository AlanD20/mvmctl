package firewall

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
