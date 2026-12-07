package network

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/pkg/errs"
)

func TestFloatingIPReservationEffectsRequireDurablePublication(t *testing.T) {
	fixture, initial := floatingIPStoreFixture(t)
	ctx := t.Context()
	want := floatingIPContractRecord()
	sync := initial.owner.deps.fsync
	initial.owner.deps.fsync = func(ctx context.Context, fd int) error {
		if fd == initial.owner.stateFD {
			return unix.EIO
		}
		return sync(ctx, fd)
	}
	require.ErrorIs(t, initial.persist(ctx, want, nil), unix.EIO)
	require.NoError(t, initial.release(ctx))

	directory := filepath.Join(filepath.Dir(fixture.recordPath), floatingIPDirectory)
	path := filepath.Join(directory, want.ID+".json")
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	reopened, err := openFloatingIPStore(ctx, fixture.uid, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.release(context.Background())) })
	visible, _, _, found, err := reopened.read(ctx, want.ID)
	require.NoError(t, err)
	require.True(t, found)
	if diff := cmp.Diff(want, visible); diff != "" {
		t.Fatalf("visible reservation (-want +got):\n%s", diff)
	}
	var directoryStat unix.Stat_t
	require.NoError(t, unix.Stat(directory, &directoryStat))

	network := fixture.record
	network.configuration = &managedNetworkConfiguration{
		l3: contractManagedNetworkL3("10.10.0.0/24", "10.10.0.1"),
	}
	tx := &managedNetworkTransaction{
		key:   networkKey{ownerUID: OwnerUID(want.OwnerUID), networkID: NetworkID(want.NetworkID)},
		store: fixture.uid, record: network,
	}
	tests := map[string]func(int, unix.Stat_t) bool{
		"record": func(_ int, stat unix.Stat_t) bool {
			return stat.Mode&unix.S_IFMT == unix.S_IFREG
		},
		"publication directory": func(_ int, stat unix.Stat_t) bool {
			return stat.Dev == directoryStat.Dev && stat.Ino == directoryStat.Ino
		},
		"owner directory": func(fd int, _ unix.Stat_t) bool {
			return fd == fixture.uid.stateFD
		},
		"authority directory": func(fd int, _ unix.Stat_t) bool {
			return fd == fixture.storeRoot.stateFD
		},
	}
	for name, reject := range tests {
		t.Run(name, func(t *testing.T) {
			fault := func(ctx context.Context, fd int) error {
				var stat unix.Stat_t
				if err := unix.Fstat(fd, &stat); err != nil {
					return err
				}
				if reject(fd, stat) {
					return unix.EIO
				}
				return sync(ctx, fd)
			}
			reopened.owner.deps.fsync = fault
			fixture.uid.deps.fsync = fault
			fixture.storeRoot.deps.fsync = fault
			t.Cleanup(func() {
				reopened.owner.deps.fsync = sync
				fixture.uid.deps.fsync = sync
				fixture.storeRoot.deps.fsync = sync
			})
			// A missing firewall lease makes reaching the dependent effect fail for a different reason.
			result, err := tx.finishFloatingIPCreation(ctx, reopened, visible)
			require.ErrorIs(t, err, unix.EIO)
			require.Equal(t, FloatingIPResult{}, result)
			require.ErrorIs(t, tx.projectNetworkAndFloatingIPReservations(ctx), unix.EIO)
			recovered, err := recoverFloatingIPOwnership(ctx, tx, reopened, visible)
			require.ErrorIs(t, err, unix.EIO)
			require.Equal(t, visible, recovered)
		})
	}

	t.Run("identical bytes on a replacement inode", func(t *testing.T) {
		replacement := filepath.Join(t.TempDir(), "replacement.json")
		require.NoError(t, os.WriteFile(replacement, before, 0600))
		fixture.uid.deps.fsync = func(ctx context.Context, fd int) error {
			require.NoError(t, os.Rename(replacement, path))
			return sync(ctx, fd)
		}
		t.Cleanup(func() { fixture.uid.deps.fsync = sync })
		_, err := tx.finishFloatingIPCreation(ctx, reopened, visible)
		require.Error(t, err)
		assertNetworkAuthorityErrorClass(t, err, errs.ClassInternal)
	})

	require.NoError(t, reopened.seal(ctx, want))
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, before, after)
}
