package kernel

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/system"
)

type buildCacheTestRunner struct {
	system.CommandRunner
	kernel string
}

func (runner buildCacheTestRunner) Run(
	_ context.Context,
	args []string,
	opts system.RunCmdOpts,
) (*system.RunResult, error) {
	if len(args) > 1 && args[1] == KernelMakeTarget {
		return &system.RunResult{}, os.WriteFile(filepath.Join(opts.Cwd, "vmlinux"), []byte(runner.kernel), 0755)
	}
	return &system.RunResult{}, nil
}

func TestBuildFromSourceCacheRequiresCompletedArtifact(t *testing.T) {
	const builtKernel = "completed vmlinux emitted by make"
	t.Setenv(infra.EnvKey("TEMP_DIR"), "")
	mirror := t.TempDir()
	t.Setenv(infra.EnvKey("ASSET_MIRROR"), mirror)
	file, err := os.Create(filepath.Join(mirror, "linux.tar.xz"))
	require.NoError(t, err)
	compressed := gzip.NewWriter(file)
	tw := tar.NewWriter(compressed)
	const config = "CONFIG_TEST=y\n"
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "linux-6.1.0/.config", Mode: 0600, Size: int64(len(config))}))
	_, err = tw.Write([]byte(config))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	require.NoError(t, compressed.Close())
	require.NoError(t, file.Close())
	originalRunner := system.DefaultRunner
	system.DefaultRunner = buildCacheTestRunner{kernel: builtKernel}
	t.Cleanup(func() { system.DefaultRunner = originalRunner })

	cases := []struct {
		name             string
		retainedMarker   bool
		emptyArtifact    bool
		blockPublication bool
	}{
		{name: "retained marker without artifact", retainedMarker: true},
		{name: "retained marker with empty artifact", retainedMarker: true, emptyArtifact: true},
		{name: "failed artifact publication", blockPublication: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			buildDir := filepath.Join(root, "build")
			spec := &model.KernelSpec{
				Version:  "6.1.0",
				Source:   "https://example.invalid/linux.tar.xz",
				BuildDir: buildDir,
			}
			cfg := BuildConfig{
				Spec:       spec,
				Version:    spec.Version,
				OutputPath: filepath.Join(root, "receiver-stage"),
				Jobs:       1,
				Arch:       "x86_64",
				UseCache:   true,
			}
			service := NewService(nil, root)
			cacheDir, err := service.kernelWorkspace(t.Context(), buildDir)
			require.NoError(t, err)
			cacheKey, err := cfg.cacheKey(nil)
			require.NoError(t, err)
			markerData := fmt.Sprintf("%s %x", cacheKey, sha256.Sum256([]byte(builtKernel)))
			marker := filepath.Join(cacheDir, fmt.Sprintf(KernelCacheMarker, cacheKey))
			cachedKernel := filepath.Join(cacheDir, fmt.Sprintf(KernelCachePath, cacheKey))

			if tc.retainedMarker {
				require.NoError(t, os.WriteFile(marker, []byte(markerData), 0644))
			}
			if tc.emptyArtifact {
				require.NoError(t, os.WriteFile(cachedKernel, nil, 0755))
			}
			if tc.blockPublication {
				require.NoError(t, os.Mkdir(cachedKernel, 0755))
			}
			require.NoError(t, os.WriteFile(cfg.OutputPath, []byte("preexisting stage"), 0600))
			// A retained or preseeded source tree must never become make's working directory.
			stale := filepath.Join(buildDir, "linux-6.1.0-x86_64")
			require.NoError(t, os.MkdirAll(stale, 0700))
			require.NoError(t, os.WriteFile(filepath.Join(buildDir, "linux-6.1.0.tar.xz"), nil, 0600))
			result, err := service.buildFromSource(t.Context(), cfg)
			require.NoError(t, err)
			require.True(t, result.Success)
			require.DirExists(t, stale)
			require.NoFileExists(t, filepath.Join(stale, "vmlinux"))
			require.NotNil(t, result.BuildResult, "a cache miss must run the build")
			stageBytes, err := os.ReadFile(cfg.OutputPath)
			require.NoError(t, err)
			assert.Equal(t, builtKernel, string(stageBytes))

			markerBytes, err := os.ReadFile(marker)
			if tc.blockPublication {
				require.ErrorIs(t, err, os.ErrNotExist, "failed publication must not leave a cache marker")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, markerData, string(markerBytes))
			cachedBytes, err := os.ReadFile(cachedKernel)
			require.NoError(t, err)
			assert.Equal(t, builtKernel, string(cachedBytes))

			cfg.OutputPath = filepath.Join(cacheDir, "new-receiver-stage")
			result, err = service.buildFromSource(t.Context(), cfg)
			require.NoError(t, err)
			require.True(t, result.Success)
			assert.Nil(t, result.BuildResult, "completed cached output must bypass make")
			stageBytes, err = os.ReadFile(cfg.OutputPath)
			require.NoError(t, err)
			assert.Equal(t, builtKernel, string(stageBytes))
			require.NoError(t, os.WriteFile(cachedKernel, make([]byte, len(builtKernel)), 0600))
			result, err = service.buildFromSource(t.Context(), cfg)
			require.NoError(t, err)
			require.NotNil(t, result.BuildResult, "same-size corruption must trigger a rebuild")
			stageBytes, err = os.ReadFile(cfg.OutputPath)
			require.NoError(t, err)
			assert.Equal(t, builtKernel, string(stageBytes))

		})
	}
}

func TestKernelWorkspaceRejectsUnsafeScratch(t *testing.T) {
	for _, kind := range []string{"symlink", "writable parent", "public workspace"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			scratch := filepath.Join(root, "scratch")
			t.Setenv(infra.EnvKey("TEMP_DIR"), scratch)
			switch kind {
			case "symlink":
				require.NoError(t, os.Symlink(root, scratch))
			case "writable parent":
				require.NoError(t, os.Mkdir(scratch, 0700))
				require.NoError(t, os.Chmod(scratch, 0777))
			case "public workspace":
				path := filepath.Join(scratch, fmt.Sprintf("kernel-build-%d", os.Geteuid()))
				require.NoError(t, os.MkdirAll(path, 0700))
				require.NoError(t, os.Chmod(path, 0755))
			}
			_, err := NewService(nil, root).kernelWorkspace(t.Context(), "")
			require.Error(t, err)
			require.NoDirExists(t, filepath.Join(root, fmt.Sprintf("kernel-build-%d", os.Geteuid())))
		})
	}
}

func TestCacheRestorePreservesStageOnMismatch(t *testing.T) {
	root := t.TempDir()
	marker := filepath.Join(root, "marker")
	artifact := filepath.Join(root, "artifact")
	output := filepath.Join(root, "output")
	require.NoError(t, os.WriteFile(output, []byte("original"), 0600))
	require.NoError(t, os.WriteFile(marker, []byte(fmt.Sprintf("key %x", sha256.Sum256([]byte("good")))), 0600))
	require.NoError(t, os.WriteFile(artifact, []byte("evil"), 0600))
	require.False(t, tryCacheHit(t.Context(), output, marker, artifact, "key"))
	require.NoError(t, os.Remove(artifact))
	target := filepath.Join(root, "target")
	require.NoError(t, os.WriteFile(target, []byte("good"), 0600))
	require.NoError(t, os.Symlink(target, artifact))
	require.False(t, tryCacheHit(t.Context(), output, marker, artifact, "key"))
	got, err := os.ReadFile(output)
	require.NoError(t, err)
	assert.Equal(t, "original", string(got))
}

func TestOfficialKernelDefaultsToPrivateManagedWorkspace(t *testing.T) {
	t.Setenv(infra.EnvKey("TEMP_DIR"), "")
	root := t.TempDir()
	service := NewService(nil, filepath.Join(root, "kernels"))
	specs, err := service.LoadSpecs()
	require.NoError(t, err)
	spec := specs["kernel-official"]
	require.NotNil(t, spec)
	require.Empty(t, spec.BuildDir, "the embedded spec must not select shared scratch")
	workspace, err := service.kernelWorkspace(t.Context(), spec.BuildDir)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "tmp"), filepath.Dir(workspace))
	info, err := os.Lstat(workspace)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0700), info.Mode().Perm())
}
