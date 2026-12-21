package network

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestManagedNetworkRoutingRetryRequiresDurableAuthority(t *testing.T) {
	ctx := t.Context()
	store := newNetworkStoreFixture(t)
	links := newLinkEffectFixture(t)
	record := store.record
	record.schemaVersion = managedNetworkSchemaVersion
	record.managedBridge.namespace = links.hostNamespace
	record.configuration = &managedNetworkConfiguration{
		l3: contractManagedNetworkL3("10.44.5.0/24", "10.44.5.1"),
	}
	bridge := record.managedBridge
	links.route.put(links.hostFD, routeLinkObservation{
		name: bridge.name, ifIndex: bridge.ifIndex, kind: linkKindBridge, alias: managedBridgeAlias(bridge.name),
	})
	links.route.applyAddress = true

	sync := store.uid.deps.fsync
	store.uid.deps.fsync = func(ctx context.Context, fd int) error {
		if fd == store.uid.stateFD {
			return unix.EIO
		}
		return sync(ctx, fd)
	}
	require.ErrorIs(t, store.uid.writeRecord(ctx, record), unix.EIO)
	original, err := os.ReadFile(store.recordPath)
	require.NoError(t, err)
	require.NoError(t, store.uid.Release(ctx))
	require.NoError(t, store.storeRoot.Release(ctx))

	root, err := openNetworkStoreRoot(ctx, realNetworkStoreDeps(), store.policy)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Release(context.Background())) })
	owner, err := root.openUID(ctx, record.ownerUID, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Release(context.Background())) })
	visible, found, err := owner.readRecord(ctx, record.networkID)
	require.NoError(t, err)
	require.True(t, found)
	tx := managedNetworkTransaction{
		storeRoot: root, store: owner, record: visible, found: true,
		route: links.route, host: links.lease(links.hostFD, links.hostNamespace),
	}
	assertNoBridgeAddress := func(t *testing.T) {
		t.Helper()
		addresses, err := links.route.listIPv4Addresses(ctx, links.hostFD, bridge.ifIndex)
		require.NoError(t, err)
		require.Empty(t, addresses)
	}

	t.Run("record sync failure", func(t *testing.T) {
		owner.deps.fsync = func(context.Context, int) error { return unix.EIO }
		t.Cleanup(func() { owner.deps.fsync = sync })
		require.ErrorIs(t, tx.configureManagedNetworkRouting(ctx, links.hostFD), unix.EIO)
		assertNoBridgeAddress(t)
	})
	t.Run("owner directory sync still fails", func(t *testing.T) {
		owner.deps.fsync = func(ctx context.Context, fd int) error {
			if fd == owner.stateFD {
				return unix.EIO
			}
			return sync(ctx, fd)
		}
		t.Cleanup(func() { owner.deps.fsync = sync })
		require.ErrorIs(t, tx.configureManagedNetworkRouting(ctx, links.hostFD), unix.EIO)
		assertNoBridgeAddress(t)
	})
	t.Run("owner directory entry sync fails", func(t *testing.T) {
		root.deps.fsync = func(context.Context, int) error { return unix.EIO }
		t.Cleanup(func() { root.deps.fsync = sync })
		require.ErrorIs(t, tx.configureManagedNetworkRouting(ctx, links.hostFD), unix.EIO)
		assertNoBridgeAddress(t)
	})
	t.Run("identical contents on a replacement inode", func(t *testing.T) {
		replacement := store.recordPath + ".replacement"
		retained := store.recordPath + ".retained"
		require.NoError(t, os.WriteFile(replacement, original, 0600))
		root.deps.fsync = func(ctx context.Context, fd int) error {
			if fd == root.stateFD {
				require.NoError(t, os.Rename(store.recordPath, retained))
				t.Cleanup(func() { require.NoError(t, os.Rename(retained, store.recordPath)) })
				require.NoError(t, os.Rename(replacement, store.recordPath))
			}
			return sync(ctx, fd)
		}
		t.Cleanup(func() { root.deps.fsync = sync })
		require.Error(t, tx.configureManagedNetworkRouting(ctx, links.hostFD))
		assertNoBridgeAddress(t)
	})

	require.NoError(t, tx.configureManagedNetworkRouting(ctx, links.hostFD))
	addresses, err := links.route.listIPv4Addresses(ctx, links.hostFD, bridge.ifIndex)
	require.NoError(t, err)
	require.Len(t, addresses, 1)
	require.Equal(t, "10.44.5.1/24", addresses[0].prefix.String())
	after, err := os.ReadFile(store.recordPath)
	require.NoError(t, err)
	require.Equal(t, original, after)
}
