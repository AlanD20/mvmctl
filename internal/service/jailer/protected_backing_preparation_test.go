package jailer

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const mutableBackingTestBytes = "independent first protected backing"

type mutableBackingPublicationFixture struct {
	*kernelLineageFixture
	kind, id                           string
	source, directory, logical, record string
	size                               uint64
	snapshot                           int
}

func newMutableBackingPublicationFixture(
	t *testing.T, kind string, snapshot bool,
) *mutableBackingPublicationFixture {
	t.Helper()
	f := &mutableBackingPublicationFixture{
		kernelLineageFixture: newKernelLineageFixture(t),
		kind:                 kind, id: testVMID, size: uint64(len(mutableBackingTestBytes)), snapshot: -1,
	}
	var leaf string
	switch kind {
	case protectedBackingRootfs:
		leaf = filepath.Join("vms", f.id, "rootfs.img")
		f.size = managedVMRootfsMinBytes
	case protectedBackingCloudInit:
		leaf = filepath.Join("vms", f.id, "cloud-init.iso")
	case protectedBackingVolume:
		f.id = "abababababababababababababababababababababababababababababababab"
		leaf = filepath.Join("volumes", f.id+".raw")
		f.size = 512
	}
	f.source = filepath.Join(f.paths[0], leaf)
	if snapshot {
		f.source = filepath.Join(f.root, "snapshot-artifact")
	}
	parent := filepath.Dir(f.source)
	require.NoError(t, os.MkdirAll(parent, 0700))
	require.NoError(t, os.WriteFile(f.source, []byte(mutableBackingTestBytes), 0600))
	require.NoError(t, os.Truncate(f.source, int64(f.size)))
	if snapshot {
		require.NoError(t, os.Chmod(f.source, 0400))
		fd, err := unix.Open(f.source, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, unix.Close(fd)) })
		f.snapshot = fd
	} else {
		for directory := parent; directory != f.paths[0]; directory = filepath.Dir(directory) {
			require.NoError(t, os.Chown(directory, 1000, 1000))
		}
		require.NoError(t, os.Chown(f.source, 1000, 1000))
	}
	f.directory = filepath.Join(f.paths[0], protectedBackingDirectory, f.kind, f.id)
	f.logical = filepath.Join(f.owner, "logical", f.kind, f.id, "logical.json")
	f.record = filepath.Join(f.anchors[0], f.kind, f.id, "record.json")
	return f
}

func (f *mutableBackingPublicationFixture) protect(t *testing.T, ctx context.Context) (*protectedBackingLease, error) {
	t.Helper()
	owner, anchor := openProtectedBranchTestFD(t, f.owner), openProtectedBranchTestFD(t, f.anchors[0])
	return protectBackingInAnchor(
		ctx, f.caches[0], f.kind, f.id, f.size, true, f.snapshot, false, anchor, []int{owner, anchor},
	)
}

type mutableBackingPublicationInterruption struct {
	context.Context
	cancel context.CancelFunc
	stop   func() bool
}

func (ctx mutableBackingPublicationInterruption) Err() error {
	if ctx.Context.Err() == nil && ctx.stop() {
		ctx.cancel()
	}
	return ctx.Context.Err()
}

func (f *mutableBackingPublicationFixture) interrupt(t *testing.T, checkpoint string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lease, err := f.protect(t, mutableBackingPublicationInterruption{
		Context: ctx, cancel: cancel, stop: func() bool {
			switch checkpoint {
			case "before reservation":
				_, err := os.Stat(filepath.Dir(f.directory))
				return err == nil
			case "reservation":
				data, err := os.ReadFile(f.logical)
				if err != nil {
					return false
				}
				var selector protectedLogicalRecord
				return json.Unmarshal(data, &selector) == nil && selector.Mutable != nil
			case "directory":
				_, err := os.Stat(f.directory)
				return err == nil
			case "copying":
				_, err := os.Stat(f.record)
				return err == nil
			case "initialization":
				data, err := os.ReadFile(f.logical)
				if err != nil {
					return false
				}
				var selector protectedLogicalRecord
				return json.Unmarshal(data, &selector) == nil && selector.Initialized
			}
			return false
		},
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, lease)
}

func TestMutableBackingReplaysFirstPublication(t *testing.T) {
	for _, row := range []struct {
		kind, checkpoint string
		snapshot         bool
	}{
		{kind: protectedBackingCloudInit, checkpoint: "before reservation"},
		{kind: protectedBackingRootfs, checkpoint: "reservation"},
		{kind: protectedBackingVolume, checkpoint: "directory"},
		{kind: protectedBackingCloudInit, checkpoint: "copying"},
		{kind: protectedBackingRootfs, checkpoint: "initialization", snapshot: true},
	} {
		t.Run(row.kind+"/"+row.checkpoint, func(t *testing.T) {
			f := newMutableBackingPublicationFixture(t, row.kind, row.snapshot)
			f.interrupt(t, row.checkpoint)
			lease, err := f.protect(t, t.Context())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, lease.Release(t.Context())) })
			backing, err := lease.Binding(t.Context())
			require.NoError(t, err)
			assert.Equal(t, f.size, backing.bytes)
			assert.Equal(t, row.snapshot, lease.record.SnapshotSource)
			var source unix.Stat_t
			require.NoError(t, unix.Stat(f.source, &source))
			assert.NotEqual(t, source.Ino, backing.identity.inode)
			file, err := os.Open(filepath.Join(f.directory, "disk"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, file.Close()) })
			got := make([]byte, len(mutableBackingTestBytes))
			_, err = io.ReadFull(file, got)
			require.NoError(t, err)
			assert.Equal(t, mutableBackingTestBytes, string(got))
		})
	}
}

func TestMutableBackingPreparationRejectsReplacementSource(t *testing.T) {
	f := newMutableBackingPublicationFixture(t, protectedBackingVolume, false)
	f.interrupt(t, "reservation")
	owner, anchor := openProtectedBranchTestFD(t, f.owner), openProtectedBranchTestFD(t, f.anchors[0])
	lease, found, err := lookupProtectedBackingInAnchor(
		t.Context(), f.caches[0], f.kind, f.id, anchor, []int{owner, anchor}, nil,
	)
	require.Error(t, err)
	assert.True(t, found)
	assert.Nil(t, lease)
	original, err := os.ReadFile(f.source)
	require.NoError(t, err)
	require.NoError(t, os.Rename(f.source, f.source+".original"))
	require.NoError(t, os.WriteFile(f.source, original, 0600))
	require.NoError(t, os.Chown(f.source, 1000, 1000))

	lease, err = f.protect(t, t.Context())
	assert.Error(t, err)
	assert.Nil(t, lease)
	assert.NoDirExists(t, f.directory)
	assert.NoFileExists(t, f.record)
}

func TestMutableBackingPreparationRetiresOnlyExactTarget(t *testing.T) {
	for _, checkpoint := range []string{"reservation", "copying"} {
		t.Run(checkpoint, func(t *testing.T) {
			f := newMutableBackingPublicationFixture(t, protectedBackingCloudInit, false)
			policy := instanceAuthorityPolicy{rootPath: f.root}
			require.NoError(t, prepareProtectedVMGrantInventory(t.Context(), policy, 1000))
			f.interrupt(t, checkpoint)
			assert.NoError(
				t,
				requireProtectedVMGrantsAbsent(t.Context(), policy, 1000, inventoryTestVM, inventoryTestUID),
			)
			entries, err := inventoryProtectedVMBackings(t.Context(), policy, 1000, f.id, 0)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.True(t, entries[0].preparation)
			assert.Equal(t, f.id, entries[0].binding.logicalID)

			// Retirement does not require opening the original staging source.
			require.NoError(t, os.Rename(f.source, f.source+".retained"))
			cachePolicy := managedCachePolicy{rootPath: f.root}
			cancellation, err := openProtectedImportCancellation(
				t.Context(), cachePolicy, f.caches[0], f.kind, f.id,
			)
			require.NoError(t, err)
			cancelErr := cancellation.cancel(t.Context(), productionProtectedImportCancellationDeps())
			require.NoError(t, closeProtectedFDs(cancellation.retained))
			require.NoError(t, cancelErr)
			entries, err = inventoryProtectedVMBackings(t.Context(), policy, 1000, f.id, 0)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			assert.Equal(t, "removed", entries[0].record.Phase)
			assert.False(t, entries[0].preparation)
			names, err := os.ReadDir(f.directory)
			require.NoError(t, err)
			assert.Empty(t, names)
			retained, err := os.ReadFile(f.source + ".retained")
			require.NoError(t, err)
			assert.Equal(t, mutableBackingTestBytes, string(retained))
		})
	}
}

func TestMutableBackingPreparationPreservesReplacedDataDirectory(t *testing.T) {
	f := newMutableBackingPublicationFixture(t, protectedBackingCloudInit, false)
	f.interrupt(t, "copying")
	require.NoError(t, os.Rename(f.directory, f.directory+".original"))
	require.NoError(t, os.Mkdir(f.directory, 0700))
	unexpected := filepath.Join(f.directory, "foreign")
	require.NoError(t, os.WriteFile(unexpected, []byte("retain this file"), 0600))

	cancellation, err := openProtectedImportCancellation(
		t.Context(), managedCachePolicy{rootPath: f.root}, f.caches[0], f.kind, f.id,
	)
	assert.Error(t, err)
	assert.Nil(t, cancellation)
	data, err := os.ReadFile(unexpected)
	require.NoError(t, err)
	assert.Equal(t, "retain this file", string(data))
}
