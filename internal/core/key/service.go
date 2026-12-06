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

// GetPubkeys returns public key contents for multiple keys.
func (s *Service) GetPubkeys(ctx context.Context, keys any) ([]string, error) {
	switch k := keys.(type) {
	case []string:
		// Use ResolveMany to handle names, ID prefixes, and .pub file paths.
		resolver := NewResolver(s.repo)
		result, err := resolver.ResolveMany(ctx, k)
		if err != nil {
			return nil, err
		}
		if len(result.Errors) > 0 && len(result.Items) == 0 {
			return nil, errs.New(errs.CodeKeyError, result.Errors[0])
		}
		contents := make([]string, 0, len(result.Items))
		for _, key := range result.Items {
			content, err := readPubKeyFile(key.PublicKeyPath)
			if err != nil {
				return nil, err
			}
			contents = append(contents, content)
		}
		// If there were partial errors, log them but still return the content we have.
		for _, errMsg := range result.Errors {
			slog.Warn("SSH key resolution", "error", errMsg)
		}
		return contents, nil
	case []*model.SSHKeyItem:
		contents := make([]string, 0, len(k))
		for _, key := range k {
			content, err := readPubKeyFile(key.PublicKeyPath)
			if err != nil {
				return nil, err
			}
			contents = append(contents, content)
		}
		return contents, nil
	default:
		return nil, errs.New(errs.CodeKeyError, "invalid keys type: expected []string or []*SSHKeyItem")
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
