package jailer

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/authorityfs"
	"mvmctl/internal/lib/privilegedwire"
	"mvmctl/pkg/errs"
)

func TestRuntimeOwnerInventoryLargeInactiveSet(t *testing.T) {
	t.Parallel()
	// Each old per-record observation encoded to at least 60 bytes plus its separator.
	// This admitted inventory exceeded the prior 64 KiB response even with no running VMs.
	records := make([]instanceRecord, 1100)
	for index := range records {
		record := runtimeStatusCleanedRecord()
		record.vmID = fmt.Sprintf("%032x", index+1)
		if index%2 == 0 {
			record.retirement = instanceRetirementComplete
			record.stoppedRelease = releaseIdentity{}
		}
		records[index] = record
	}
	f := newRuntimeStatusFixture(t, records...)
	caller := testInstanceCaller()
	server := &RuntimeOwnerInventoryServer{authority: f.authority}
	observe := func(ctx context.Context, request RuntimeOwnerInventoryRequest) (RuntimeOwnerInventoryResult, error) {
		return server.observeWithDeps(ctx, RuntimeStatusCaller{UID: caller.uid, GID: caller.gid}, request,
			f.recovery, f.identity)
	}
	running, err := readRuntimeOwnerInventory(t.Context(), observe)
	require.NoError(t, err)
	assert.Empty(t, running)
	assert.Empty(t, f.opened, "stopped and retired records cannot supply a PID")

	// An unresolved record beyond the previous frame limit still blocks a negative preflight.
	launching := testLaunchingInstanceRecord()
	launching.vmID = "ffffffffffffffffffffffffffffffff"
	f.writeRecord(t, launching)
	running, err = readRuntimeOwnerInventory(t.Context(), observe)
	require.ErrorContains(t, err, "requires lifecycle reconciliation")
	assert.Nil(t, running)
}

func TestRuntimeOwnerInventoryRunningPages(t *testing.T) {
	t.Parallel()
	records := make([]instanceRecord, runtimeOwnerInventoryPageSize+1)
	want := make([]string, len(records))
	for index := range records {
		record := testActiveInstanceRecord(false)
		record.vmID = fmt.Sprintf("%032x", index+1)
		record.launch.process.pid = 10000 + index
		records[index] = record
		want[index] = record.vmID
	}
	foreign := testActiveInstanceRecord(false)
	foreign.ownerUID++
	foreign.vmID = "fffffffffffffffffffffffffffffffd"
	foreign.launch.process.pid = 9000
	f := newRuntimeStatusFixture(t, append(records, foreign)...)
	caller := testInstanceCaller()
	server := &RuntimeOwnerInventoryServer{authority: f.authority}
	requests := 0
	observe := func(ctx context.Context, request RuntimeOwnerInventoryRequest) (RuntimeOwnerInventoryResult, error) {
		requests++
		page, err := server.observeWithDeps(ctx, RuntimeStatusCaller{UID: caller.uid, GID: caller.gid}, request,
			f.recovery, f.identity)
		if err != nil {
			return page, err
		}
		var frame bytes.Buffer
		require.NoError(t, privilegedwire.EncodeSuccess(ctx, &frame, RuntimeOwnerInventoryAction, page))
		decoded, err := privilegedwire.DecodeResponse[RuntimeOwnerInventoryResult](
			ctx, &frame, RuntimeOwnerInventoryAction)
		require.NoError(t, err)
		return decoded.Result(), nil
	}
	running, err := readRuntimeOwnerInventory(t.Context(), observe)
	require.NoError(t, err)
	assert.Equal(t, want, running)
	assert.Equal(t, 2, requests)
	assert.NotContains(t, f.opened, foreign.launch.process.pid)

	// A PID that exits behind the cursor changes the digest, even when the tail of the result is unchanged.
	first, err := observe(t.Context(), RuntimeOwnerInventoryRequest{})
	require.NoError(t, err)
	require.True(t, first.More)
	next := RuntimeOwnerInventoryRequest{AfterVMID: first.VMIDs[len(first.VMIDs)-1], Digest: first.Digest}
	f.alive[records[0].launch.process.pid] = false
	page, err := observe(t.Context(), next)
	require.ErrorContains(t, err, "running VM inventory changed")
	assert.Nil(t, page.VMIDs)

	// A failed process read behind the cursor still refuses continuation and returns no evidence.
	f.recovery.pidfdOpen = func(context.Context, int) (int, error) { return -1, unix.EPERM }
	page, err = observe(t.Context(), next)
	require.ErrorContains(t, err, "open runtime status pidfd")
	assert.Nil(t, page.VMIDs)
}

func TestRuntimeOwnerInventoryRejectsPublicationWhileWaiting(t *testing.T) {
	t.Parallel()
	f := newRuntimeStatusFixture(t, runtimeStatusCleanedRecord())
	caller := testInstanceCaller()
	held, err := f.authority.lockObservedInstance(t.Context(), caller, testVMID)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, held.Release(context.WithoutCancel(t.Context()))) })
	key, err := authorityfs.NewVMKey(testVMID)
	require.NoError(t, err)
	waitObserved := f.tree.vmWaitObserved(t, caller.uid, key)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type observation struct {
		page RuntimeOwnerInventoryResult
		err  error
	}
	observed := make(chan observation, 1)
	go func() {
		server := &RuntimeOwnerInventoryServer{authority: f.authority}
		page, err := server.observeWithDeps(ctx, RuntimeStatusCaller{UID: caller.uid, GID: caller.gid},
			RuntimeOwnerInventoryRequest{}, f.recovery, f.identity)
		observed <- observation{page: page, err: err}
	}()
	select {
	case <-waitObserved:
	case <-ctx.Done():
		t.Fatal("inventory never reached the contended VM lock")
	}

	publisher, err := f.tree.openJailer(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, publisher.Release(context.WithoutCancel(t.Context()))) })
	index, err := publisher.acquireIndex(ctx)
	require.NoError(t, err, "inventory must not retain the index while waiting")
	t.Cleanup(func() { assert.NoError(t, index.Release(context.WithoutCancel(t.Context()))) })
	published := testLaunchingInstanceRecord()
	published.vmID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	f.writeRecord(t, published)
	require.NoError(t, index.Release(ctx))
	require.NoError(t, held.Release(ctx))

	got := <-observed
	require.ErrorContains(t, got.err, "VM inventory changed")
	assert.Equal(t, errs.ClassRetryable, errs.AsDomainError(got.err).Class)
	assert.Empty(t, got.page.Digest)
	assert.Nil(t, got.page.VMIDs)
}

func TestRuntimeOwnerInventoryClientDiscardsPartialResults(t *testing.T) {
	t.Parallel()
	ids := make([]string, runtimeOwnerInventoryPageSize+2)
	for index := range ids {
		ids[index] = fmt.Sprintf("%032x", index+1)
	}
	digest := runtimeOwnerInventoryDigest(ids)
	first := RuntimeOwnerInventoryResult{VMIDs: ids[:runtimeOwnerInventoryPageSize], Digest: digest, More: true}
	tests := map[string]struct {
		page RuntimeOwnerInventoryResult
		want string
	}{
		"missing entire tail": {RuntimeOwnerInventoryResult{VMIDs: []string{}, Digest: digest}, "incomplete"},
		"missing final ID": {RuntimeOwnerInventoryResult{VMIDs: ids[runtimeOwnerInventoryPageSize : len(ids)-1],
			Digest: digest}, "response is incomplete"},
		"repeated page": {first, "not canonical and advancing"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			running, err := readRuntimeOwnerInventory(t.Context(),
				func(_ context.Context, request RuntimeOwnerInventoryRequest) (RuntimeOwnerInventoryResult, error) {
					if request.AfterVMID == "" {
						return first, nil
					}
					assert.Equal(t, ids[runtimeOwnerInventoryPageSize-1], request.AfterVMID)
					assert.Equal(t, digest, request.Digest)
					return tc.page, nil
				})
			require.ErrorContains(t, err, tc.want)
			assert.Nil(t, running)
		})
	}
}
