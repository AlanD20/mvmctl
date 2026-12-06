package key

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
)

type publicationTestRepo struct {
	Repository
	current    *model.SSHKeyItem
	failBefore error
	failAfter  error
}

func (r *publicationTestRepo) GetByName(_ context.Context, name string) (*model.SSHKeyItem, error) {
	if r.current == nil || r.current.Name != name {
		return nil, nil
	}
	return r.current, nil
}

func (r *publicationTestRepo) Replace(_ context.Context, previous, next *model.SSHKeyItem) error {
	if previous != nil && previous.IsDefault {
		next.IsDefault = true
	}
	if r.failBefore != nil && r.current.ID != next.ID {
		return r.failBefore
	}
	r.current = next
	return r.failAfter
}

func TestManagedKeypairPublicationResumesExactStagedPair(t *testing.T) {
	for _, interruptedAfter := range []string{"private rename", "both renames", "failed commit", "uncertain commit"} {
		t.Run(interruptedAfter, func(t *testing.T) {
			ctx := t.Context()
			dirPath := t.TempDir()
			dir, err := lockKeysDirectory(ctx, dirPath)
			require.NoError(t, err)
			defer dir.Close()

			privatePath := filepath.Join(dirPath, "identity")
			oldBytes := []string{"previous private", "ssh-ed25519 YWJj previous"}
			newBytes := []string{"candidate private", "ssh-ed25519 ZGVm candidate"}
			previous, err := newKeyItem("identity", oldBytes[1], privatePath+".pub", &privatePath, true)
			require.NoError(t, err)
			next, err := newKeyItem("identity", newBytes[1], privatePath+".pub", &privatePath, false)
			require.NoError(t, err)
			request := keyPublicationRequest{
				Operation: "create", Name: "identity", Source: dirPath, Algorithm: "ed25519",
				Overwrite: true, Comment: "candidate",
			}
			stagePath, err := os.MkdirTemp(dirPath, ".stage-test-")
			require.NoError(t, err)
			stage, err := os.Open(stagePath)
			require.NoError(t, err)

			record := keyPublication{Request: request, Next: *next, PreviousID: previous.ID}
			for index, stageName := range []string{"key", "key.pub"} {
				final := "identity"
				if stageName == "key.pub" {
					final += ".pub"
				}
				require.NoError(t, os.WriteFile(filepath.Join(dirPath, final), []byte(oldBytes[index]), 0600))
				require.NoError(t, os.WriteFile(filepath.Join(stagePath, stageName), []byte(newBytes[index]), 0600))
				oldFile, err := inspectKeyEntry(ctx, dir, final)
				require.NoError(t, err)
				newFile, err := inspectKeyEntry(ctx, stage, stageName)
				require.NoError(t, err)
				record.OldIdentity += oldFile.Exact
				record.Entries = append(record.Entries, keyPublicationEntry{
					Stage: stageName, Final: final, Old: oldFile, New: newFile,
				})
			}
			previous.ManagedKeyIdentity = record.OldIdentity
			repo := &publicationTestRepo{current: previous}
			service := NewService(repo, dirPath)
			sealed, err := sealKeyPublication(ctx, dir, stage, &record)
			require.NoError(t, err)
			require.True(t, sealed)

			switch interruptedAfter {
			case "private rename":
				require.NoError(t, record.Entries[0].move(ctx, dir, stage, true))
			case "both renames":
				require.NoError(t, record.move(ctx, dir, stage, true))
			case "failed commit":
				repo.failBefore = errors.New("catalog commit refused")
				_, err := service.finishKeyPublication(ctx, dir, stage, &record, previous)
				require.ErrorIs(t, err, repo.failBefore)
				catalog, err := repo.GetByName(ctx, "identity")
				require.NoError(t, err)
				require.Equal(t, previous.ID, catalog.ID)
				assert.True(t, catalog.IsDefault)
				for index, suffix := range []string{"", ".pub"} {
					bytes, err := os.ReadFile(privatePath + suffix)
					require.NoError(t, err)
					assert.Equal(t, oldBytes[index], string(bytes))
				}
				repo.failBefore = nil
			case "uncertain commit":
				repo.failAfter = errors.New("catalog commit acknowledgment lost")
				_, err := service.finishKeyPublication(ctx, dir, stage, &record, previous)
				require.ErrorIs(t, err, repo.failAfter)
				repo.failAfter = nil
			}
			require.NoError(t, stage.Close())
			require.NoError(t, dir.Close())

			reopened := NewService(repo, dirPath)
			replacement, err := reopened.CreateKeypair(ctx, &CreateParams{
				Managed: true, OutputDir: dirPath, Name: "identity", Algorithm: "ed25519",
				Overwrite: true, Comment: "candidate",
			}, nil)
			require.NoError(t, err)
			assert.Equal(t, next.ID, replacement.ID)
			assert.Equal(t, privatePath+".pub", replacement.PublicKeyPath)
			assert.True(t, replacement.IsDefault)
			assert.NoDirExists(t, filepath.Join(dirPath, keyPublicationDir))
			for index, suffix := range []string{"", ".pub"} {
				bytes, err := os.ReadFile(privatePath + suffix)
				require.NoError(t, err)
				assert.Equal(t, newBytes[index], string(bytes))
			}
		})
	}
}
