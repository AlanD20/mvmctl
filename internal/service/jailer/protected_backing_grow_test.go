package jailer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestProtectedBackingGrowthSealsReplayBeforeAdmittingBytes(t *testing.T) {
	// Rationale: A visible rename or target-sized inode can survive an operation whose sync failed.
	for _, kind := range []string{protectedBackingRootfs, protectedBackingVolume} {
		t.Run(kind, func(t *testing.T) {
			f := newProtectedCacheCleanupFixture(t)
			ready := f.objects[kind]
			path := filepath.Join(f.cachePath, protectedBackingDirectory, kind, ready.ID, "disk")
			base := int64(4096)
			if kind == protectedBackingRootfs {
				base = int64(managedVMRootfsMinBytes)
			}
			target := base + 4096
			require.NoError(t, os.WriteFile(path, []byte("original bytes"), 0600))
			require.NoError(t, os.Truncate(path, base))
			fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
			require.NoError(t, err)
			require.NoError(t, setProtectedACL(t.Context(), fd, nil))
			ready.Backing, err = protectedIdentity(fd)
			require.NoError(t, err)
			require.NoError(t, unix.Close(fd))
			ready.Phase = "ready"
			f.writeObject(t, kind, ready)
			reopen := func(bytes uint64) (*protectedBackingLease, error) {
				owner := openProtectedBranchTestFD(t, f.ownerPath)
				anchor := openProtectedBranchTestFD(t, f.anchorPath)
				return protectBackingInAnchor(
					t.Context(), f.cache, kind, ready.ID, bytes, false, -1, false, anchor, []int{owner, anchor},
				)
			}
			lease, err := reopen(uint64(base))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, lease.Release(t.Context())) })
			deps := realProtectedBackingGrowthDeps()
			fault := errors.New("injected growth durability failure")
			write := deps.writeRecord
			deps.writeRecord = func(ctx context.Context, dir int, leaf string, record protectedBackingRecord) error {
				require.Equal(t, "growing", record.Phase)
				require.NoError(t, write(ctx, dir, leaf, record))
				return fault
			}
			require.ErrorIs(t, lease.grow(t.Context(), uint64(target), deps), fault)
			_, err = lease.Binding(t.Context())
			require.Error(t, err)
			require.NoError(t, lease.Release(t.Context()))

			readDisk := func(size int64) {
				t.Helper()
				var stat unix.Stat_t
				require.NoError(t, unix.Lstat(path, &stat))
				assert.Equal(t, protectedBackingIdentity{
					Device: ready.Backing.Device, Inode: ready.Backing.Inode, Size: size,
				}, protectedBackingIdentity{Device: uint64(stat.Dev), Inode: stat.Ino, Size: stat.Size})
			}
			readDisk(base)

			replay := func(phase string, deps protectedBackingGrowthDeps) {
				t.Helper()
				metadata := openProtectedBranchTestFD(t, filepath.Join(f.anchorPath, kind, ready.ID))
				directory := openProtectedBranchTestFD(t, filepath.Dir(path))
				disk, err := openProtectedFile(t.Context(), directory, "disk", unix.O_RDWR)
				require.NoError(t, err)
				lock, err := acquireProtectedLock(t.Context(), metadata)
				require.NoError(t, err)
				fresh := &protectedBackingLease{
					fd: disk, directoryFD: directory, metadataFD: metadata, lockFD: lock,
					retained: []int{metadata, directory, disk, lock},
				}
				defer func() { require.NoError(t, fresh.Release(t.Context())) }()
				require.NoError(t, readProtectedRecord(t.Context(), metadata, "record.json", &fresh.record))
				assert.Equal(t, phase, fresh.record.Phase)
				assert.True(t, sameProtectedNode(ready.Backing, fresh.record.Backing))
				require.ErrorIs(t, fresh.admitDiskWithGrowth(t.Context(), deps), fault)
			}

			deps = realProtectedBackingGrowthDeps()
			deps.sealRecord = func(context.Context, int) error { return fault }
			replay("growing", deps)
			readDisk(base)

			deps = realProtectedBackingGrowthDeps()
			deps.syncBacking = func(context.Context, int) error { return fault }
			replay("growing", deps)
			readDisk(target)

			deps = realProtectedBackingGrowthDeps()
			deps.writeRecord = func(ctx context.Context, dir int, leaf string, record protectedBackingRecord) error {
				require.Equal(t, "ready", record.Phase)
				require.Equal(t, target, record.Backing.Size)
				require.NoError(t, write(ctx, dir, leaf, record))
				return fault
			}
			replay("growing", deps)
			deps = realProtectedBackingGrowthDeps()
			deps.sealRecord = func(context.Context, int) error { return fault }
			replay("ready", deps)

			fresh, err := reopen(uint64(target))
			require.NoError(t, err)
			defer func() { require.NoError(t, fresh.Release(t.Context())) }()
			binding, err := fresh.Binding(t.Context())
			require.NoError(t, err)
			assert.Equal(t, uint64(target), binding.bytes)
			assert.Equal(t, ready.Backing.Inode, binding.identity.inode)
			deps = realProtectedBackingGrowthDeps()
			deps.writeRecord = func(context.Context, int, string, protectedBackingRecord) error {
				t.Error("same-target retry must not publish a second growth transition")
				return fault
			}
			require.NoError(t, fresh.grow(t.Context(), uint64(target), deps))
			require.Error(t, fresh.Grow(t.Context(), uint64(base)))
			readDisk(target)
		})
	}
}

func TestProtectedBackingGrowthRejectsUnadmittedRecovery(t *testing.T) {
	// Rationale: A journal never authorizes resizing the wrong file or a file retained by a VM.
	for _, conflict := range []string{"writer", "replacement", "unrecorded extent"} {
		t.Run(conflict, func(t *testing.T) {
			f := newProtectedCacheCleanupFixture(t)
			record := f.objects[protectedBackingVolume]
			path := filepath.Join(f.cachePath, protectedBackingDirectory, record.Kind, record.ID, "disk")
			require.NoError(t, os.WriteFile(path, []byte("data"), 0600))
			fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC, 0)
			require.NoError(t, err)
			record.Backing, err = protectedIdentity(fd)
			require.NoError(t, err)
			record.Phase, record.GrowBytes = "growing", 16
			if conflict == "writer" {
				record.References = []protectedBackingReference{{VMID: testVMID, ExecutionUID: 2000, Writable: true}}
			}
			require.NoError(t, setProtectedACL(t.Context(), fd, record.References))
			require.NoError(t, unix.Close(fd))
			f.writeObject(t, record.Kind, record)
			switch conflict {
			case "replacement":
				require.NoError(t, os.Rename(path, path+".old"))
				require.NoError(t, os.WriteFile(path, []byte("keep"), 0600))
			case "unrecorded extent":
				require.NoError(t, os.Truncate(path, 8))
			}
			before := protectedCacheTestTree(t, f.root)
			owner := openProtectedBranchTestFD(t, f.ownerPath)
			anchor := openProtectedBranchTestFD(t, f.anchorPath)
			lease, err := protectBackingInAnchor(
				t.Context(), f.cache, record.Kind, record.ID, 0, false, -1, false, anchor, []int{owner, anchor},
			)
			require.Error(t, err)
			require.Nil(t, lease)
			assert.Equal(t, before, protectedCacheTestTree(t, f.root))
		})
	}
}

func TestInitialRawVolumeGrowthRetriesFileSyncAtTarget(t *testing.T) {
	// Rationale: The raw inode may expose its new size despite a failed file sync.
	f := newProtectedInitialVolumeFixture(t, false)
	raw, err := f.storage.openInitialRaw(t.Context(), f.input.ID, true)
	require.NoError(t, err)
	original := raw.identity
	const target uint64 = 4096
	require.Less(t, original.size, target)
	_, err = raw.grow(t.Context(), f.storage.cache, target+1, syncGrownBacking)
	require.Error(t, err)
	initial, err := os.Stat(f.rawPath)
	require.NoError(t, err)
	assert.Equal(t, int64(original.size), initial.Size())
	fault := errors.New("injected raw volume file sync failure")
	failSync := func(_ context.Context, fd int) error {
		pinned, err := protectedIdentity(fd)
		require.NoError(t, err)
		assert.Equal(t, original.inode, pinned.Inode)
		assert.Equal(t, int64(target), pinned.Size)
		return fault
	}
	_, err = raw.grow(t.Context(), f.storage.cache, target, failSync)
	require.ErrorIs(t, err, fault)
	require.NoError(t, raw.Release())

	fresh, err := f.storage.openInitialRaw(t.Context(), f.input.ID, true)
	require.NoError(t, err)
	defer func() { require.NoError(t, fresh.Release()) }()
	_, err = fresh.grow(t.Context(), f.storage.cache, target, failSync)
	require.ErrorIs(t, err, fault)
	result, err := fresh.grow(t.Context(), f.storage.cache, target, syncGrownBacking)
	require.NoError(t, err)
	assert.Equal(t, f.input.ID, result.VolumeID)
	assert.Equal(t, target, result.LogicalBytes)
	assert.False(t, result.Protected)
}
