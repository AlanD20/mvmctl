package firewall

import (
	"testing"

	"github.com/stretchr/testify/assert"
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
