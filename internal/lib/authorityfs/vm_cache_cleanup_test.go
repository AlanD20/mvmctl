package authorityfs

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoveVMCacheDirectoryPreservesOtherTrees(t *testing.T) {
	for _, symlink := range []bool{false, true} {
		name := "managed VM"
		if symlink {
			name = "VM directory replaced with symlink"
		}
		t.Run(name, func(t *testing.T) {
			cache := t.TempDir()
			vms := filepath.Join(cache, "vms")
			require.NoError(t, os.Mkdir(vms, 0700))
			other := filepath.Join(vms, "other")
			require.NoError(t, os.Mkdir(other, 0700))
			kept := filepath.Join(other, "keep")
			require.NoError(t, os.WriteFile(kept, []byte("other VM data"), 0600))
			target := filepath.Join(vms, "target")
			if symlink {
				require.NoError(t, os.Symlink(other, target))
			} else {
				require.NoError(t, os.Mkdir(target, 0700))
				require.NoError(t, os.Symlink(kept, filepath.Join(target, "linked")))
			}

			err := RemoveVMCacheDirectory(t.Context(), cache, "target")

			if symlink {
				assert.Error(t, err)
				assert.FileExists(t, filepath.Join(target, "keep"))
			} else {
				require.NoError(t, err)
				assert.NoDirExists(t, target)
			}
			contents, readErr := os.ReadFile(kept)
			require.NoError(t, readErr)
			assert.Equal(t, "other VM data", string(contents))
		})
	}
}
