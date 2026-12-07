package network

import (
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestTopologyReservationsDistinguishUnpublishedStages(t *testing.T) {
	t.Parallel()

	for _, when := range []string{"retained", "published before pin", "aborted after pin"} {
		t.Run(when, func(t *testing.T) {
			fixture := newNetworkStoreFixture(t)
			ctx := t.Context()
			record, network, _ := floatingVMAdmissionRecord(t)
			journal, err := openTopologyJournal(ctx, fixture.uid, VMID(testVMID))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, journal.store.Release(context.Background())) })
			require.NoError(t, journal.persist(ctx, record))

			const partial = `{"schema":2,"lifecycle":"clea`
			name, fd, err := createNetworkAuthorityTemp(ctx, journal.store)
			require.NoError(t, err)
			require.NoError(t, writeAllNetworkAuthorityRecord(ctx, journal.store.deps, fd, []byte(partial)))
			require.NoError(t, unix.Close(fd))
			path := filepath.Join(filepath.Dir(fixture.recordPath), "topologies", name)

			if when != "retained" {
				cleaning := record
				cleaning.Lifecycle, cleaning.Pending = topologyCleaning, "begin_cleanup"
				cleaningRaw, err := json.Marshal(cleaning)
				require.NoError(t, err)
				openAt2 := fixture.storeRoot.deps.openAt2
				fixture.storeRoot.deps.openAt2 = func(
					ctx context.Context, parent int, leaf string, how *unix.OpenHow,
				) (int, error) {
					if leaf == name && when == "published before pin" {
						require.NoError(t, os.WriteFile(path, cleaningRaw, 0600))
						require.NoError(t, os.Rename(path, filepath.Join(filepath.Dir(path), testVMID+".json")))
					}
					fd, err := openAt2(ctx, parent, leaf, how)
					if leaf == name && when == "aborted after pin" {
						require.NoError(t, err)
						require.NoError(t, os.Remove(path))
					}
					return fd, err
				}
			}

			key, err := newTopologyKey(testOwnerUID+1, strings.Repeat("e", 32), testNetworkID)
			require.NoError(t, err)
			guest := netip.MustParseAddr(record.GuestIPv4)
			endpoint, err := deriveEndpointL3(key, network.configuration.l3, endpointL3Input{guestAddress: guest})
			require.NoError(t, err)
			err = reserveTopologyEndpoint(ctx, fixture.storeRoot, key, endpoint)
			require.ErrorContains(t, err, "guest MAC or managed-network address is already reserved")

			endpoint, err = deriveEndpointL3(key, network.configuration.l3,
				endpointL3Input{guestAddress: netip.MustParseAddr("10.44.0.3")})
			require.NoError(t, err)
			require.NoError(t, reserveTopologyEndpoint(ctx, fixture.storeRoot, key, endpoint))
			reserved, err := primaryIPv4Reservations(ctx, fixture.uid, NetworkID(testNetworkID))
			require.NoError(t, err)
			require.Equal(t, []netip.Addr{guest}, reserved)
			tx := managedNetworkTransaction{key: networkKey{networkID: NetworkID(strings.Repeat("e", 64))}}
			require.NoError(t, tx.checkNetworkTopologyClaims(ctx, fixture.uid, false))

			if when == "retained" {
				raw, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, partial, string(raw))
			}
			unknown := filepath.Join(filepath.Dir(path), "unknown")
			require.NoError(t, os.WriteFile(unknown, nil, 0600))
			err = reserveTopologyEndpoint(ctx, fixture.storeRoot, key, endpoint)
			require.ErrorContains(t, err, "endpoint reservation filename is invalid")
		})
	}
}

func TestHostResetRecoversInterruptedTopologyJournalStages(t *testing.T) {
	t.Parallel()

	fixture := newNetworkStoreFixture(t)
	ctx := t.Context()
	record, _, _ := floatingVMAdmissionRecord(t)
	record.Lifecycle, record.Progress = topologyCleaned, topologyProgress{}
	topology, err := openTopologyJournal(ctx, fixture.uid, VMID(testVMID))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, topology.store.Release(context.Background())) })
	require.NoError(t, topology.persist(ctx, record))

	networkless, err := openNetworklessJournal(ctx, fixture.uid, VMID(strings.Repeat("e", 32)), true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, networkless.store.Release(context.Background())) })
	empty := networklessJournalRecord{
		Schema: networklessJournalSchema, Lifecycle: networklessCleaned,
		OwnerUID: testOwnerUID, VMID: string(networkless.vmID), BootID: testBootID, LaunchGeneration: 1,
		Token: "0100000000000000000000000000000000000000000000000000000000000000",
	}
	require.NoError(t, networkless.persist(ctx, empty))

	for directory, store := range map[string]*networkStoreUID{
		"topologies": topology.store, "networkless": networkless.store,
	} {
		name, fd, err := createNetworkAuthorityTemp(ctx, store)
		require.NoError(t, err)
		require.NoError(t, writeAllNetworkAuthorityRecord(ctx, store.deps, fd, []byte(`{"schema":2`)))
		require.NoError(t, unix.Close(fd))
		path := filepath.Join(filepath.Dir(fixture.recordPath), directory, name)
		t.Cleanup(func() {
			_, err := os.Lstat(path)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}

	inventory, err := readHostResetNetworkInventory(ctx, fixture.storeRoot)
	require.NoError(t, err)
	require.Equal(t, record, inventory.topologies[VMID(testVMID)])
	got, found, err := networkless.read(ctx)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, empty, got)
}
