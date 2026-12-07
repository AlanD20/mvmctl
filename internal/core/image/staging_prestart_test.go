package image

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImageStagingRetriesSameIDAfterPreStartCancellation(t *testing.T) {
	if runVMJournalIsolated(t) {
		return
	}
	for _, name := range []string{"before inspection", "before recovery record", "foreign remnant", "recorded intent"} {
		t.Run(name, func(t *testing.T) {
			stage, source, directory := newVMJournalStage(t)
			before, err := os.ReadFile(source)
			require.NoError(t, err)
			foreignPath := filepath.Join(directory, stagedRecoveryLeaf)
			foreignData := []byte("unrecognized manifest")
			if name == "foreign remnant" {
				require.NoError(t, os.WriteFile(foreignPath, foreignData, 0600))
			}
			var recorded []byte
			if name == "recorded intent" {
				require.NoError(t, stage.prepareRecovery(t.Context(), "alpine", false, true, nil))
				recorded, err = os.ReadFile(foreignPath)
				require.NoError(t, err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if name == "before recovery record" || name == "recorded intent" {
				err = optimizeStagedImage(ctx, source, stage.request.ImageID, "ext4", "alpine", false, true,
					nil, stage)
			} else {
				_, err = stage.inspect(ctx, imageInspectionOrdinary, "ext4")
			}
			require.ErrorIs(t, err, context.Canceled)

			after, err := os.ReadFile(source)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			if name == "foreign remnant" || name == "recorded intent" {
				manifest, err := os.ReadFile(foreignPath)
				require.NoError(t, err)
				if name == "foreign remnant" {
					assert.Equal(t, foreignData, manifest)
				} else {
					assert.Equal(t, recorded, manifest)
				}
				copy, err := os.ReadFile(filepath.Join(directory, "rootfs.img"))
				require.NoError(t, err)
				assert.Equal(t, before, copy)
				return
			}

			retry, err := prepareStagedImage(t.Context(), source, stage.request.ImageID, "ext4")
			require.NoError(t, err, "same image ID must admit a new staging attempt")
			t.Cleanup(func() { assert.NoError(t, retry.close(true)) })
			copy, err := os.ReadFile(filepath.Join(directory, "rootfs.img"))
			require.NoError(t, err)
			assert.Equal(t, before, copy)
		})
	}
}
