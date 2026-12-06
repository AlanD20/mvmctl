package api_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/key"
	"mvmctl/internal/infra"
	"mvmctl/internal/lib/logging"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/api"
	"mvmctl/pkg/api/inputs"
)

func newKeyRemovalOperation(t *testing.T, keysDir string) *api.Operation {
	t.Helper()
	repo := testutil.NewKeyRepo()
	return &api.Operation{
		Repos:    api.Repos{Key: repo, VM: testutil.NewVMRepo()},
		Services: api.Services{Key: key.NewService(repo, keysDir)},
		AuditLog: logging.NewAuditLog(t.Context()),
	}
}

func TestKeyRemovePreservesImportSources(t *testing.T) {
	ctx := t.Context()
	keysDir := t.TempDir()
	op := newKeyRemovalOperation(t, keysDir)

	public := []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILM6vM6Z9PfT6dQ0PtTzL6z8vC0 external\n")
	private := []byte("user-managed private key")
	privatePath := filepath.Join(t.TempDir(), "personal")
	publicPath := privatePath + ".pub"
	require.NoError(t, os.WriteFile(privatePath, private, 0600))
	require.NoError(t, os.WriteFile(publicPath, public, 0644))
	item, err := op.KeyImport(ctx, inputs.KeyImportInput{Name: "test-key", PubKeyPath: publicPath})
	require.NoError(t, err)
	require.NotNil(t, item.PrivateKeyPath)
	assert.Equal(t, privatePath, *item.PrivateKeyPath)

	result := op.KeyRemove(ctx, inputs.KeyInput{Identifiers: []string{"test-key"}}, true)
	require.False(t, result.HasErrors(), "%+v", result.Errors())
	saved, err := op.Repos.Key.GetByName(ctx, item.Name)
	require.NoError(t, err)
	assert.Nil(t, saved)
	assert.NoFileExists(t, filepath.Join(keysDir, "test-key.pub"))
	for path, want := range map[string][]byte{privatePath: private, publicPath: public} {
		actual, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, want, actual)
	}
}

func TestKeyRemovePreservesFilesWithoutManagedOwnership(t *testing.T) {
	ctx := t.Context()
	keysDir := t.TempDir()
	op := newKeyRemovalOperation(t, keysDir)
	privatePath := filepath.Join(keysDir, "test-key")
	publicPath := filepath.Join(keysDir, "test-key.pub")
	private := []byte("private bytes with no ownership marker")
	public := []byte("public bytes with no ownership marker")
	require.NoError(t, os.WriteFile(privatePath, private, 0600))
	require.NoError(t, os.WriteFile(publicPath, public, 0644))
	item := &model.SSHKeyItem{
		ID: "SHA256:external", Name: "test-key", PublicKeyPath: publicPath, PrivateKeyPath: &privatePath,
	}
	require.NoError(t, op.Repos.Key.Upsert(ctx, item))

	result := op.KeyRemove(ctx, inputs.KeyInput{Identifiers: []string{item.Name}}, false)
	require.False(t, result.HasErrors(), "%+v", result.Errors())
	for path, want := range map[string][]byte{privatePath: private, publicPath: public} {
		actual, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, want, actual)
	}
	saved, err := op.Repos.Key.GetByName(ctx, item.Name)
	require.NoError(t, err)
	assert.Nil(t, saved)
}

func TestKeyRemovePreservesRowWhenManagedCleanupFails(t *testing.T) {
	ctx := t.Context()
	for _, symlink := range []bool{false, true} {
		name := "directory-at-public-path"
		if symlink {
			name = "symlink-to-keys-directory"
		}
		t.Run(name, func(t *testing.T) {
			keysDir := filepath.Join(t.TempDir(), "keys")
			publicPath := filepath.Join(keysDir, "test-key.pub")
			require.NoError(t, os.Mkdir(keysDir, 0700))
			op := newKeyRemovalOperation(t, keysDir)
			source := filepath.Join(t.TempDir(), "source.pub")
			require.NoError(t, os.WriteFile(source, []byte("ssh-ed25519 YWJj original\n"), 0644))
			item, err := op.KeyImport(ctx, inputs.KeyImportInput{Name: "test-key", PubKeyPath: source})
			require.NoError(t, err)
			require.NoError(t, os.Remove(publicPath))
			var externalPath string
			if symlink {
				require.NoError(t, os.Remove(keysDir))
				externalDir := t.TempDir()
				externalPath = filepath.Join(externalDir, "test-key.pub")
				require.NoError(t, os.WriteFile(externalPath, []byte("external public key"), 0644))
				require.NoError(t, os.Symlink(externalDir, keysDir))
			} else {
				require.NoError(t, os.Mkdir(publicPath, 0700))
			}
			input := inputs.KeyInput{Identifiers: []string{item.Name}}

			result := op.KeyRemove(ctx, input, true)
			require.True(t, result.HasErrors())
			if symlink {
				assert.Contains(t, result.Errors()[0].Message, "open managed key directory")
			} else {
				assert.Contains(t, result.Errors()[0].Message, "verify managed key entry")
			}
			saved, err := op.Repos.Key.GetByName(ctx, item.Name)
			require.NoError(t, err)
			require.NotNil(t, saved)
			assert.Equal(t, publicPath, saved.PublicKeyPath)

			if symlink {
				require.NoError(t, os.Remove(keysDir))
				got, err := os.ReadFile(externalPath)
				require.NoError(t, err)
				assert.Equal(t, "external public key", string(got))
			} else {
				require.NoError(t, os.Remove(publicPath))
			}
			result = op.KeyRemove(ctx, input, false)
			require.False(t, result.HasErrors(), "%+v", result.Errors())
			saved, err = op.Repos.Key.GetByName(ctx, item.Name)
			require.NoError(t, err)
			assert.Nil(t, saved)
		})
	}
}

type failedKeyVMLookup struct {
	*testutil.VMRepo
	err error
}

func (r failedKeyVMLookup) FindBySSHKeyID(context.Context, string) ([]*model.VMItem, error) {
	return nil, r.err
}

func TestKeyRemoveChecksVMReferencesEvenWithForce(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name      string
		reference string
		lookupErr error
	}{
		{name: "stored name", reference: "test-key"},
		{name: "stored fingerprint", reference: "SHA256:dependent"},
		{name: "failed lookup", lookupErr: errors.New("lookup unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keysDir := t.TempDir()
			op := newKeyRemovalOperation(t, keysDir)
			publicPath := filepath.Join(keysDir, "test-key.pub")
			public := []byte("managed public key bytes")
			require.NoError(t, os.WriteFile(publicPath, public, 0644))
			item := &model.SSHKeyItem{ID: "SHA256:dependent", Name: "test-key", PublicKeyPath: publicPath}
			require.NoError(t, op.Repos.Key.Upsert(ctx, item))
			if tc.lookupErr != nil {
				op.Repos.VM = failedKeyVMLookup{VMRepo: testutil.NewVMRepo(), err: tc.lookupErr}
			} else {
				require.NoError(t, op.Repos.VM.Upsert(ctx, &model.VMItem{
					ID: "vm-id", Name: "dependent-vm", SSHKeys: []string{tc.reference},
				}))
			}

			result := op.KeyRemove(ctx, inputs.KeyInput{Identifiers: []string{item.Name}}, true)
			require.True(t, result.HasErrors())
			if tc.lookupErr != nil {
				assert.ErrorIs(t, result.Errors()[0].Exception, tc.lookupErr)
			} else {
				assert.Contains(t, result.Errors()[0].Message, "dependent-vm")
			}
			saved, err := op.Repos.Key.GetByName(ctx, item.Name)
			require.NoError(t, err)
			require.NotNil(t, saved)
			assert.Equal(t, publicPath, saved.PublicKeyPath)
			actual, err := os.ReadFile(publicPath)
			require.NoError(t, err)
			assert.Equal(t, public, actual)
		})
	}
}

func TestKeyRemoveHonorsGeneratedKeyOwnership(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen is unavailable")
	}
	for _, tc := range []struct {
		name         string
		customOutput bool
		replaceEntry string
	}{
		{name: "managed pair"},
		{name: "explicit output inside cache", customOutput: true},
		{name: "replaced private inode", replaceEntry: "generated"},
		{name: "replaced public inode", replaceEntry: "generated.pub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			base := t.TempDir()
			t.Setenv(infra.EnvKey("CONFIG_DIR"), base)
			keysDir := filepath.Join(base, "keys")
			op := newKeyRemovalOperation(t, keysDir)
			repo := key.NewRepository(testutil.NewInMemoryDB(t))
			op.Repos.Key = repo
			op.Services.Key = key.NewService(repo, keysDir)
			create := inputs.KeyCreateInput{Name: "generated"}
			if tc.customOutput {
				create.OutputDir = keysDir
			}
			created, err := op.KeyCreate(ctx, create)
			require.NoError(t, err)
			if tc.name == "managed pair" {
				create.Overwrite = true
				replacement, err := op.KeyCreate(ctx, create)
				require.NoError(t, err)
				assert.NotEqual(t, created.ID, replacement.ID)
				created = replacement
			}
			private := filepath.Join(keysDir, "generated")
			public := private + ".pub"
			privateBytes, err := os.ReadFile(private)
			require.NoError(t, err)
			publicBytes, err := os.ReadFile(public)
			require.NoError(t, err)
			assert.NotEmpty(t, privateBytes)
			assert.NotEmpty(t, publicBytes)
			if tc.replaceEntry != "" {
				path := filepath.Join(keysDir, tc.replaceEntry)
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				// Identical contents under a different inode are still external.
				require.NoError(t, os.Rename(path, path+".original"))
				require.NoError(t, os.WriteFile(path, data, 0600))
			}

			input := inputs.KeyInput{Identifiers: []string{"generated"}}
			result := op.KeyRemove(ctx, input, true)
			stored, err := repo.GetByName(ctx, "generated")
			require.NoError(t, err)
			if tc.replaceEntry != "" {
				require.True(t, result.HasErrors())
				assert.Contains(t, result.Errors()[0].Message, "has changed")
				require.NotNil(t, stored)
				assert.Equal(t, created.ID, stored.ID)
			} else {
				require.False(t, result.HasErrors(), "%+v", result.Errors())
				assert.Nil(t, stored)
			}
			if tc.customOutput || tc.replaceEntry != "" {
				for path, want := range map[string][]byte{private: privateBytes, public: publicBytes} {
					got, err := os.ReadFile(path)
					require.NoError(t, err)
					assert.Equal(t, want, got)
				}
			} else {
				assert.NoFileExists(t, private)
				assert.NoFileExists(t, public)
			}
		})
	}
}

func TestKeyRemovePreservesSourceAlreadyInsideCache(t *testing.T) {
	ctx := t.Context()
	keysDir := t.TempDir()
	op := newKeyRemovalOperation(t, keysDir)
	public := []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILM6vM6Z9PfT6dQ0PtTzL6z8vC0 external\n")
	private := []byte("source private key")
	privatePath := filepath.Join(keysDir, "test-key")
	publicPath := privatePath + ".pub"
	require.NoError(t, os.WriteFile(privatePath, private, 0600))
	require.NoError(t, os.WriteFile(publicPath, public, 0644))
	_, err := op.KeyImport(ctx, inputs.KeyImportInput{Name: "test-key", PubKeyPath: publicPath})
	require.NoError(t, err)

	result := op.KeyRemove(ctx, inputs.KeyInput{Identifiers: []string{"test-key"}}, true)
	require.False(t, result.HasErrors(), "%+v", result.Errors())
	for path, want := range map[string][]byte{privatePath: private, publicPath: public} {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
}

func TestKeyRemoveAndImportOverwritePreserveChangedPublicCopy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace bool
	}{
		{name: "edited bytes"},
		{name: "replacement inode", replace: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			keysDir := t.TempDir()
			op := newKeyRemovalOperation(t, keysDir)
			repo := key.NewRepository(testutil.NewInMemoryDB(t))
			op.Repos.Key = repo
			op.Services.Key = key.NewService(repo, keysDir)
			sources := t.TempDir()
			original := filepath.Join(sources, "original.pub")
			proposed := filepath.Join(sources, "proposed.pub")
			originalBytes := []byte("ssh-ed25519 YWJj original\n")
			proposedBytes := []byte("ssh-ed25519 ZGVm proposed\n")
			require.NoError(t, os.WriteFile(original, originalBytes, 0644))
			require.NoError(t, os.WriteFile(proposed, proposedBytes, 0644))
			item, err := op.KeyImport(ctx, inputs.KeyImportInput{Name: "imported", PubKeyPath: original})
			require.NoError(t, err)

			cached := filepath.Join(keysDir, "imported.pub")
			changed := []byte("ssh-ed25519 Z2hp caller-edit\n")
			if tc.replace {
				require.NoError(t, os.Rename(cached, cached+".owned"))
				changed = originalBytes
			}
			require.NoError(t, os.WriteFile(cached, changed, 0644))

			remove := op.KeyRemove(ctx, inputs.KeyInput{Identifiers: []string{"imported"}}, true)
			require.True(t, remove.HasErrors())
			assert.Contains(t, remove.Errors()[0].Message, "has changed")
			_, err = op.KeyImport(ctx, inputs.KeyImportInput{Name: "imported", PubKeyPath: proposed, Overwrite: true})
			require.ErrorContains(t, err, "has changed")
			_, err = op.KeyImport(ctx, inputs.KeyImportInput{Name: "imported", PubKeyPath: cached, Overwrite: true})
			require.ErrorContains(t, err, "has changed")
			stored, err := repo.GetByName(ctx, "imported")
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Equal(t, item.ID, stored.ID)
			for path, want := range map[string][]byte{original: originalBytes, proposed: proposedBytes, cached: changed} {
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, want, got)
			}
		})
	}
}

func TestManagedPairReplacementAndFingerprintReimport(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen is unavailable")
	}
	ctx := t.Context()
	base := t.TempDir()
	t.Setenv(infra.EnvKey("CONFIG_DIR"), base)
	keysDir := filepath.Join(base, "keys")
	op := newKeyRemovalOperation(t, keysDir)
	repo := key.NewRepository(testutil.NewInMemoryDB(t))
	op.Repos.Key = repo
	op.Services.Key = key.NewService(repo, keysDir)

	created, err := op.KeyCreate(ctx, inputs.KeyCreateInput{Name: "original", SetDefault: true})
	require.NoError(t, err)
	require.NotNil(t, created.PrivateKeyPath)
	publicBytes, err := os.ReadFile(created.PublicKeyPath)
	require.NoError(t, err)
	duplicate := filepath.Join(t.TempDir(), "duplicate.pub")
	require.NoError(t, os.WriteFile(duplicate, publicBytes, 0644))

	reimport, err := op.KeyImport(ctx, inputs.KeyImportInput{Name: "alternate", PubKeyPath: duplicate})
	require.NoError(t, err)
	assert.Equal(t, created.ID, reimport.ID)
	assert.Equal(t, created.Name, reimport.Name)
	assert.Equal(t, created.ManagedKeyIdentity, reimport.ManagedKeyIdentity)
	assert.NoFileExists(t, filepath.Join(keysDir, "alternate.pub"))

	importedBytes := []byte("ssh-ed25519 ZGVm caller-source\n")
	source := filepath.Join(t.TempDir(), "imported.pub")
	require.NoError(t, os.WriteFile(source, importedBytes, 0644))
	input := inputs.KeyImportInput{Name: created.Name, PubKeyPath: source, Overwrite: true}
	require.NoError(t, op.Repos.VM.Upsert(ctx, &model.VMItem{
		ID: "dependent-id", Name: "dependent", SSHKeys: []string{created.ID},
	}))
	_, err = op.KeyImport(ctx, input)
	require.ErrorContains(t, err, "dependent")
	original, err := repo.GetByName(ctx, created.Name)
	require.NoError(t, err)
	require.NotNil(t, original)
	assert.Equal(t, created.ID, original.ID)
	require.NoError(t, op.Repos.VM.Delete(ctx, "dependent-id"))

	replacement, err := op.KeyImport(ctx, input)
	require.NoError(t, err)
	assert.NotEqual(t, created.ID, replacement.ID)
	assert.Equal(t, created.Name, replacement.Name)
	assert.True(t, replacement.IsDefault)
	assert.Nil(t, replacement.PrivateKeyPath)
	assert.NoFileExists(t, *created.PrivateKeyPath)
	cached, err := os.ReadFile(replacement.PublicKeyPath)
	require.NoError(t, err)
	assert.Equal(t, importedBytes, cached)

	result := op.KeyRemove(ctx, inputs.KeyInput{Identifiers: []string{replacement.Name}}, false)
	require.False(t, result.HasErrors(), "%+v", result.Errors())
	assert.NoFileExists(t, replacement.PublicKeyPath)
	cacheEntries, err := os.ReadDir(keysDir)
	require.NoError(t, err)
	assert.Empty(t, cacheEntries)
	for path, want := range map[string][]byte{source: importedBytes, duplicate: publicBytes} {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
}
