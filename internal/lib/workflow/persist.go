package workflow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/crypto"
	"mvmctl/internal/lib/model"
)

// --- File locking ---

// acquireLock creates the lock file only for a writer. It returns a release
// function that unlocks and closes the file. The dir must already exist.
func acquireLock(dir string, exclusive bool) (func(), error) {
	lockPath := filepath.Join(dir, ".lock")
	flags := os.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK
	if exclusive {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(lockPath, flags, 0644)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", lockPath, err)
	}

	info, err := f.Stat()
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if !info.Mode().IsRegular() {
		return nil, errors.Join(fmt.Errorf("workflow lock %s is not a regular file", lockPath), f.Close())
	}

	how := unix.LOCK_SH
	if exclusive {
		how = unix.LOCK_EX
	}

	if err := unix.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, fmt.Errorf("acquire lock on %s: %w", lockPath, err)
	}

	var released bool
	return func() {
		if released {
			return
		}
		released = true
		unix.Flock(int(f.Fd()), unix.LOCK_UN)
		f.Close()
	}, nil
}

// --- State file helpers ---

// marshalState serialises the state to YAML bytes using 2-space indent.
// If the state has a ContentHash it is written, otherwise omitted.
func marshalState(state *model.WorkflowState) ([]byte, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(state); err != nil {
		return nil, err
	}
	enc.Close()
	return buf.Bytes(), nil
}

// --- WriteWorkflowState ---

// WriteWorkflowState persists a WorkflowState to a YAML file within dir.
// It creates missing directories, backs up the previous state, and uses an
// atomic rename under the inventory lock.
func WriteWorkflowState(dir string, state *model.WorkflowState) error {
	return writeWorkflowState(dir, state, (*os.File).Sync)
}

type workflowSync func(*os.File) error

func writeWorkflowState(dir string, state *model.WorkflowState, syncFile workflowSync) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create workflow state dir %s: %w", dir, err)
	}

	statePath := filepath.Join(dir, "state.yaml")
	backupPath := filepath.Join(dir, "state.yaml.backup")

	// Acquire exclusive lock.
	release, err := acquireLock(dir, true)
	if err != nil {
		return fmt.Errorf("lock workflow state: %w", err)
	}
	defer release()

	// Backup existing state file before overwriting.
	if _, statErr := os.Stat(statePath); statErr == nil {
		if cpErr := infra.CopyFile(statePath, backupPath); cpErr != nil {
			return fmt.Errorf("backup state file %s: %w", statePath, cpErr)
		}
	}

	// Marshal state to bytes in memory first, then write to disk.
	// This avoids keeping an os.File open across yaml encoding, which
	// has caused "bad file descriptor" errors during Encode.
	data, err := marshalState(state)
	if err != nil {
		return fmt.Errorf("marshal workflow state: %w", err)
	}

	// Sync the identity inventory before publishing it, then sync its directory entry.
	tmp, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return fmt.Errorf("create temporary state: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		return errors.Join(fmt.Errorf("write state: %w", err), tmp.Close(), os.Remove(tmpPath))
	}
	if err := syncFile(tmp); err != nil {
		return errors.Join(fmt.Errorf("sync state: %w", err), tmp.Close(), os.Remove(tmpPath))
	}
	if err := tmp.Close(); err != nil {
		return errors.Join(err, os.Remove(tmpPath))
	}
	if err := os.Rename(tmpPath, statePath); err != nil {
		return errors.Join(fmt.Errorf("publish state: %w", err), os.Remove(tmpPath))
	}
	return syncWorkflowDirectories(dir, syncFile)
}

// Sync the inventory entry and the directory links leading to it. An existing
// link may itself be the visible outcome of an earlier, uncertain mkdir.
func syncWorkflowDirectories(dir string, syncFile workflowSync) error {
	path, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	for {
		directory, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open workflow directory %s for sync: %w", path, err)
		}
		if err := errors.Join(syncFile(directory), directory.Close()); err != nil {
			return fmt.Errorf("sync workflow directory %s: %w", path, err)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
	}
}

// --- ReadWorkflowState ---

// ReadWorkflowState reads a WorkflowState from a state.yaml file in dir.
// Acquires a shared lock if a .lock file exists. Verifies the ContentHash
// if present in the file. Returns an integrity error on hash mismatch.
func ReadWorkflowState(dir string) (*model.WorkflowState, error) {
	return readWorkflowState(dir, false, nil)
}

// LoadWorkflowStateForMutation makes the exact saved inventory durable before
// any step reuses its claims or receipts. It returns os.ErrNotExist when the
// inventory is absent. Call under the workflow operation lock.
func LoadWorkflowStateForMutation(
	ctx context.Context,
	dir, workflowID, schema string,
) (*model.WorkflowState, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	state, err := readWorkflowState(dir, true, (*os.File).Sync)
	if err != nil {
		return nil, err
	}
	if err := verifyWorkflowInventory(state, workflowID, schema); err != nil {
		return nil, err
	}
	return state, nil
}

func verifyWorkflowInventory(state *model.WorkflowState, workflowID, schema string) error {
	if state.WorkflowID != workflowID || state.SchemaVersion != schema || state.SpecPath == "" ||
		state.Resources == nil {
		return fmt.Errorf("invalid saved inventory for workflow %q", workflowID)
	}
	return nil
}

func readWorkflowState(dir string, strict bool, syncFile workflowSync) (*model.WorkflowState, error) {
	release, err := acquireLock(dir, false)
	if err == nil {
		defer release()
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	state, err := readWorkflowStateFile(filepath.Join(dir, "state.yaml"), strict, syncFile)
	if err != nil {
		return nil, err
	}
	if syncFile != nil {
		if err := syncWorkflowDirectories(dir, syncFile); err != nil {
			return nil, err
		}
	}
	return state, nil
}

func readWorkflowStateFile(path string, strict bool, syncFile workflowSync) (_ *model.WorkflowState, returnErr error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		if strict && errors.Is(err, os.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	defer func() {
		if err := file.Close(); err != nil {
			returnErr = errors.Join(returnErr, err)
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("workflow state %s is not a regular file", path)
	}
	decoder := yaml.NewDecoder(file)
	decoder.KnownFields(strict)

	var state model.WorkflowState
	if err := decoder.Decode(&state); err != nil {
		return nil, fmt.Errorf("unmarshal workflow state: %w", err)
	}
	if strict {
		var extra yaml.Node
		if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("read workflow state %s: expected exactly one YAML document", path)
		}
	}

	// Verify content hash if present.
	if state.ContentHash != "" {
		expected := state.ContentHash
		state.ContentHash = ""
		data, err := marshalState(&state)
		state.ContentHash = expected
		if err != nil {
			return nil, fmt.Errorf("compute content hash: %w", err)
		}
		got := crypto.SHA256(data)
		if expected != got {
			return nil, fmt.Errorf(
				"state file integrity check failed: content hash mismatch (file=%s computed=%s)",
				expected, got,
			)
		}
	}

	if syncFile != nil {
		if err := syncFile(file); err != nil {
			return nil, fmt.Errorf("sync workflow state %s: %w", path, err)
		}
	}
	return &state, nil
}
