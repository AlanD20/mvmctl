package jailer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/pkg/errs"
)

// Rationale: first installation may create only the two fixed managed store components. The write capability must pin
// the exact resulting directories without creating a release architecture or version as an incidental side effect.
func TestOpenTrustedReleaseStoreForWriteCreatesFixedManagedBase(t *testing.T) {
	t.Parallel()

	fixture := newTrustedReleaseStoreFixture(t)
	require.NoError(t, os.RemoveAll(fixture.mvmctlPath))
	lease, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
	require.NoError(t, err)

	assertExactMode(t, fixture.mvmctlPath, 0700)
	assertExactMode(t, fixture.binariesPath, 0700)
	assert.NoDirExists(t, fixture.architecturePath)
	var pinned unix.Stat_t
	require.NoError(t, unix.Fstat(lease.store.binariesFD, &pinned))
	assert.Equal(t, fileInode(t, fixture.binariesPath), pinned.Ino)
	require.NoError(t, lease.Release(t.Context()))
	require.NoError(t, lease.Release(t.Context()))
}

func TestOpenTrustedReleaseStoreForWriteDoesNotCreateAncestors(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"var": "var",
		"lib": "lib",
	}
	for name, level := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fixture := newTrustedReleaseStoreFixture(t)
			require.NoError(t, os.RemoveAll(fixture.pathForLevel(level)))
			lease, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
			assert.Nil(t, lease)
			require.Error(t, err)
			assert.Equal(t, errs.CodeBinaryTrustedInstallFailed, errs.AsDomainError(err).Code)
		})
	}
}

func TestOpenTrustedReleaseStoreForWriteRejectsUnsafeManagedBase(t *testing.T) {
	t.Parallel()

	tests := map[string]func(*testing.T, *trustedReleaseStoreFixture){
		"mvmctl symlink": func(t *testing.T, fixture *trustedReleaseStoreFixture) {
			require.NoError(t, os.RemoveAll(fixture.mvmctlPath))
			target := filepath.Join(fixture.root, "attacker")
			require.NoError(t, os.Mkdir(target, 0700))
			require.NoError(t, os.Symlink(target, fixture.mvmctlPath))
		},
		"binaries symlink": func(t *testing.T, fixture *trustedReleaseStoreFixture) {
			require.NoError(t, os.RemoveAll(fixture.binariesPath))
			target := filepath.Join(fixture.root, "attacker")
			require.NoError(t, os.Mkdir(target, 0700))
			require.NoError(t, os.Symlink(target, fixture.binariesPath))
		},
		"mvmctl writable mode": func(t *testing.T, fixture *trustedReleaseStoreFixture) {
			require.NoError(t, os.Chmod(fixture.mvmctlPath, 0775))
		},
		"binaries wrong mode": func(t *testing.T, fixture *trustedReleaseStoreFixture) {
			require.NoError(t, os.Chmod(fixture.binariesPath, 0755))
		},
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fixture := newTrustedReleaseStoreFixture(t)
			mutate(t, fixture)
			lease, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
			assert.Nil(t, lease)
			require.Error(t, err)
			assert.Equal(t, errs.CodeBinaryUntrusted, errs.AsDomainError(err).Code)
		})
	}
}

// Rationale: creation below a shared state base must neither repair it nor bypass its trusted-owner checks.
func TestOpenTrustedReleaseStoreForWritePreservesSharedStateBase(t *testing.T) {
	t.Parallel()
	for _, wrongOwner := range []bool{true, false} {
		name := "safe shared base"
		if wrongOwner {
			name = "unexpected shared owner"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fixture := newTrustedReleaseStoreFixture(t)
			require.NoError(t, os.RemoveAll(fixture.binariesPath))
			require.NoError(t, os.Chmod(fixture.mvmctlPath, 0755))
			var before unix.Stat_t
			require.NoError(t, unix.Lstat(fixture.mvmctlPath, &before))
			realFstat := fixture.deps.fstat
			fixture.deps.fstat = func(ctx context.Context, fd int, stat *unix.Stat_t) error {
				if err := realFstat(ctx, fd, stat); err != nil {
					return err
				}
				if wrongOwner && stat.Ino == before.Ino && stat.Dev == before.Dev {
					stat.Uid++
				}
				return nil
			}
			lease, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
			if wrongOwner {
				require.Error(t, err)
				assert.Nil(t, lease)
				assert.NoDirExists(t, fixture.binariesPath)
			} else {
				require.NoError(t, err)
				require.NoError(t, lease.Release(t.Context()))
				assertExactMode(t, fixture.binariesPath, 0700)
				assert.NoDirExists(t, fixture.architecturePath)
			}
			var after unix.Stat_t
			require.NoError(t, unix.Lstat(fixture.mvmctlPath, &after))
			assert.Equal(t, before.Ino, after.Ino)
			assert.Equal(t, before.Mode, after.Mode)
			assert.Equal(t, before.Uid, after.Uid)
			assert.Equal(t, before.Gid, after.Gid)
		})
	}
}

func TestOpenTrustedReleaseStoreForWriteAcceptsConcurrentSharedStateBaseWithoutRepair(t *testing.T) {
	t.Parallel()
	fixture := newTrustedReleaseStoreFixture(t)
	require.NoError(t, os.RemoveAll(fixture.mvmctlPath))
	realMkdirAt := fixture.deps.mkdirAt
	fixture.deps.mkdirAt = func(ctx context.Context, parentFD int, name string, mode uint32) error {
		if name == "mvmctl" {
			require.NoError(t, os.Mkdir(fixture.mvmctlPath, 0755))
			return unix.EEXIST
		}
		return realMkdirAt(ctx, parentFD, name, mode)
	}
	lease, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
	require.NoError(t, err)
	require.NoError(t, lease.Release(t.Context()))
	assertExactMode(t, fixture.mvmctlPath, 0755)
	assertExactMode(t, fixture.binariesPath, 0700)
}

func TestOpenTrustedReleaseStoreForWriteTreatsEEXISTAsConcurrentCreation(t *testing.T) {
	t.Parallel()

	fixture := newTrustedReleaseStoreFixture(t)
	require.NoError(t, os.RemoveAll(fixture.mvmctlPath))
	realMkdirAt := fixture.deps.mkdirAt
	fixture.deps.mkdirAt = func(ctx context.Context, parentFD int, name string, mode uint32) error {
		require.NoError(t, realMkdirAt(ctx, parentFD, name, mode))
		return unix.EEXIST
	}
	fixture.deps.fchown = func(context.Context, int, int, int) error {
		return errors.New("must not chown a concurrently created store directory")
	}
	fixture.deps.fchmod = func(context.Context, int, uint32) error {
		return errors.New("must not chmod a concurrently created store directory")
	}

	lease, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
	require.NoError(t, err)
	assertExactMode(t, fixture.mvmctlPath, 0700)
	assertExactMode(t, fixture.binariesPath, 0700)
	require.NoError(t, lease.Release(t.Context()))
}

func TestOpenTrustedReleaseStoreForWriteSetsCreatedMetadata(t *testing.T) {
	t.Parallel()

	fixture := newTrustedReleaseStoreFixture(t)
	require.NoError(t, os.RemoveAll(fixture.mvmctlPath))
	realFchown := fixture.deps.fchown
	realFchmod := fixture.deps.fchmod
	var chownCalls atomic.Int32
	var chmodCalls atomic.Int32
	fixture.deps.fchown = func(ctx context.Context, fd, uid, gid int) error {
		chownCalls.Add(1)
		assert.Equal(t, int(fixture.policy.expectedUID), uid)
		assert.Equal(t, int(fixture.policy.expectedGID), gid)
		return realFchown(ctx, fd, uid, gid)
	}
	fixture.deps.fchmod = func(ctx context.Context, fd int, mode uint32) error {
		chmodCalls.Add(1)
		assert.Equal(t, trustedReleaseStoreDirectoryMode, mode)
		return realFchmod(ctx, fd, mode)
	}

	lease, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
	require.NoError(t, err)
	assert.Equal(t, int32(2), chownCalls.Load())
	assert.Equal(t, int32(2), chmodCalls.Load())
	require.NoError(t, lease.Release(t.Context()))
}

func TestOpenTrustedReleaseStoreForWriteRejectsCreationFailures(t *testing.T) {
	t.Parallel()

	tests := map[string]func(*trustedReleaseStoreDeps){
		"mkdir": func(deps *trustedReleaseStoreDeps) {
			deps.mkdirAt = func(context.Context, int, string, uint32) error { return unix.EIO }
		},
		"open created directory": func(deps *trustedReleaseStoreDeps) {
			realOpenAt := deps.openAt
			var mvmctlCalls int
			deps.openAt = func(ctx context.Context, parentFD int, name string, flags int, mode uint32) (int, error) {
				if name == "mvmctl" {
					mvmctlCalls++
					if mvmctlCalls == 2 {
						return -1, unix.EIO
					}
				}
				return realOpenAt(ctx, parentFD, name, flags, mode)
			}
		},
		"fchown": func(deps *trustedReleaseStoreDeps) {
			deps.fchown = func(context.Context, int, int, int) error { return unix.EIO }
		},
		"fchmod": func(deps *trustedReleaseStoreDeps) {
			deps.fchmod = func(context.Context, int, uint32) error { return unix.EIO }
		},
		"fsync": func(deps *trustedReleaseStoreDeps) {
			deps.fsync = func(context.Context, int) error { return unix.EIO }
		},
	}
	for name, inject := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fixture := newTrustedReleaseStoreFixture(t)
			require.NoError(t, os.RemoveAll(fixture.mvmctlPath))
			inject(&fixture.deps)
			lease, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
			assert.Nil(t, lease)
			require.Error(t, err)
			assert.ErrorIs(t, err, unix.EIO)
			assert.Equal(t, errs.CodeBinaryTrustedInstallFailed, errs.AsDomainError(err).Code)
		})
	}
}

func TestOpenTrustedReleaseStoreForWriteDoesNotRepairConcurrentUnsafeDirectory(t *testing.T) {
	t.Parallel()

	fixture := newTrustedReleaseStoreFixture(t)
	require.NoError(t, os.RemoveAll(fixture.mvmctlPath))
	realMkdirAt := fixture.deps.mkdirAt
	fixture.deps.mkdirAt = func(ctx context.Context, parentFD int, name string, mode uint32) error {
		require.NoError(t, realMkdirAt(ctx, parentFD, name, mode))
		if name == "mvmctl" {
			require.NoError(t, os.Chmod(fixture.mvmctlPath, 0775))
		}
		return unix.EEXIST
	}

	lease, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
	assert.Nil(t, lease)
	require.Error(t, err)
	assert.Equal(t, errs.CodeBinaryUntrusted, errs.AsDomainError(err).Code)
	assertExactMode(t, fixture.mvmctlPath, 0775)
}

func TestOpenTrustedReleaseStoreForWriteSyncsNewChildAndParent(t *testing.T) {
	t.Parallel()

	fixture := newTrustedReleaseStoreFixture(t)
	require.NoError(t, os.RemoveAll(fixture.mvmctlPath))
	fdNames := make(map[int]string)
	realOpen := fixture.deps.open
	fixture.deps.open = func(ctx context.Context, name string, flags int, mode uint32) (int, error) {
		fd, err := realOpen(ctx, name, flags, mode)
		if err == nil {
			fdNames[fd] = "root"
		}
		return fd, err
	}
	realOpenAt := fixture.deps.openAt
	fixture.deps.openAt = func(
		ctx context.Context,
		parentFD int,
		name string,
		flags int,
		mode uint32,
	) (int, error) {
		fd, err := realOpenAt(ctx, parentFD, name, flags, mode)
		if err == nil {
			fdNames[fd] = name
		}
		return fd, err
	}
	realFsync := fixture.deps.fsync
	synced := make([]string, 0, 4)
	fixture.deps.fsync = func(ctx context.Context, fd int) error {
		synced = append(synced, fdNames[fd])
		return realFsync(ctx, fd)
	}

	lease, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
	require.NoError(t, err)
	if diff := cmp.Diff([]string{"mvmctl", "lib", "binaries", "mvmctl"}, synced); diff != "" {
		t.Errorf("trusted store creation sync order mismatch (-want +got):\n%s", diff)
	}
	require.NoError(t, lease.Release(t.Context()))
}

func TestOpenTrustedReleaseStoreForWriteResealsVisibleDirectories(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		parent string
	}{
		{name: "shared state directory", parent: "lib"},
		{name: "private binaries directory", parent: "mvmctl"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fixture := newTrustedReleaseStoreFixture(t)
			child := fixture.binariesPath
			if tc.parent == "lib" {
				child = fixture.mvmctlPath
			}
			require.NoError(t, os.RemoveAll(child))
			parentInode := fileInode(t, filepath.Dir(child))
			realFsync := fixture.deps.fsync
			fixture.deps.fsync = func(ctx context.Context, fd int) error {
				var stat unix.Stat_t
				if err := unix.Fstat(fd, &stat); err != nil {
					return err
				}
				if stat.Ino == parentInode {
					if _, err := os.Stat(child); err == nil {
						return unix.EIO
					}
				}
				return realFsync(ctx, fd)
			}

			_, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
			require.ErrorIs(t, err, unix.EIO)
			inode := fileInode(t, child)
			_, err = openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
			require.ErrorIs(t, err, unix.EIO)
			assert.Equal(t, errs.CodeBinaryTrustedInstallFailed, errs.AsDomainError(err).Code)

			fixture.deps.fsync = realFsync
			lease, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
			require.NoError(t, err)
			require.NoError(t, lease.Release(t.Context()))
			assert.Equal(t, inode, fileInode(t, child))
			assert.NoDirExists(t, fixture.architecturePath)
		})
	}
}

func TestOpenTrustedReleaseStoreForWriteRejectsReplacementAfterMkdir(t *testing.T) {
	t.Parallel()

	fixture := newTrustedReleaseStoreFixture(t)
	require.NoError(t, os.RemoveAll(fixture.mvmctlPath))
	realMkdirAt := fixture.deps.mkdirAt
	fixture.deps.mkdirAt = func(ctx context.Context, parentFD int, name string, mode uint32) error {
		err := realMkdirAt(ctx, parentFD, name, mode)
		if err == nil && name == "mvmctl" {
			require.NoError(t, os.Rename(fixture.mvmctlPath, fixture.mvmctlPath+".created"))
			require.NoError(t, os.Symlink(fixture.mvmctlPath+".created", fixture.mvmctlPath))
		}
		return err
	}

	lease, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
	assert.Nil(t, lease)
	require.Error(t, err)
	assert.Equal(t, errs.CodeBinaryUntrusted, errs.AsDomainError(err).Code)
}

func TestOpenTrustedReleaseStoreForWriteHonorsCancellationAfterCreation(t *testing.T) {
	t.Parallel()

	fixture := newTrustedReleaseStoreFixture(t)
	require.NoError(t, os.RemoveAll(fixture.mvmctlPath))
	ctx, cancel := context.WithCancel(t.Context())
	realMkdirAt := fixture.deps.mkdirAt
	fixture.deps.mkdirAt = func(ctx context.Context, parentFD int, name string, mode uint32) error {
		err := realMkdirAt(ctx, parentFD, name, mode)
		cancel()
		return err
	}
	cleanupWasCanceled := false
	realClose := fixture.deps.close
	fixture.deps.close = func(closeCtx context.Context, fd int) error {
		cleanupWasCanceled = cleanupWasCanceled || closeCtx.Err() != nil
		return realClose(closeCtx, fd)
	}

	lease, err := openTrustedReleaseStoreForWrite(ctx, fixture.deps, fixture.policy)
	assert.Nil(t, lease)
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, errs.CodeBinaryTrustedInstallFailed, errs.AsDomainError(err).Code)
	assert.False(t, cleanupWasCanceled)
}

func TestOpenTrustedReleaseStoreForWritePreservesPrimaryErrorWhenCleanupFails(t *testing.T) {
	t.Parallel()

	fixture := newTrustedReleaseStoreFixture(t)
	require.NoError(t, os.Chmod(fixture.mvmctlPath, 0775))
	realClose := fixture.deps.close
	fixture.deps.close = func(ctx context.Context, fd int) error {
		return errors.Join(realClose(ctx, fd), unix.EIO)
	}

	lease, err := openTrustedReleaseStoreForWrite(t.Context(), fixture.deps, fixture.policy)
	assert.Nil(t, lease)
	require.Error(t, err)
	domainErr := errs.AsDomainError(err)
	require.NotNil(t, domainErr)
	assert.Equal(t, errs.CodeBinaryUntrusted, domainErr.Code)
	assert.ErrorIs(t, err, unix.EIO)
}
