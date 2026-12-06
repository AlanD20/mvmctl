package key

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
)

// An explicit output directory remains caller-owned even if it is the default cache.
const externalKeyIdentity = "external"
const keyDigestLength = 2 * sha256.Size

// A directory flock serializes writers sharing this catalog, including overwrites.
// Closing the returned descriptor releases it without leaving a lock path behind.
func lockKeysDirectory(ctx context.Context, path string) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if path == "" {
		return nil, nil
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return os.NewFile(uintptr(fd), path), nil
		}
		if !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EINTR) {
			break
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	return nil, errors.Join(err, ctx.Err(), unix.Close(fd))
}

func keyDirectoryHandlePath(dir *os.File) string {
	return fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), dir.Fd())
}

// keyEntryIdentity binds the exact regular file and its contents. A copy, hard
// link, or symlink lacks the same evidence even when its bytes match.
func keyEntryIdentity(ctx context.Context, dir *os.File, name string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	var before, after unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil {
		return "", err
	}
	const maxKeyBytes = 1 << 20
	if before.Mode&unix.S_IFMT != unix.S_IFREG || before.Nlink != 1 || before.Size <= 0 || before.Size > maxKeyBytes {
		return "", fmt.Errorf("%q is not a single regular key file", name)
	}
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(file, maxKeyBytes+1))
	if err != nil {
		return "", err
	}
	if err := unix.Fstatat(int(dir.Fd()), name, &after, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		// An unlinked name is never evidence that this open file can be removed.
		return "", fmt.Errorf("key entry %q disappeared or changed during inspection", name)
	}
	if size != before.Size || before.Dev != after.Dev || before.Ino != after.Ino ||
		before.Ctim != after.Ctim || before.Mtim != after.Mtim || before.Size != after.Size {
		return "", fmt.Errorf("key entry %q changed during inspection", name)
	}
	fmt.Fprintf(hash, "\n%d:%d:%d:%d", before.Dev, before.Ino, before.Ctim.Sec, before.Ctim.Nsec)
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func verifyKeyEntry(ctx context.Context, dir *os.File, name, identity string) (bool, error) {
	actual, err := keyEntryIdentity(ctx, dir, name)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("verify managed key entry %q: %w", name, err)
	}
	if actual != identity {
		return false, fmt.Errorf("managed key entry %q has changed", name)
	}
	return true, nil
}

func removeProvenKeyEntry(ctx context.Context, dir *os.File, name, identity string) error {
	present, err := verifyKeyEntry(ctx, dir, name, identity)
	if err != nil || !present {
		return err
	}
	return unlinkKeyEntry(ctx, dir, name)
}

func unlinkKeyEntry(ctx context.Context, dir *os.File, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Unlinkat(int(dir.Fd()), name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	return nil
}

func (s *Service) generateManagedKeypair(
	ctx context.Context,
	dir *os.File,
	params *CreateParams,
	existing *model.SSHKeyItem,
	comment string,
) (string, string, error) {
	dirPath := keyDirectoryHandlePath(dir)
	staging, err := os.MkdirTemp(dirPath, ".key-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(staging)
	private := params.Name
	public := private + ".pub"
	privateStage := filepath.Join(staging, private)
	publicStage := filepath.Join(staging, public)
	content, err := generateKeypair(ctx, privateStage, publicStage, comment, params.Algorithm, params.Bits)
	if err != nil {
		return "", "", err
	}

	if params.Overwrite {
		if err := s.clearManagedOutput(ctx, dir, params.Name, existing); err != nil {
			return "", "", err
		}
	}
	fd := int(dir.Fd())
	err = unix.Renameat2(unix.AT_FDCWD, privateStage, fd, private, unix.RENAME_NOREPLACE)
	if err != nil {
		return "", "", err
	}
	privateIdentity, err := keyEntryIdentity(ctx, dir, private)
	if err != nil {
		return "", "", err
	}
	err = unix.Renameat2(unix.AT_FDCWD, publicStage, fd, public, unix.RENAME_NOREPLACE)
	if err != nil {
		cleanupErr := removeProvenKeyEntry(context.WithoutCancel(ctx), dir, private, privateIdentity)
		return "", "", errors.Join(err, cleanupErr)
	}
	publicIdentity, err := keyEntryIdentity(ctx, dir, public)
	if err != nil {
		return "", "", err
	}
	return content, privateIdentity + publicIdentity, nil
}

func (s *Service) clearManagedOutput(
	ctx context.Context,
	dir *os.File,
	name string,
	existing *model.SSHKeyItem,
) error {
	if existing != nil && len(existing.ManagedKeyIdentity) == 2*keyDigestLength {
		return s.removeManagedEntries(ctx, dir, existing)
	}
	var stat unix.Stat_t
	err := unix.Fstatat(int(dir.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if err == nil {
		return fmt.Errorf("existing private key %q lacks managed ownership. Move it before overwriting", name)
	}
	if !errors.Is(err, unix.ENOENT) {
		return err
	}
	if existing != nil {
		return s.removeManagedEntries(ctx, dir, existing)
	}
	return nil
}

func sameKeyFile(first, second string) bool {
	source, err := os.Stat(first)
	if err != nil {
		return false
	}
	cached, err := os.Stat(second)
	return err == nil && os.SameFile(source, cached)
}

func writeImportedKey(ctx context.Context, dir *os.File, name, content, previousIdentity string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(keyDirectoryHandlePath(dir), ".import-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(staging)
	path := filepath.Join(staging, "key.pub")
	if err := os.WriteFile(path, []byte(content+"\n"), 0666); err != nil {
		return "", err
	}
	if previousIdentity != "" {
		if err := removeProvenKeyEntry(ctx, dir, name, previousIdentity); err != nil {
			return "", err
		}
	}
	if err := unix.Renameat2(unix.AT_FDCWD, path, int(dir.Fd()), name, unix.RENAME_NOREPLACE); err != nil {
		return "", err
	}
	return keyEntryIdentity(ctx, dir, name)
}
