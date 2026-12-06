package api_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/core/key"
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
	publicPath := filepath.Join(t.TempDir(), "test-key.pub")
	private := []byte("private bytes with no ownership marker")
	public := []byte("public bytes outside managed storage")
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
			var externalPath string
			if symlink {
				externalDir := t.TempDir()
				externalPath = filepath.Join(externalDir, "test-key.pub")
				require.NoError(t, os.WriteFile(externalPath, []byte("external public key"), 0644))
				require.NoError(t, os.Symlink(externalDir, keysDir))
			} else {
				require.NoError(t, os.MkdirAll(publicPath, 0700))
			}
			op := newKeyRemovalOperation(t, keysDir)
			item := &model.SSHKeyItem{ID: "SHA256:retry", Name: "test-key", PublicKeyPath: publicPath}
			require.NoError(t, op.Repos.Key.Upsert(ctx, item))
			input := inputs.KeyInput{Identifiers: []string{item.Name}}

			result := op.KeyRemove(ctx, input, true)
			require.True(t, result.HasErrors())
			assert.Contains(t, result.Errors()[0].Message, "remove managed public key")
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
