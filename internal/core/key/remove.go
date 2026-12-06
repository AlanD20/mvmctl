package key

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// Remove cleans the managed public key entry before deleting its catalog record.
func (s *Service) Remove(ctx context.Context, key *model.SSHKeyItem) error {
	if err := s.removeManagedPublicKey(ctx, key); err != nil {
		slog.Error("remove managed public key", "key_id", key.ID, "error", err)
		return errs.WrapMsg(errs.CodeKeyError,
			fmt.Sprintf("remove managed public key (%v). Retry after resolving the error", err), err)
	}
	if err := s.repo.Delete(ctx, key.ID); err != nil {
		slog.Error("delete SSH key record", "key_id", key.ID, "error", err)
		return errs.WrapMsg(errs.CodeKeyError,
			fmt.Sprintf("delete SSH key record (%v). Retry removal", err), err)
	}
	return nil
}

func (s *Service) removeManagedPublicKey(ctx context.Context, key *model.SSHKeyItem) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Private paths have no ownership marker and can refer to an import source.
	name := key.Name + ".pub"
	if s.keysDir == "" || filepath.Base(name) != name || key.PublicKeyPath != filepath.Join(s.keysDir, name) {
		return nil
	}

	dir, err := filepath.Abs(s.keysDir)
	if err != nil {
		return err
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, dir, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Unlinkat(fd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	return nil
}
