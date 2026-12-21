package key

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

const keyPublicationAborted = "aborted"

// KeyReferenceCheck guards the retirement of an existing key fingerprint.
type KeyReferenceCheck func(context.Context, *model.SSHKeyItem) error

func (s *Service) resumeKeyPublication(
	ctx context.Context,
	dir *os.File,
	request keyPublicationRequest,
	checkReferences KeyReferenceCheck,
) (*model.SSHKeyItem, error) {
	if dir == nil {
		return nil, nil
	}
	stage, record, err := openKeyPublication(ctx, dir)
	if err != nil || record == nil {
		return nil, err
	}
	defer stage.Close()
	// A prior directory sync may have returned an uncertain outcome.
	if err := dir.Sync(); err != nil {
		return nil, err
	}
	current, err := s.repo.GetByName(ctx, record.Request.Name)
	if err != nil {
		return nil, err
	}
	aborted, err := keyPublicationAbortedState(ctx, stage)
	if err != nil {
		return nil, err
	}
	if aborted {
		if err := stage.Sync(); err != nil {
			return nil, err
		}
		return nil, record.cleanup(ctx, dir, stage, "")
	}
	if current != nil && current.ID == record.Next.ID {
		identity, published, err := record.publishedIdentity(ctx, dir)
		if err != nil {
			return nil, err
		}
		publishedOwner := record.Next
		publishedOwner.ManagedKeyIdentity = identity
		if published && sameCatalogKeyOwner(current, &publishedOwner) {
			if err := record.cleanup(ctx, dir, stage, identity); err != nil {
				return nil, err
			}
			if record.Request == request {
				return current, nil
			}
			return nil, nil
		}
	}
	if (current == nil && record.PreviousID != "") || (current != nil && current.ID != record.PreviousID) {
		return nil, fmt.Errorf("key catalog changed during pending key publication")
	}
	if current != nil && current.ManagedKeyIdentity != record.OldIdentity {
		restored, err := record.restoredIdentity(ctx, dir)
		if err != nil || current.ManagedKeyIdentity != restored {
			return nil, fmt.Errorf("key catalog ownership changed during pending key publication: %v", err)
		}
	}
	if record.Request != request {
		if err := s.restoreKeyPublication(ctx, dir, stage, record, current); err != nil {
			return nil, err
		}
		if err := markKeyPublicationAborted(ctx, stage); err != nil {
			return nil, err
		}
		return nil, record.cleanup(ctx, dir, stage, "")
	}
	if err := checkKeyReplacementReferences(ctx, checkReferences, current); err != nil {
		return nil, errors.Join(err, s.restoreKeyPublication(ctx, dir, stage, record, current))
	}
	return s.finishKeyPublication(ctx, dir, stage, record, current)
}

func markKeyPublicationAborted(ctx context.Context, stage *os.File) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Mkdirat(int(stage.Fd()), keyPublicationAborted, 0700); err != nil {
		return err
	}
	return stage.Sync()
}

func keyPublicationAbortedState(ctx context.Context, stage *os.File) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var info unix.Stat_t
	err := unix.Fstatat(int(stage.Fd()), keyPublicationAborted, &info, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode&unix.S_IFMT != unix.S_IFDIR {
		return false, fmt.Errorf("invalid managed key publication abort marker")
	}
	return true, nil
}

func checkKeyReplacementReferences(
	ctx context.Context,
	checkReferences KeyReferenceCheck,
	old *model.SSHKeyItem,
) error {
	if old != nil && checkReferences != nil {
		return checkReferences(ctx, old)
	}
	return nil
}

func (s *Service) restoreKeyPublication(
	ctx context.Context,
	dir, stage *os.File,
	record *keyPublication,
	old *model.SSHKeyItem,
) error {
	if err := record.move(ctx, dir, stage, false); err != nil {
		return err
	}
	if old == nil || !isManagedKey(old) {
		return nil
	}
	identity, err := record.restoredIdentity(ctx, dir)
	if err != nil || old.ManagedKeyIdentity == identity {
		return err
	}
	restored := *old
	restored.ManagedKeyIdentity = identity
	return s.repo.Replace(ctx, old, &restored)
}

func (p keyPublication) restoredIdentity(ctx context.Context, dir *os.File) (string, error) {
	if p.OldIdentity == "" || p.OldIdentity == externalKeyIdentity {
		return p.OldIdentity, nil
	}
	var identity string
	for index, entry := range p.Entries {
		if len(p.OldIdentity) == keyDigestLength && entry.Stage == "key" {
			continue
		}
		if entry.Old.Moved == "" {
			start := 0
			if len(p.OldIdentity) == 2*keyDigestLength {
				start = index * keyDigestLength
			}
			identity += p.OldIdentity[start : start+keyDigestLength]
			continue
		}
		final, err := inspectKeyEntry(ctx, dir, entry.Final)
		if err != nil || final.Moved != entry.Old.Moved {
			return "", fmt.Errorf("restored key identity changed for %q: %v", entry.Final, err)
		}
		identity += final.Exact
	}
	return identity, nil
}

func (s *Service) finishKeyPublication(
	ctx context.Context,
	dir, stage *os.File,
	record *keyPublication,
	old *model.SSHKeyItem,
) (*model.SSHKeyItem, error) {
	if err := record.move(ctx, dir, stage, true); err != nil {
		restoreErr := s.restoreKeyPublication(context.WithoutCancel(ctx), dir, stage, record, old)
		return nil, errors.Join(err, restoreErr)
	}
	identity, published, err := record.publishedIdentity(ctx, dir)
	if err != nil || !published {
		restoreErr := s.restoreKeyPublication(context.WithoutCancel(ctx), dir, stage, record, old)
		return nil, errors.Join(fmt.Errorf("verify published key files: %v", err), restoreErr)
	}
	next := record.Next
	next.ManagedKeyIdentity = identity
	if err := s.repo.Replace(ctx, old, &next); err != nil {
		// Commit may have succeeded. Confirm the catalog outcome before restoring any files.
		recoveryCtx := context.WithoutCancel(ctx)
		current, readErr := s.repo.GetByName(recoveryCtx, next.Name)
		if readErr != nil {
			return nil, errors.Join(err, readErr)
		}
		if sameCatalogKeyOwner(current, &next) {
			return nil, err
		}
		if sameCatalogKeyOwner(current, old) {
			return nil, errors.Join(err, s.restoreKeyPublication(recoveryCtx, dir, stage, record, current))
		}
		return nil, fmt.Errorf("key catalog changed after uncertain publication: %w", err)
	}
	if err := record.cleanup(ctx, dir, stage, identity); err != nil {
		return nil, err
	}
	return &next, nil
}

func isManagedKey(key *model.SSHKeyItem) bool {
	return key != nil && key.ManagedKeyIdentity != "" && key.ManagedKeyIdentity != externalKeyIdentity
}

func (s *Service) stageKeyPublication(
	ctx context.Context,
	dir, stage *os.File,
	request keyPublicationRequest,
	next, old *model.SSHKeyItem,
	pair, copyPublic bool,
) (bool, *model.SSHKeyItem, error) {
	record := keyPublication{Request: request, Next: *next}
	if old != nil {
		record.PreviousID = old.ID
		record.OldIdentity = old.ManagedKeyIdentity
	}
	oldEntries, err := s.managedEntries(old)
	if err != nil {
		return false, nil, err
	}
	var oldPrivate, oldPublic string
	if len(oldEntries) > 0 {
		oldPublic = oldEntries[len(oldEntries)-1].identity
		if len(oldEntries) == 2 {
			oldPrivate = oldEntries[0].identity
		}
		if err := s.checkManagedFileReferences(ctx, old, next, oldPrivate != "", pair); err != nil {
			return false, nil, err
		}
	}
	for _, spec := range []struct {
		staged, final, previous string
		create                  bool
	}{
		{"key", next.Name, oldPrivate, pair},
		{"key.pub", next.Name + ".pub", oldPublic, copyPublic},
	} {
		if !spec.create && spec.previous == "" {
			continue
		}
		entry := keyPublicationEntry{Stage: spec.staged, Final: spec.final}
		var err error
		entry.Old, err = keyEntryIfPresent(ctx, dir, spec.final)
		if err != nil {
			return false, nil, err
		}
		if entry.Old.Exact != "" && entry.Old.Exact != spec.previous {
			if spec.previous == "" {
				return false, nil, errs.AlreadyExists(errs.CodeKeyAlreadyExists,
					fmt.Sprintf("key file %q lacks managed ownership. Move it before replacing", spec.final))
			}
			return false, nil, fmt.Errorf("managed key entry %q has changed", spec.final)
		}
		if spec.create {
			entry.New, err = inspectKeyEntry(ctx, stage, spec.staged)
			if err != nil {
				return false, nil, err
			}
			if err := syncKeyStageFile(ctx, stage, spec.staged); err != nil {
				return false, nil, err
			}
		}
		record.Entries = append(record.Entries, entry)
	}
	sealed, err := sealKeyPublication(ctx, dir, stage, &record)
	if err != nil {
		return sealed, nil, err
	}
	item, err := s.finishKeyPublication(ctx, dir, stage, &record, old)
	return true, item, err
}

func syncKeyStageFile(ctx context.Context, stage *os.File, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fd, err := unix.Openat(int(stage.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), name)
	return errors.Join(file.Sync(), file.Close())
}

func (s *Service) checkManagedFileReferences(
	ctx context.Context,
	old, next *model.SSHKeyItem,
	managedPrivate, publishPair bool,
) error {
	// Public imports may hold a caller-owned sibling private path. When it
	// aliases the retired managed private file, ownership cannot be dropped.
	if managedPrivate && !publishPair && next != nil && next.PrivateKeyPath != nil &&
		(samePath(old.PrivateKeyPath, next.PrivateKeyPath) || sameKeyFile(*old.PrivateKeyPath, *next.PrivateKeyPath)) {
		return fmt.Errorf("managed private key is referenced by the replacement")
	}
	keys, err := s.repo.List(ctx)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if key.ID == old.ID {
			continue
		}
		if key.PublicKeyPath == old.PublicKeyPath || sameKeyFile(key.PublicKeyPath, old.PublicKeyPath) ||
			managedPrivate && key.PrivateKeyPath != nil &&
				(samePath(old.PrivateKeyPath, key.PrivateKeyPath) || sameKeyFile(*old.PrivateKeyPath, *key.PrivateKeyPath)) {
			return fmt.Errorf("managed key files are referenced by key %q", key.Name)
		}
	}
	return nil
}

func samePath(first, second *string) bool {
	return first != nil && second != nil && filepath.Clean(*first) == filepath.Clean(*second)
}
