package kernel

import (
	"context"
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
			cacheDir := t.TempDir()
			buildDir := filepath.Join(cacheDir, "build")
			spec := &model.KernelSpec{
				Version:  "6.1.0",
				Source:   "https://example.invalid/linux.tar.xz",
				BuildDir: buildDir,
			}
			cfg := BuildConfig{
				Spec:       spec,
				Version:    spec.Version,
				OutputPath: filepath.Join(cacheDir, "receiver-stage"),
				Jobs:       1,
				Arch:       "x86_64",
				UseCache:   true,
			}
			service := NewService(nil, cacheDir)
			cacheKey := fmt.Sprintf("%s-%s", cfg.Version, service.computeConfigHash(spec, cfg.Version, nil, nil))
			marker := filepath.Join(cacheDir, fmt.Sprintf(KernelCacheMarker, cacheKey))
			cachedKernel := filepath.Join(cacheDir, fmt.Sprintf(KernelCachePath, cacheKey))

			if tc.retainedMarker {
				require.NoError(t, os.WriteFile(marker, []byte(cacheKey), 0644))
			}
			if tc.emptyArtifact {
				require.NoError(t, os.WriteFile(cachedKernel, nil, 0755))
			}
			if tc.blockPublication {
				require.NoError(t, os.Mkdir(cachedKernel, 0755))
			}
			require.NoError(t, os.WriteFile(cfg.OutputPath, []byte("preexisting stage"), 0600))
			kernelSrcDir := filepath.Join(buildDir, fmt.Sprintf(KernelSrcDirPattern, cfg.Version, cfg.Arch))
			require.NoError(t, os.MkdirAll(kernelSrcDir, 0755))
			tarball := filepath.Join(buildDir, fmt.Sprintf(KernelTarballPattern, cfg.Version))
			require.NoError(t, os.WriteFile(tarball, nil, 0600))
			require.NoError(t, os.WriteFile(filepath.Join(kernelSrcDir, ".config"), []byte("CONFIG_TEST=y\n"), 0600))

			result, err := service.buildFromSource(t.Context(), cfg)
			require.NoError(t, err)
			require.True(t, result.Success)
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
			assert.Equal(t, cacheKey, string(markerBytes))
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
		})
	}
}
