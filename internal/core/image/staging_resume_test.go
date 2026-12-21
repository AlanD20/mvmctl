package image

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/system"
	"mvmctl/pkg/errs"
)

func TestResumeStagedImagePreservesExactIntentAndSource(t *testing.T) {
	if runVMJournalIsolated(t) {
		return
	}
	cache, err := infra.GetCacheDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(cache, "images"), 0700))
	// The filesystem probe is external; retained identities, manifests, locks and bytes remain real.
	installVMJournalRunner(t, &vmJournalRunner{effect: func(
		context.Context, []string, system.RunCmdOpts,
	) (*system.RunResult, error) {
		return &system.RunResult{Stdout: "ext4\n"}, nil
	}})

	tests := map[string]struct {
		priorID       string
		changeRetry   func(*testing.T, *model.ImageSpec, *LocalImportOptions)
		changeStage   func(*testing.T, *stagedImage, string)
		extracted     string
		qcow2Version  uint32
		qcow2Backing  uint64
		qcow2Features uint64
		wantError     bool
	}{
		"retained replacement": {priorID: "prior"},
		"changed replacement": {
			priorID:     "prior",
			changeRetry: func(_ *testing.T, _ *model.ImageSpec, o *LocalImportOptions) { o.ReplacesImageID = "other" },
			wantError:   true,
		},
		"lost replacement": {
			priorID:     "prior",
			changeRetry: func(_ *testing.T, _ *model.ImageSpec, o *LocalImportOptions) { o.ReplacesImageID = "" },
			wantError:   true,
		},
		"unexpected replacement": {
			changeRetry: func(_ *testing.T, _ *model.ImageSpec, o *LocalImportOptions) { o.ReplacesImageID = "other" },
			wantError:   true,
		},
		"unchanged":            {},
		"filesystem extension": {extracted: ".ext4"},
		"equivalent source and detector set": {
			changeRetry: func(t *testing.T, spec *model.ImageSpec, options *LocalImportOptions) {
				link := filepath.Join(t.TempDir(), "alias.raw")
				require.NoError(t, os.Symlink(spec.Source, link))
				spec.Source = link
				options.DisabledDetectors = []string{"size", "label", "size"}
			},
		},
		"standalone QCOW2 v2":    {qcow2Version: 2},
		"standalone QCOW2 v3":    {qcow2Version: 3, qcow2Features: 1 << 4},
		"QCOW2 with backing":     {qcow2Version: 3, qcow2Backing: 256, wantError: true},
		"QCOW2 external data":    {qcow2Version: 3, qcow2Features: 1 << 2, wantError: true},
		"unknown QCOW2 features": {qcow2Version: 3, qcow2Features: 1 << 5, wantError: true},
		"foreign extracted path": {extracted: "foreign", wantError: true},
		"missing manifest": {
			changeStage: func(t *testing.T, stage *stagedImage, _ string) {
				require.NoError(t, stage.root.Remove(stagedRecoveryLeaf))
			},
			wantError: true,
		},
		"unbound manifest": {
			changeStage: func(t *testing.T, stage *stagedImage, _ string) {
				stage.recovery.LocalImport = nil
				require.NoError(t, stage.saveRecovery(t.Context()))
			},
			wantError: true,
		},
		"symlink manifest": {
			changeStage: func(t *testing.T, stage *stagedImage, source string) {
				require.NoError(t, stage.root.Remove(stagedRecoveryLeaf))
				require.NoError(t, stage.root.Symlink(source, stagedRecoveryLeaf))
			},
			wantError: true,
		},
		"changed extraction": {
			changeStage: func(t *testing.T, _ *stagedImage, source string) {
				writeRetainedFixturePrefix(t, source, "changed")
			},
			wantError: true,
		},
		"changed original bytes": {
			changeRetry: func(t *testing.T, spec *model.ImageSpec, _ *LocalImportOptions) {
				info, err := os.Stat(spec.Source)
				require.NoError(t, err)
				writeRetainedFixturePrefix(t, spec.Source, "changed!")
				require.NoError(t, os.Chtimes(spec.Source, info.ModTime(), info.ModTime()))
			},
			wantError: true,
		},
		"other original with identical bytes": {
			changeRetry: func(t *testing.T, spec *model.ImageSpec, _ *LocalImportOptions) {
				other := filepath.Join(t.TempDir(), "other.raw")
				require.NoError(t, os.WriteFile(other, []byte("original"), 0600))
				spec.Source = other
			},
			wantError: true,
		},
		"replaced original at same path": {
			changeRetry: func(t *testing.T, spec *model.ImageSpec, _ *LocalImportOptions) {
				require.NoError(t, os.Rename(spec.Source, spec.Source+".previous"))
				require.NoError(t, os.WriteFile(spec.Source, []byte("original"), 0600))
			},
			wantError: true,
		},
		"changed declaration": {
			changeRetry: func(_ *testing.T, spec *model.ImageSpec, _ *LocalImportOptions) { spec.Version = "2" },
			wantError:   true,
		},
		"changed format": {
			changeRetry: func(_ *testing.T, spec *model.ImageSpec, _ *LocalImportOptions) { spec.Format = "qcow2" },
			wantError:   true,
		},
		"changed partition": {
			changeRetry: func(_ *testing.T, _ *model.ImageSpec, options *LocalImportOptions) { options.Partition = 2 },
			wantError:   true,
		},
		"changed detectors": {
			changeRetry: func(_ *testing.T, _ *model.ImageSpec, options *LocalImportOptions) {
				options.DisabledDetectors = []string{"label"}
			},
			wantError: true,
		},
		"changed optimization": {
			changeRetry: func(_ *testing.T, _ *model.ImageSpec, options *LocalImportOptions) {
				options.SkipOptimization = false
			},
			wantError: true,
		},
		"changed default": {
			changeRetry: func(_ *testing.T, _ *model.ImageSpec, options *LocalImportOptions) { options.SetDefault = true },
			wantError:   true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			id := fmt.Sprintf("%x", sha256.Sum256([]byte(t.Name())))
			extracted := filepath.Join(cache, "images", id+".img")
			switch tc.extracted {
			case ".ext4":
				extracted = filepath.Join(cache, "images", id+".ext4")
			case "foreign":
				extracted = filepath.Join(cache, "images", "unrelated-"+id+".ext4")
			}
			originalPath := filepath.Join(t.TempDir(), "original.raw")
			spec := model.ImageSpec{
				Type: "fixture", Name: "fixture 1", Version: "1", Arch: "x86_64", Format: "raw", Source: originalPath,
			}
			sourceBytes := []byte("original")
			if tc.qcow2Version != 0 {
				spec.Format = "qcow2"
				sourceBytes = make([]byte, 104)
				copy(sourceBytes, "QFI\xfb")
				binary.BigEndian.PutUint32(sourceBytes[4:8], tc.qcow2Version)
				binary.BigEndian.PutUint64(sourceBytes[8:16], tc.qcow2Backing)
				binary.BigEndian.PutUint64(sourceBytes[72:80], tc.qcow2Features)
			}
			require.NoError(t, os.WriteFile(originalPath, sourceBytes, 0600))
			options := LocalImportOptions{
				ReplacesImageID:   tc.priorID,
				Partition:         1,
				DisabledDetectors: []string{"label", "size"},
				SkipOptimization:  true,
			}
			original, err := PrepareLocalImport(t.Context(), spec, options)
			require.NoError(t, err)

			require.NoError(t, os.WriteFile(extracted, []byte("extracted"), 0600))
			stage, err := prepareStagedImage(t.Context(), extracted, id, "ext4")
			require.NoError(t, err)
			local := &localImportRecovery{
				Intent: original.intent, Timestamp: "2026-12-07T09:00:00Z", StandaloneSource: original.standaloneSource,
			}
			require.NoError(t, stage.prepareRecovery(t.Context(), "alpine", false, true, local))
			if tc.changeStage != nil {
				tc.changeStage(t, stage, extracted)
			}
			require.NoError(t, stage.close(false))

			if tc.changeRetry != nil {
				tc.changeRetry(t, &spec, &options)
			}
			retry, err := PrepareLocalImport(t.Context(), spec, options)
			require.NoError(t, err)
			rootfs := filepath.Join(cache, "images", "staging", id, "rootfs.img")
			before, err := os.Stat(rootfs)
			require.NoError(t, err)
			service := NewService(nil)
			reopened, err := service.openRetainedLocalImport(t.Context(), id, retry)
			if tc.wantError {
				// Verify preservation before checking the error so neither branch ignores the owned file.
				after, statErr := os.Stat(rootfs)
				require.NoError(t, statErr)
				assert.True(t, os.SameFile(before, after), "refusal must retain the exact staging inode")
				var domainErr *errs.DomainError
				require.ErrorAs(t, err, &domainErr)
				if tc.qcow2Version != 0 {
					assert.Equal(t, "resume requires a standalone local image source", domainErr.Message)
				}
				return
			}

			require.NoError(t, err)
			assert.Equal(t, extracted, reopened.sourcePath)
			assert.Equal(t, "2026-12-07T09:00:00Z", reopened.recovery.LocalImport.Timestamp)
			require.NoError(t, reopened.close(false))
			// A second admission proves the first one released the recovery lock.
			again, err := service.openRetainedLocalImport(t.Context(), id, retry)
			require.NoError(t, err)
			require.NoError(t, again.close(false))
			after, err := os.Stat(rootfs)
			require.NoError(t, err)
			assert.True(t, os.SameFile(before, after), "resume admission must retain the exact staging inode")
			sourceAfter, err := os.ReadFile(extracted)
			require.NoError(t, err)
			assert.Equal(t, "extracted", string(sourceAfter))
		})
	}
}

func writeRetainedFixturePrefix(t *testing.T, path, value string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteAt([]byte(value), 0)
	require.NoError(t, err)
	require.NoError(t, file.Close())
}
