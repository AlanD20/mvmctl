package network

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestManagedNetworkRetirementPlanRefusesChangedLifetimesAfterPartialProgress(t *testing.T) {
	fixture := newNetworkStoreFixture(t)
	first, second := floatingIPContractRecord(), floatingIPContractRecord()
	second.ID, second.Name, second.IPv4 = strings.Repeat("d", 32), "second", "10.10.0.101"
	plan, err := newManagedNetworkRetirement(fixture.record, []floatingIPRecord{second, first})
	require.NoError(t, err)
	require.NoError(t, publishManagedNetworkRetirement(t.Context(), fixture.uid, fixture.record, plan))
	read, err := readManagedNetworkRetirement(t.Context(), fixture.uid, fixture.record)
	require.NoError(t, err)
	require.NotNil(t, read)
	if diff := cmp.Diff(plan, *read); diff != "" {
		t.Fatalf("persisted plan (-want +got):\n%s", diff)
	}

	// Complete one admitted retirement, then reconstruct the exact plan in a fresh attempt.
	first.Generation++
	first.Revision++
	first.Retired = true
	retried, err := newManagedNetworkRetirement(fixture.record, []floatingIPRecord{first, second})
	require.NoError(t, err)
	require.NoError(t, publishManagedNetworkRetirement(t.Context(), fixture.uid, fixture.record, retried))

	for name, change := range map[string]func(*floatingIPRecord){
		"replacement ID": func(r *floatingIPRecord) { r.ID = strings.Repeat("e", 32) },
		"advanced generation": func(r *floatingIPRecord) {
			r.Generation++
			r.Revision++
		},
		"rebound address": func(r *floatingIPRecord) { r.IPv4 = "10.10.0.102" },
	} {
		t.Run(name, func(t *testing.T) {
			newLifetime := second
			change(&newLifetime)
			replacement, err := newManagedNetworkRetirement(fixture.record, []floatingIPRecord{first, newLifetime})
			require.NoError(t, err)
			require.Error(t, publishManagedNetworkRetirement(t.Context(), fixture.uid, fixture.record, replacement))
		})
	}
}

func TestManagedNetworkRetirementPlanRefusesAnyOwnedOrUnfinishedReservation(t *testing.T) {
	fixture := newNetworkStoreFixture(t)
	first, second := floatingIPContractRecord(), floatingIPContractRecord()
	second.ID, second.Name, second.IPv4 = strings.Repeat("d", 32), "second", "10.10.0.101"
	for _, phase := range []floatingIPPhase{floatingIPOwned, floatingIPFencing} {
		t.Run(string(phase), func(t *testing.T) {
			blocker := second
			blocker.Phase = phase
			if phase == floatingIPOwned {
				blocker.Owner = persistentFloatingIPOwner()
			} else {
				blocker.Operation, blocker.BeforeOwner = floatingIPRelease, persistentFloatingIPOwner()
			}
			_, err := newManagedNetworkRetirement(fixture.record, []floatingIPRecord{first, blocker})
			require.Error(t, err)
		})
	}
}

func TestForcedNetworkRemovalKeepsEarlierReservationWhenAnotherIsOwned(t *testing.T) {
	ctx := t.Context()
	fixture, store := floatingIPStoreFixture(t)
	first, second := floatingIPContractRecord(), floatingIPContractRecord()
	first.ID, first.Name, first.IPv4 = strings.Repeat("a", 32), "first", "10.10.0.101"
	require.NoError(t, store.persist(ctx, first, nil))
	records := floatingIPAssociationRecords()
	for index, record := range records {
		var before *floatingIPRecord
		if index > 0 {
			before = &records[index-1]
		}
		require.Equal(t, second.ID, record.ID)
		require.NoError(t, store.persist(ctx, record, before))
	}
	tx := &managedNetworkTransaction{
		key:   networkKey{ownerUID: OwnerUID(fixture.uid.uid), networkID: fixture.record.networkID},
		store: fixture.uid, record: fixture.record, found: true,
	}
	server := NewManagedNetworkRemovalServer(unexpectedSnapshotCensus{})
	_, err := server.removeManagedNetworkCascade(ctx, tx)
	require.Error(t, err)
	require.True(t, ManagedNetworkRemovalUnattempted(err))
	got, _, _, found, err := store.read(ctx, first.ID)
	require.NoError(t, err)
	require.True(t, found)
	if diff := cmp.Diff(first, got); diff != "" {
		t.Fatalf("admission failure changed the earlier reservation (-want +got):\n%s", diff)
	}
	plan, err := readManagedNetworkRetirement(ctx, fixture.uid, fixture.record)
	require.NoError(t, err)
	require.Nil(t, plan)
}

type unexpectedSnapshotCensus struct{}

func (unexpectedSnapshotCensus) RequireNoNetworkSnapshotReferences(context.Context, uint32, string) error {
	return errors.New("unexpected snapshot census")
}

func TestManagedNetworkRetirementPlanRetryRequiresDirectorySync(t *testing.T) {
	ctx := t.Context()
	fixture := newNetworkStoreFixture(t)
	plan, err := newManagedNetworkRetirement(fixture.record, nil)
	require.NoError(t, err)
	rename := fixture.uid.deps.renameNoReplace
	sync := fixture.uid.deps.fsync
	published := false
	fixture.uid.deps.renameNoReplace = func(ctx context.Context, from int, name string, to int, target string) error {
		err := rename(ctx, from, name, to, target)
		published = err == nil
		return err
	}
	fixture.uid.deps.fsync = func(ctx context.Context, fd int) error {
		if published {
			return unix.EIO
		}
		return sync(ctx, fd)
	}
	require.ErrorIs(t, publishManagedNetworkRetirement(ctx, fixture.uid, fixture.record, plan), unix.EIO)
	read, err := readManagedNetworkRetirement(ctx, fixture.uid, fixture.record)
	require.NoError(t, err)
	require.NotNil(t, read)
	require.ErrorIs(t, publishManagedNetworkRetirement(ctx, fixture.uid, fixture.record, *read), unix.EIO)

	fixture.uid.deps.fsync = sync
	fixture.uid.deps.renameNoReplace = func(context.Context, int, string, int, string) error {
		return errors.New("retained plan must never be republished")
	}
	require.NoError(t, publishManagedNetworkRetirement(ctx, fixture.uid, fixture.record, *read))
}

func TestNetworkRemovalRetrySealsVisibleResourceAndDelegationRetirement(t *testing.T) {
	ctx := t.Context()
	fixture, resources := floatingIPStoreFixture(t)
	delegations, err := openFloatingIPDelegationStore(ctx, fixture.uid, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, delegations.release(context.Background())) })
	record, _, grant := delegationFixture(t)
	require.NoError(t, resources.persist(ctx, record, nil))
	require.NoError(t, delegations.persist(ctx, grant, nil))
	revoking := grant
	revoking.Revision++
	revoking.State = floatingIPDelegationRevoking
	require.NoError(t, delegations.persist(ctx, revoking, &grant))

	var resourceDir, delegationDir unix.Stat_t
	require.NoError(t, unix.Fstat(resources.owner.stateFD, &resourceDir))
	require.NoError(t, unix.Fstat(delegations.owner.stateFD, &delegationDir))
	sync := fixture.uid.deps.fsync
	failResource, failDelegation := true, true
	faultSync := func(ctx context.Context, fd int) error {
		var current unix.Stat_t
		if err := unix.Fstat(fd, &current); err != nil {
			return err
		}
		switch {
		case failResource && current.Dev == resourceDir.Dev && current.Ino == resourceDir.Ino:
			return unix.EIO
		case failDelegation && current.Dev == delegationDir.Dev && current.Ino == delegationDir.Ino:
			return unix.ENOSPC
		default:
			return sync(ctx, fd)
		}
	}
	fixture.uid.deps.fsync, resources.owner.deps.fsync, delegations.owner.deps.fsync = faultSync, faultSync, faultSync
	revoked := revoking
	revoked.Revision++
	revoked.State = floatingIPDelegationRevoked
	require.ErrorIs(t, delegations.persist(ctx, revoked, &revoking), unix.ENOSPC)
	retired, err := floatingIPRetirementRecord(record)
	require.NoError(t, err)
	require.ErrorIs(t, resources.persist(ctx, retired, &record), unix.EIO)

	reopened, err := openFloatingIPStore(ctx, fixture.uid, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.release(context.Background())) })
	gotResource, _, _, found, err := reopened.read(ctx, record.ID)
	require.NoError(t, err)
	require.True(t, found)
	if diff := cmp.Diff(retired, gotResource); diff != "" {
		t.Fatalf("visible resource retirement (-want +got):\n%s", diff)
	}
	visibleDelegations, err := openFloatingIPDelegationStore(ctx, fixture.uid, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, visibleDelegations.release(context.Background())) })
	gotGrant, _, _, found, err := visibleDelegations.read(ctx, grant.ID)
	require.NoError(t, err)
	require.True(t, found)
	if diff := cmp.Diff(revoked, gotGrant); diff != "" {
		t.Fatalf("visible grant retirement (-want +got):\n%s", diff)
	}

	tx := &managedNetworkTransaction{store: fixture.uid}
	require.ErrorIs(t, tx.sealRemovalCascadeHistory(ctx, reopened), unix.EIO)
	failResource = false
	require.ErrorIs(t, tx.sealRemovalCascadeHistory(ctx, reopened), unix.ENOSPC)
	failDelegation = false
	require.NoError(t, tx.sealRemovalCascadeHistory(ctx, reopened))
}
