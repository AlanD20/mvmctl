package key

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
)

const keyPublicationDir = ".mvm-key-publication"
const keyPublicationIntent = "intent.json"

type keyPublicationRequest struct {
	Operation string
	Name      string
	Algorithm string
	Bits      int
	Comment   string
	Source    string
	Content   string
	Overwrite bool
	Default   bool
}

type keyPublicationEntry struct {
	Stage string
	Final string
	Old   keyFileIdentity
	New   keyFileIdentity
}

type keyPublication struct {
	Request     keyPublicationRequest
	Next        model.SSHKeyItem
	PreviousID  string
	OldIdentity string
	Entries     []keyPublicationEntry
}

func openKeyPublication(ctx context.Context, dir *os.File) (*os.File, *keyPublication, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	fd, err := unix.Openat(int(dir.Fd()), keyPublicationDir,
		unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	stage := os.NewFile(uintptr(fd), keyPublicationDir)
	record, err := readKeyPublication(ctx, stage)
	if errors.Is(err, os.ErrNotExist) {
		names, readErr := stage.Readdirnames(2)
		if len(names) == 1 && names[0] == keyPublicationAborted {
			markerErr := unix.Unlinkat(int(stage.Fd()), keyPublicationAborted, unix.AT_REMOVEDIR)
			if markerErr != nil {
				return nil, nil, errors.Join(markerErr, stage.Close())
			}
			names = nil
		}
		if len(names) == 0 && (readErr == nil || readErr == io.EOF) {
			err = errors.Join(stage.Close(), removeKeyPublicationDir(ctx, dir))
			return nil, nil, err
		}
	}
	if err != nil {
		return nil, nil, errors.Join(err, stage.Close())
	}
	return stage, record, nil
}

func readKeyPublication(ctx context.Context, stage *os.File) (*keyPublication, error) {
	fd, err := unix.Openat(int(stage.Fd()), keyPublicationIntent, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|
		unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	intent := os.NewFile(uintptr(fd), keyPublicationIntent)
	defer intent.Close()
	_, err = inspectKeyEntry(ctx, stage, keyPublicationIntent)
	if err != nil {
		return nil, err
	}
	const maxIntentBytes = 1 << 20
	decoder := json.NewDecoder(io.LimitReader(intent, maxIntentBytes+1))
	decoder.DisallowUnknownFields()
	var record keyPublication
	if err := decoder.Decode(&record); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("invalid managed key publication intent")
	}
	if err := record.validate(); err != nil {
		return nil, err
	}
	return &record, nil
}

func (p keyPublication) validate() error {
	name := p.Request.Name
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name || p.Next.Name != name ||
		p.Next.ID == "" || p.Next.ID != p.Next.Fingerprint || len(p.Entries) > 2 ||
		!validCatalogIdentity(p.OldIdentity) {
		return fmt.Errorf("invalid managed key publication intent")
	}
	if len(p.Entries) == 0 {
		return fmt.Errorf("managed key publication intent has no entries")
	}
	for index, entry := range p.Entries {
		wantFinal := name
		if entry.Stage == "key.pub" {
			wantFinal += ".pub"
		}
		if (entry.Stage != "key" && entry.Stage != "key.pub") || entry.Final != wantFinal ||
			(len(p.Entries) == 2 && ((index == 0) != (entry.Stage == "key"))) ||
			!entry.Old.valid() || !entry.New.valid() {
			return fmt.Errorf("invalid managed key publication entry")
		}
	}
	if len(p.OldIdentity) == 2*keyDigestLength &&
		(len(p.Entries) != 2 || p.Entries[0].Stage != "key" || p.Entries[1].Stage != "key.pub") {
		return fmt.Errorf("managed key publication intent is missing part of the original pair")
	}
	return nil
}

func validCatalogIdentity(identity string) bool {
	switch len(identity) {
	case 0, keyDigestLength, 2 * keyDigestLength:
		return true
	default:
		return identity == externalKeyIdentity
	}
}

func (f keyFileIdentity) valid() bool {
	return f == (keyFileIdentity{}) || len(f.Exact) == keyDigestLength && len(f.Moved) == keyDigestLength
}

func sealKeyPublication(ctx context.Context, dir, stage *os.File, p *keyPublication) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := p.validate(); err != nil {
		return false, err
	}
	path := filepath.Join(keyDirectoryHandlePath(stage), keyPublicationIntent)
	intent, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return false, err
	}
	writeErr := json.NewEncoder(intent).Encode(p)
	if err := errors.Join(writeErr, intent.Sync(), intent.Close(), stage.Sync()); err != nil {
		return false, err
	}
	err = unix.Renameat2(int(dir.Fd()), filepath.Base(stage.Name()), int(dir.Fd()),
		keyPublicationDir, unix.RENAME_NOREPLACE)
	if err != nil {
		return false, err
	}
	return true, dir.Sync()
}

func removeKeyPublicationDir(ctx context.Context, dir *os.File) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Unlinkat(int(dir.Fd()), keyPublicationDir, unix.AT_REMOVEDIR); err != nil {
		return err
	}
	return dir.Sync()
}

func keyEntryIfPresent(ctx context.Context, dir *os.File, name string) (keyFileIdentity, error) {
	identity, err := inspectKeyEntry(ctx, dir, name)
	if errors.Is(err, os.ErrNotExist) {
		return keyFileIdentity{}, nil
	}
	if err != nil {
		return keyFileIdentity{}, fmt.Errorf("verify managed key entry %q: %w", name, err)
	}
	return identity, nil
}

// position verifies both names before a move. An exchanged file may have a new
// ctime, but must still be the recorded inode and contain its recorded bytes.
func (e keyPublicationEntry) position(ctx context.Context, dir, stage *os.File) (bool, error) {
	final, err := keyEntryIfPresent(ctx, dir, e.Final)
	if err != nil {
		return false, err
	}
	staged, err := keyEntryIfPresent(ctx, stage, e.Stage)
	if err != nil {
		return false, err
	}
	switch {
	case final.Moved == e.Old.Moved && staged.Moved == e.New.Moved:
		return false, nil
	case final.Moved == e.New.Moved && staged.Moved == e.Old.Moved:
		return true, nil
	default:
		return false, fmt.Errorf("managed key entry %q has changed during publication", e.Final)
	}
}

func (e keyPublicationEntry) move(ctx context.Context, dir, stage *os.File, publish bool) error {
	moved, err := e.position(ctx, dir, stage)
	if err != nil || moved == publish || e.Old.Moved == e.New.Moved {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	finalFD, stageFD := int(dir.Fd()), int(stage.Fd())
	if e.Old.Moved != "" && e.New.Moved != "" {
		return unix.Renameat2(stageFD, e.Stage, finalFD, e.Final, unix.RENAME_EXCHANGE)
	}
	if publish == (e.New.Moved != "") {
		return unix.Renameat2(stageFD, e.Stage, finalFD, e.Final, unix.RENAME_NOREPLACE)
	}
	return unix.Renameat2(finalFD, e.Final, stageFD, e.Stage, unix.RENAME_NOREPLACE)
}

func (p keyPublication) move(ctx context.Context, dir, stage *os.File, publish bool) error {
	for _, entry := range p.Entries {
		if _, err := entry.position(ctx, dir, stage); err != nil {
			return err
		}
	}
	for _, entry := range p.Entries {
		if err := entry.move(ctx, dir, stage, publish); err != nil {
			return err
		}
	}
	for _, entry := range p.Entries {
		moved, err := entry.position(ctx, dir, stage)
		if err != nil {
			return err
		}
		if entry.Old.Moved != entry.New.Moved && moved != publish {
			return fmt.Errorf("managed key entry %q moved during publication", entry.Final)
		}
	}
	return errors.Join(stage.Sync(), dir.Sync())
}

func (p keyPublication) publishedIdentity(ctx context.Context, dir *os.File) (string, bool, error) {
	identity := ""
	for _, entry := range p.Entries {
		final, err := keyEntryIfPresent(ctx, dir, entry.Final)
		if err != nil || final.Moved != entry.New.Moved {
			return "", false, err
		}
		identity += final.Exact
	}
	if identity == "" {
		identity = externalKeyIdentity
	}
	return identity, true, nil
}

func (p keyPublication) cleanup(ctx context.Context, dir, stage *os.File, committedIdentity string) error {
	if committedIdentity != "" {
		identity, published, err := p.publishedIdentity(ctx, dir)
		if err != nil {
			return err
		}
		if !published || identity != committedIdentity {
			return fmt.Errorf("committed managed key files have changed")
		}
	}
	for _, entry := range p.Entries {
		file, err := keyEntryIfPresent(ctx, stage, entry.Stage)
		if err != nil {
			return err
		}
		discard := entry.New
		if committedIdentity != "" {
			discard = entry.Old
		}
		if file.Moved != "" && file.Moved != discard.Moved {
			return fmt.Errorf("retained key entry %q has changed", entry.Final)
		}
		if err := removeProvenKeyEntry(ctx, stage, entry.Stage, file.Exact); err != nil {
			return err
		}
	}
	if err := stage.Sync(); err != nil {
		return err
	}
	if err := unlinkKeyEntry(ctx, stage, keyPublicationIntent); err != nil {
		return err
	}
	if committedIdentity == "" {
		if err := unix.Unlinkat(int(stage.Fd()), keyPublicationAborted, unix.AT_REMOVEDIR); err != nil {
			return err
		}
	}
	if err := stage.Sync(); err != nil {
		return err
	}
	return removeKeyPublicationDir(ctx, dir)
}
