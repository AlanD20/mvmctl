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
		if _, err = s.resumeKeyPublication(ctx, dir, keyPublicationRequest{}, nil); err == nil {
			err = s.removeKey(ctx, dir, key)
		}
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
	entries, err := s.managedEntries(key)
	if err != nil {
		return err
	}
	var removeFiles func(context.Context) error
	if dir != nil && len(entries) != 0 {
		if err := s.checkManagedFileReferences(ctx, key, nil, len(entries) == 2, false); err != nil {
			return err
		}
		removeFiles = func(ctx context.Context) error { return removeManagedEntries(ctx, dir, entries) }
	}
	return s.repo.Retire(ctx, key, removeFiles)
}

type managedKeyEntry struct{ name, identity string }

func (s *Service) managedEntries(key *model.SSHKeyItem) ([]managedKeyEntry, error) {
	if !isManagedKey(key) {
		return nil, nil
	}
	public := key.Name + ".pub"
	if filepath.Base(public) != public || key.PublicKeyPath != filepath.Join(s.keysDir, public) {
		return nil, fmt.Errorf("invalid managed public key path")
	}
	switch len(key.ManagedKeyIdentity) {
	case keyDigestLength:
		return []managedKeyEntry{{public, key.ManagedKeyIdentity}}, nil
	case 2 * keyDigestLength:
		if key.PrivateKeyPath == nil || *key.PrivateKeyPath != filepath.Join(s.keysDir, key.Name) {
			return nil, fmt.Errorf("invalid managed private key path")
		}
		return []managedKeyEntry{
			{key.Name, key.ManagedKeyIdentity[:keyDigestLength]},
			{public, key.ManagedKeyIdentity[keyDigestLength:]},
		}, nil
	default:
		return nil, fmt.Errorf("invalid managed key identity")
	}
}

func (s *Service) verifyManagedEntries(ctx context.Context, dir *os.File, key *model.SSHKeyItem) error {
	entries, err := s.managedEntries(key)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		present, err := verifyKeyEntry(ctx, dir, entry.name, entry.identity)
		if err != nil {
			return err
		}
		if !present {
			return fmt.Errorf("managed key entry %q is missing", entry.name)
		}
	}
	return nil
}

func removeManagedEntries(ctx context.Context, dir *os.File, entries []managedKeyEntry) error {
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
	return dir.Sync()
}
