package jailer

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestExecutionIdentityStoreReopenSealsVisibleTransitions(t *testing.T) {
	t.Parallel()
	for _, transition := range []struct {
		before string
		after  string
	}{
		{executionIdentityPending, executionIdentityReady},
		{executionIdentityReady, executionIdentityRetiring},
		{executionIdentityRetiring, executionIdentityRetired},
	} {
		t.Run(transition.after, func(t *testing.T) {
			ctx := t.Context()
			root := prepareInstanceAuthorityTestRoot(t)
			policy := testInstanceAuthorityPolicy(root)
			deps := realInstanceAuthorityDeps()
			store, err := openExecutionIdentityStoreWithDeps(ctx, deps, policy, true)
			require.NoError(t, err)
			name, err := executionIdentityAccountName(testVMID)
			require.NoError(t, err)
			uid, gid := uint32(2000), uint32(2001)
			predecessor := executionIdentityRecord{
				Schema: 1, OwnerUID: 1000, VMID: testVMID, Name: name, Nonce: strings.Repeat("b", 32),
				Phase: transition.before,
			}
			if transition.before != executionIdentityPending {
				predecessor.UID, predecessor.GID = &uid, &gid
			}
			require.NoError(t, store.write(ctx, predecessor, false))

			// Fail only allocator-directory sync. The staged inode is synced and rename remains visible.
			var directory unix.Stat_t
			require.NoError(t, unix.Fstat(store.directory, &directory))
			sync := deps.fsync
			deps.fsync = func(ctx context.Context, fd int) error {
				var stat unix.Stat_t
				if err := unix.Fstat(fd, &stat); err != nil {
					return err
				}
				if stat.Dev == directory.Dev && stat.Ino == directory.Ino {
					return unix.EIO
				}
				return sync(ctx, fd)
			}
			store.deps = deps
			next := predecessor
			next.Phase, next.UID, next.GID = transition.after, &uid, &gid
			require.ErrorIs(t, store.write(ctx, next, true), unix.EIO)
			require.NoError(t, store.close(ctx))

			rejected, err := openExecutionIdentityStoreWithDeps(ctx, deps, policy, false)
			require.ErrorIs(t, err, unix.EIO)
			require.Nil(t, rejected)

			reopened, err := openExecutionIdentityStoreWithDeps(ctx, realInstanceAuthorityDeps(), policy, false)
			require.NoError(t, err)
			defer func() { require.NoError(t, reopened.close(ctx)) }()
			record, found, err := reopened.read(ctx, testVMID)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, next, record)
		})
	}
}
