package api_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/image"
	"mvmctl/internal/core/snapshot"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/provisioner"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api"
	"mvmctl/pkg/api/inputs"
	"mvmctl/pkg/api/results"
	"mvmctl/pkg/errs"
)

func TestImageImportResumeRefusesChangedBackendBeforeEffects(t *testing.T) {
	// No repositories/services are provided: backend changes must be refused before
	// opening retained staging or reaching a different optimizer/publication path.
	op := &api.Operation{ProvisionerType: provisioner.ProvisionerGuestFS}
	result, err := op.ImageImportWithResult(t.Context(), inputs.ImageImportInput{
		Name: "retained", Source: "original.raw", ResumeID: strings.Repeat("a", 64),
	}, nil)
	require.Error(t, err)
	assert.Nil(t, result)
	var domainErr *errs.DomainError
	require.ErrorAs(t, err, &domainErr)
	assert.Equal(t, errs.CodeValidationFailed, domainErr.Code)
	assert.Contains(t, domainErr.Message, "LoopMount")
}

func TestImageImportCachedDefaultResult(t *testing.T) {
	// Rationale: SQLite updates do not mutate the previously loaded image; the
	// acquisition result must report a committed default change and surface failures.
	if os.Getenv("MVM_IMAGE_DEFAULT_TEST_CHILD") != "1" {
		// Isolate the once-cached image path from other API tests' cache overrides.
		command := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestImageImportCachedDefaultResult$")
		command.Env = append(os.Environ(), "MVM_IMAGE_DEFAULT_TEST_CHILD=1", "MVM_CACHE_DIR="+t.TempDir())
		output, err := command.CombinedOutput()
		require.NoError(t, err, string(output))
		return
	}
	for name, tc := range map[string]struct {
		setDefault bool
		resume     bool
		failWrite  bool
	}{
		"missing stage cannot select cached image": {setDefault: true, resume: true},
		"default_write_failure":                    {setDefault: true, failWrite: true},
		"selects_cached_image":                     {setDefault: true},
		"retains_old_default":                      {},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			db := testutil.NewInMemoryDB(t)
			repo := image.NewRepository(db)
			source := filepath.Join(t.TempDir(), "cached.raw")
			require.NoError(t, os.WriteFile(source, []byte("cached image"), 0600))
			require.NoError(t, repo.Upsert(ctx, &model.ImageItem{
				ID: "cached-image", Type: "cached", Version: "1", Path: source, IsPresent: true,
			}))
			require.NoError(t, repo.Upsert(ctx, &model.ImageItem{
				ID: "old-default", Type: "previous", IsDefault: true, IsPresent: true,
			}))
			if tc.failWrite {
				_, err := db.ExecContext(ctx, `CREATE TRIGGER reject_image_default
					BEFORE UPDATE OF is_default ON images WHEN NEW.is_default = 1
					BEGIN SELECT RAISE(ABORT, 'default write rejected'); END`)
				require.NoError(t, err)
			}
			op := &api.Operation{Repos: api.Repos{Image: repo}}
			if tc.resume {
				op.ProvisionerType = provisioner.ProvisionerLoopMount
				op.Services.Image = image.NewService(repo)
				result, err := op.ImageImportWithResult(ctx, inputs.ImageImportInput{
					Name: "cached", Source: source, Format: "raw", Version: "1", SetDefault: true, ResumeID: strings.Repeat("a", 64),
				}, nil)
				require.ErrorContains(t, err, "no retained optimization")
				require.Nil(t, result)
				current, err := repo.GetDefault(ctx)
				require.NoError(t, err)
				require.NotNil(t, current)
				assert.Equal(t, "old-default", current.ID)
				return
			}
			result, err := op.ImageImport(ctx, inputs.ImageImportInput{
				Name: "cached", Source: source, Format: "raw", Version: "1", SetDefault: tc.setDefault,
			}, nil)
			if tc.failWrite {
				var domainErr *errs.DomainError
				require.ErrorAs(t, err, &domainErr)
				assert.Equal(t, errs.CodeImageImportFailed, domainErr.Code)
				storedDefault, readErr := repo.GetDefault(ctx)
				require.NoError(t, readErr)
				require.NotNil(t, storedDefault)
				assert.Equal(t, "old-default", storedDefault.ID)
				contents, readErr := os.ReadFile(source)
				require.NoError(t, readErr)
				assert.Equal(t, "cached image", string(contents))
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, tc.setDefault, result.IsDefault)
			stored, readErr := repo.Get(ctx, result.ID)
			require.NoError(t, readErr)
			require.NotNil(t, stored)
			assert.Equal(t, tc.setDefault, stored.IsDefault)
			storedDefault, readErr := repo.GetDefault(ctx)
			require.NoError(t, readErr)
			require.NotNil(t, storedDefault)
			wantDefaultID := "old-default"
			if tc.setDefault {
				wantDefaultID = "cached-image"
			}
			assert.Equal(t, wantDefaultID, storedDefault.ID)
		})
	}
}

func TestImageSetDefaultRetiredSelectionKeepsPreviousDefault(t *testing.T) {
	ctx := t.Context()
	repo := image.NewRepository(testutil.NewInMemoryDB(t))
	previous := &model.ImageItem{ID: "previous", IsPresent: true}
	target := &model.ImageItem{ID: "selected-image", Name: "local-image", IsPresent: true}
	require.NoError(t, repo.Upsert(ctx, previous))
	require.NoError(t, repo.Upsert(ctx, target))
	require.NoError(t, repo.SetDefault(ctx, previous.ID))

	op := &api.Operation{Repos: api.Repos{Image: retiringDefaultImageRepo{Repository: repo}}}
	var domainErr *errs.DomainError
	err := op.ImageSetDefault(ctx, inputs.ImageInput{Identifiers: []string{target.Name}})
	require.ErrorAs(t, err, &domainErr)
	assert.Equal(t, errs.CodeImageNotFound, domainErr.Code)

	current, err := repo.GetDefault(ctx)
	require.NoError(t, err)
	require.NotNil(t, current)
	assert.Equal(t, previous.ID, current.ID)
}

type retiringDefaultImageRepo struct {
	image.Repository
}

func (r retiringDefaultImageRepo) SetDefault(ctx context.Context, id string) error {
	if err := r.Repository.SoftDelete(ctx, id); err != nil {
		return err
	}
	return r.Repository.SetDefault(ctx, id)
}

func TestImagePruneRetiresExactTombstoneAndRetriesAfterProjectionFailure(t *testing.T) {
	if os.Getenv("MVM_IMAGE_PRUNE_TEST_CHILD") != "1" {
		command := exec.CommandContext(t.Context(), os.Args[0],
			"-test.run=^TestImagePruneRetiresExactTombstoneAndRetriesAfterProjectionFailure$")
		command.Env = append(os.Environ(), "MVM_IMAGE_PRUNE_TEST_CHILD=1", "MVM_WARM_POOL=disk",
			"MVM_CACHE_DIR="+t.TempDir())
		output, err := command.CombinedOutput()
		require.NoError(t, err, string(output))
		return
	}

	ctx := t.Context()
	db := testutil.NewInMemoryDB(t)
	repo := image.NewRepository(db)
	snapshots := snapshot.NewRepository(db)
	for _, item := range []*model.ImageItem{
		{ID: "late-reference", CreatedAt: "2025-12-31T00:00:00Z", FSType: "ext4"},
		{ID: "retained", CreatedAt: "2026-01-01T00:00:00Z", FSType: "ext4"},
		{ID: "default", Name: "orphan", CreatedAt: "2026-01-02T00:00:00Z", FSType: "ext4", IsDefault: true},
		{ID: "orphan", CreatedAt: "2026-01-03T00:00:00Z", FSType: "ext4"},
	} {
		item.IsPresent = true
		require.NoError(t, repo.Upsert(ctx, item))
	}
	require.NoError(t, repo.SoftDelete(ctx, "orphan"))
	require.NoError(t, snapshots.Upsert(ctx, &model.SnapshotItem{ID: "image-owner", ImageID: "retained"}))
	dir := filepath.Join(os.Getenv("MVM_CACHE_DIR"), "images")
	require.NoError(t, os.MkdirAll(dir, 0700))
	for _, id := range []string{"late-reference", "retained", "default", "orphan"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, id+".raw"), []byte(id), 0600))
	}
	projection := &pruneSnapshotsWithLateReference{Repository: snapshots}
	op := &api.Operation{
		Repos:    api.Repos{Image: repo, VM: testutil.NewVMRepo(), Snapshot: projection},
		Services: api.Services{Image: image.NewService(repo)},
	}
	preview, err := op.ImagePrune(ctx, true, false)
	require.NoError(t, err)
	testutil.AssertDiff(t, []string{"late-reference", "orphan"}, preview)
	projection.insertAfterList = true
	assert.FileExists(t, filepath.Join(dir, "orphan.raw"))
	_, err = db.ExecContext(ctx, `CREATE TRIGGER reject_orphan_retirement BEFORE DELETE ON images
		WHEN OLD.id = 'orphan' BEGIN SELECT RAISE(ABORT, 'image row delete rejected'); END`)
	require.NoError(t, err)
	removed, err := op.ImagePrune(ctx, false, false)
	var partial *results.MutationBatchError
	require.ErrorAs(t, err, &partial)
	assert.Empty(t, removed)
	require.Len(t, partial.Outcomes, 1)
	assert.Equal(t, "orphan", partial.Outcomes[0].ID)
	assert.Equal(t, results.MutationAcknowledged, partial.Outcomes[0].Effect)
	assert.NoFileExists(t, filepath.Join(dir, "orphan.raw"))
	orphan, err := repo.Get(ctx, "orphan")
	require.NoError(t, err)
	require.NotNil(t, orphan)
	assert.NotNil(t, orphan.DeletedAt)

	_, err = db.ExecContext(ctx, `DROP TRIGGER reject_orphan_retirement`)
	require.NoError(t, err)
	removed, err = op.ImagePrune(ctx, false, false)
	require.NoError(t, err)
	testutil.AssertDiff(t, []string{"orphan"}, removed)
	orphan, err = repo.Get(ctx, "orphan")
	require.NoError(t, err)
	assert.Nil(t, orphan)
	for _, id := range []string{"retained", "default", "late-reference"} {
		stored, err := repo.Get(ctx, id)
		require.NoError(t, err)
		assert.NotNil(t, stored)
		assert.FileExists(t, filepath.Join(dir, id+".raw"))
	}
}

type pruneSnapshotsWithLateReference struct {
	snapshot.Repository
	insertAfterList bool
}

func (repo *pruneSnapshotsWithLateReference) ListAll(ctx context.Context) ([]*model.SnapshotItem, error) {
	rows, err := repo.Repository.ListAll(ctx)
	if err != nil || !repo.insertAfterList {
		return rows, err
	}
	repo.insertAfterList = false
	return rows, repo.Repository.Upsert(ctx, &model.SnapshotItem{ID: "late-owner", ImageID: "late-reference"})
}
