package key_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/key"
	"mvmctl/internal/core/vm"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/errs"
)

func TestKeyL1_List(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testutil.NewInMemoryDB(t)
	repo := key.NewRepository(db)

	now := time.Now().Format(time.RFC3339)

	// Seed two SSH keys with distinct names — ORDER BY name means "admin-key" comes first.
	k1 := &model.SSHKeyItem{
		ID:            "key-1111111111111111111111111111111111111111111111111111111111111111",
		Name:          "admin-key",
		Fingerprint:   "SHA256:abc123def456",
		Algorithm:     "ed25519",
		Comment:       "admin@example.com",
		PublicKeyPath: "/home/user/.ssh/id_ed25519.pub",
		IsPresent:     true,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	k2 := &model.SSHKeyItem{
		ID:            "key-2222222222222222222222222222222222222222222222222222222222222222",
		Name:          "deploy-key",
		Fingerprint:   "SHA256:xyz789uvw012",
		Algorithm:     "rsa",
		Comment:       "deploy@ci.example.com",
		PublicKeyPath: "/home/user/.ssh/id_rsa.pub",
		IsPresent:     true,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	require.NoError(t, repo.Upsert(ctx, k1))
	require.NoError(t, repo.Upsert(ctx, k2))

	// List all and verify count and field values.
	items, err := repo.List(ctx)
	require.NoError(t, err)
	require.Len(t, items, 2)

	assert.Equal(t, "admin-key", items[0].Name)
	assert.Equal(t, "SHA256:abc123def456", items[0].Fingerprint)
	assert.Equal(t, "ed25519", items[0].Algorithm)

	assert.Equal(t, "deploy-key", items[1].Name)
	assert.Equal(t, "SHA256:xyz789uvw012", items[1].Fingerprint)
	assert.Equal(t, "rsa", items[1].Algorithm)
}

func TestKeyL1_Defaults(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testutil.NewInMemoryDB(t)
	repo := key.NewRepository(db)

	now := time.Now().Format(time.RFC3339)

	// Seed two SSH keys, neither is default.
	k1 := &model.SSHKeyItem{
		ID:            "key-3333333333333333333333333333333333333333333333333333333333333333",
		Name:          "primary-key",
		Fingerprint:   "SHA256:aaa111bbb222",
		Algorithm:     "ed25519",
		Comment:       "user@primary",
		PublicKeyPath: "/home/user/.ssh/id_ed25519.pub",
		IsDefault:     false,
		IsPresent:     true,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	k2 := &model.SSHKeyItem{
		ID:            "key-4444444444444444444444444444444444444444444444444444444444444444",
		Name:          "secondary-key",
		Fingerprint:   "SHA256:ccc333ddd444",
		Algorithm:     "rsa",
		Comment:       "user@secondary",
		PublicKeyPath: "/home/user/.ssh/id_rsa.pub",
		IsDefault:     false,
		IsPresent:     true,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	require.NoError(t, repo.Upsert(ctx, k1))
	require.NoError(t, repo.Upsert(ctx, k2))

	// No defaults yet.
	defaults, err := repo.GetDefaults(ctx)
	require.NoError(t, err)
	assert.Empty(t, defaults)

	// Set k1 as default.
	require.NoError(t, repo.SetDefault(ctx, k1.ID))

	// GetDefaults should return only k1.
	defaults, err = repo.GetDefaults(ctx)
	require.NoError(t, err)
	require.Len(t, defaults, 1)
	assert.Equal(t, "primary-key", defaults[0].Name)
	assert.Equal(t, "ed25519", defaults[0].Algorithm)

	require.NoError(t, repo.SetDefault(ctx, k2.ID))
	require.NoError(t, repo.SetDefault(ctx, k2.ID))

	missingKey := *k2
	missingKey.ID, missingKey.Name = "missing-key", "retired-key"
	require.NoError(t, repo.Upsert(ctx, &missingKey))
	removed, err := repo.GetByName(ctx, missingKey.Name)
	require.NoError(t, err)
	require.NotNil(t, removed)
	require.NoError(t, repo.UpdateManyIsPresent(ctx, []string{removed.ID}, false))
	var domainErr *errs.DomainError
	require.ErrorAs(t, repo.SetDefault(ctx, removed.ID), &domainErr)
	assert.Equal(t, errs.CodeKeyNotFound, domainErr.Code)
	require.NoError(t, repo.Retire(ctx, removed, nil))
	require.ErrorAs(t, repo.SetDefault(ctx, removed.ID), &domainErr)
	assert.Equal(t, errs.CodeKeyNotFound, domainErr.Code)

	defaults, err = repo.GetDefaults(ctx)
	require.NoError(t, err)
	require.Len(t, defaults, 2)
	assert.ElementsMatch(t, []string{k1.ID, k2.ID}, []string{defaults[0].ID, defaults[1].ID})
}

func TestReplaceKeyGuardsCatalogOwnerAndRetainedVMReferences(t *testing.T) {
	for _, tc := range []struct {
		name           string
		reference      string
		stale          bool
		movedOwnerPath bool
		wantError      string
	}{
		{name: "late name reference", reference: "admin", wantError: "dependent"},
		{name: "late ID reference", reference: "SHA256:previous", wantError: "dependent"},
		{name: "different owner", stale: true, wantError: "owner changed"},
		{name: "same fingerprint with changed owner path", movedOwnerPath: true, wantError: "owner changed"},
		{name: "unrelated name", reference: "admin-backup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			database := testutil.NewInMemoryDB(t)
			repo := key.NewRepository(database)
			previous := &model.SSHKeyItem{
				ID: "SHA256:previous", Name: "admin", Fingerprint: "SHA256:previous",
				PublicKeyPath: "/keys/admin.pub", IsDefault: true,
				CreatedAt: "2026-01-02T03:04:05Z", UpdatedAt: "2026-01-02T03:04:05Z",
			}
			require.NoError(t, repo.Upsert(ctx, previous))
			admitted, err := repo.GetByName(ctx, "admin")
			require.NoError(t, err)
			require.NotNil(t, admitted)

			expectedID := previous.ID
			expectedPath := previous.PublicKeyPath
			if tc.stale {
				require.NoError(t, repo.Retire(ctx, previous, nil))
				intruder := *previous
				intruder.ID, intruder.Fingerprint = "SHA256:current", "SHA256:current"
				require.NoError(t, repo.Upsert(ctx, &intruder))
				expectedID = intruder.ID
			}
			if tc.movedOwnerPath {
				repointed := *previous
				repointed.PublicKeyPath = "/keys/repointed-admin.pub"
				require.NoError(t, repo.Upsert(ctx, &repointed))
				expectedPath = repointed.PublicKeyPath
			}
			if tc.reference != "" {
				// Repository VM tests use a networkless fixture with external resource IDs.
				_, err := database.ExecContext(ctx, "PRAGMA foreign_keys = OFF")
				require.NoError(t, err)
				vms := vm.NewRepository(database)
				require.NoError(t, vms.Upsert(ctx, &model.VMItem{
					ID: "vm-id", Name: "dependent", Status: model.VMStatusStopped,
					NetworkPlacement: model.VMNetworkPlacementNetworkless,
					ImageID:          "image-id", KernelID: "kernel-id", BinaryID: "firecracker-id",
					ConfigPath: "/config", CloudInitMode: "off", VCPUCount: 1, MemSizeMiB: 128, DiskSizeMiB: 64,
					RootfsPath: "/rootfs", RootfsSuffix: ".ext4",
					SSHKeys: []string{tc.reference},
				}))
			}
			next := &model.SSHKeyItem{
				ID: "SHA256:replacement", Name: "admin", Fingerprint: "SHA256:replacement",
				PublicKeyPath: "/keys/admin.pub",
				CreatedAt:     "2026-01-02T03:04:06Z", UpdatedAt: "2026-01-02T03:04:06Z",
			}
			err = repo.Replace(ctx, admitted, next)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
			} else {
				require.NoError(t, err)
				expectedID = next.ID
			}
			keys, err := repo.List(ctx)
			require.NoError(t, err)
			require.Len(t, keys, 1)
			assert.Equal(t, "admin", keys[0].Name)
			assert.Equal(t, expectedID, keys[0].ID)
			assert.Equal(t, expectedPath, keys[0].PublicKeyPath)
			assert.True(t, keys[0].IsDefault)
		})
	}
}

func TestManagedKeyRetirementSurvivesCatalogFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		failedWrite string
		present     bool
	}{
		"before cleanup": {"UPDATE OF is_present", true},
		"after cleanup":  {"DELETE", false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := testutil.NewInMemoryDB(t)
			repo := key.NewRepository(db)
			svc := key.NewService(repo, t.TempDir())
			const content = "ssh-ed25519 YWJj original"
			item, err := svc.Import(ctx, "operator", setupPubKeyFile(t, content), content, false, true, nil)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, `CREATE TRIGGER fail_retirement BEFORE `+tc.failedWrite+`
				ON ssh_keys BEGIN SELECT RAISE(ABORT, 'retirement interrupted'); END`)
			require.NoError(t, err)
			require.ErrorContains(t, svc.Remove(ctx, item), "retirement interrupted")
			saved, err := repo.Get(ctx, item.ID)
			require.NoError(t, err)
			require.NotNil(t, saved)
			assert.Equal(t, tc.present, saved.IsPresent)
			assert.Equal(t, tc.present, saved.IsDefault)
			assert.Equal(t, item.ManagedKeyIdentity, saved.ManagedKeyIdentity)
			if tc.present {
				assert.FileExists(t, item.PublicKeyPath)
			} else {
				assert.NoFileExists(t, item.PublicKeyPath)
			}

			_, err = db.ExecContext(ctx, "DROP TRIGGER fail_retirement")
			require.NoError(t, err)
			require.NoError(t, svc.Remove(ctx, saved))
			saved, err = repo.Get(ctx, item.ID)
			require.NoError(t, err)
			assert.Nil(t, saved)
			assert.NoFileExists(t, item.PublicKeyPath)
		})
	}
}
