package network

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestManagedNetworkInventoriesRecoverUnpublishedRecordStages(t *testing.T) {
	tests := map[string]func(*testing.T, *networkStoreFixture) error{
		"unrelated create": func(t *testing.T, fixture *networkStoreFixture) error {
			tx := managedNetworkTransaction{storeRoot: fixture.storeRoot, key: networkKey{
				ownerUID: OwnerUID(testOwnerUID + 1), networkID: NetworkID(strings.Repeat("c", 64)),
			}}
			return tx.rejectPrefixOverlap(t.Context(), contractManagedNetworkL3("10.44.5.0/24", "10.44.5.1"))
		},
		"host reset": func(t *testing.T, fixture *networkStoreFixture) error {
			inventory, err := readHostResetNetworkInventory(t.Context(), fixture.storeRoot)
			if err == nil {
				require.Equal(t, map[NetworkID]uint32{NetworkID(testNetworkID): testOwnerUID}, inventory.cancelled)
				require.Empty(t, inventory.removed)
			}
			return err
		},
	}
	for name, scan := range tests {
		t.Run(name, func(t *testing.T) {
			fixture := newNetworkStoreFixture(t)
			dir := filepath.Dir(fixture.recordPath)
			fd, err := openNetworkStoreDirectory(t.Context(), fixture.uid.deps, fixture.uid.stateFD,
				"cancelled", true, fixture.uid.policy)
			require.NoError(t, err)
			cancelled := &networkStoreUID{
				uid:     fixture.uid.uid,
				deps:    fixture.uid.deps,
				policy:  fixture.uid.policy,
				stateFD: fd,
			}
			t.Cleanup(func() { require.NoError(t, cancelled.Release(context.Background())) })

			name, fd, err := createNetworkAuthorityTemp(t.Context(), fixture.uid)
			require.NoError(t, err)
			require.NoError(t, unix.Close(fd)) // Interrupted before writing any live record bytes.
			liveStage := filepath.Join(dir, name)
			require.NoError(t, os.Chmod(liveStage, 0000)) // A restrictive umask can produce this mode.

			raw, err := encodeManagedNetworkCancellationReceipt(fixture.uid.uid, NetworkID(testNetworkID))
			require.NoError(t, err)
			name, fd, err = createNetworkAuthorityTemp(t.Context(), cancelled)
			require.NoError(t, err)
			require.NoError(t, writeAllNetworkAuthorityRecord(t.Context(), cancelled.deps, fd, raw[:len(raw)/2]))
			require.NoError(t, unix.Close(fd))
			cancellationStage := filepath.Join(dir, "cancelled", name)
			cancellationRecord := filepath.Join(dir, "cancelled", testNetworkID+".json")
			require.NoError(t, os.WriteFile(cancellationRecord, raw, 0600))

			require.NoError(t, scan(t, fixture))
			for _, path := range []string{liveStage, cancellationStage, fixture.recordPath} {
				_, err := os.Lstat(path)
				require.ErrorIs(t, err, os.ErrNotExist, path)
			}
			retained, err := os.ReadFile(cancellationRecord)
			require.NoError(t, err)
			require.Equal(t, raw, retained)
		})
	}
}

func TestHostResetNetworkInventoryRetainsUnsafeRecordStages(t *testing.T) {
	stageName := ".mvm-network-0123456789abcdef0123456789abcdef.tmp"
	tests := map[string]struct {
		directory string
		prepare   func(*testing.T, string)
	}{
		"symlink": {prepare: func(t *testing.T, path string) {
			require.NoError(t, os.Symlink("missing", path))
		}},
		"directory": {prepare: func(t *testing.T, path string) {
			require.NoError(t, os.Mkdir(path, 0700))
		}},
		"extra link": {prepare: func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "target")
			require.NoError(t, os.WriteFile(target, nil, 0600))
			require.NoError(t, os.Link(target, path))
		}},
		"unexpected mode": {prepare: func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, nil, 0600))
			require.NoError(t, os.Chmod(path, 0640))
		}},
		"oversized removal plan": {directory: "removing", prepare: func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, make([]byte, maxNetworkAuthorityRecordBytes), 0600))
		}},
		"oversized cancellation": {directory: "cancelled", prepare: func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, make([]byte, maxNetworkAuthorityRecordBytes), 0600))
		}},
		"unsafe topology stage": {directory: "topologies", prepare: func(t *testing.T, path string) {
			require.NoError(t, os.Symlink("missing", path))
		}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			fixture := newNetworkStoreFixture(t)
			dir := filepath.Dir(fixture.recordPath)
			if tc.directory != "" {
				dir = filepath.Join(dir, tc.directory)
				require.NoError(t, os.Mkdir(dir, 0700))
			}
			path := filepath.Join(dir, stageName)
			tc.prepare(t, path)
			_, err := readHostResetNetworkInventory(t.Context(), fixture.storeRoot)
			require.Error(t, err)
			_, err = os.Lstat(path)
			require.NoError(t, err, "unsafe and unrelated stages must be retained")
		})
	}
}

func TestManagedNetworkInventoryRejectsReplacedRecordStage(t *testing.T) {
	fixture := newNetworkStoreFixture(t)
	name, fd, err := createNetworkAuthorityTemp(t.Context(), fixture.uid)
	require.NoError(t, err)
	require.NoError(t, unix.Close(fd))
	path := filepath.Join(filepath.Dir(fixture.recordPath), name)
	count := 0
	openAt2 := fixture.storeRoot.deps.openAt2
	fixture.storeRoot.deps.openAt2 = func(ctx context.Context, parent int, leaf string, how *unix.OpenHow) (int, error) {
		if leaf == name {
			count++
			if count == 2 {
				if err := os.Remove(path); err != nil {
					return -1, err
				}
				if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
					return -1, err
				}
			}
		}
		return openAt2(ctx, parent, leaf, how)
	}

	tx := managedNetworkTransaction{storeRoot: fixture.storeRoot}
	err = tx.rejectPrefixOverlap(t.Context(), contractManagedNetworkL3("10.44.5.0/24", "10.44.5.1"))
	require.ErrorContains(t, err, "unpublished managed network stage changed before cleanup")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "replacement", string(raw))
}

func TestManagedNetworkInventoryRejectsUnknownStageNames(t *testing.T) {
	fixture := newNetworkStoreFixture(t)
	name := ".mvm-network-0123456789ABCDEF0123456789abcdef.tmp"
	dir := filepath.Join(filepath.Dir(fixture.recordPath), "cancelled")
	require.NoError(t, os.Mkdir(dir, 0700))
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, nil, 0600))

	tx := managedNetworkTransaction{storeRoot: fixture.storeRoot}
	err := tx.rejectPrefixOverlap(t.Context(), contractManagedNetworkL3("10.44.5.0/24", "10.44.5.1"))
	require.ErrorContains(t, err, "incomplete or unknown state")
	_, err = os.Lstat(path)
	require.NoError(t, err)
}

func TestHostResetRecoversOnlyUnpublishedRemovalPlans(t *testing.T) {
	for _, leaf := range []string{"", testNetworkID + ".json", ".mvm-network-unknown.tmp"} {
		t.Run("additional entry "+leaf, func(t *testing.T) {
			fixture := newNetworkStoreFixture(t)
			dir := filepath.Join(filepath.Dir(fixture.recordPath), "removing")
			require.NoError(t, os.Mkdir(dir, 0700))
			stage := filepath.Join(dir, ".mvm-network-0123456789abcdef0123456789abcdef.tmp")
			require.NoError(t, os.WriteFile(stage, []byte(`{"schema":`), 0600))
			if leaf != "" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, leaf), []byte("pending"), 0600))
			}
			_, err := readHostResetNetworkInventory(t.Context(), fixture.storeRoot)
			if leaf != "" {
				require.Error(t, err)
				require.FileExists(t, stage)
				require.FileExists(t, filepath.Join(dir, leaf))
				return
			}
			require.NoError(t, err)
			require.NoFileExists(t, stage)
		})
	}
}
