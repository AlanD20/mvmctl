package workflow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"mvmctl/internal/infra"
)

// TestMain isolates all workflow cache access, including runs launched under sudo.
func TestMain(m *testing.M) {
	code, err := runWithWorkflowTestCache(m)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func runWithWorkflowTestCache(m *testing.M) (code int, returnErr error) {
	for _, key := range []string{"SUDO_UID", "SUDO_GID", "SUDO_USER"} {
		if err := os.Unsetenv(key); err != nil {
			return 1, err
		}
	}
	temp, err := filepath.Abs(os.TempDir())
	if err != nil {
		return 1, err
	}
	temp, err = filepath.EvalSymlinks(temp)
	if err != nil {
		return 1, err
	}
	cache, err := os.MkdirTemp(temp, "mvm-workflow-test-")
	if err != nil {
		return 1, err
	}
	scratch, err := os.Lstat(cache)
	if err != nil {
		return 1, err
	}
	defer func() {
		returnErr = errors.Join(returnErr, removeWorkflowTestCache(cache, scratch))
	}()
	if err := os.Setenv("MVM_CACHE_DIR", cache); err != nil {
		return 1, err
	}
	resolved, err := infra.GetCacheDir()
	if err != nil {
		return 1, err
	}
	if resolved != cache {
		return 1, fmt.Errorf("workflow test cache %q is outside scratch %q", resolved, cache)
	}
	states, err := filepath.EvalSymlinks(infra.GetWorkflowsStateDir())
	if err != nil {
		return 1, err
	}
	if states != filepath.Join(cache, "workflows") {
		return 1, fmt.Errorf("workflow test state %q is outside scratch %q", states, cache)
	}

	return m.Run(), nil
}

func removeWorkflowTestCache(cache string, scratch os.FileInfo) error {
	current, err := os.Lstat(cache)
	if err != nil {
		return err
	}
	if !current.IsDir() || !os.SameFile(scratch, current) {
		return fmt.Errorf("workflow test scratch %q was replaced", cache)
	}
	return os.RemoveAll(cache)
}
