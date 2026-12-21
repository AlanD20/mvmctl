package rotating

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

const (
	maxBackups          = 3
	rotationMagic       = "MVMROT1\n"
	rotationEntryBytes  = 3 * 8 // device, inode, extent
	rotationEvidenceMin = len(rotationMagic) + rotationEntryBytes + sha256.Size
	rotationEvidenceMax = rotationEvidenceMin + maxBackups*rotationEntryBytes
)

type rotationEntry struct {
	original string
	stage    string
	location string
	stat     unix.Stat_t
}

func (w *RotatingFileWriter) rotationEntries(last int) []rotationEntry {
	entries := make([]rotationEntry, last+1)
	for i := range entries {
		original := w.path
		if i > 0 {
			original = fmt.Sprintf("%s.%d", w.path, i)
		}
		entries[i].original = original
		entries[i].stage = rotationStagePath(w.path, i)
	}
	return entries
}

func (w *RotatingFileWriter) rotate(ctx context.Context, current unix.Stat_t) (unix.Stat_t, error) {
	entries := w.rotationEntries(w.backupCount)
	for i := range entries {
		entry := &entries[i]
		stat, exists, err := inspectManagedPath(ctx, w.deps, entry.original)
		if err != nil {
			return unix.Stat_t{}, err
		}
		if i == 0 && (!exists || !sameFileExtent(stat, current)) {
			return unix.Stat_t{}, fmt.Errorf("current log inode or extent changed before rotation")
		}
		if exists {
			entry.stat, entry.location = stat, entry.original
		}
	}
	fd := w.fileFD
	w.fileFD = -1
	if err := w.deps.close(context.WithoutCancel(ctx), fd); err != nil {
		return unix.Stat_t{}, wrapCloseError("current log", err)
	}
	evidence := encodeRotation(entries)
	if err := w.setEvidence(ctx, evidence); err != nil {
		return unix.Stat_t{}, err
	}

	if err := w.publishRotation(ctx, entries); err != nil {
		recoveryErr := w.recoverRotation(context.WithoutCancel(ctx), int64(len(evidence)))
		return unix.Stat_t{}, errors.Join(err, recoveryErr)
	}
	if err := w.finishRotation(context.WithoutCancel(ctx)); err != nil {
		return unix.Stat_t{}, err
	}
	return w.openRotatedCurrent(ctx)
}

func (w *RotatingFileWriter) publishRotation(ctx context.Context, entries []rotationEntry) error {
	for i := range entries {
		entry := &entries[i]
		if entry.location != "" {
			if err := w.moveRotationEntry(ctx, entry, entry.stage); err != nil {
				return fmt.Errorf("stage rotation entry %d: %w", i, err)
			}
		}
	}
	if err := w.syncLogDirectory(ctx); err != nil {
		return err
	}

	last := len(entries) - 1
	for i := 0; i < last; i++ {
		entry := &entries[i]
		if entry.location != "" {
			if err := w.moveRotationEntry(ctx, entry, entries[i+1].original); err != nil {
				return fmt.Errorf("publish rotation entry %d: %w", i, err)
			}
		}
	}
	// The publication must persist before the sole destructive step. Recovery can then distinguish a committed prune
	// from a missing inode and confirm that all retained records reached their final locations.
	if err := w.syncLogDirectory(ctx); err != nil {
		return err
	}
	if err := w.verifyPublishedRotation(ctx, entries); err != nil {
		return err
	}
	if oldest := entries[last]; oldest.location != "" {
		return unlinkExpectedPath(ctx, w.deps, oldest.location, oldest.stat)
	}
	return nil
}

func (w *RotatingFileWriter) verifyPublishedRotation(ctx context.Context, entries []rotationEntry) error {
	for i, entry := range entries {
		var expected unix.Stat_t
		if i > 0 {
			expected = entries[i-1].stat
		}
		if err := w.verifyRotationPath(ctx, entry.original, expected); err != nil {
			return err
		}
		expected = unix.Stat_t{}
		if i == len(entries)-1 {
			expected = entry.stat
		}
		if err := w.verifyRotationPath(ctx, entry.stage, expected); err != nil {
			return err
		}
	}
	return nil
}

func (w *RotatingFileWriter) verifyRotationPath(ctx context.Context, path string, expected unix.Stat_t) error {
	stat, exists, err := inspectManagedPath(ctx, w.deps, path)
	if err != nil {
		return err
	}
	if exists != (expected.Ino != 0) || (exists && !sameFileExtent(stat, expected)) {
		return fmt.Errorf("unexpected rotation inode or extent at %q", path)
	}
	return nil
}

func (w *RotatingFileWriter) moveRotationEntry(ctx context.Context, entry *rotationEntry, destination string) error {
	source := entry.location
	if err := verifyExpectedPath(ctx, w.deps, source, entry.stat); err != nil {
		return err
	}
	if _, exists, err := inspectManagedPath(ctx, w.deps, destination); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("rotation destination %q already exists", destination)
	}
	renameErr := w.deps.rename(ctx, source, destination)
	locatedAt, verifyErr := locateExpectedPath(ctx, w.deps, entry.stat, source, destination)
	if locatedAt != "" {
		entry.location = locatedAt
	}
	return errors.Join(renameErr, verifyErr)
}

func (w *RotatingFileWriter) recoverRotation(ctx context.Context, evidenceSize int64) error {
	lockStat, err := w.lockExtent(ctx)
	if err != nil {
		return err
	}
	if lockStat.Size != evidenceSize {
		return fmt.Errorf("rotation evidence extent changed")
	}
	entries, err := w.readRotationEvidence(ctx, evidenceSize)
	if err != nil {
		return err
	}
	for i := range entries {
		for _, path := range []string{entries[i].original, entries[i].stage} {
			if err := w.findRotationEntry(ctx, entries, i, path); err != nil {
				return fmt.Errorf("unfinished rotation state: %w", err)
			}
		}
	}
	last := len(entries) - 1
	oldestPruned := entries[last].stat.Ino != 0 && entries[last].location == ""
	for i := range entries {
		entry := &entries[i]
		if entry.stat.Ino == 0 {
			continue
		}
		if oldestPruned && i != last && entry.location != entries[i+1].original {
			return fmt.Errorf("unfinished rotation state: oldest inode missing before verified publication")
		}
		if !oldestPruned && entry.location == "" {
			return fmt.Errorf("unfinished rotation state: admitted rotation inode missing")
		}
	}
	if !oldestPruned {
		if err := w.restoreRotation(ctx, entries); err != nil {
			return fmt.Errorf("restore interrupted rotation: %w", err)
		}
	}
	return w.finishRotation(ctx)
}

func (w *RotatingFileWriter) findRotationEntry(
	ctx context.Context,
	entries []rotationEntry,
	index int,
	path string,
) error {
	stat, exists, err := inspectManagedPath(ctx, w.deps, path)
	if err != nil || !exists {
		return err
	}
	if sameFileExtent(entries[index].stat, stat) {
		return assignRotationLocation(&entries[index], path)
	}
	if index > 0 && path == entries[index].original && sameFileExtent(entries[index-1].stat, stat) {
		return assignRotationLocation(&entries[index-1], path)
	}
	return fmt.Errorf("unrecognized inode or extent at %q", path)
}

func assignRotationLocation(entry *rotationEntry, path string) error {
	if entry.location != "" {
		return fmt.Errorf("ambiguous rotation inode at %q", path)
	}
	entry.location = path
	return nil
}

func (w *RotatingFileWriter) restoreRotation(ctx context.Context, entries []rotationEntry) error {
	// First unpublish moved backups. Their stage paths were checked before any recovery mutation.
	for i := range entries {
		entry := &entries[i]
		if entry.location != "" && entry.location != entry.original && entry.location != entry.stage {
			if err := w.moveRotationEntry(ctx, entry, entry.stage); err != nil {
				return err
			}
		}
	}
	for i := len(entries) - 1; i >= 0; i-- {
		entry := &entries[i]
		if entry.location == entry.stage {
			if err := w.moveRotationEntry(ctx, entry, entry.original); err != nil {
				return err
			}
		}
	}
	return nil
}

func (w *RotatingFileWriter) finishRotation(ctx context.Context) error {
	if err := w.syncLogDirectory(ctx); err != nil {
		return err
	}
	return w.clearEvidence(ctx)
}

func (w *RotatingFileWriter) openRotatedCurrent(ctx context.Context) (unix.Stat_t, error) {
	fd, stat, err := openManagedFile(ctx, w.deps, w.path, logOpenFlags|unix.O_EXCL)
	if err != nil {
		return stat, fmt.Errorf("open rotated current log: %w", err)
	}
	return w.installCurrent(ctx, fd, stat)
}

func (w *RotatingFileWriter) checkLegacyRotation(ctx context.Context) error {
	for i := 0; i <= maxBackups; i++ {
		if err := w.refuseLegacyRotationPath(ctx, rotationStagePath(w.path, i)); err != nil {
			return err
		}
	}
	return w.refuseLegacyRotationPath(ctx, rotationPruneEvidencePath(w.path))
}

func (w *RotatingFileWriter) refuseLegacyRotationPath(ctx context.Context, path string) error {
	_, exists, err := inspectManagedPath(ctx, w.deps, path)
	if err != nil {
		return errors.Join(ErrRecoveryRequired, err)
	}
	if exists {
		return fmt.Errorf("%w: unfinished rotation state at %q", ErrRecoveryRequired, path)
	}
	return nil
}

func encodeRotation(entries []rotationEntry) []byte {
	evidence := make([]byte, 0, rotationEvidenceMax)
	evidence = append(evidence, rotationMagic...)
	for _, entry := range entries {
		evidence = binary.LittleEndian.AppendUint64(evidence, entry.stat.Dev)
		evidence = binary.LittleEndian.AppendUint64(evidence, entry.stat.Ino)
		evidence = binary.LittleEndian.AppendUint64(evidence, uint64(entry.stat.Size))
	}
	digest := sha256.Sum256(evidence)
	return append(evidence, digest[:]...)
}

func (w *RotatingFileWriter) readRotationEvidence(ctx context.Context, evidenceSize int64) ([]rotationEntry, error) {
	payloadSize := int(evidenceSize) - sha256.Size
	entryBytes := payloadSize - len(rotationMagic)
	if evidenceSize < int64(rotationEvidenceMin) || evidenceSize > int64(rotationEvidenceMax) ||
		entryBytes%rotationEntryBytes != 0 {
		return nil, fmt.Errorf("invalid rotation evidence size")
	}
	data := make([]byte, evidenceSize)
	n, err := w.deps.pread(ctx, w.lockFD, data, 0)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(data[:payloadSize])
	if n != len(data) || !bytes.HasPrefix(data, []byte(rotationMagic)) || !bytes.Equal(digest[:], data[payloadSize:]) {
		return nil, fmt.Errorf("invalid rotation evidence")
	}
	entries := w.rotationEntries(entryBytes/rotationEntryBytes - 1)
	for i := range entries {
		recordOffset := len(rotationMagic) + i*rotationEntryBytes
		record := data[recordOffset : recordOffset+rotationEntryBytes]
		stat := &entries[i].stat
		stat.Dev = binary.LittleEndian.Uint64(record)
		stat.Ino = binary.LittleEndian.Uint64(record[8:])
		stat.Size = int64(binary.LittleEndian.Uint64(record[16:]))
		if stat.Size < 0 || (stat.Ino == 0 && (i == 0 || stat.Size != 0 || stat.Dev != 0)) {
			return nil, fmt.Errorf("invalid rotation entry %d", i)
		}
	}
	return entries, nil
}
