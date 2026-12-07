package api

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/cache"
	"mvmctl/internal/lib/authorityfs"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/service/jailer"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/errs"
)

type refusingProtectedCacheCleaner struct {
	ack     jailer.ProtectedCacheCleanResult
	err     error
	called  bool
	onClean func()
	request jailer.ProtectedCacheCleanRequest
}

func (cleaner *refusingProtectedCacheCleaner) Clean(
	_ context.Context, request jailer.ProtectedCacheCleanRequest,
) (jailer.ProtectedCacheCleanResult, error) {
	cleaner.called = true
	cleaner.request = request
	if cleaner.onClean != nil {
		cleaner.onClean()
	}
	return cleaner.ack, cleaner.err
}

func TestCacheCleanupRefusalPreservesDirectoryAndFailureProjection(t *testing.T) {
	// Rationale: Public cleanup must not delete caller files or report success after root refusal.
	for name, cleaner := range map[string]*refusingProtectedCacheCleaner{
		"root refusal":              {err: errs.New(errs.CodeCacheCleanFailed, "permanent branch locks remain")},
		"uncertain acknowledgement": {},
	} {
		t.Run(name, func(t *testing.T) {
			cache := t.TempDir()
			path := filepath.Join(cache, "caller-owned")
			content := []byte("preserve caller bytes on incomplete root cleanup")
			require.NoError(t, os.WriteFile(path, content, 0600))
			pruned := &model.PruneAllResult{PrunedIDs: []string{"owned-kernel"}, FailedIDs: []string{}}
			op := &Operation{CacheDir: cache}
			got, err := op.completeCacheClean(t.Context(), false, pruned, openCleanupTestCache(t, cache), cleaner)
			require.Error(t, err)
			var domain *errs.DomainError
			require.ErrorAs(t, err, &domain)
			assert.Equal(t, errs.CodeCacheCleanFailed, domain.Code)
			want := &model.CleanResult{CacheDir: cache, PruneResult: *pruned, CacheDirRemoved: false}
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("cleanup refusal projection (-want +got):\n%s", diff)
			}
			bytes, err := os.ReadFile(path)
			require.NoError(t, err)
			if diff := cmp.Diff(content, bytes); diff != "" {
				t.Errorf("retained caller bytes (-want +got):\n%s", diff)
			}
		})
	}
}

func TestCacheCleanRefusesInvalidPersistentInventoryBeforePruning(t *testing.T) {
	cache := t.TempDir()
	sentinel := filepath.Join(cache, "retained")
	require.NoError(t, os.WriteFile(sentinel, []byte("retained"), 0600))
	snapshots := testutil.NewSnapshotRepo()
	require.NoError(t, snapshots.Upsert(t.Context(), &model.SnapshotItem{ID: "invalid-id"}))
	op := &Operation{CacheDir: cache, Repos: Repos{Snapshot: snapshots, Volume: testutil.NewVolumeRepo()}}

	result, err := op.CacheClean(t.Context(), false)

	assert.ErrorContains(t, err, "invalid snapshot record")
	require.NotNil(t, result)
	assert.Empty(t, result.PruneResult.PrunedIDs)
	assert.False(t, result.CacheDirRemoved)
	assert.FileExists(t, sentinel)
}

type snapshotRepoWithLateReference struct {
	*testutil.SnapshotRepo
	late *model.SnapshotItem
}

func (repo *snapshotRepoWithLateReference) ListAll(ctx context.Context) ([]*model.SnapshotItem, error) {
	rows, err := repo.SnapshotRepo.ListAll(ctx)
	if err != nil || repo.late == nil {
		return rows, err
	}
	// Publish a new snapshot immediately after the cache-clean inventory read.
	late := repo.late
	repo.late = nil
	return rows, repo.SnapshotRepo.Upsert(ctx, late)
}

func TestCacheCleanDryRunProjectsOnlySelectedSnapshotRetirements(t *testing.T) {
	ctx := t.Context()
	cacheDir := t.TempDir()
	t.Setenv("MVM_WARM_POOL", "disk")
	images := testutil.NewImageRepo()
	kernels := testutil.NewKernelRepo()
	snapshotID := strings.Repeat("a", 64)
	blockedSnapshotID := strings.Repeat("b", 64)
	lateSnapshotID := strings.Repeat("c", 64)
	deletedAt := "2026-12-01T00:00:00Z"
	for _, id := range []string{"image-eligible", "image-blocked"} {
		require.NoError(t, images.Upsert(ctx, &model.ImageItem{ID: id, IsPresent: true}))
	}
	for _, id := range []string{"kernel-eligible", "kernel-blocked"} {
		require.NoError(t, kernels.Upsert(ctx, &model.KernelItem{ID: id, DeletedAt: &deletedAt}))
	}
	snapshots := &snapshotRepoWithLateReference{SnapshotRepo: testutil.NewSnapshotRepo(), late: &model.SnapshotItem{
		ID: lateSnapshotID, ImageID: "image-blocked", KernelID: "kernel-blocked",
	}}
	require.NoError(t, snapshots.Upsert(ctx, &model.SnapshotItem{
		ID: snapshotID, ImageID: "image-eligible", KernelID: "kernel-eligible",
	}))
	require.NoError(t, snapshots.Upsert(ctx, &model.SnapshotItem{
		ID: blockedSnapshotID, ImageID: "image-blocked", KernelID: "kernel-blocked",
	}))
	op := &Operation{
		CacheDir: cacheDir,
		Repos: Repos{
			VM: testutil.NewVMRepo(), Network: testutil.NewNetworkRepo(), Binary: testutil.NewBinaryRepo(),
			Image: images, Kernel: kernels, Snapshot: snapshots, Volume: testutil.NewVolumeRepo(),
		},
		Services: Services{Cache: cache.NewService(cacheDir, t.TempDir())},
	}

	result, err := op.CacheClean(ctx, true)
	require.NoError(t, err)
	require.NotNil(t, result)
	slices.Sort(result.PruneResult.PrunedIDs)
	want := &model.CleanResult{
		CacheDir: cacheDir, CacheDirPlanned: true,
		PruneResult: model.PruneAllResult{
			PrunedIDs: []string{snapshotID, blockedSnapshotID, "image-eligible", "kernel-eligible"},
		},
	}
	testutil.AssertDiff(t, want, result)
	assert.DirExists(t, cacheDir)

	for _, id := range []string{snapshotID, blockedSnapshotID, lateSnapshotID} {
		row, err := snapshots.Get(ctx, id)
		require.NoError(t, err)
		assert.NotNil(t, row, "dry run should preserve snapshot %s", id)
	}
	prune, err := op.CachePruneAll(ctx, true, true)
	require.NoError(t, err)
	testutil.AssertDiff(t, &model.PruneAllResult{}, prune)
}

func TestCacheCleanupDryRunAndAbsentCacheDoNotRequestRootMutation(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		name := "absent cache"
		if dryRun {
			name = "dry run"
		}
		t.Run(name, func(t *testing.T) {
			cache := filepath.Join(t.TempDir(), "cache")
			if dryRun {
				require.NoError(t, os.Mkdir(cache, 0700))
			}
			cleaner := &refusingProtectedCacheCleaner{err: errs.New(errs.CodeInternal, "root mutation must not run")}
			op := &Operation{CacheDir: cache}
			got, err := op.completeCacheClean(t.Context(), dryRun, nil, openCleanupTestCache(t, cache), cleaner)
			require.NoError(t, err)
			assert.False(t, cleaner.called, "no mutation is authorized")
			assert.Equal(t, dryRun, got.CacheDirPlanned)
			assert.False(t, got.CacheDirRemoved)
			if dryRun {
				assert.DirExists(t, cache)
			} else {
				assert.NoDirExists(t, cache)
			}
		})
	}
}

func TestCacheCleanupConfirmedRetirementAllowsOrdinaryRemoval(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "cache")
	require.NoError(t, os.Mkdir(cache, 0700))
	require.NoError(t, os.Mkdir(filepath.Join(cache, jailer.ProtectedCacheQuarantineDirectory), 0700))
	nested := filepath.Join(cache, "nested")
	require.NoError(t, os.Mkdir(nested, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(nested, "caller-owned"), []byte("ordinary cache data"), 0600))
	outside := filepath.Join(t.TempDir(), "outside")
	require.NoError(t, os.WriteFile(outside, []byte("outside data"), 0600))
	require.NoError(t, os.Symlink(outside, filepath.Join(nested, "link")))
	op := &Operation{CacheDir: cache}
	cleaner := &refusingProtectedCacheCleaner{ack: jailer.ProtectedCacheCleanResult{Cleaned: true}}
	selected := openCleanupTestCache(t, cache)
	expected, err := selected.Identity(t.Context())
	require.NoError(t, err)
	got, err := op.completeCacheClean(t.Context(), false, nil, selected, cleaner)
	require.NoError(t, err)
	assert.Equal(t, jailer.ProtectedCacheCleanRequest{CacheRoot: cache, ExpectedIdentity: expected}, cleaner.request)
	assert.True(t, got.CacheDirRemoved)
	assert.NoDirExists(t, cache)
	assert.FileExists(t, outside)
}

func TestCacheCleanRefusesSymlinkBeforePruning(t *testing.T) {
	for _, path := range []string{"ancestor", "cache root", "prune directory"} {
		t.Run(path, func(t *testing.T) {
			parent := t.TempDir()
			cache := filepath.Join(parent, "cache")
			outside := t.TempDir()
			switch path {
			case "ancestor":
				require.NoError(t, os.Symlink(outside, filepath.Join(parent, "redirect")))
				require.NoError(t, os.Mkdir(filepath.Join(outside, "cache"), 0700))
				cache = filepath.Join(parent, "redirect", "cache")
			case "cache root":
				require.NoError(t, os.Symlink(outside, cache))
			case "prune directory":
				require.NoError(t, os.Mkdir(cache, 0700))
				require.NoError(t, os.Symlink(outside, filepath.Join(cache, "vms")))
			}
			sentinel := filepath.Join(outside, "sentinel")
			require.NoError(t, os.WriteFile(sentinel, []byte("outside data"), 0600))

			// A wrongly admitted cache would enter pruning with no repositories.
			op := &Operation{CacheDir: cache}
			result, err := op.CacheClean(t.Context(), false)
			require.Error(t, err)
			var domain *errs.DomainError
			require.ErrorAs(t, err, &domain)
			assert.Equal(t, errs.CodeCacheCleanFailed, domain.Code)
			assert.False(t, result.CacheDirRemoved)
			assert.FileExists(t, sentinel)
		})
	}
}

func TestCacheCleanupRefusesReplacementAfterAcknowledgement(t *testing.T) {
	parent := t.TempDir()
	cache := filepath.Join(parent, "cache")
	moved := filepath.Join(parent, "moved")
	require.NoError(t, os.Mkdir(cache, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(cache, "original"), []byte("original data"), 0600))
	cleaner := &refusingProtectedCacheCleaner{
		ack: jailer.ProtectedCacheCleanResult{Cleaned: true},
		onClean: func() {
			require.NoError(t, os.Rename(cache, moved))
			require.NoError(t, os.Mkdir(cache, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(cache, "replacement"), []byte("replacement data"), 0600))
		},
	}

	op := &Operation{CacheDir: cache}
	result, err := op.completeCacheClean(t.Context(), false, nil, openCleanupTestCache(t, cache), cleaner)
	require.Error(t, err)
	assert.True(t, cleaner.called)
	assert.False(t, result.CacheDirRemoved)
	assert.FileExists(t, filepath.Join(moved, "original"))
	assert.FileExists(t, filepath.Join(cache, "replacement"))
}

func TestCacheCleanupRefusesParentReplacementAfterAcknowledgement(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(base, "parent")
	movedParent := filepath.Join(base, "moved-parent")
	cache := filepath.Join(parent, "cache")
	unrelated := filepath.Join(movedParent, "cache")
	callerFile := filepath.Join(cache, "caller-owned")
	content := []byte("preserve the original selected cache")
	require.NoError(t, os.MkdirAll(cache, 0700))
	require.NoError(t, os.WriteFile(callerFile, content, 0600))
	originalCache, err := os.Stat(cache)
	require.NoError(t, err)

	var unrelatedCache os.FileInfo
	cleaner := &refusingProtectedCacheCleaner{
		ack: jailer.ProtectedCacheCleanResult{Cleaned: true},
		onClean: func() {
			// Keep the original cache inode at the selected pathname while
			// replacing the pinned parent's old child with an unrelated directory.
			require.NoError(t, os.Rename(parent, movedParent))
			require.NoError(t, os.Mkdir(parent, 0700))
			require.NoError(t, os.Rename(unrelated, cache))
			require.NoError(t, os.Mkdir(unrelated, 0700))
			unrelatedCache, err = os.Stat(unrelated)
			require.NoError(t, err)
		},
	}

	op := &Operation{CacheDir: cache}
	result, err := op.completeCacheClean(t.Context(), false, nil, openCleanupTestCache(t, cache), cleaner)
	require.Error(t, err)
	assert.True(t, cleaner.called)
	assert.False(t, result.CacheDirRemoved)
	selected, err := os.Stat(cache)
	require.NoError(t, err)
	assert.True(t, os.SameFile(originalCache, selected))
	external, err := os.Stat(unrelated)
	require.NoError(t, err)
	assert.True(t, os.SameFile(unrelatedCache, external))
	actual, err := os.ReadFile(callerFile)
	require.NoError(t, err)
	assert.Equal(t, content, actual)
}

func TestCacheCleanupPreservesNonemptyQuarantineAfterAcknowledgement(t *testing.T) {
	cache := t.TempDir()
	quarantine := filepath.Join(cache, jailer.ProtectedCacheQuarantineDirectory)
	require.NoError(t, os.Mkdir(quarantine, 0700))
	residue := filepath.Join(quarantine, "retirement-residue")
	require.NoError(t, os.WriteFile(residue, []byte("preserve incomplete retirement"), 0600))
	callerFile := filepath.Join(cache, "caller-owned")
	require.NoError(t, os.WriteFile(callerFile, []byte("preserve ordinary data"), 0600))

	op := &Operation{CacheDir: cache}
	cleaner := &refusingProtectedCacheCleaner{ack: jailer.ProtectedCacheCleanResult{Cleaned: true}}
	result, err := op.completeCacheClean(t.Context(), false, nil, openCleanupTestCache(t, cache), cleaner)
	require.Error(t, err)
	assert.False(t, result.CacheDirRemoved)
	assert.FileExists(t, residue)
	assert.FileExists(t, callerFile)
}

func TestCacheCleanupRetainsQuarantineUntilOrdinaryRemovalCompletes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("ordinary caller permissions are needed")
	}
	cache := t.TempDir()
	quarantine := filepath.Join(cache, jailer.ProtectedCacheQuarantineDirectory)
	require.NoError(t, os.Mkdir(quarantine, 0700))
	unreadable := filepath.Join(cache, "unreadable")
	require.NoError(t, os.Mkdir(unreadable, 0000))
	t.Cleanup(func() { require.NoError(t, os.Chmod(unreadable, 0700)) })
	op := &Operation{CacheDir: cache}
	cleaner := &refusingProtectedCacheCleaner{ack: jailer.ProtectedCacheCleanResult{Cleaned: true}}

	result, err := op.completeCacheClean(t.Context(), false, nil, openCleanupTestCache(t, cache), cleaner)
	require.Error(t, err)
	assert.True(t, cleaner.called)
	assert.False(t, result.CacheDirRemoved)
	assert.DirExists(t, quarantine)
}

func openCleanupTestCache(t *testing.T, path string) *authorityfs.CacheCleanup {
	t.Helper()
	cache, err := authorityfs.OpenCacheCleanup(t.Context(), path)
	require.NoError(t, err)
	if cache != nil {
		t.Cleanup(func() { require.NoError(t, cache.Close()) })
	}
	return cache
}
