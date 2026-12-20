package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"mvmctl/internal/infra"
)

// A checked parent makes the next name stable against other users. Sticky
// temporary directories allow creation but protect our own children from replacement.
func (s *Service) kernelWorkspace(ctx context.Context, buildDir string) (string, error) {
	if override, _ := infra.EnvGet("TEMP_DIR"); override != "" {
		buildDir = override
	} else if buildDir == "" {
		buildDir = filepath.Join(filepath.Dir(s.kernelsDir), "tmp")
	}
	base, err := filepath.Abs(buildDir)
	if err != nil {
		return "", err
	}
	uid := os.Geteuid()
	root := filepath.Join(base, fmt.Sprintf("kernel-build-%d", uid))
	path := "/"
	for part := range strings.SplitSeq(strings.TrimPrefix(root, "/"), "/") {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
				return "", err
			}
			info, err = os.Lstat(path)
		}
		if err != nil {
			return "", err
		}
		owner := int(info.Sys().(*syscall.Stat_t).Uid)
		mode := info.Mode()
		if !info.IsDir() || (owner != 0 && owner != uid) || (mode.Perm()&0022 != 0 && mode&os.ModeSticky == 0) {
			return "", fmt.Errorf("unsafe kernel workspace ancestor %s", path)
		}
		if path == root && (owner != uid || mode.Perm() != 0700) {
			return "", fmt.Errorf("kernel workspace must be private and owned by uid %d: %s", uid, path)
		}
	}
	return root, nil
}

func (cfg BuildConfig) cacheKey(userConfig []byte) (string, error) {
	// JSON preserves field boundaries and sorts map keys.
	data, err := json.Marshal([]any{cfg.Version, cfg.Arch, cfg.Spec.Source, cfg.SHA256, cfg.Spec.SHA256URL,
		cfg.SkipChecksum, cfg.Spec.BaseConfigURLTemplate, cfg.Spec.ConfigFragments, cfg.Spec.DefaultConfigs,
		cfg.FeatureEnforces, userConfig})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func openBuildFile(ctx context.Context, path string, limit int64) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil {
		stat := info.Sys().(*syscall.Stat_t)
		if !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > limit ||
			int(stat.Uid) != os.Geteuid() || stat.Nlink != 1 || info.Mode().Perm()&0022 != 0 {
			err = fmt.Errorf("unsafe kernel build file %s", path)
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func tryCacheHit(ctx context.Context, outputPath, cacheMarker, cachedKernelPath, cacheKey string) bool {
	prefix := cacheKey + " "
	size := int64(len(prefix) + sha256.Size*2)
	f, err := openBuildFile(ctx, cacheMarker, size)
	if err != nil {
		return false
	}
	defer f.Close()
	marker, err := io.ReadAll(io.LimitReader(f, size+1))
	if err != nil || int64(len(marker)) != size || !strings.HasPrefix(string(marker), prefix) {
		return false
	}
	if _, err := copyKernelBuildArtifact(ctx, cachedKernelPath, outputPath, string(marker[len(prefix):])); err != nil {
		slog.Debug("Failed to restore cached kernel build", "error", err)
		return false
	}
	slog.Info("Using cached kernel build", "path", outputPath)
	return true
}

func publishKernelBuildCache(ctx context.Context, outputPath, cacheMarker, cachedKernelPath, cacheKey string) error {
	stagingDir, err := os.MkdirTemp(filepath.Dir(cachedKernelPath), ".kernel-cache-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stagingDir)
	stagedArtifact := filepath.Join(stagingDir, "vmlinux")
	digest, err := copyKernelBuildArtifact(ctx, outputPath, stagedArtifact, "")
	if err != nil {
		return err
	}
	stagedMarker := filepath.Join(stagingDir, "marker")
	if err := os.WriteFile(stagedMarker, []byte(cacheKey+" "+digest), 0600); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A torn or concurrent publication can only hit if the bytes match the marker.
	if err := os.Rename(stagedArtifact, cachedKernelPath); err != nil {
		return err
	}
	return os.Rename(stagedMarker, cacheMarker)
}

func copyKernelBuildArtifact(ctx context.Context, src, dst, expected string) (string, error) {
	const limit = 1 << 30
	source, err := openBuildFile(ctx, src, limit)
	if err != nil {
		return "", err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return "", err
	}
	dest, err := os.CreateTemp(filepath.Dir(dst), ".kernel-copy-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(dest.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dest, h), io.LimitReader(source, limit+1))
	digest := fmt.Sprintf("%x", h.Sum(nil))
	if err == nil && (n < 1 || n > limit || n != info.Size() || expected != "" && digest != expected) {
		err = fmt.Errorf("invalid kernel build artifact at %s", src)
	}
	if err == nil {
		err = dest.Chmod(0755)
	}
	if err == nil {
		err = dest.Sync()
	}
	if err := errors.Join(err, dest.Close(), ctx.Err()); err != nil {
		return "", err
	}
	return digest, os.Rename(dest.Name(), dst)
}
