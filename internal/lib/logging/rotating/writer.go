// Package rotating provides a context-aware rotating log writer.
// Layer: Lib leaf utility — imports only the standard library and external dependencies.
package rotating

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

const (
	managedFileMode = 0o600
	lockRetryDelay  = 5 * time.Millisecond

	logOpenFlags  = unix.O_RDWR | unix.O_APPEND | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
	lockOpenFlags = unix.O_RDWR | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK
)

// RotatingFileWriter writes complete records while serializing rotation across writer instances and processes.
//
// THREAD-SAFE: gate serializes the complete descriptor, rotation, write, and close lifecycle within one process.
type RotatingFileWriter struct {
	path        string
	lockPath    string
	maxBytes    int64
	backupCount int
	deps        writerDependencies

	// gate guards both descriptors and the complete write, rotation, and close lifecycle.
	gate      chan struct{}
	fileFD    int
	lockFD    int
	lockStat  unix.Stat_t
	closed    bool
	closeErr  error
	poisoned  bool
	poisonErr error
}

type writerDependencies struct {
	open     func(context.Context, string, int, uint32) (int, error)
	fchmod   func(context.Context, int, uint32) error
	fstat    func(context.Context, int, *unix.Stat_t) error
	lstat    func(context.Context, string, *unix.Stat_t) error
	flock    func(context.Context, int, int) error
	close    func(context.Context, int) error
	rename   func(context.Context, string, string) error
	unlink   func(context.Context, string) error
	write    func(context.Context, int, []byte) (int, error)
	pread    func(context.Context, int, []byte, int64) (int, error)
	pwrite   func(context.Context, int, []byte, int64) (int, error)
	truncate func(context.Context, int, int64) error
	sync     func(context.Context, int) error
	syncDir  func(context.Context, string) error
	wait     func(context.Context) error
	euid     func() uint32
}

// NewRotatingFileWriter opens or creates path and its stable sibling lock file.
// It settles an interrupted rotation or refuses an uncertain append before opening the current log.
func NewRotatingFileWriter(ctx context.Context, path string) (*RotatingFileWriter, error) {
	if ctx == nil {
		return nil, fmt.Errorf("rotating: initialize writer: nil context")
	}
	return newRotatingFileWriter(ctx, path, defaultWriterDependencies())
}

func newRotatingFileWriter(ctx context.Context, path string, deps writerDependencies) (*RotatingFileWriter, error) {
	writer := &RotatingFileWriter{
		path:        path,
		lockPath:    path + ".lock",
		maxBytes:    10 * 1024 * 1024,
		backupCount: maxBackups,
		deps:        deps,
		gate:        make(chan struct{}, 1),
		fileFD:      -1,
		lockFD:      -1,
	}
	writer.gate <- struct{}{}

	lockFD, lockStat, err := openManagedFile(ctx, deps, writer.lockPath, lockOpenFlags)
	if err != nil {
		return nil, fmt.Errorf("rotating: initialize lock file: %w", err)
	}
	writer.lockFD, writer.lockStat = lockFD, lockStat
	if err := writer.acquireLock(ctx); err != nil {
		return nil, writer.abortInitialization(ctx, fmt.Errorf("acquire lock: %w", err))
	}
	if err := ctx.Err(); err != nil {
		unlockErr := writer.releaseLock(context.WithoutCancel(ctx))
		return nil, writer.abortInitialization(
			ctx,
			errors.Join(fmt.Errorf("context after acquiring lock: %w", err), unlockErr),
		)
	}

	openErr := writer.recoverPending(ctx)
	if openErr == nil {
		_, openErr = writer.ensureCurrentFile(ctx)
	}
	unlockErr := writer.releaseLock(ctx)
	if err := errors.Join(openErr, unlockErr); err != nil {
		return nil, writer.abortInitialization(ctx, err)
	}
	return writer, nil
}

// Write writes p using a non-cancellable compatibility context.
func (w *RotatingFileWriter) Write(p []byte) (int, error) {
	return w.WriteContext(context.Background(), p)
}

// WriteContext writes p as one serialized record and observes cancellation while waiting for the cross-process lock.
func (w *RotatingFileWriter) WriteContext(ctx context.Context, p []byte) (n int, returnErr error) {
	if ctx == nil {
		return 0, fmt.Errorf("rotating: write: nil context")
	}
	if err := w.acquireLifecycle(ctx); err != nil {
		return 0, fmt.Errorf("rotating: write: acquire lifecycle: %w", err)
	}
	defer w.releaseLifecycle()
	if w.closed {
		return 0, fmt.Errorf("rotating: write: %w", os.ErrClosed)
	}
	if w.poisoned {
		return 0, w.poisonErr
	}
	if err := w.acquireLock(ctx); err != nil {
		return 0, fmt.Errorf("rotating: write: acquire lock: %w", err)
	}
	var poisonCause error
	defer func() {
		cleanupCause := poisonCause
		if unlockErr := w.releaseLock(context.WithoutCancel(ctx)); unlockErr != nil {
			cleanupCause = errors.Join(cleanupCause, unlockErr)
		}
		if cleanupCause != nil {
			returnErr = errors.Join(returnErr, w.poison(context.WithoutCancel(ctx), cleanupCause))
		}
	}()
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("rotating: write: context after acquiring lock: %w", err)
	}

	if err := w.recoverPending(ctx); err != nil {
		return 0, err
	}
	stat, err := w.ensureCurrentFile(ctx)
	if err != nil {
		return 0, fmt.Errorf("rotating: write: %w", err)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if shouldRotate(stat.Size, int64(len(p)), w.maxBytes) {
		stat, err = w.rotate(ctx, stat)
		if err != nil {
			return 0, fmt.Errorf("rotating: write: rotate: %w", err)
		}
	}
	if err := w.verifyCurrentExtent(ctx, stat); err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := w.setEvidence(ctx, []byte{appendPending}); err != nil {
		return 0, err
	}

	n, err = w.deps.write(ctx, w.fileFD, p)
	cleanupCtx := context.WithoutCancel(ctx)
	if n < 0 || n > len(p) {
		invalidCountErr := fmt.Errorf("invalid byte count %d for %d-byte input", n, len(p))
		poisonCause = errors.Join(invalidCountErr, err, w.rollbackAppend(cleanupCtx, stat, nil))
		return 0, poisonCause
	}
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil {
		rollbackErr := w.rollbackAppend(cleanupCtx, stat, p[:n])
		poisonCause = errors.Join(fmt.Errorf("rotating: write record: %w", err), rollbackErr)
		return n, poisonCause
	}
	stat.Size += int64(n)
	if err := w.verifyCurrentExtent(cleanupCtx, stat); err != nil {
		poisonCause = errors.Join(ErrRecoveryRequired, err)
		return n, poisonCause
	}
	if err := w.sealAppend(cleanupCtx); err != nil {
		poisonCause = err
		return n, err
	}
	return n, nil
}

// Close closes the retained descriptors exactly once and returns the cached first result.
func (w *RotatingFileWriter) Close() error {
	if w == nil {
		return nil
	}
	if err := w.acquireLifecycle(context.Background()); err != nil {
		return err
	}
	defer w.releaseLifecycle()
	if w.closed {
		return w.closeErr
	}
	w.closed = true
	if w.poisoned {
		w.closeErr = w.poisonErr
		return w.closeErr
	}

	ctx := context.Background()
	var errs []error
	if w.fileFD >= 0 {
		errs = append(errs, wrapCloseError("log file", w.deps.close(ctx, w.fileFD)))
		w.fileFD = -1
	}
	if w.lockFD >= 0 {
		errs = append(errs, wrapCloseError("lock file", w.deps.close(ctx, w.lockFD)))
		w.lockFD = -1
	}
	w.closeErr = errors.Join(errs...)
	return w.closeErr
}

func (w *RotatingFileWriter) acquireLifecycle(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.gate:
		if err := ctx.Err(); err != nil {
			w.releaseLifecycle()
			return err
		}
		return nil
	}
}

func (w *RotatingFileWriter) releaseLifecycle() {
	w.gate <- struct{}{}
}

func (w *RotatingFileWriter) acquireLock(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := w.deps.flock(ctx, w.lockFD, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return nil
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return err
		}
		if err := w.deps.wait(ctx); err != nil {
			return err
		}
	}
}

func (w *RotatingFileWriter) releaseLock(ctx context.Context) error {
	for {
		if err := w.deps.flock(ctx, w.lockFD, unix.LOCK_UN); err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			return fmt.Errorf("rotating: unlock: %w", err)
		}
		return nil
	}
}

func (w *RotatingFileWriter) poison(ctx context.Context, cause error) error {
	if w.poisoned {
		return w.poisonErr
	}
	w.poisoned = true
	var poisonErrors []error
	poisonErrors = append(poisonErrors, cause)
	if w.fileFD >= 0 {
		poisonErrors = append(poisonErrors, wrapCloseError("log file", w.deps.close(ctx, w.fileFD)))
		w.fileFD = -1
	}
	if w.lockFD >= 0 {
		poisonErrors = append(poisonErrors, wrapCloseError("lock file", w.deps.close(ctx, w.lockFD)))
		w.lockFD = -1
	}
	w.poisonErr = fmt.Errorf(
		"rotating: writer poisoned after incomplete or uncertain record: %w",
		errors.Join(poisonErrors...),
	)
	return w.poisonErr
}

func (w *RotatingFileWriter) ensureCurrentFile(ctx context.Context) (unix.Stat_t, error) {
	candidateFD, candidateStat, err := openManagedFile(ctx, w.deps, w.path, logOpenFlags)
	if err != nil {
		return unix.Stat_t{}, fmt.Errorf("reopen current log: %w", err)
	}
	if w.fileFD < 0 {
		return w.installCurrent(ctx, candidateFD, candidateStat)
	}

	var currentStat unix.Stat_t
	if err := w.deps.fstat(ctx, w.fileFD, &currentStat); err != nil {
		closeErr := w.deps.close(context.WithoutCancel(ctx), candidateFD)
		return unix.Stat_t{}, errors.Join(
			fmt.Errorf("stat open log: %w", err),
			wrapCloseError("reopened log file", closeErr),
		)
	}
	if currentStat.Dev == candidateStat.Dev && currentStat.Ino == candidateStat.Ino {
		if err := w.deps.close(context.WithoutCancel(ctx), candidateFD); err != nil {
			return unix.Stat_t{}, fmt.Errorf("close duplicate log file: %w", err)
		}
		return currentStat, nil
	}

	oldFD := w.fileFD
	w.fileFD = -1
	if err := w.deps.close(context.WithoutCancel(ctx), oldFD); err != nil {
		candidateCloseErr := w.deps.close(context.WithoutCancel(ctx), candidateFD)
		return unix.Stat_t{}, errors.Join(
			fmt.Errorf("close stale log file: %w", err),
			wrapCloseError("reopened log file", candidateCloseErr),
		)
	}
	return w.installCurrent(ctx, candidateFD, candidateStat)
}

func (w *RotatingFileWriter) installCurrent(ctx context.Context, fd int, stat unix.Stat_t) (unix.Stat_t, error) {
	// Seal the stable lock and current names before either can carry durable append evidence.
	if err := w.syncLogDirectory(ctx); err != nil {
		return stat, errors.Join(err, wrapCloseError("current log", w.deps.close(context.WithoutCancel(ctx), fd)))
	}
	w.fileFD = fd
	return stat, nil
}

func rotationStagePath(path string, index int) string {
	return fmt.Sprintf("%s.rotate-stage-%d", path, index)
}

func rotationPruneEvidencePath(path string) string {
	return path + ".rotate-prune"
}

func verifyExpectedPath(ctx context.Context, deps writerDependencies, path string, expected unix.Stat_t) error {
	stat, exists, err := inspectManagedPath(ctx, deps, path)
	if err != nil {
		return fmt.Errorf("inspect %q before rename: %w", path, err)
	}
	if !exists || !sameFileExtent(stat, expected) {
		return fmt.Errorf("admit %q before rename: inode changed", path)
	}
	return nil
}

func locateExpectedPath(
	ctx context.Context,
	deps writerDependencies,
	expected unix.Stat_t,
	source string,
	destination string,
) (string, error) {
	sourceStat, sourceExists, sourceErr := inspectManagedPath(ctx, deps, source)
	destinationStat, destinationExists, destinationErr := inspectManagedPath(ctx, deps, destination)
	if err := errors.Join(sourceErr, destinationErr); err != nil {
		return "", fmt.Errorf("verify rename result: %w", err)
	}
	sourceMatches := sourceExists && sameFileExtent(sourceStat, expected)
	destinationMatches := destinationExists && sameFileExtent(destinationStat, expected)
	switch {
	case sourceMatches && !destinationExists:
		return source, nil
	case destinationMatches && !sourceExists:
		return destination, nil
	default:
		return "", fmt.Errorf("verify rename result: expected inode has ambiguous location")
	}
}

func unlinkExpectedPath(ctx context.Context, deps writerDependencies, path string, expected unix.Stat_t) error {
	if err := verifyExpectedPath(ctx, deps, path, expected); err != nil {
		return err
	}
	unlinkErr := deps.unlink(ctx, path)
	stat, exists, inspectErr := inspectManagedPath(ctx, deps, path)
	if inspectErr != nil {
		return errors.Join(unlinkErr, inspectErr)
	}
	if !exists {
		return unlinkErr
	}
	if sameFileIdentity(stat, expected) {
		return errors.Join(unlinkErr, fmt.Errorf("unlinked path still exists"))
	}
	return errors.Join(unlinkErr, fmt.Errorf("unlinked path names an unexpected inode"))
}

func sameFileIdentity(left, right unix.Stat_t) bool {
	return left.Dev == right.Dev && left.Ino == right.Ino
}

func sameFileExtent(left, right unix.Stat_t) bool {
	return sameFileIdentity(left, right) && left.Size == right.Size
}

func (w *RotatingFileWriter) syncLogDirectory(ctx context.Context) error {
	if err := w.deps.syncDir(ctx, filepath.Dir(w.path)); err != nil {
		return fmt.Errorf("rotating: sync log directory: %w", err)
	}
	return nil
}

func (w *RotatingFileWriter) abortInitialization(ctx context.Context, primary error) error {
	var cleanupErrors []error
	if w.fileFD >= 0 {
		cleanupErrors = append(
			cleanupErrors,
			wrapCloseError("log file", w.deps.close(context.WithoutCancel(ctx), w.fileFD)),
		)
		w.fileFD = -1
	}
	if w.lockFD >= 0 {
		cleanupErrors = append(
			cleanupErrors,
			wrapCloseError("lock file", w.deps.close(context.WithoutCancel(ctx), w.lockFD)),
		)
		w.lockFD = -1
	}
	return fmt.Errorf("rotating: initialize writer: %w", errors.Join(primary, errors.Join(cleanupErrors...)))
}

func openManagedFile(
	ctx context.Context,
	deps writerDependencies,
	path string,
	baseFlags int,
) (int, unix.Stat_t, error) {
	// CRITICAL: The exclusive create distinguishes new files that need mode finalization; every existing-file open
	// rejects a symlink leaf and admits only the expected user's private, one-link regular file.
	fd, err := deps.open(ctx, path, baseFlags|unix.O_CREAT|unix.O_EXCL, managedFileMode)
	created := err == nil
	if errors.Is(err, unix.EEXIST) && baseFlags&unix.O_EXCL == 0 {
		fd, err = deps.open(ctx, path, baseFlags, 0)
	}
	if err != nil {
		return -1, unix.Stat_t{}, fmt.Errorf("open %q: %w", path, err)
	}
	abort := func(primary error) (int, unix.Stat_t, error) {
		closeErr := deps.close(context.WithoutCancel(ctx), fd)
		return -1, unix.Stat_t{}, errors.Join(primary, wrapCloseError(path, closeErr))
	}
	if created {
		if err := deps.fchmod(ctx, fd, managedFileMode); err != nil {
			return abort(fmt.Errorf("set mode on %q: %w", path, err))
		}
	}

	var stat unix.Stat_t
	if err := deps.fstat(ctx, fd, &stat); err != nil {
		return abort(fmt.Errorf("stat %q: %w", path, err))
	}
	if err := admitManagedFile(path, stat, deps.euid()); err != nil {
		return abort(err)
	}
	return fd, stat, nil
}

func inspectManagedPath(ctx context.Context, deps writerDependencies, path string) (unix.Stat_t, bool, error) {
	var stat unix.Stat_t
	if err := deps.lstat(ctx, path, &stat); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return unix.Stat_t{}, false, nil
		}
		return unix.Stat_t{}, false, err
	}
	if err := admitManagedFile(path, stat, deps.euid()); err != nil {
		return unix.Stat_t{}, false, err
	}
	return stat, true, nil
}

func admitManagedFile(path string, stat unix.Stat_t, expectedEUID uint32) error {
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("admit %q: not a regular file", path)
	}
	if stat.Uid != expectedEUID {
		return fmt.Errorf("admit %q: unexpected owner", path)
	}
	if stat.Nlink != 1 {
		return fmt.Errorf("admit %q: expected exactly one link", path)
	}
	if stat.Mode&0o7777 != managedFileMode {
		return fmt.Errorf("admit %q: mode is not 0600", path)
	}
	return nil
}

func shouldRotate(currentSize, writeSize, maxBytes int64) bool {
	if maxBytes <= 0 || currentSize == 0 || writeSize == 0 {
		return false
	}
	return currentSize > maxBytes-writeSize
}

func wrapCloseError(description string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("close %s: %w", description, err)
}

func defaultWriterDependencies() writerDependencies {
	return writerDependencies{
		open: func(_ context.Context, path string, flags int, mode uint32) (int, error) {
			return unix.Open(path, flags, mode)
		},
		fchmod: func(_ context.Context, fd int, mode uint32) error {
			return unix.Fchmod(fd, mode)
		},
		fstat: func(_ context.Context, fd int, stat *unix.Stat_t) error {
			return unix.Fstat(fd, stat)
		},
		lstat: func(_ context.Context, path string, stat *unix.Stat_t) error {
			return unix.Lstat(path, stat)
		},
		flock: func(_ context.Context, fd, how int) error {
			return unix.Flock(fd, how)
		},
		close: func(_ context.Context, fd int) error {
			return unix.Close(fd)
		},
		rename: func(_ context.Context, oldPath, newPath string) error {
			return unix.Renameat2(
				unix.AT_FDCWD,
				oldPath,
				unix.AT_FDCWD,
				newPath,
				unix.RENAME_NOREPLACE,
			)
		},
		unlink: func(_ context.Context, path string) error {
			return unix.Unlink(path)
		},
		write: func(_ context.Context, fd int, p []byte) (int, error) {
			return unix.Write(fd, p)
		},
		pread: func(_ context.Context, fd int, p []byte, offset int64) (int, error) {
			return unix.Pread(fd, p, offset)
		},
		pwrite: func(_ context.Context, fd int, p []byte, offset int64) (int, error) {
			return unix.Pwrite(fd, p, offset)
		},
		truncate: func(_ context.Context, fd int, size int64) error {
			return unix.Ftruncate(fd, size)
		},
		sync: func(_ context.Context, fd int) error {
			return unix.Fsync(fd)
		},
		syncDir: func(_ context.Context, path string) error {
			fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if err != nil {
				return err
			}
			return errors.Join(unix.Fsync(fd), unix.Close(fd))
		},
		wait: func(ctx context.Context) error {
			timer := time.NewTimer(lockRetryDelay)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		},
		euid: func() uint32 {
			return uint32(os.Geteuid())
		},
	}
}
