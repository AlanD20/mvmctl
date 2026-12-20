package key_test

import (
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"mvmctl/internal/core/key"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/testutil"
	"mvmctl/pkg/errs"
)

// --- Helpers ---

// setupPubKeyFile writes a public key file to a temp dir and returns its path.
func setupPubKeyFile(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "key.pub")
	require.NoError(t, os.WriteFile(path, []byte(content+"\n"), 0644))
	return path
}

func TestReadSelectedPublicKeysChecksTheProvisionedFingerprint(t *testing.T) {
	first, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	second, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	selected, err := ssh.NewPublicKey(first)
	require.NoError(t, err)
	replacement, err := ssh.NewPublicKey(second)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "selected.pub")
	selection := []*model.SSHKeyItem{{ID: ssh.FingerprintSHA256(selected), PublicKeyPath: path}}
	original := ssh.MarshalAuthorizedKey(selected)
	require.NoError(t, os.WriteFile(path, original, 0600))
	keys, err := key.ReadSelectedPublicKeys(t.Context(), selection)
	require.NoError(t, err)
	assert.Equal(t, []string{strings.TrimSpace(string(original))}, keys)

	for name, content := range map[string][]byte{
		"different key": ssh.MarshalAuthorizedKey(replacement),
		"extra entry":   append(append([]byte(nil), original...), ssh.MarshalAuthorizedKey(replacement)...),
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, content, 0600))
			keys, err := key.ReadSelectedPublicKeys(t.Context(), selection)
			require.ErrorContains(t, err, "differs from its catalog fingerprint")
			assert.Nil(t, keys)
		})
	}
}

// --- NewService ---
// Rationale: Verify the constructor returns a usable, non-nil service.

func TestNewService(t *testing.T) {
	repo := testutil.NewKeyRepo()
	svc := key.NewService(repo, t.TempDir())
	require.NotNil(t, svc)
}

// --- GetPubkey ---
// Rationale: GetPubkey dispatches by entity type. *SSHKeyItem reads the file
// directly. string resolves via repo then reads. Wrong types must return
// a DomainError with CodeKeyError, not panic.

func TestService_GetPubkey(t *testing.T) {
	ctx := context.Background()

	pubKeyContent := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAILM6vM6Z9PfT6dQ0PtTzL6z8vC0 test@host"
	pubKeyPath := setupPubKeyFile(t, pubKeyContent)

	missingFilePath := filepath.Join(t.TempDir(), "nonexistent.pub")

	testKey := &model.SSHKeyItem{
		ID:            "SHA256:abc123",
		Name:          "test-key",
		Fingerprint:   "SHA256:abc123",
		PublicKeyPath: pubKeyPath,
		IsPresent:     true,
	}

	tests := map[string]struct {
		entity   any
		seedRepo func(context.Context, *testutil.KeyRepo)
		want     string
		wantErr  string
	}{
		// Error paths FIRST — establish error contract
		"invalid_type": {
			entity:  int(42),
			wantErr: "Invalid key identifier",
		},
		"file_not_found": {
			entity: &model.SSHKeyItem{
				ID:            "SHA256:missing",
				Name:          "missing",
				PublicKeyPath: missingFilePath,
			},
			wantErr: "Public key file not found",
		},
		"not_found_string": {
			entity:  "nonexistent",
			wantErr: "Key not found",
		},

		// Happy paths
		"sshkey_item": {
			entity: testKey,
			want:   pubKeyContent,
		},
		"string_resolved": {
			entity: "test-key",
			seedRepo: func(_ context.Context, repo *testutil.KeyRepo) {
				require.NoError(t, repo.Upsert(ctx, testKey))
			},
			want: pubKeyContent,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			repo := testutil.NewKeyRepo()
			svc := key.NewService(repo, filepath.Dir(pubKeyPath))
			if tc.seedRepo != nil {
				tc.seedRepo(ctx, repo)
			}

			got, err := svc.GetPubkey(ctx, tc.entity)

			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				var de *errs.DomainError
				if ok := errors.As(err, &de); ok {
					assert.NotEmpty(t, de.Code,
						"error code must not be empty; got message: %s", de.Message)
				}
				return
			}
			require.NoError(t, err)
			if diff := cmp.Diff(tc.want, got); diff != "" {
				t.Errorf("GetPubkey() mismatch (-want +got):\n%s", diff)
			}
		})
	}

	// Context cancellation: the *SSHKeyItem path does not use ctx (it reads
	// a file directly). Cancellation should not affect this path. With the
	// in-memory repo even the string path is a no-op — the test documents
	// that the function does not panic or hang on cancelled context.
	t.Run("context_cancelled_sshkey_item", func(t *testing.T) {
		cctx, cancel := context.WithCancel(context.Background())
		cancel()

		repo := testutil.NewKeyRepo()
		svc := key.NewService(repo, filepath.Dir(pubKeyPath))

		got, err := svc.GetPubkey(cctx, testKey)
		require.NoError(t, err)
		if diff := cmp.Diff(pubKeyContent, got); diff != "" {
			t.Errorf("GetPubkey() mismatch (-want +got):\n%s", diff)
		}
	})

	t.Run("context_cancelled_string", func(t *testing.T) {
		cctx, cancel := context.WithCancel(context.Background())
		cancel()

		repo := testutil.NewKeyRepo()
		require.NoError(t, repo.Upsert(ctx, testKey))
		svc := key.NewService(repo, filepath.Dir(pubKeyPath))

		got, err := svc.GetPubkey(cctx, "test-key")
		// With in-memory repo the context is not checked, so this
		// succeeds. With a real SQLite repo this would error.
		require.NoError(t, err)
		if diff := cmp.Diff(pubKeyContent, got); diff != "" {
			t.Errorf("GetPubkey() mismatch (-want +got):\n%s", diff)
		}
	})
}

func TestLaunchHoldGuardsProvisionedKeysUntilRegistration(t *testing.T) {
	ctx := t.Context()
	repo := key.NewRepository(testutil.NewInMemoryDB(t))
	svc := key.NewService(repo, t.TempDir())
	public, _, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	selected, err := ssh.NewPublicKey(public)
	require.NoError(t, err)
	content := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(selected)))
	item, err := svc.Import(ctx, "operator", setupPubKeyFile(t, content), content, false, false, nil)
	require.NoError(t, err)
	keys := []*model.SSHKeyItem{item}
	_, err = svc.HoldLaunchKeys(ctx, keys, []string{"restrict " + content})
	require.ErrorContains(t, err, "contents changed")

	hold, err := svc.HoldLaunchKeys(ctx, keys, []string{content})
	require.NoError(t, err)
	timeout, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	err = svc.Remove(timeout, item)
	require.NoError(t, hold.Close())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.FileExists(t, item.PublicKeyPath)
	require.NoError(t, svc.Remove(ctx, item))
	_, err = svc.HoldLaunchKeys(ctx, keys, []string{content})
	assert.ErrorContains(t, err, "selected SSH key changed")
}
