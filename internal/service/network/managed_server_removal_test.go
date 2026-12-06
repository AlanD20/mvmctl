package network

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/service/firewall"
)

func TestManagedNetworkRemovalKeepsBridgeUpWhenBlocked(t *testing.T) {
	t.Parallel()

	blocked := errors.New("firewall network still has durable VM reservations")
	for _, test := range []struct {
		name         string
		blocker      error
		wantBridgeUp bool
	}{
		{name: "durable stopped VM", blocker: blocked, wantBridgeUp: true},
		{name: "no outstanding references"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newLinkEffectFixture(t)
			bridge := linkIdentity{name: fixture.names.managedBridge, ifIndex: 10, namespace: fixture.hostNamespace}
			fixture.route.put(fixture.hostFD, routeLinkObservation{
				name: bridge.name, ifIndex: bridge.ifIndex, kind: linkKindBridge,
				alias: managedBridgeAlias(bridge.name), flags: unix.IFF_UP,
			})
			tx := &managedNetworkTransaction{
				host:  fixture.lease(fixture.hostFD, fixture.hostNamespace),
				route: fixture.route,
				record: networkAuthorityRecord{
					ownerUID: testOwnerUID, networkID: NetworkID(testNetworkID), managedBridge: bridge,
					configuration: &managedNetworkConfiguration{
						l3: contractManagedNetworkL3("10.44.0.0/24", "10.44.0.1"),
					},
				},
			}
			firewallRemoved := false
			lease := &testNetworkFirewallRemoval{
				blocker: test.blocker,
				remove: func() {
					link := fixture.route.mustLink(t, fixture.hostFD, bridge.name)
					assert.Zero(t, link.flags&unix.IFF_UP, "bridge must be down before firewall revocation")
					firewallRemoved = true
				},
			}
			err := tx.lowerBridgeAndRemoveFirewall(t.Context(), lease)
			link := fixture.route.mustLink(t, fixture.hostFD, bridge.name)
			assert.Equal(t, test.wantBridgeUp, link.flags&unix.IFF_UP != 0)
			if test.blocker != nil {
				assert.False(t, firewallRemoved)
				assert.ErrorIs(t, err, test.blocker)
				return
			}
			require.NoError(t, err)
			assert.True(t, firewallRemoved)
		})
	}
}

type testNetworkFirewallRemoval struct {
	blocker error
	remove  func()
}

func (lease *testNetworkFirewallRemoval) VerifyNetworkRemovable(context.Context, firewall.NetworkIntent) error {
	return lease.blocker
}

func (lease *testNetworkFirewallRemoval) RemoveNetwork(context.Context, firewall.NetworkIntent) error {
	lease.remove()
	return nil
}
