package workflow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"mvmctl/internal/lib/model"
)

// FinalizingStatePrefix identifies the sibling receipt retained across interrupted teardown.
const FinalizingStatePrefix = ".finalizing-"

// FinalizeEmptyWorkflowState removes a durably empty workflow inventory under its operation lock.
func FinalizeEmptyWorkflowState(ctx context.Context, dir, workflowID, schema string) error {
	return finalizeEmptyWorkflowState(ctx, dir, workflowID, schema, (*os.File).Sync)
}

func finalizeEmptyWorkflowState(ctx context.Context, dir, workflowID, schema string, syncFile workflowSync) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	state, err := readWorkflowState(dir, true, syncFile)
	if err != nil {
		return err
	}
	if err := verifyEmptyWorkflowState(state, workflowID, schema); err != nil {
		return err
	}

	// Keep the verified inventory reachable until the removal of its directory
	// has been published. A retry can prove emptiness even after state.yaml
	// or the directory itself has already been unlinked.
	receipt := finalizingStatePath(dir)
	if err := os.Link(filepath.Join(dir, "state.yaml"), receipt); err != nil {
		return fmt.Errorf("link empty workflow inventory: %w", err)
	}
	return finishWorkflowFinalization(dir, receipt, workflowID, schema, syncFile)
}

// ResumeWorkflowStateFinalization finishes a previous teardown while holding the operation lock.
// A true result confirms that the saved inventory has been removed.
func ResumeWorkflowStateFinalization(ctx context.Context, dir, workflowID, schema string) (bool, error) {
	return resumeWorkflowStateFinalization(ctx, dir, workflowID, schema, (*os.File).Sync)
}

func resumeWorkflowStateFinalization(
	ctx context.Context,
	dir, workflowID, schema string,
	syncFile workflowSync,
) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	receipt := finalizingStatePath(dir)
	if _, err := os.Lstat(receipt); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if err := finishWorkflowFinalization(dir, receipt, workflowID, schema, syncFile); err != nil {
		return false, err
	}
	return true, nil
}

func finalizingStatePath(dir string) string {
	return filepath.Join(filepath.Dir(dir), FinalizingStatePrefix+filepath.Base(dir))
}

func verifyEmptyWorkflowState(state *model.WorkflowState, workflowID, schema string) error {
	if err := verifyWorkflowInventory(state, workflowID, schema); err != nil {
		return err
	}
	if len(state.Resources) != 0 {
		return fmt.Errorf("workflow %q has no verified empty inventory", workflowID)
	}
	return nil
}

func finishWorkflowFinalization(dir, receipt, workflowID, schema string, syncFile workflowSync) error {
	receiptInfo, err := os.Lstat(receipt)
	if err != nil {
		return err
	}
	if !receiptInfo.Mode().IsRegular() {
		return fmt.Errorf("workflow finalization receipt %s is not a regular file", receipt)
	}
	state, err := readWorkflowStateFile(receipt, true, syncFile)
	if err != nil {
		return err
	}
	if err := verifyEmptyWorkflowState(state, workflowID, schema); err != nil {
		return err
	}
	entries, err := workflowFinalizationEntries(dir, receiptInfo)
	if err != nil {
		return err
	}
	parent := filepath.Dir(dir)
	if err := syncWorkflowDirectories(parent, syncFile); err != nil {
		return err
	}

	for _, name := range entries {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncWorkflowDirectories(parent, syncFile); err != nil {
		return err
	}
	// The directory removal is durable. A crash that restores the receipt
	// only repeats finalization of an already absent directory.
	return os.Remove(receipt)
}

func workflowFinalizationEntries(dir string, receipt os.FileInfo) ([]string, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("workflow state %s is not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		file, err := entry.Info()
		if err != nil {
			return nil, err
		}
		if !file.Mode().IsRegular() {
			return nil, fmt.Errorf("unexpected workflow state entry %s", filepath.Join(dir, entry.Name()))
		}
		switch entry.Name() {
		case "state.yaml":
			if !os.SameFile(file, receipt) {
				return nil, fmt.Errorf("workflow inventory %s does not match its finalization receipt", dir)
			}
		case "state.yaml.backup", ".lock":
		default:
			suffix, temporary := strings.CutPrefix(entry.Name(), ".state-")
			if _, err := strconv.ParseUint(suffix, 10, 64); !temporary || err != nil {
				return nil, fmt.Errorf("unexpected workflow state entry %s", filepath.Join(dir, entry.Name()))
			}
		}
		names = append(names, entry.Name())
	}
	return names, nil
}
