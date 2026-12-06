package key

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// Remove cleans managed key entries before deleting the matching catalog record.
func (s *Service) Remove(ctx context.Context, key *model.SSHKeyItem) error {
	dir, err := lockKeysDirectory(ctx, s.keysDir)
	if err != nil {
		err = fmt.Errorf("open managed key directory: %w", err)
	} else {
		if dir != nil {
			defer dir.Close()
		}
		err = s.removeKey(ctx, dir, key)
	}
	if err != nil {
		slog.Error("remove SSH key", "key_id", key.ID, "error", err)
		return errs.WrapMsg(
			errs.CodeKeyError,
			fmt.Sprintf("remove SSH key (%v). Retry after resolving the error", err),
			err,
		)
	}
	return nil
}

func (s *Service) removeKey(ctx context.Context, dir *os.File, selected *model.SSHKeyItem) error {
	key, err := s.repo.GetByName(ctx, selected.Name)
	if err != nil || key == nil {
		return err
	}
	if key.ID != selected.ID || key.ManagedKeyIdentity != selected.ManagedKeyIdentity ||
		key.PublicKeyPath != selected.PublicKeyPath {
		return fmt.Errorf("key catalog entry changed before removal")
	}
	if dir != nil {
		if err := s.removeManagedEntries(ctx, dir, key); err != nil {
			return err
		}
	}
	return s.repo.Delete(ctx, key.ID)
}

func (s *Service) removeManagedEntries(ctx context.Context, dir *os.File, key *model.SSHKeyItem) error {
	public := key.Name + ".pub"
	if key.ManagedKeyIdentity == externalKeyIdentity || filepath.Base(public) != public ||
		key.PublicKeyPath != filepath.Join(s.keysDir, public) {
		return nil
	}
	switch len(key.ManagedKeyIdentity) {
	case 0:
		return nil
	case keyDigestLength:
		return removeProvenKeyEntry(ctx, dir, public, key.ManagedKeyIdentity)
	case 2 * keyDigestLength:
		if key.PrivateKeyPath == nil || *key.PrivateKeyPath != filepath.Join(s.keysDir, key.Name) {
			return fmt.Errorf("invalid managed key identity path")
		}
	default:
		return fmt.Errorf("invalid managed key identity")
	}
	entries := []struct{ name, identity string }{
		{key.Name, key.ManagedKeyIdentity[:keyDigestLength]},
		{public, key.ManagedKeyIdentity[keyDigestLength:]},
	}
	// Preflight both entries so an existing mismatch leaves the pair intact.
	for _, entry := range entries {
		if _, err := verifyKeyEntry(ctx, dir, entry.name, entry.identity); err != nil {
			return err
		}
	}
	for _, entry := range entries {
		if err := removeProvenKeyEntry(ctx, dir, entry.name, entry.identity); err != nil {
			return fmt.Errorf("remove managed key entry %q: %w", entry.name, err)
		}
	}
	return nil
}
