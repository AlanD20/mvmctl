package jailer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/pkg/errs"
)

func TestHostResetInstanceInventoryAdmitsInterruptedWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	guard, dirs, directory := openHostResetInstanceInventory(t)
	live := testLaunchingInstanceRecord()
	require.NoError(t, dirs.writeRecord(ctx, live))

	stage, fd, err := createInstanceRecordTemp(ctx, dirs)
	require.NoError(t, err)
	partial := []byte(`{"schema_version":7,`)
	require.NoError(t, writeAllInstanceRecord(ctx, dirs.deps, fd, partial))
	require.NoError(t, dirs.deps.close(ctx, fd))
	stagePath := filepath.Join(directory, stage)
	require.NoError(t, os.Chmod(stagePath, 0400))
	// An interrupted first publication can also leave an empty stage.
	emptyStage, emptyFD, err := createInstanceRecordTemp(ctx, dirs)
	require.NoError(t, err)
	require.NoError(t, dirs.deps.close(ctx, emptyFD))
	require.NoError(t, os.Chmod(filepath.Join(directory, emptyStage), 0000))

	err = guard.requireCleanedInstanceInventory(ctx)
	require.ErrorContains(t, err, "host reset requires every instance to be cleaned")
	cleaning, err := beginInstanceCleanup(testInstanceCaller(), live)
	require.NoError(t, err)
	cleaned, err := completeInstanceCleanup(cleaning)
	require.NoError(t, err)
	require.NoError(t, dirs.writeRecord(ctx, cleaned))

	require.NoError(t, guard.requireCleanedInstanceInventory(ctx))
	got, err := os.ReadFile(stagePath)
	require.NoError(t, err)
	assert.Equal(t, partial, got)
	assertExactMode(t, filepath.Join(directory, emptyStage), 0000)
}

func TestHostResetInstanceInventoryRefusesUnsafeStages(t *testing.T) {
	t.Parallel()
	tests := map[string]func(*testing.T, string){
		"uncanonical name": func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path+".unknown", nil, 0600))
		},
		"directory": func(t *testing.T, path string) {
			require.NoError(t, os.Mkdir(path, 0700))
		},
		"symlink": func(t *testing.T, path string) {
			require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "foreign"), path))
		},
		"hard link": func(t *testing.T, path string) {
			other := filepath.Join(t.TempDir(), "foreign")
			require.NoError(t, os.WriteFile(other, nil, 0600))
			require.NoError(t, os.Link(other, path))
		},
		"wider mode": func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, nil, 0600))
			require.NoError(t, os.Chmod(path, 0640))
		},
		"oversized": func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, nil, 0600))
			require.NoError(t, os.Truncate(path, maxSnapshotInstanceRecordBytes+1))
		},
	}
	for name, create := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			guard, _, directory := openHostResetInstanceInventory(t)
			create(t, filepath.Join(directory, ".mvm-instance-"+strings.Repeat("a", 32)+".tmp"))
			before, err := os.ReadDir(directory)
			require.NoError(t, err)
			err = guard.requireCleanedInstanceInventory(t.Context())
			require.Error(t, err)
			assert.Equal(t, errs.CodeVMAtomicFailed, errs.AsDomainError(err).Code)
			after, err := os.ReadDir(directory)
			require.NoError(t, err)
			require.Len(t, after, 1)
			assert.Equal(t, before[0].Name(), after[0].Name())
		})
	}
}

func openHostResetInstanceInventory(t *testing.T) (*HostResetGuard, *instanceUIDDirectories, string) {
	t.Helper()
	root := prepareInstanceAuthorityTestRoot(t)
	roots := openTestInstanceAuthorityRoots(t, root)
	dirs, err := roots.openUIDDirectories(t.Context(), testAuthorityUID)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, dirs.Release(t.Context())) })
	guard := &HostResetGuard{state: &hostResetGuardState{roots: roots}}
	t.Cleanup(func() {
		assert.NoError(t, closeInstanceFDs(t.Context(), roots.deps, guard.state.retained))
	})
	return guard, dirs, filepath.Join(root, "var/lib/mvmctl/instances/1000")
}
