package network

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestFloatingIPInventoriesRecoverOnlyUnpublishedRecordStages(t *testing.T) {
	fixture, resources := floatingIPStoreFixture(t)
	ctx := t.Context()
	grants, err := openFloatingIPDelegationStore(ctx, fixture.uid, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, grants.release(context.Background())) })
	resource, principal, grant := delegationFixture(t)
	require.NoError(t, resources.persist(ctx, resource, nil))
	require.NoError(t, grants.persist(ctx, grant, nil))

	// A stage can contain even a complete record without publishing that authority.
	unpublishedResource := resource
	unpublishedResource.ID = "cccccccccccccccccccccccccccccccc"
	rawResource, err := encodeFloatingIPRecord(unpublishedResource)
	require.NoError(t, err)
	unpublishedGrant := grant
	unpublishedGrant.ID = "dddddddddddddddddddddddddddddddd"
	rawGrant, err := encodeFloatingIPDelegationRecord(unpublishedGrant)
	require.NoError(t, err)
	resourceStage := writeFloatingIPPublicationStage(t, resources.owner,
		filepath.Join(filepath.Dir(fixture.recordPath), floatingIPDirectory), rawResource)
	grantStage := writeFloatingIPPublicationStage(t, grants.owner,
		filepath.Join(filepath.Dir(fixture.recordPath), floatingIPDelegationDirectory), rawGrant[:len(rawGrant)/2])

	// The unlocked inventory hint may observe canonical records but cannot unlink stages.
	visibleResources, err := resources.list(ctx)
	require.NoError(t, err)
	require.Equal(t, []floatingIPRecord{resource}, visibleResources)
	visibleGrants, err := grants.list(ctx)
	require.NoError(t, err)
	require.Equal(t, []floatingIPDelegationRecord{grant}, visibleGrants)
	retained, err := os.ReadFile(resourceStage)
	require.NoError(t, err)
	require.Equal(t, rawResource, retained)
	retained, err = os.ReadFile(grantStage)
	require.NoError(t, err)
	require.Equal(t, rawGrant[:len(rawGrant)/2], retained)

	reservations, err := recoverFloatingIPv4Reservations(ctx, fixture.uid, NetworkID(resource.NetworkID))
	require.NoError(t, err)
	require.Len(t, reservations, 1)
	require.Equal(t, resource.IPv4, reservations[0].String())
	admitted, err := findFloatingIPGuestGrant(ctx, grants, principal, resource, grant.Method)
	require.NoError(t, err)
	require.Equal(t, grant, admitted)
	for _, path := range []string{resourceStage, grantStage} {
		_, err := os.Lstat(path)
		require.ErrorIs(t, err, os.ErrNotExist)
	}
	storedResource, _, _, found, err := resources.read(ctx, resource.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, resource, storedResource)
	storedGrant, _, _, found, err := grants.read(ctx, grant.ID)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, grant, storedGrant)
}

func TestFloatingIPInventoryRefusesUnsafePublicationStage(t *testing.T) {
	fixture, resources := floatingIPStoreFixture(t)
	ctx := t.Context()
	dir := filepath.Join(filepath.Dir(fixture.recordPath), floatingIPDirectory)
	path := filepath.Join(dir, ".mvm-network-0123456789abcdef0123456789abcdef.tmp")
	original := filepath.Join(t.TempDir(), "original")
	require.NoError(t, os.WriteFile(original, []byte("retain"), 0600))
	require.NoError(t, os.Link(original, path))

	_, err := resources.list(ctx)
	require.Error(t, err)
	_, err = resources.listRecoveringStages(ctx)
	require.Error(t, err)
	retained, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "retain", string(retained))
}

func TestFloatingIPDelegationReplayAndUseRequireDurablePublication(t *testing.T) {
	for _, faultTarget := range []string{"grant directory", "parent directory"} {
		t.Run(faultTarget, func(t *testing.T) {
			fixture, resources := floatingIPStoreFixture(t)
			ctx := t.Context()
			resource, principal, grant := delegationFixture(t)
			require.NoError(t, resources.persist(ctx, resource, nil))

			grants, err := openFloatingIPDelegationStore(ctx, fixture.uid, true)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, grants.release(context.Background())) })
			target := grants.owner.stateFD
			if faultTarget == "parent directory" {
				target = fixture.uid.stateFD
			}
			var want unix.Stat_t
			require.NoError(t, unix.Fstat(target, &want))
			realSync := fixture.uid.deps.fsync
			failSync := true
			faultSync := func(ctx context.Context, fd int) error {
				var current unix.Stat_t
				if err := unix.Fstat(fd, &current); err != nil {
					return err
				}
				if failSync && want.Dev == current.Dev && want.Ino == current.Ino {
					return unix.EIO
				}
				return realSync(ctx, fd)
			}
			fixture.uid.deps.fsync, grants.owner.deps.fsync = faultSync, faultSync
			require.ErrorIs(t, grants.persist(ctx, grant, nil), unix.EIO)
			_, _, _, _, err = grants.read(ctx, grant.ID)
			require.Error(t, err, "uncertain writer handle must continue refusing operations")

			reopened, err := openFloatingIPDelegationStore(ctx, fixture.uid, false)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, reopened.release(context.Background())) })
			visible, _, _, found, err := reopened.read(ctx, grant.ID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, grant, visible)

			retry := func() (floatingIPDelegationRecord, error) {
				return ensureFloatingIPDelegation(ctx, reopened, grant.ID, resource, principal,
					grant.Method, grant.LeaseDuration)
			}
			ack, err := retry()
			require.ErrorIs(t, err, unix.EIO)
			require.Zero(t, ack)
			admitted, err := findFloatingIPGuestGrant(ctx, reopened, principal, resource, grant.Method)
			require.ErrorIs(t, err, unix.EIO)
			require.Zero(t, admitted)

			failSync = false
			ack, err = retry()
			require.NoError(t, err)
			require.Equal(t, grant, ack)
			admitted, err = findFloatingIPGuestGrant(ctx, reopened, principal, resource, grant.Method)
			require.NoError(t, err)
			require.Equal(t, grant, admitted)
		})
	}
}

func writeFloatingIPPublicationStage(t *testing.T, store *networkStoreUID, dir string, raw []byte) string {
	t.Helper()
	name, fd, err := createNetworkAuthorityTemp(t.Context(), store)
	require.NoError(t, err)
	t.Cleanup(func() {
		if fd >= 0 {
			require.NoError(t, unix.Close(fd))
		}
	})
	require.NoError(t, writeAllNetworkAuthorityRecord(t.Context(), store.deps, fd, raw))
	closeErr := unix.Close(fd)
	fd = -1
	require.NoError(t, closeErr)
	return filepath.Join(dir, name)
}

func TestFloatingIPInventoryIgnoresStageAbortedDuringScan(t *testing.T) {
	for _, timing := range []string{"before open", "after open"} {
		t.Run(timing, func(t *testing.T) {
			fixture, resources := floatingIPStoreFixture(t)
			resource := floatingIPContractRecord()
			require.NoError(t, resources.persist(t.Context(), resource, nil))
			stage := writeFloatingIPPublicationStage(t, resources.owner,
				filepath.Join(filepath.Dir(fixture.recordPath), floatingIPDirectory), []byte("partial"))
			open := resources.owner.deps.openAt2
			resources.owner.deps.openAt2 = func(ctx context.Context, dir int, name string, how *unix.OpenHow) (int, error) {
				if name != filepath.Base(stage) {
					return open(ctx, dir, name, how)
				}
				if timing == "before open" {
					require.NoError(t, os.Remove(stage))
					return open(ctx, dir, name, how)
				}
				fd, err := open(ctx, dir, name, how)
				require.NoError(t, os.Remove(stage))
				return fd, err
			}
			got, err := resources.list(t.Context())
			require.NoError(t, err)
			require.Equal(t, []floatingIPRecord{resource}, got)
			require.NoFileExists(t, stage)
		})
	}
}
