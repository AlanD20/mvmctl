// Package key provides SSH public key management.
// Layer: Core domain — never imports other core/* packages.
package key

import (
	"context"
	"log/slog"
	"os"
	"strings"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// Service provides stateless SSH key operations.
type Service struct {
	repo    Repository
	keysDir string
}

// NewService creates a KeyService.
func NewService(repo Repository, keysDir string) *Service {
	return &Service{
		repo:    repo,
		keysDir: keysDir,
	}
}

// GetPubkey returns the public key content for a key.
func (s *Service) GetPubkey(ctx context.Context, entity any) (string, error) {
	switch e := entity.(type) {
	case *model.SSHKeyItem:
		return readPubKeyFile(e.PublicKeyPath)
	case string:
		resolver := NewResolver(s.repo)
		sshKey, err := resolver.Resolve(ctx, e)
		if err != nil {
			return "", err
		}
		return readPubKeyFile(sshKey.PublicKeyPath)
	default:
		return "", errs.New(errs.CodeKeyError, "Invalid key identifier")
	}
}

// List returns all keys in the cache, optionally verifying filesystem presence.
func (s *Service) List(ctx context.Context, verify bool) ([]*model.SSHKeyItem, error) {
	if verify {
		dir, err := lockKeysDirectory(ctx, s.keysDir)
		if err != nil {
			return nil, err
		}
		if dir != nil {
			defer dir.Close()
		}
	}
	keys, err := s.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	if !verify {
		return keys, nil
	}

	var missingIDs []string
	for _, key := range keys {
		if _, err := os.Stat(key.PublicKeyPath); os.IsNotExist(err) {
			missingIDs = append(missingIDs, key.ID)
		}
	}

	if len(missingIDs) > 0 {
		if err := s.repo.UpdateManyIsPresent(ctx, missingIDs, false); err != nil {
			return nil, err
		}
		keys, err = s.repo.List(ctx)
		if err != nil {
			return nil, err
		}
	}

	return keys, nil
}

// SetDefaults sets multiple keys as default.
// Does NOT clear other defaults.
func (s *Service) SetDefaults(ctx context.Context, keys []*model.SSHKeyItem) error {
	dir, err := lockKeysDirectory(ctx, s.keysDir)
	if err != nil {
		return err
	}
	if dir != nil {
		defer dir.Close()
	}
	for _, k := range keys {
		if err := s.repo.SetDefault(ctx, k.ID); err != nil {
			return err
		}
	}

	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = k.Name
	}
	slog.Info("Set default SSH keys", "names", strings.Join(names, ", "))
	return nil
}

// ClearDefaultKeys clears all default SSH keys.
func (s *Service) ClearDefaultKeys(ctx context.Context) error {
	dir, err := lockKeysDirectory(ctx, s.keysDir)
	if err != nil {
		return err
	}
	if dir != nil {
		defer dir.Close()
	}
	slog.Info("Cleared default SSH keys")
	return s.repo.ClearDefaults(ctx)
}
