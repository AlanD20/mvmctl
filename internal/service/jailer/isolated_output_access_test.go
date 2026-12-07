package jailer

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/pkg/errs"
)

// After the ACL update becomes visible, reopened cleanup must still seal the historical inode before success.
func TestPersistentOutputRevocationSealsReopenedPrivateInode(t *testing.T) {
	t.Parallel()
	fixture := newPersistentOutputResources(t)
	managed := fixture.managed
	executionUID := testExecutionUID
	if executionUID == managed.caller.uid {
		executionUID++
	}
	const logName = "firecracker.log"
	fixture.write(t, logName, "retained log")
	path := filepath.Join(fixture.directory, logName)
	require.NoError(t, unix.Setxattr(path, isolatedOutputAccessACLName, isolatedPersistentOutputACL(executionUID), 0))
	var original unix.Stat_t
	require.NoError(t, unix.Lstat(path, &original))
	require.EqualValues(t, unix.S_IFREG|0660, original.Mode)
	identities := &instanceOutputIdentities{
		log: instanceObjectIdentity{device: uint64(original.Dev), inode: original.Ino},
	}
	fault := errors.New("injected output ACL sync failure")
	for index, cleanup := range []string{"revocation", "reopen with sync failure", "reopen with successful sync"} {
		t.Run(cleanup, func(t *testing.T) {
			ctx := t.Context()
			cache, err := pinManagedCache(ctx, managed.deps, managed.policy, managed.caller, managed.locator)
			require.NoError(t, err)
			deps := fixture.deps
			realSync := deps.fsync
			deps.fsync = func(ctx context.Context, fd int) error {
				var stat unix.Stat_t
				if err := unix.Fstat(fd, &stat); err != nil {
					return err
				}
				if stat.Dev == original.Dev && stat.Ino == original.Ino && index < 2 {
					return fault
				}
				return realSync(ctx, fd)
			}
			lease := &managedVMPersistentOutputLease{state: &managedVMPersistentOutputState{
				deps: deps, cache: cache, owner: managed.caller, executionUID: executionUID,
				vmDirectoryFD: -1, outputs: []managedPersistentOutput{{name: managedPersistentLog, fd: -1}},
			}}
			t.Cleanup(func() { require.NoError(t, lease.Release(context.Background())) })
			err = revokeRecordedIsolatedPersistentOutputs(ctx, lease, testVMID, identities)
			if index < 2 {
				require.ErrorIs(t, err, fault)
				assert.Equal(t, true, errs.AsDomainError(err).Details["durability_uncertain"])
			} else {
				require.NoError(t, err)
			}
			var current unix.Stat_t
			require.NoError(t, unix.Lstat(path, &current))
			assert.Equal(t, original.Dev, current.Dev)
			assert.Equal(t, original.Ino, current.Ino)
			assert.EqualValues(t, unix.S_IFREG|0600, current.Mode)
			var acl [isolatedOutputACLBytes]byte
			_, err = unix.Getxattr(path, isolatedOutputAccessACLName, acl[:])
			assert.ErrorIs(t, err, unix.ENODATA)
			assert.Equal(t, "retained log", readPersistentOutput(t, fixture.directory, logName))
		})
	}
}
