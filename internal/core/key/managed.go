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
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
	"mvmctl/pkg/errs"
)

// An explicit output directory remains caller-owned even if it is the default cache.
const externalKeyIdentity = "external"
const keyDigestLength = 2 * sha256.Size

// A directory flock serializes writers sharing this catalog, including overwrites.
// Closing the returned descriptor releases it without leaving a lock path behind.
func lockKeysDirectory(ctx context.Context, path string) (*os.File, error) {
	return lockKeyDirectoryMode(ctx, path, unix.LOCK_EX)
}

// HoldLaunchKeys rechecks the provisioned keys and prevents retirement until
// the caller closes the hold after registering the VM. Acquire before the VM
// writer transaction to preserve the directory-before-catalog lock order.
func (s *Service) HoldLaunchKeys(
	ctx context.Context, selected []*model.SSHKeyItem, provisioned []string,
) (io.Closer, error) {
	dir, err := lockKeyDirectoryMode(ctx, s.keysDir, unix.LOCK_SH)
	if err != nil {
		return nil, err
	}
	if dir == nil {
		return nil, errs.New(errs.CodeKeyError, "managed key directory is unavailable")
	}
	if err := s.checkLaunchKeys(ctx, dir, selected, provisioned); err != nil {
		return nil, errors.Join(err, dir.Close())
	}
	return dir, nil
}

func (s *Service) checkLaunchKeys(
	ctx context.Context, dir *os.File, selected []*model.SSHKeyItem, provisioned []string,
) error {
	for _, key := range selected {
		current, err := s.repo.Get(ctx, key.ID)
		if err != nil {
			return err
		}
		if current == nil || !current.IsPresent || current.Fingerprint != key.ID || !sameCatalogKeyOwner(current, key) {
			return errs.New(errs.CodeVMSSHKeyNotFound, "selected SSH key changed before launch",
				errs.WithClass(errs.ClassConflict), errs.WithEntity(key.ID))
		}
		if err := s.verifyManagedEntries(ctx, dir, current); err != nil {
			return err
		}
	}
	actual, err := ReadSelectedPublicKeys(ctx, selected)
	if err != nil {
		return err
	}
	if !slices.Equal(actual, provisioned) {
		return errs.New(errs.CodeKeyError, "selected SSH key contents changed before launch",
			errs.WithClass(errs.ClassConflict))
	}
	return nil
}

func lockKeyDirectoryMode(ctx context.Context, path string, mode int) (*os.File, error) {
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
		err = unix.Flock(fd, mode|unix.LOCK_NB)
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
	file, err := inspectKeyEntry(ctx, dir, name)
	return file.Exact, err
}

// A rename changes ctime. The journal additionally records an identity that
// survives a rename, including the inode, bytes, mode, owner and mtime.
type keyFileIdentity struct {
	Exact string
	Moved string
}

func inspectKeyEntry(ctx context.Context, dir *os.File, name string) (keyFileIdentity, error) {
	if err := ctx.Err(); err != nil {
		return keyFileIdentity{}, err
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return keyFileIdentity{}, err
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	var before, after unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil {
		return keyFileIdentity{}, err
	}
	const maxKeyBytes = 1 << 20
	if before.Mode&unix.S_IFMT != unix.S_IFREG || before.Nlink != 1 || before.Size <= 0 || before.Size > maxKeyBytes {
		return keyFileIdentity{}, fmt.Errorf("%q is not a single regular key file", name)
	}
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(file, maxKeyBytes+1))
	if err != nil {
		return keyFileIdentity{}, err
	}
	if err := unix.Fstatat(int(dir.Fd()), name, &after, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		// An unlinked name is never evidence that this open file can be removed.
		return keyFileIdentity{}, fmt.Errorf("key entry %q disappeared or changed during inspection", name)
	}
	if size != before.Size || before.Dev != after.Dev || before.Ino != after.Ino ||
		before.Ctim != after.Ctim || before.Mtim != after.Mtim || before.Size != after.Size ||
		before.Mode != after.Mode || before.Uid != after.Uid || before.Gid != after.Gid || before.Nlink != after.Nlink {
		return keyFileIdentity{}, fmt.Errorf("key entry %q changed during inspection", name)
	}
	content := hash.Sum(nil)
	fmt.Fprintf(hash, "\n%d:%d:%d:%d", before.Dev, before.Ino, before.Ctim.Sec, before.Ctim.Nsec)
	exact := hex.EncodeToString(hash.Sum(nil))
	hash.Reset()
	hash.Write(content)
	fmt.Fprintf(hash, "\n%d:%d:%d:%d:%d:%d:%d",
		before.Dev, before.Ino, before.Mtim.Sec, before.Mtim.Nsec, before.Mode, before.Uid, before.Gid)
	return keyFileIdentity{Exact: exact, Moved: hex.EncodeToString(hash.Sum(nil))}, nil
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

func sameKeyFile(first, second string) bool {
	source, err := os.Stat(first)
	if err != nil {
		return false
	}
	cached, err := os.Stat(second)
	return err == nil && os.SameFile(source, cached)
}
