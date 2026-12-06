package volume

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/system"
	"mvmctl/internal/service/jailer"
	"mvmctl/pkg/errs"
)

// RemoveBacking requests exact, replayable removal of authoritative volume storage.
func RemoveBacking(ctx context.Context, volumeID string) error {
	cacheRoot, err := infra.GetCacheDir()
	if err != nil {
		return err
	}
	if _, err := jailer.NewProtectedVolumeClient().Remove(ctx, jailer.ProtectedVolumeRemoveRequest{
		CacheRoot: cacheRoot, VolumeID: volumeID,
	}); err != nil {
		slog.Error("remove authoritative volume storage", "volume_id", volumeID, "error", err)
		return err
	}
	return nil
}

// VolumesToDrives converts volume items to Firecracker drive configurations.
// Each volume's CacheType is passed through verbatim; no default is applied.
func VolumesToDrives(vols []*model.VolumeItem) []model.DriveConfig {
	drives := make([]model.DriveConfig, 0, len(vols))
	for _, vol := range vols {
		if vol == nil {
			continue
		}
		drives = append(drives, model.DriveConfig{
			DriveID:      vol.ID,
			PathOnHost:   vol.Path,
			IsRootDevice: false,
			IsReadOnly:   vol.IsReadOnly,
			CacheType:    vol.CacheType,
			IOEngine:     "Sync",
		})
	}
	return drives
}

// formatProcessError formats an error from a subprocess command to match
//
// - Non-zero exit:   "Command failed (exit N): cmd\n[sanitized_stderr]"
// - Command not found: "Command not found: cmd"
// - Timeout:          "Command timed out after Ns: cmd"
//
// stderr is the captured stderr content (from an explicit buffer set on cmd.Stderr).
// If stderr is empty, falls back to exitErr.Stderr (populated by cmd.Output()).
func formatProcessError(cmdName string, stderr string, err error) string {
	var exitErr *exec.ExitError

	if !errors.As(err, &exitErr) {
		// Command not found
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Sprintf("Command not found: %s", cmdName)
		}
		// Other non-exit errors (e.g., context cancelled, permissions) — return raw error
		return err.Error()
	}

	// Non-zero exit
	exitCode := exitErr.ExitCode()

	sanitized := sanitizeStderr(stderr)
	// Fall back to exitErr.Stderr (populated by cmd.Output() when cmd.Stderr was nil)
	if sanitized == "" && len(exitErr.Stderr) > 0 {
		sanitized = sanitizeStderr(string(exitErr.Stderr))
	}

	msg := fmt.Sprintf("Command failed (exit %d): %s", exitCode, cmdName)
	if sanitized != "" {
		msg += "\n" + sanitized
	}
	return msg
}

// sanitizeStderr strips whitespace, truncates to 100 chars, and adds "...".
func sanitizeStderr(stderr string) string {
	cleaned := strings.TrimSpace(stderr)
	const limit = 100
	if len(cleaned) > limit {
		return cleaned[:limit] + "..."
	}
	return cleaned
}

// GetDiskInfo returns disk information using qemu-img info.
func GetDiskInfo(ctx context.Context, path string) (map[string]any, error) {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil, errs.New(errs.CodeVolumeError, fmt.Sprintf("Disk file not found: %s", path))
		}
		return nil, fmt.Errorf("stat disk file: %w", err)
	}

	result, err := system.DefaultRunner.Run(
		ctx,
		[]string{"qemu-img", "info", "--output=json", path},
		system.RunCmdOpts{Check: true, Capture: true},
	)
	if err != nil {
		return nil, errs.New(errs.CodeVolumeError, fmt.Sprintf("qemu-img info failed: %s", err.Error()))
	}

	var data map[string]any
	if err := json.Unmarshal([]byte(result.Stdout), &data); err != nil {
		return nil, fmt.Errorf("parse qemu-img info output: %w", err)
	}

	return data, nil
}
