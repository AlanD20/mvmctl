package jailer

import (
	"context"
	"crypto/sha256"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/system"
)

func TestVMRootfsExportCopySurvivesSourcePathReplacement(t *testing.T) {
	// Rationale: the descriptor copy owns its admitted inode; replacing its old
	// pathname must not redirect reads. QA separately owns the guest-marker journey.
	directory := t.TempDir()
	sourcePath := filepath.Join(directory, "source")
	want := []byte{0, 1, 4, 0xff}
	require.NoError(t, os.WriteFile(sourcePath, want, 0600))
	source, err := os.Open(sourcePath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, source.Close()) })
	require.NoError(t, os.Rename(sourcePath, sourcePath+".protected"))
	require.NoError(t, os.WriteFile(sourcePath, []byte{10, 13}, 0600))
	target, err := os.Create(filepath.Join(directory, "copy"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, target.Close()) })
	require.NoError(t, copyVMRootfsExportBytes(t.Context(), int(source.Fd()), int(target.Fd()), uint64(len(want))))
	got, err := os.ReadFile(target.Name())
	require.NoError(t, err)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("independent protected copy (-want +got):\n%s", diff)
	}
}

func TestVMRootfsExportCopyPreservesSparseBytesExtentAndDescriptorOffsets(t *testing.T) {
	// Rationale: a sparsely grown VM disk must not allocate its entire capacity in
	// the independent export; the trailing hole is still part of its logical bytes.
	const length = 16<<20 + 123
	want := make([]byte, length)
	directory := t.TempDir()
	source, err := os.Create(filepath.Join(directory, "source"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, source.Close()) })
	require.NoError(t, source.Truncate(length))
	for offset, payload := range map[int64][]byte{
		128<<10 + 31: []byte("first protected extent\x00\xff"),
		8<<20 + 73:   []byte("second protected extent\xff\x00"),
	} {
		_, err := source.WriteAt(payload, offset)
		require.NoError(t, err)
		copy(want[offset:], payload)
	}
	require.NoError(t, source.Sync())
	var sourceBefore unix.Stat_t
	require.NoError(t, unix.Fstat(int(source.Fd()), &sourceBefore))
	require.Less(t, sourceBefore.Blocks*512, int64(length/4), "fixture filesystem must represent holes")
	_, err = unix.Seek(int(source.Fd()), 0, unix.SEEK_DATA)
	require.NoError(t, err, "fixture filesystem must support the sparse-copy contract")
	_, err = source.Seek(37, io.SeekStart)
	require.NoError(t, err)
	// Both separated data extents fall within the first destination accounting block.
	fs := unix.Statfs_t{Frsize: 16 << 20, Bavail: 1}
	assert.NoError(t, requireVMRootfsExportBlocks(t.Context(), int(source.Fd()), length, false, fs))
	assert.ErrorIs(t, requireVMRootfsExportBlocks(t.Context(), int(source.Fd()), length, true, fs), unix.ENOSPC)
	fs.Bavail = 0
	assert.ErrorIs(t, requireVMRootfsExportBlocks(t.Context(), int(source.Fd()), length, false, fs), unix.ENOSPC)
	target, err := os.Create(filepath.Join(directory, "target"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, target.Close()) })
	_, err = target.WriteAt([]byte("old target tail must disappear"), length+4096)
	require.NoError(t, err)
	_, err = target.Seek(19, io.SeekStart)
	require.NoError(t, err)

	require.NoError(t, copyVMRootfsExportBytes(t.Context(), int(source.Fd()), int(target.Fd()), length))
	got, err := os.ReadFile(target.Name())
	require.NoError(t, err)
	// Hashes independently compare the entire logical image, including every hole,
	// without asking cmp to render a multi-megabyte byte-slice failure.
	if diff := cmp.Diff(sha256.Sum256(want), sha256.Sum256(got)); diff != "" {
		t.Errorf("sparse exported bytes (-want +got):\n%s", diff)
	}
	var copied unix.Stat_t
	require.NoError(t, unix.Fstat(int(target.Fd()), &copied))
	assert.Equal(t, int64(length), copied.Size, "trailing holes must retain the exact logical extent")
	assert.Less(t, copied.Blocks*512, int64(length/2), "export must not materialize the sparse capacity")
	assert.NotEqual(t, sourceBefore.Ino, copied.Ino, "the export must be an independent inode")
	position, err := source.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	assert.Equal(t, int64(37), position, "extent discovery must restore the source descriptor position")
	position, err = target.Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	assert.Equal(t, int64(19), position)
	_, err = target.WriteAt([]byte("changed only the exported copy"), 128<<10+31)
	require.NoError(t, err)
	original, err := os.ReadFile(source.Name())
	require.NoError(t, err)
	if diff := cmp.Diff(sha256.Sum256(want), sha256.Sum256(original)); diff != "" {
		t.Errorf("export mutation changed protected source (-want +got):\n%s", diff)
	}
}

func TestVMRootfsExportCopyRefusesWrongExtentAndCancellationBeforeMutation(t *testing.T) {
	for name, test := range map[string]struct {
		length    uint64
		cancelled bool
	}{
		"short_extent": {length: 3}, "long_extent": {length: 5},
		"cancelled": {length: 4, cancelled: true},
	} {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			sourcePath, targetPath := filepath.Join(directory, "source"), filepath.Join(directory, "target")
			require.NoError(t, os.WriteFile(sourcePath, []byte("disk"), 0600))
			want := []byte("target untouched")
			require.NoError(t, os.WriteFile(targetPath, want, 0600))
			source, err := os.Open(sourcePath)
			require.NoError(t, err)
			defer func() { require.NoError(t, source.Close()) }()
			target, err := os.OpenFile(targetPath, os.O_RDWR, 0600)
			require.NoError(t, err)
			defer func() { require.NoError(t, target.Close()) }()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.cancelled {
				cancel()
			}
			err = copyVMRootfsExportBytes(ctx, int(source.Fd()), int(target.Fd()), test.length)
			require.Error(t, err)
			if test.cancelled {
				assert.ErrorIs(t, err, context.Canceled)
			}
			got, readErr := os.ReadFile(targetPath)
			require.NoError(t, readErr)
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("refused copy mutated target (-want +got):\n%s", diff)
			}
		})
	}
}

func TestVMRootfsExportCapacityRoundsUpWithoutMultiplyingAvailableBlocks(t *testing.T) {
	tests := map[string]struct {
		length uint64
		fs     unix.Statfs_t
		err    error
	}{
		"one_byte_over": {
			length: 4097,
			fs:     unix.Statfs_t{Bsize: 65536, Frsize: 4096, Bavail: 1, Bfree: 16},
			err:    unix.ENOSPC,
		},
		"exact_blocks": {
			length: 4096,
			fs:     unix.Statfs_t{Bsize: 4096, Bavail: 1},
		},
		"large_statfs_capacity": {
			length: math.MaxInt64,
			fs:     unix.Statfs_t{Frsize: 4096, Bavail: 1 << 52},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := requireVMRootfsExportBlocks(t.Context(), -1, test.length, true, test.fs)
			if test.err != nil {
				assert.ErrorIs(t, err, test.err)
				return
			}
			assert.NoError(t, err)
		})
	}
	assert.ErrorIs(t, admitVMRootfsExportSpace(t.Context(), -1, -1, 4096, true), unix.EBADF)
}

// The real root namespace is confined by the existing instance-authority policy.
func newVMRootfsExportOutputFixture(t *testing.T) (*instanceUIDDirectories, *vmRootfsExportOutput, string) {
	t.Helper()
	dirs, _ := newVMRootfsExportJournalFixture(t)
	output, err := prepareVMRootfsExportOutput(t.Context(), dirs, rootfsExportTestProgress("Running", "prepared"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, output.close(context.Background())) })
	leaf := filepath.Join(
		dirs.policy.rootPath,
		"var/lib/mvmctl/vm-rootfs-export-data/1000",
		output.entry.imageID,
		"disk.raw",
	)
	return dirs, output, leaf
}

func exportFixtureServer(dirs *instanceUIDDirectories) *VMRootfsExportServer {
	return &VMRootfsExportServer{instances: newInstanceAuthorityWithPolicy(dirs.deps, dirs.policy, nil)}
}

func TestVMRootfsExportRootConcurrentAllocationIsBusyUntilCandidateRetirement(t *testing.T) {
	dirs, output, _ := newVMRootfsExportOutputFixture(t)
	other := rootfsExportTestProgress("Stopped", "prepared")
	other.ImageID = strings.Repeat("d", 64)
	_, err := prepareVMRootfsExportOutput(t.Context(), dirs, other)
	require.ErrorIs(t, err, unix.EWOULDBLOCK)

	require.NoError(t, output.discard(t.Context()))
	require.NoError(t, output.close(t.Context()))
	retry, err := prepareVMRootfsExportOutput(t.Context(), dirs, other)
	require.NoError(t, err)
	defer func() { require.NoError(t, retry.close(t.Context())) }()
	assert.NoError(t, retry.discard(t.Context()))
}

func TestVMRootfsExportRootSentinelSurvivesReceiverDeathUntilRelease(t *testing.T) {
	dirs, output, leaf := newVMRootfsExportOutputFixture(t)
	marker := filepath.Dir(leaf) + ".copy"
	got, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, output.entry.imageID, string(got))
	_, err = os.Lstat(leaf)
	assert.ErrorIs(t, err, os.ErrNotExist)
	var anonymous unix.Stat_t
	require.NoError(t, unix.Fstat(output.fd, &anonymous))
	assert.Zero(t, anonymous.Nlink)
	// Receiver death loses the candidate FD, not the durable release authority.
	require.NoError(t, output.close(t.Context()))
	assert.FileExists(t, marker)
	result, err := exportFixtureServer(dirs).Release(t.Context(), 1000, 1000,
		VMRootfsExportReleaseRequest{ImageID: strings.Repeat("c", 64)})
	require.NoError(t, err)
	assert.True(t, result.Found)
	assert.True(t, result.Released)
	assert.False(t, result.SourceRecoveryPending)
	_, err = os.Lstat(filepath.Dir(leaf))
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Lstat(marker)
	assert.ErrorIs(t, err, os.ErrNotExist)
	// Named release can still replay the root-owned tombstone after the public hint disappears.
	result, err = exportFixtureServer(dirs).Release(t.Context(), 1000, 1000,
		VMRootfsExportReleaseRequest{ImageID: strings.Repeat("c", 64)})
	require.NoError(t, err)
	assert.True(t, result.Found)
	assert.True(t, result.Released)
}

func TestVMRootfsExportRootPublicationReleasePreservesReaderAndSourceIntent(t *testing.T) {
	dirs, output, leaf := newVMRootfsExportOutputFixture(t)
	journal, err := openVMRootfsExportJournal(t.Context(), dirs, testVMID, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, journal.close(context.Background())) }()
	intent := rootfsExportTestProgress("Running", "resume_inflight")
	require.NoError(t, journal.write(t.Context(), intent))
	want := []byte(strings.Repeat("disk", 1024))
	require.NoError(t, writeSnapshotBytes(t.Context(), output.fd, want))
	result, err := output.publish(t.Context(), uint64(len(want)))
	require.NoError(t, err)
	var named unix.Stat_t
	require.NoError(t, unix.Lstat(leaf, &named))
	assert.Equal(t, uint64(named.Dev), result.Device)
	assert.Equal(t, named.Ino, result.Inode)
	assert.Equal(t, uint32(unix.S_IFREG|0440), named.Mode)
	assert.Zero(t, named.Uid)
	assert.Zero(t, named.Gid)
	reader, err := os.Open(leaf)
	require.NoError(t, err)
	defer func() { require.NoError(t, reader.Close()) }()
	// A live root ImageID lease is busy, never a second cleanup owner.
	_, err = exportFixtureServer(dirs).Release(t.Context(), 1000, 1000,
		VMRootfsExportReleaseRequest{ImageID: result.ImageID})
	require.Error(t, err)
	require.NoError(t, output.close(t.Context()))
	released, err := exportFixtureServer(dirs).Release(t.Context(), 1000, 1000,
		VMRootfsExportReleaseRequest{ImageID: result.ImageID})
	require.NoError(t, err)
	assert.True(t, released.SourceRecoveryPending)
	assert.Equal(t, testVMID, released.SourceVMID)
	_, err = os.Lstat(leaf)
	assert.ErrorIs(t, err, os.ErrNotExist)
	marker := filepath.Dir(leaf) + ".copy"
	assert.FileExists(t, marker)
	got := make([]byte, len(want))
	_, err = reader.ReadAt(got, 0)
	require.NoError(t, err)
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("reader changed after release (-want +got):\n%s", diff)
	}
	remaining, err := journal.read(t.Context())
	require.NoError(t, err)
	if diff := cmp.Diff(
		intent,
		*remaining,
		cmp.AllowUnexported(protectedBackingBinding{}, managedCacheIdentity{}, managedVMConfigStat{}),
	); diff != "" {
		t.Errorf("release changed source recovery authority (-want +got):\n%s", diff)
	}
	intent.Stage = "complete"
	require.NoError(t, journal.write(t.Context(), intent))
	released, err = exportFixtureServer(dirs).Release(t.Context(), 1000, 1000,
		VMRootfsExportReleaseRequest{ImageID: result.ImageID})
	require.NoError(t, err)
	assert.False(t, released.SourceRecoveryPending)
	_, err = os.Lstat(marker)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestVMRootfsExportRootReleasePreservesReplacementMarker(t *testing.T) {
	dirs, output, leaf := newVMRootfsExportOutputFixture(t)
	marker := filepath.Dir(leaf) + ".copy"
	require.NoError(t, output.close(t.Context()))
	// Even a root-owned replacement with the same bytes and mode cannot inherit deletion authority.
	require.NoError(t, os.Rename(marker, marker+".original"))
	want := []byte(strings.Repeat("c", 64))
	require.NoError(t, os.WriteFile(marker, want, 0600))
	require.NoError(t, os.Chmod(marker, 0440))
	_, err := exportFixtureServer(dirs).Release(t.Context(), 1000, 1000,
		VMRootfsExportReleaseRequest{ImageID: string(want)})
	require.Error(t, err)
	_, err = os.Lstat(filepath.Dir(leaf))
	assert.ErrorIs(t, err, os.ErrNotExist)
	got, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	require.NoError(t, os.Rename(marker+".original", marker))
	_, err = exportFixtureServer(dirs).Release(t.Context(), 1000, 1000,
		VMRootfsExportReleaseRequest{ImageID: string(want)})
	require.NoError(t, err)
	_, err = os.Lstat(marker)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestVMRootfsExportRootDuplicateIDAndAncestorReplacementCannotRedirectCleanup(t *testing.T) {
	dirs, output, leaf := newVMRootfsExportOutputFixture(t)
	want := []byte(strings.Repeat("disk", 1024))
	require.NoError(t, writeSnapshotBytes(t.Context(), output.fd, want))
	_, err := output.publish(t.Context(), uint64(len(want)))
	require.NoError(t, err)
	require.NoError(t, output.close(t.Context()))
	other := rootfsExportTestProgress("Stopped", "prepared")
	other.VMID, other.Rootfs.logicalID = strings.Repeat("d", 32), strings.Repeat("d", 32)
	other.CacheRoot = "/home/operator/another-cache"
	_, err = prepareVMRootfsExportOutput(t.Context(), dirs, other)
	require.Error(t, err)
	got, err := os.ReadFile(leaf)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	uidDir := filepath.Dir(filepath.Dir(leaf))
	require.NoError(t, os.Rename(uidDir, uidDir+".original"))
	require.NoError(t, os.Mkdir(uidDir, 0700))
	_, err = exportFixtureServer(dirs).Release(t.Context(), 1000, 1000,
		VMRootfsExportReleaseRequest{ImageID: other.ImageID})
	require.Error(t, err)
	got, err = os.ReadFile(filepath.Join(uidDir+".original", other.ImageID, "disk.raw"))
	require.NoError(t, err)
	assert.Equal(t, want, got)
	require.NoError(t, os.Remove(uidDir))
	require.NoError(t, os.Rename(uidDir+".original", uidDir))
	_, err = exportFixtureServer(dirs).Release(t.Context(), 1000, 1000,
		VMRootfsExportReleaseRequest{ImageID: other.ImageID})
	require.NoError(t, err)
}

func TestVMRootfsExportRootPublicationRefusesWrongExtentAndNeverOverwrites(t *testing.T) {
	for _, refusal := range []string{"wrong_extent", "existing_leaf"} {
		t.Run(refusal, func(t *testing.T) {
			_, output, leaf := newVMRootfsExportOutputFixture(t)
			payload := []byte(strings.Repeat("disk", 1024))
			require.NoError(t, writeSnapshotBytes(t.Context(), output.fd, payload))
			length := uint64(len(payload))
			if refusal == "wrong_extent" {
				length++
			} else {
				require.NoError(t, os.WriteFile(leaf, []byte("unowned"), 0600))
			}
			_, err := output.publish(t.Context(), length)
			require.Error(t, err)
			if refusal == "wrong_extent" {
				require.NoError(t, output.discard(t.Context()))
				_, err = os.Lstat(leaf)
				assert.ErrorIs(t, err, os.ErrNotExist)
			} else {
				require.Error(t, output.discard(t.Context()))
				got, err := os.ReadFile(leaf)
				require.NoError(t, err)
				assert.Equal(t, "unowned", string(got))
			}
		})
	}
}

func TestVMRootfsExportRootOperatorCanOnlyReadIndependentCopy(t *testing.T) {
	dirs, output, leaf := newVMRootfsExportOutputFixture(t)
	require.NoError(t, writeSnapshotBytes(t.Context(), output.fd, []byte(strings.Repeat("disk", 1024))))
	_, err := output.publish(t.Context(), 4096)
	require.NoError(t, err)
	// Run the actual kernel permission checks with no supplementary groups or
	// root capabilities. Cwd confines the test to its disposable authority tree.
	require.NoError(t, os.Chmod(dirs.policy.rootPath, 0711))
	relative, err := filepath.Rel(dirs.policy.rootPath, leaf)
	require.NoError(t, err)
	const check = `import errno, os, sys
leaf = sys.argv[1]
assert os.getuid() == 1000 and not os.getgroups()
with open(leaf, 'rb') as f:
    assert f.read() == b'disk' * 1024
def denied(operation):
    try:
        operation()
    except OSError as e:
        assert e.errno in (errno.EACCES, errno.EPERM), e
    else:
        raise AssertionError('operator mutation/traversal was allowed')
denied(lambda: os.open(leaf, os.O_WRONLY))
denied(lambda: os.unlink(leaf))
denied(lambda: os.rename(leaf, leaf + '.replacement'))
denied(lambda: os.open(os.path.dirname(leaf) + '/new', os.O_CREAT | os.O_WRONLY, 0o600))
denied(lambda: os.rename(os.path.dirname(leaf), os.path.dirname(leaf) + '.replacement'))
denied(lambda: os.rename('var/lib/mvmctl/vm-rootfs-export-data/1000', 'var/lib/mvmctl/other'))
denied(lambda: os.listdir('var/lib/mvmctl/vm-rootfs-exports'))
`
	_, err = system.DefaultRunner.Run(t.Context(), []string{"setpriv", "--reuid=1000", "--regid=1000",
		"--clear-groups", "--bounding-set=-all", "python3", "-c", check, relative},
		system.RunCmdOpts{Check: true, Capture: true, Cwd: dirs.policy.rootPath, Timeout: 10 * time.Second})
	require.NoError(t, err)
	_, err = system.DefaultRunner.Run(t.Context(), []string{
		"setpriv",
		"--reuid=1001",
		"--regid=1001",
		"--clear-groups",
		"--bounding-set=-all",
		"python3",
		"-c",
		"import os,sys;\ntry: open(sys.argv[1], 'rb')\nexcept PermissionError: pass\nelse: raise AssertionError('foreign caller read copy')",
		relative,
	},
		system.RunCmdOpts{Check: true, Capture: true, Cwd: dirs.policy.rootPath, Timeout: 10 * time.Second})
	require.NoError(t, err)
	require.NoError(t, output.discard(t.Context()))
}

func TestVMRootfsExportRootCanceledAndForeignReleaseCannotDeleteCopy(t *testing.T) {
	dirs, output, leaf := newVMRootfsExportOutputFixture(t)
	want := []byte(strings.Repeat("disk", 1024))
	require.NoError(t, writeSnapshotBytes(t.Context(), output.fd, want))
	result, err := output.publish(t.Context(), 4096)
	require.NoError(t, err)
	require.NoError(t, output.close(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = exportFixtureServer(dirs).Release(ctx, 1000, 1000, VMRootfsExportReleaseRequest{ImageID: result.ImageID})
	require.ErrorIs(t, err, context.Canceled)
	foreign, err := exportFixtureServer(
		dirs,
	).Release(t.Context(), 1001, 1001, VMRootfsExportReleaseRequest{ImageID: result.ImageID})
	require.NoError(t, err)
	assert.False(t, foreign.Found)
	got, err := os.ReadFile(leaf)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	_, err = exportFixtureServer(
		dirs,
	).Release(t.Context(), 1000, 1000, VMRootfsExportReleaseRequest{ImageID: result.ImageID})
	require.NoError(t, err)
}

func TestVMRootfsExportRootFilesystemFailurePublishesNoFallback(t *testing.T) {
	dirs, output, leaf := newVMRootfsExportOutputFixture(t)
	// A failed candidate filesystem operation has no caller-cache fallback and
	// leaves its root-only retirement authority reachable for a later receiver.
	require.NoError(t, unix.Close(output.fd))
	output.fd = -1
	_, err := output.publish(t.Context(), 4096)
	require.Error(t, err)
	_, err = os.Lstat(leaf)
	assert.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, output.close(t.Context()))
	result, err := exportFixtureServer(dirs).Release(t.Context(), 1000, 1000,
		VMRootfsExportReleaseRequest{ImageID: strings.Repeat("c", 64)})
	require.NoError(t, err)
	assert.True(t, result.Found)
	assert.True(t, result.Released)
	_, err = os.Lstat(filepath.Dir(leaf) + ".copy")
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestVMRootfsExportRootReleaseRetiresDataWithoutClaimingUnknownSourceRestored(t *testing.T) {
	dirs, output, leaf := newVMRootfsExportOutputFixture(t)
	journal, err := openVMRootfsExportJournal(t.Context(), dirs, testVMID, false)
	require.NoError(t, err)
	defer func() { require.NoError(t, journal.close(context.Background())) }()
	intent := rootfsExportTestProgress("Running", "resume_inflight")
	require.NoError(t, journal.write(t.Context(), intent))
	path := filepath.Join(dirs.policy.rootPath, "var/lib/mvmctl/vm-rootfs-exports/1000", testVMID+".json")
	require.NoError(t, os.Chmod(path, 0666))
	require.NoError(t, output.close(t.Context()))
	result, err := exportFixtureServer(dirs).Release(t.Context(), 1000, 1000,
		VMRootfsExportReleaseRequest{ImageID: intent.ImageID})
	require.NoError(t, err)
	assert.True(t, result.Released)
	assert.True(t, result.SourceRecoveryPending)
	_, err = os.Lstat(filepath.Dir(leaf))
	assert.ErrorIs(t, err, os.ErrNotExist)
	assert.FileExists(t, filepath.Dir(leaf)+".copy")
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0666), info.Mode().Perm(), "copy release must not rewrite source recovery authority")
}

func TestVMRootfsExportRootNeverAdoptsUnrecordedDirectory(t *testing.T) {
	// Older receivers could leave a final name without a receipt. That name
	// remains ambiguous even when it contains an empty root-owned directory.
	for name, interrupted := range map[string]bool{"preexisting_empty": false, "crash_before_identity": true} {
		t.Run(name, func(t *testing.T) {
			dirs, _ := newVMRootfsExportJournalFixture(t)
			progress := rootfsExportTestProgress("Running", "prepared")
			entry, err := lockVMRootfsExportStoreEntry(t.Context(), dirs, progress.ImageID)
			require.NoError(t, err)
			require.NoError(t, entry.openDataParents(t.Context(), true))
			if interrupted {
				root, rootErr := exportNode(entry.dataRoot)
				require.NoError(t, rootErr)
				uid, uidErr := exportNode(entry.uidDirectory)
				require.NoError(t, uidErr)
				// Durable allocation intent and sentinel exist, but the receiver
				// died between mkdir and the exact directory-identity checkpoint.
				entry.record = &vmRootfsExportCopyRecord{Schema: 1, Source: progress, Phase: "allocating",
					DataRoot: root, UIDDirectory: uid}
				require.NoError(t, entry.writeRecord(t.Context()))
				require.NoError(t, entry.createPresenceMarker(t.Context()))
			}
			require.NoError(t, unix.Mkdirat(entry.uidDirectory, progress.ImageID, 0700))
			require.NoError(t, unix.Fsync(entry.uidDirectory))
			var before unix.Stat_t
			require.NoError(t, unix.Fstatat(entry.uidDirectory, progress.ImageID, &before, unix.AT_SYMLINK_NOFOLLOW))
			require.NoError(t, entry.close(t.Context()))
			if !interrupted {
				_, err = prepareVMRootfsExportOutput(t.Context(), dirs, progress)
				require.Error(t, err)
			}
			path := filepath.Join(dirs.policy.rootPath, "var/lib/mvmctl/vm-rootfs-export-data/1000", progress.ImageID)
			var after unix.Stat_t
			require.NoError(t, unix.Lstat(path, &after), "failed prepare must preserve an unrecorded empty directory")
			assert.Equal(t, before.Ino, after.Ino)
			assert.Equal(t, before.Dev, after.Dev)
			_, err = exportFixtureServer(dirs).Release(t.Context(), 1000, 1000,
				VMRootfsExportReleaseRequest{ImageID: progress.ImageID})
			require.Error(t, err)
			require.NoError(t, unix.Lstat(path, &after), "a later receiver must not guess missing directory identity")
			assert.Equal(t, before.Ino, after.Ino)
			assert.Equal(t, before.Dev, after.Dev)
			if interrupted {
				assert.FileExists(t, path+".copy")
			}
			names, err := os.ReadDir(path)
			require.NoError(t, err)
			assert.Empty(t, names, "no output may be published in an unadopted directory")
		})
	}
}

func TestVMRootfsExportRootPreservesUnreservedStagingName(t *testing.T) {
	dirs, _ := newVMRootfsExportJournalFixture(t)
	progress := rootfsExportTestProgress("Running", "prepared")
	entry, err := lockVMRootfsExportStoreEntry(t.Context(), dirs, progress.ImageID)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, entry.close(context.Background())) })
	require.NoError(t, entry.openDataParents(t.Context(), true))
	stage := progress.ImageID + vmRootfsExportStagingSuffix
	require.NoError(t, unix.Mkdirat(entry.uidDirectory, stage, 0700))
	var before unix.Stat_t
	require.NoError(t, unix.Fstatat(entry.uidDirectory, stage, &before, unix.AT_SYMLINK_NOFOLLOW))
	require.NoError(t, entry.close(t.Context()))

	_, err = prepareVMRootfsExportOutput(t.Context(), dirs, progress)
	require.Error(t, err)
	result, err := exportFixtureServer(dirs).Release(t.Context(), 1000, 1000,
		VMRootfsExportReleaseRequest{ImageID: progress.ImageID})
	require.Error(t, err)
	assert.False(t, result.Released)
	base := filepath.Join(dirs.policy.rootPath, "var/lib/mvmctl/vm-rootfs-export-data/1000")
	var after unix.Stat_t
	require.NoError(t, unix.Lstat(filepath.Join(base, stage), &after))
	assert.Equal(t, before.Ino, after.Ino)
	for _, name := range []string{progress.ImageID, progress.ImageID + ".copy"} {
		_, err := os.Lstat(filepath.Join(base, name))
		assert.ErrorIs(t, err, os.ErrNotExist, name)
	}
}

func TestVMRootfsExportRootReleasesInterruptedStagedAllocation(t *testing.T) {
	tests := map[string]struct {
		receipt     bool
		rename      bool
		unexpected  bool
		replacement bool
	}{
		"before_directory_receipt": {},
		"before_final_rename":      {receipt: true},
		"after_final_rename":       {receipt: true, rename: true},
		"unexpected_staged_leaf":   {unexpected: true},
		"replaced_staged_inode":    {receipt: true, replacement: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dirs, journal := newVMRootfsExportJournalFixture(t)
			progress := rootfsExportTestProgress("Running", "prepared")
			entry, err := lockVMRootfsExportStoreEntry(t.Context(), dirs, progress.ImageID)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, entry.close(context.Background())) })
			require.NoError(t, entry.openDataParents(t.Context(), true))
			root, err := exportNode(entry.dataRoot)
			require.NoError(t, err)
			uid, err := exportNode(entry.uidDirectory)
			require.NoError(t, err)
			entry.record = &vmRootfsExportCopyRecord{
				Schema: 1, Source: progress, Phase: "staging", DataRoot: root, UIDDirectory: uid,
			}
			require.NoError(t, entry.writeRecord(t.Context()))
			require.NoError(t, entry.createPresenceMarker(t.Context()))

			base := filepath.Join(dirs.policy.rootPath, "var/lib/mvmctl/vm-rootfs-export-data/1000")
			final := filepath.Join(base, progress.ImageID)
			stage := final + vmRootfsExportStagingSuffix
			require.NoError(t, os.Mkdir(stage, 0700))
			require.NoError(t, unix.Fsync(entry.uidDirectory))
			var staged unix.Stat_t
			require.NoError(t, unix.Lstat(stage, &staged))
			if test.receipt {
				entry.record.Directory = vmRootfsExportNode{Device: uint64(staged.Dev), Inode: staged.Ino}
				require.NoError(t, entry.writeRecord(t.Context()))
			}
			if test.rename {
				require.NoError(t, os.Rename(stage, final))
			}
			if test.replacement {
				require.NoError(t, os.Rename(stage, stage+".original"))
				require.NoError(t, os.Mkdir(stage, 0700))
				require.NoError(t, unix.Lstat(stage, &staged))
			}
			if test.unexpected {
				require.NoError(t, os.WriteFile(filepath.Join(stage, "disk.raw"), []byte("unexplained"), 0600))
			}
			require.NoError(t, unix.Fsync(entry.uidDirectory))
			require.NoError(t, entry.close(t.Context()))

			server := exportFixtureServer(dirs)
			request := VMRootfsExportReleaseRequest{ImageID: progress.ImageID}
			result, err := server.Release(t.Context(), 1000, 1000, request)
			if test.unexpected || test.replacement {
				require.Error(t, err)
				var after unix.Stat_t
				require.NoError(t, unix.Lstat(stage, &after))
				assert.Equal(t, staged.Ino, after.Ino)
				if test.unexpected {
					got, err := os.ReadFile(filepath.Join(stage, "disk.raw"))
					require.NoError(t, err)
					assert.Equal(t, "unexplained", string(got))
				}
				assert.FileExists(t, final+".copy")
				return
			}
			require.NoError(t, err)
			assert.True(t, result.Found)
			assert.True(t, result.Released)
			assert.False(t, result.SourceRecoveryPending)
			for _, path := range []string{final, stage, final + ".copy"} {
				_, err := os.Lstat(path)
				assert.ErrorIs(t, err, os.ErrNotExist, path)
			}
			intent, err := journal.read(t.Context())
			require.NoError(t, err)
			assert.Nil(t, intent, "allocation recovery must not start source recovery")
			replay, err := server.Release(t.Context(), 1000, 1000, request)
			require.NoError(t, err)
			assert.Equal(t, result, replay)
		})
	}
}
