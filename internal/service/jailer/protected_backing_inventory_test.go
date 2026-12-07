package jailer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const inventoryTestVM = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const inventoryOtherVM = "cccccccccccccccccccccccccccccccc"
const inventoryTestUID = 65536

type inventoryPublicationContext struct {
	context.Context
	publish func()
}

func (ctx *inventoryPublicationContext) Done() <-chan struct{} {
	if ctx.publish != nil {
		publish := ctx.publish
		ctx.publish = nil
		publish()
	}
	return ctx.Context.Done()
}

func TestProtectedVMGrantInventoryReobservesFirstPublication(t *testing.T) {
	f := newKernelLineageFixture(t)
	policy := instanceAuthorityPolicy{rootPath: f.root}
	require.NoError(t, prepareProtectedVMGrantInventory(t.Context(), policy, 1000))
	require.NoError(t, os.Mkdir(f.logicalPath(), 0700))
	logical := openProtectedBranchTestFD(t, f.logicalPath())
	t.Cleanup(func() { require.NoError(t, unix.Close(logical)) })
	lock, err := acquireProtectedLock(t.Context(), logical)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(lock)) })

	// Complete selector publication when the census first waits, while the publisher
	// still retains its logical lock for the rest of the unrelated import.
	ctx := &inventoryPublicationContext{Context: t.Context(), publish: func() {
		require.NoError(t, writeProtectedRecord(t.Context(), logical, "logical.json", protectedLogicalRecord{
			Version: 2, Owner: 1000, Kind: "kernel", ID: lineageTestKernelID,
			Cache: protectedCacheIdentity(f.caches[0].identity), Kernel: &protectedKernelLineage{},
		}))
	}}
	assert.NoError(t, requireProtectedVMGrantsAbsent(ctx, policy, 1000, inventoryTestVM, inventoryTestUID))
}

func TestProtectedVMGrantInventoryRetainsDependencyOnContendedBacking(t *testing.T) {
	f := newKernelLineageFixture(t)
	policy := instanceAuthorityPolicy{rootPath: f.root}
	require.NoError(t, prepareProtectedVMGrantInventory(t.Context(), policy, 1000))
	lease, err := f.importKernel(t, t.Context(), 0, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lease.Release(t.Context())) })
	require.NoError(t, lease.Grant(t.Context(), inventoryOtherVM, inventoryTestUID+1, vmVolumeReadOnly))

	t.Run("unrelated grant", func(t *testing.T) {
		assert.NoError(t, requireProtectedVMGrantsAbsent(t.Context(), policy, 1000, inventoryTestVM, inventoryTestUID))
	})
	t.Run("execution UID match", func(t *testing.T) {
		assert.ErrorIs(t, requireProtectedVMGrantsAbsent(t.Context(), policy, 1000, inventoryTestVM,
			inventoryTestUID+1), unix.EWOULDBLOCK)
	})
	t.Run("pending VM grant", func(t *testing.T) {
		pending := lease.record
		pending.Phase = "acl"
		pending.NextReferences = []protectedBackingReference{{VMID: inventoryTestVM, ExecutionUID: inventoryTestUID}}
		require.NoError(t, writeProtectedRecord(t.Context(), lease.metadataFD, "record.json", pending))
		assert.ErrorIs(t, requireProtectedVMGrantsAbsent(t.Context(), policy, 1000, inventoryTestVM,
			inventoryTestUID), unix.EWOULDBLOCK)
	})
}

func TestProtectedVMGrantInventoryRefusesMissingInitializedAuthority(t *testing.T) {
	f := newKernelLineageFixture(t)
	policy := instanceAuthorityPolicy{rootPath: f.root}
	require.NoError(t, prepareProtectedVMGrantInventory(t.Context(), policy, 1000))
	lease, err := f.importKernel(t, t.Context(), 0, true)
	require.NoError(t, err)
	require.NoError(t, lease.Release(t.Context()))
	record := filepath.Join(f.anchors[0], "kernel", lineageTestKernelID, "record.json")
	require.NoError(t, os.Rename(record, filepath.Join(f.root, "retained-record")))

	assert.ErrorIs(t, requireProtectedVMGrantsAbsent(t.Context(), policy, 1000, inventoryTestVM,
		inventoryTestUID), unix.ENOENT)
}
