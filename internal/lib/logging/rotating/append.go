package rotating

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"golang.org/x/sys/unix"
)

// ErrRecoveryRequired means the log has an incomplete append or rotation whose ownership cannot be proved.
var ErrRecoveryRequired = errors.New("rotating: log recovery required")

const appendPending = 'A'

// The lock inode remains linked across opens and rotations. All writers inspect its evidence only after flock.
func (w *RotatingFileWriter) lockExtent(ctx context.Context) (unix.Stat_t, error) {
	var stat unix.Stat_t
	if err := w.deps.fstat(ctx, w.lockFD, &stat); err != nil {
		return stat, err
	}
	if err := admitManagedFile(w.lockPath, stat, w.deps.euid()); err != nil {
		return stat, err
	}
	if !sameFileIdentity(stat, w.lockStat) {
		return stat, fmt.Errorf("stable lock inode changed")
	}
	return stat, verifyExpectedPath(ctx, w.deps, w.lockPath, stat)
}

func (w *RotatingFileWriter) recoverPending(ctx context.Context) error {
	stat, err := w.lockExtent(ctx)
	if err != nil {
		return errors.Join(ErrRecoveryRequired, err)
	}
	switch {
	case stat.Size == 0:
		// Earlier versions used stage names with no recoverable ownership evidence.
		return w.checkLegacyRotation(ctx)
	case stat.Size == 1:
		return fmt.Errorf("%w: stable lock contains an unfinished append", ErrRecoveryRequired)
	case stat.Size < int64(rotationEvidenceMin) || stat.Size > int64(rotationEvidenceMax):
		return fmt.Errorf("%w: lock file is not empty and has unknown evidence", ErrRecoveryRequired)
	default:
		if err := w.recoverRotation(ctx, stat.Size); err != nil {
			return errors.Join(ErrRecoveryRequired, err)
		}
		return nil
	}
}

func (w *RotatingFileWriter) setEvidence(ctx context.Context, data []byte) error {
	stat, err := w.lockExtent(ctx)
	if err != nil {
		return errors.Join(ErrRecoveryRequired, err)
	}
	if stat.Size != 0 {
		return fmt.Errorf("%w: lock file is not empty", ErrRecoveryRequired)
	}
	n, err := w.deps.pwrite(ctx, w.lockFD, data, 0)
	if n != len(data) {
		err = errors.Join(err, io.ErrShortWrite)
	}
	if err != nil {
		return fmt.Errorf("persist log recovery evidence: %w", err)
	}
	if err := w.deps.sync(ctx, w.lockFD); err != nil {
		return fmt.Errorf("sync log recovery evidence: %w", err)
	}
	return nil
}

func (w *RotatingFileWriter) clearEvidence(ctx context.Context) error {
	if _, err := w.lockExtent(ctx); err != nil {
		return errors.Join(ErrRecoveryRequired, err)
	}
	if err := w.deps.truncate(ctx, w.lockFD, 0); err != nil {
		return fmt.Errorf("clear log recovery evidence: %w", err)
	}
	if err := w.deps.sync(ctx, w.lockFD); err != nil {
		return fmt.Errorf("sync cleared log recovery evidence: %w", err)
	}
	return nil
}

func (w *RotatingFileWriter) verifyCurrentExtent(ctx context.Context, expected unix.Stat_t) error {
	var stat unix.Stat_t
	if err := w.deps.fstat(ctx, w.fileFD, &stat); err != nil {
		return err
	}
	if err := admitManagedFile(w.path, stat, w.deps.euid()); err != nil {
		return err
	}
	if !sameFileExtent(stat, expected) {
		return fmt.Errorf("current log inode or extent changed")
	}
	return verifyExpectedPath(ctx, w.deps, w.path, stat)
}

func (w *RotatingFileWriter) rollbackAppend(ctx context.Context, before unix.Stat_t, written []byte) error {
	if err := w.restoreAppendExtent(ctx, before, written); err != nil {
		// Leave the durable evidence in place. A later writer must not acknowledge a record on this boundary.
		return errors.Join(ErrRecoveryRequired, fmt.Errorf("restore log extent: %w", err))
	}
	return w.sealAppend(ctx)
}

func (w *RotatingFileWriter) restoreAppendExtent(ctx context.Context, before unix.Stat_t, written []byte) error {
	if _, err := w.lockExtent(ctx); err != nil {
		return err
	}
	var current unix.Stat_t
	if err := w.deps.fstat(ctx, w.fileFD, &current); err != nil {
		return err
	}
	if !sameFileIdentity(current, before) || current.Size < before.Size {
		return fmt.Errorf("current log no longer contains the admitted extent")
	}
	if current.Size == before.Size {
		return w.verifyCurrentExtent(ctx, before)
	}
	if current.Size-before.Size != int64(len(written)) {
		return fmt.Errorf("unexpected bytes beyond the admitted extent")
	}
	var tail [4096]byte
	for offset := 0; offset < len(written); {
		length := min(len(tail), len(written)-offset)
		n, err := w.deps.pread(ctx, w.fileFD, tail[:length], before.Size+int64(offset))
		if err != nil {
			return err
		}
		if n != length || !bytes.Equal(tail[:length], written[offset:offset+length]) {
			return fmt.Errorf("unrecognized bytes beyond the admitted extent")
		}
		offset += length
	}
	if _, err := w.lockExtent(ctx); err != nil {
		return err
	}
	var rechecked unix.Stat_t
	if err := w.deps.fstat(ctx, w.fileFD, &rechecked); err != nil {
		return err
	}
	if !sameFileExtent(rechecked, current) || rechecked.Ctim != current.Ctim || rechecked.Mtim != current.Mtim {
		return fmt.Errorf("current log changed during append verification")
	}
	if err := verifyExpectedPath(ctx, w.deps, w.path, rechecked); err != nil {
		return err
	}
	if err := w.deps.truncate(ctx, w.fileFD, before.Size); err != nil {
		return err
	}
	return w.verifyCurrentExtent(ctx, before)
}

func (w *RotatingFileWriter) sealAppend(ctx context.Context) error {
	// If the machine loses power, a cleared marker must never outlive a durable data or rollback extent.
	if err := w.deps.sync(ctx, w.fileFD); err != nil {
		return fmt.Errorf("seal log extent: %w", err)
	}
	return w.clearEvidence(ctx)
}
