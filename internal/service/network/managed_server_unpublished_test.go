package network

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func newManagedBridgePreparationTest(t *testing.T) (
	*networkStoreFixture, *linkEffectFixture, *managedNetworkTransaction, networkAuthorityRecord,
) {
	t.Helper()
	store := newNetworkStoreFixture(t)
	links := newLinkEffectFixture(t)
	intent := store.record
	intent.schemaVersion = managedNetworkSchemaVersion
	intent.managedBridge.ifIndex = 0
	intent.managedBridge.namespace = links.hostNamespace
	intent.configuration = &managedNetworkConfiguration{
		l3: contractManagedNetworkL3("10.44.5.0/24", "10.44.5.1"),
	}
	tx := &managedNetworkTransaction{
		key:   networkKey{ownerUID: OwnerUID(intent.ownerUID), networkID: intent.networkID},
		route: links.route, host: links.lease(links.hostFD, links.hostNamespace),
		storeRoot: store.storeRoot, store: store.uid,
	}
	return store, links, tx, intent
}

func TestManagedBridgeCreationRequiresSealedPreparation(t *testing.T) {
	store, links, tx, intent := newManagedBridgePreparationTest(t)
	sync := store.uid.deps.fsync
	store.uid.deps.fsync = func(ctx context.Context, fd int) error {
		if fd == store.uid.stateFD {
			return unix.EIO
		}
		return sync(ctx, fd)
	}
	_, err := tx.prepareManagedBridge(t.Context(), links.hostFD, intent)
	require.ErrorIs(t, err, unix.EIO)
	require.Nil(t, links.route.link(links.hostFD, intent.managedBridge.name))

	tx.preparation, err = store.uid.readPreparation(t.Context(), intent.networkID)
	require.NoError(t, err)
	require.NotNil(t, tx.preparation)
	_, err = tx.prepareManagedBridge(t.Context(), links.hostFD, intent)
	require.ErrorIs(t, err, unix.EIO)
	require.Nil(t, links.route.link(links.hostFD, intent.managedBridge.name))

	store.uid.deps.fsync = sync
	record, err := tx.prepareManagedBridge(t.Context(), links.hostFD, intent)
	require.NoError(t, err)
	require.Equal(
		t,
		links.route.mustLink(t, links.hostFD, intent.managedBridge.name).ifIndex,
		record.managedBridge.ifIndex,
	)
}

func TestManagedBridgeCreationRecoversFromMissingAcknowledgement(t *testing.T) {
	store, links, tx, intent := newManagedBridgePreparationTest(t)
	links.route.createError = unix.EIO
	_, err := tx.prepareManagedBridge(t.Context(), links.hostFD, intent)
	require.ErrorIs(t, err, unix.EIO)
	link := links.route.mustLink(t, links.hostFD, intent.managedBridge.name)
	require.Empty(t, link.alias)
	require.Zero(t, link.flags&unix.IFF_UP)

	// Read the JSON independently of the recovery codec. The exclusive create's MAC and full logical intent
	// must already have been published while the ifindex is still unknown.
	path := filepath.Join(filepath.Dir(store.recordPath), string(intent.networkID)+".prepare")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var retained managedNetworkRecordWire
	require.NoError(t, json.Unmarshal(raw, &retained))
	require.Equal(t, managedNetworkRecordWire{
		SchemaVersion: 3, OwnerUID: intent.ownerUID, NetworkID: string(intent.networkID), BootID: testBootID,
		ManagedBridge: networkAuthorityLinkWire{
			Name: intent.managedBridge.name.String(), Namespace: networkAuthorityNamespaceWire{
				Device: links.hostNamespace.device, Inode: links.hostNamespace.inode,
			},
		}, Prefix: "10.44.5.0/24", Gateway: "10.44.5.1", CreationMAC: net.HardwareAddr(link.address[:]).String(),
	}, retained)
	require.Equal(t, byte(2), link.address[0]&3)

	// The create error stays armed. A successful replay must recover the existing link without creating again.
	indexed, preparation, err := store.storeRoot.findManagedClaims(t.Context(), intent.networkID)
	require.NoError(t, err)
	require.Nil(t, indexed)
	require.NotNil(t, preparation)
	tx.preparation = preparation
	tx.record, err = tx.prepareManagedBridge(t.Context(), links.hostFD, intent)
	require.NoError(t, err)
	require.Equal(t, link.ifIndex, tx.record.managedBridge.ifIndex)
	labeled := links.route.mustLink(t, links.hostFD, intent.managedBridge.name)
	require.Equal(t, managedBridgeAlias(intent.managedBridge.name), labeled.alias)
	require.Equal(t, link.address, labeled.address)

	// Keep the preparation until final record is durable, including a retry after publication succeeded.
	require.Error(t, tx.finishPreparation(t.Context()))
	require.NoError(t, store.uid.writeRecord(t.Context(), tx.record))
	require.NoError(t, tx.finishPreparation(t.Context()))
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	published, found, err := store.uid.readRecord(t.Context(), intent.networkID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, link.ifIndex, published.managedBridge.ifIndex)
	require.Equal(t, intent.configuration, published.configuration)
}

func TestManagedBridgePreparationRefusesChangedLinkDuringReplayAndRemoval(t *testing.T) {
	tests := map[string]func(*linkEffectFixture, *routeLinkObservation){
		"different creation MAC": func(_ *linkEffectFixture, link *routeLinkObservation) { link.address[5] ^= 0x80 },
		"foreign alias":          func(_ *linkEffectFixture, link *routeLinkObservation) { link.alias = "foreign" },
		"up":                     func(_ *linkEffectFixture, link *routeLinkObservation) { link.flags = unix.IFF_UP },
		"attached endpoint": func(links *linkEffectFixture, link *routeLinkObservation) {
			links.route.put(links.hostFD, routeLinkObservation{
				name: "foreign0", kind: "dummy", ifIndex: 99, master: link.ifIndex,
			})
		},
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			_, links, tx, intent := newManagedBridgePreparationTest(t)
			links.route.createError = unix.EIO
			_, err := tx.prepareManagedBridge(t.Context(), links.hostFD, intent)
			require.ErrorIs(t, err, unix.EIO)
			link := links.route.mustLink(t, links.hostFD, intent.managedBridge.name)
			change(links, &link)
			links.route.put(links.hostFD, link)
			_, err = tx.prepareManagedBridge(t.Context(), links.hostFD, intent)
			require.Error(t, err)
			require.Error(t, tx.discardPreparedBridge(t.Context(), links.hostFD, links.hostNamespace, intent.bootID))
			require.Equal(t, link, links.route.mustLink(t, links.hostFD, intent.managedBridge.name))
		})
	}
}

func TestManagedBridgePreparationRefusesAnExistingUnrecordedBridge(t *testing.T) {
	store, links, tx, intent := newManagedBridgePreparationTest(t)
	name := intent.managedBridge.name
	foreign := routeLinkObservation{
		name: name, alias: managedBridgeAlias(name), kind: linkKindBridge, ifIndex: 20,
		address: [6]byte{0x02, 0x11, 0x22, 0x33, 0x44, 0x55},
	}
	links.route.put(links.hostFD, foreign)
	_, err := tx.prepareManagedBridge(t.Context(), links.hostFD, intent)
	require.Error(t, err)
	require.Error(t, tx.discardPreparedBridge(t.Context(), links.hostFD, links.hostNamespace, intent.bootID))
	require.Equal(t, foreign, links.route.mustLink(t, links.hostFD, name))
	preparation, err := store.uid.readPreparation(t.Context(), intent.networkID)
	require.NoError(t, err)
	require.Nil(t, preparation)
}

func TestManagedBridgePreparationRemovalRequiresCurrentBootEvidence(t *testing.T) {
	_, links, tx, intent := newManagedBridgePreparationTest(t)
	links.route.createError = unix.EIO
	_, err := tx.prepareManagedBridge(t.Context(), links.hostFD, intent)
	require.ErrorIs(t, err, unix.EIO)
	name := intent.managedBridge.name
	link := links.route.mustLink(t, links.hostFD, name)
	require.Error(t, tx.discardPreparedBridge(t.Context(), links.hostFD, links.hostNamespace, testOtherBootID))
	require.Equal(t, link, links.route.mustLink(t, links.hostFD, name))
	require.NoError(t, tx.discardPreparedBridge(t.Context(), links.hostFD, links.hostNamespace, intent.bootID))
	require.Nil(t, links.route.link(links.hostFD, name))
}

func TestManagedBridgeRetryRefreshesAutoUplinkOnlyBeforeCreation(t *testing.T) {
	for _, test := range []struct {
		name            string
		created         bool
		changeNamespace bool
	}{
		{name: "absent bridge"},
		{name: "lost creation acknowledgement", created: true},
		{name: "different namespace", changeNamespace: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, links, tx, intent := newManagedBridgePreparationTest(t)
			intent.configuration.nat = true
			intent.configuration.uplink = &selectedUplink{
				link: linkIdentity{name: "eth0", ifIndex: 10, namespace: links.hostNamespace},
				route: routeIPv4Observation{destination: netip.MustParsePrefix("0.0.0.0/0"),
					ifIndex: 10, table: unix.RT_TABLE_MAIN, kind: unix.RTN_UNICAST},
			}
			if test.created {
				links.route.createError = unix.EIO
				_, err := tx.prepareManagedBridge(t.Context(), links.hostFD, intent)
				require.ErrorIs(t, err, unix.EIO)
			} else {
				require.NoError(t, tx.publishPreparation(t.Context(), intent))
			}
			old, err := store.uid.readPreparation(t.Context(), intent.networkID)
			require.NoError(t, err)
			require.NotNil(t, old)
			tx.preparation = old
			if test.changeNamespace {
				intent.managedBridge.namespace.inode++
				intent.configuration.uplink.link.namespace = intent.managedBridge.namespace
			}
			intent.configuration.uplink.link.name = "eth1"
			intent.configuration.uplink.link.ifIndex = 11
			intent.configuration.uplink.route.ifIndex = 11
			record, retryErr := tx.prepareManagedBridge(t.Context(), links.hostFD, intent)
			current, err := store.uid.readPreparation(t.Context(), intent.networkID)
			require.NoError(t, err)
			require.NotNil(t, current)
			if test.created || test.changeNamespace {
				require.Error(t, retryErr)
				require.Equal(t, old, current)
				if test.created {
					link := links.route.mustLink(t, links.hostFD, intent.managedBridge.name)
					require.Equal(t, old.address, link.address)
					require.Empty(t, link.alias)
				} else {
					require.Nil(t, links.route.link(links.hostFD, intent.managedBridge.name))
				}
				return
			}
			require.NoError(t, retryErr)
			require.Equal(t, intent.configuration.uplink, current.record.configuration.uplink)
			link := links.route.mustLink(t, links.hostFD, intent.managedBridge.name)
			require.Equal(t, current.address, link.address)
			require.Equal(t, record.managedBridge.ifIndex, link.ifIndex)
		})
	}
}
