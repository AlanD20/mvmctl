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

	"mvmctl/internal/lib/instancerecord"
)

func TestStoppedJailDirectoryRetryRequiresDurableUnlink(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	path := filepath.Join(root, "run")
	require.NoError(t, os.Mkdir(path, 0700))
	parent, err := unix.Open(root, instanceDirectoryFlags, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(parent)) })
	record := instanceRecord{vmID: testVMID, launch: &instanceLaunchRecord{
		executionIdentity: vmExecutionIdentity{uid: uint32(os.Geteuid()), gid: uint32(os.Getegid())},
	}}

	syncErr := errors.New("jail parent sync interrupted")
	failSync := true
	syncParent := func(_ context.Context, fd int) error {
		require.Equal(t, parent, fd, "cleanup must sync the admitted parent")
		require.NoDirExists(t, path, "rmdir must precede directory sync")
		if failSync {
			return syncErr
		}
		return unix.Fsync(fd)
	}

	require.ErrorIs(t, removeJailDirectory(t.Context(), parent, "run", jailCleanupRun, record, syncParent), syncErr)
	require.NoDirExists(t, path)
	require.ErrorIs(t, removeJailDirectory(t.Context(), parent, "run", jailCleanupRun, record, syncParent), syncErr)

	failSync = false
	require.NoError(t, removeJailDirectory(t.Context(), parent, "run", jailCleanupRun, record, syncParent))
	assert.NoDirExists(t, path)
}

func TestPriorBootJailRecoveryRequiresDurableAbsence(t *testing.T) {
	t.Parallel()
	directory := t.TempDir()
	path := filepath.Join(directory, testVMID)
	parent, err := unix.Open(directory, instanceDirectoryFlags, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(parent)) })

	syncErr := errors.New("jail parent sync interrupted")
	require.ErrorIs(t, requireAbsentStoppedJailEntry(
		t.Context(), parent, testVMID, testVMID, func(_ context.Context, fd int) error {
			require.Equal(t, parent, fd)
			return syncErr
		},
	), syncErr)

	syncDirectory := func(_ context.Context, fd int) error {
		require.Equal(t, parent, fd)
		return unix.Fsync(fd)
	}
	require.NoError(t, requireAbsentStoppedJailEntry(t.Context(), parent, testVMID, testVMID, syncDirectory))

	const marker = "unexpected tree contents"
	require.Error(t, requireAbsentStoppedJailEntry(
		t.Context(), parent, testVMID, testVMID, func(ctx context.Context, fd int) error {
			require.NoError(t, os.Mkdir(path, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(path, "marker"), []byte(marker), 0600))
			return syncDirectory(ctx, fd)
		},
	))
	require.Error(t, requireAbsentStoppedJailEntry(t.Context(), parent, testVMID, testVMID, syncDirectory))
	contents, err := os.ReadFile(filepath.Join(path, "marker"))
	require.NoError(t, err)
	assert.Equal(t, marker, string(contents))
}

func TestRecordedJailTreeCleanupRetiresExactStageAndCanonicalTree(t *testing.T) {
	t.Parallel()
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		t.Skip("the canonical jail tree contract requires root-owned fixtures")
	}
	for name, tc := range map[string]struct {
		staged bool
		sealed bool
	}{
		"parent interrupted before inode receipt": {staged: true},
		"parent interrupted before child rename":  {staged: true, sealed: true},
		"host rebooted after canonical rename":    {sealed: true},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			parent, err := unix.Open(dir, instanceDirectoryFlags, 0)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, unix.Close(parent)) })
			var stat unix.Stat_t
			require.NoError(t, unix.Fstat(parent, &stat))
			record := testLaunchingInstanceRecord()
			record.launch.jailTree = &instancerecord.JailTree{
				Token: testReleaseHash, Parent: instancerecord.ObjectIdentity{
					Device: uint64(stat.Dev), Inode: stat.Ino,
				},
			}
			leaf := record.vmID
			if tc.staged {
				leaf = jailTreeStagePrefix + record.launch.jailTree.Token
			}
			path := filepath.Join(dir, leaf)
			require.NoError(t, os.Mkdir(path, 0700))
			if tc.sealed {
				require.NoError(t, unix.Stat(path, &stat))
				record.launch.jailTree.Directory = &instancerecord.ObjectIdentity{
					Device: uint64(stat.Dev), Inode: stat.Ino,
				}
			}
			syncErr := errors.New("tree removal sync interrupted")
			failSync := func(_ context.Context, fd int) error {
				require.Equal(t, parent, fd)
				return syncErr
			}
			require.ErrorIs(t, resolveRecordedLaunchJailTree(t.Context(), parent, record, failSync), syncErr)
			require.NoDirExists(t, path)
			require.NoError(t, resolveRecordedLaunchJailTree(
				t.Context(), parent, record, realInstanceAuthorityDeps().fsync,
			))
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestRecordedJailTreeCleanupPreservesAmbiguousPublication(t *testing.T) {
	t.Parallel()
	for name, stagePresent := range map[string]bool{
		"canonical tree has no descriptor receipt":       false,
		"both names exist after interrupted publication": true,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			parent, err := unix.Open(dir, instanceDirectoryFlags, 0)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, unix.Close(parent)) })
			var stat unix.Stat_t
			require.NoError(t, unix.Fstat(parent, &stat))
			record := testLaunchingInstanceRecord()
			record.launch.jailTree = &instancerecord.JailTree{
				Token: testReleaseHash, Parent: instancerecord.ObjectIdentity{
					Device: uint64(stat.Dev), Inode: stat.Ino,
				},
			}
			canonical := filepath.Join(dir, record.vmID)
			stage := filepath.Join(dir, jailTreeStagePrefix+record.launch.jailTree.Token)
			require.NoError(t, os.Mkdir(canonical, 0700))
			const marker = "unexpected canonical contents"
			require.NoError(t, os.WriteFile(filepath.Join(canonical, "marker"), []byte(marker), 0600))
			if stagePresent {
				require.NoError(t, os.Mkdir(stage, 0700))
				require.NoError(t, unix.Stat(stage, &stat))
				// Even a sealed stage cannot authorize replacing or removing a second visible tree.
				record.launch.jailTree.Directory = &instancerecord.ObjectIdentity{
					Device: uint64(stat.Dev), Inode: stat.Ino,
				}
			}
			require.Error(
				t,
				resolveRecordedLaunchJailTree(t.Context(), parent, record, realInstanceAuthorityDeps().fsync),
			)
			got, err := os.ReadFile(filepath.Join(canonical, "marker"))
			require.NoError(t, err)
			assert.Equal(t, marker, string(got))
			if stagePresent {
				entries, err := os.ReadDir(stage)
				require.NoError(t, err)
				assert.Empty(t, entries)
			}
		})
	}
}

func TestStoppedJailDirectoryAdmitsOnlyExactJailerPrivateShape(t *testing.T) {
	isolated := vmExecutionIdentity{uid: 12345, gid: 12346}
	preSeal := instanceRecord{launch: &instanceLaunchRecord{executionIdentity: isolated}}
	active := preSeal
	active.active = &instanceActiveIdentity{}
	tests := map[string]struct {
		kind   jailCleanupDirectory
		mode   uint32
		uid    uint32
		gid    uint32
		active bool
		want   bool
	}{
		"root before Jailer": {kind: jailCleanupRoot, mode: 0755, want: true},
		"root after Jailer":  {kind: jailCleanupRoot, mode: 0700, uid: isolated.uid, gid: isolated.gid, want: true},
		"active root must be sealed": {
			kind: jailCleanupRoot, mode: 0700, uid: isolated.uid, gid: isolated.gid, active: true,
		},
		"inactive root after partial sealing": {
			kind: jailCleanupRoot, mode: 0755, uid: isolated.uid, gid: isolated.gid, want: true,
		},
		"active root cannot retain partial sealing": {
			kind: jailCleanupRoot, mode: 0755, uid: isolated.uid, gid: isolated.gid, active: true,
		},
		"partial sealing cannot admit foreign owner": {
			kind: jailCleanupRoot, mode: 0755, uid: isolated.uid + 1, gid: isolated.gid,
		},
		"partial sealing cannot admit foreign group": {
			kind: jailCleanupRoot, mode: 0755, uid: isolated.uid, gid: isolated.gid + 1,
		},
		"Jailer run": {kind: jailCleanupRun, mode: 0700, uid: isolated.uid, gid: isolated.gid, want: true},
		"Jailer devices": {
			kind: jailCleanupDevices, mode: 0700, uid: isolated.uid, gid: isolated.gid, want: true,
		},
		"Jailer device net": {
			kind: jailCleanupDeviceNet, mode: 0700, uid: isolated.uid, gid: isolated.gid, want: true,
		},
		"fixed mvm must remain root":  {kind: jailCleanupMVM, mode: 0700, uid: isolated.uid, gid: isolated.gid},
		"foreign owner":               {kind: jailCleanupRun, mode: 0700, uid: isolated.uid + 1, gid: isolated.gid},
		"group-writable private root": {kind: jailCleanupRoot, mode: 0770, uid: isolated.uid, gid: isolated.gid},
		"runtime remains root":        {kind: jailCleanupRuntime, mode: 0700, want: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			record := preSeal
			if tc.active {
				record = active
			}
			stat := unix.Stat_t{Mode: unix.S_IFDIR | tc.mode, Uid: tc.uid, Gid: tc.gid}
			assert.Equal(t, tc.want, stoppedJailDirectoryAdmitted(tc.kind, stat, record))
		})
	}
}
