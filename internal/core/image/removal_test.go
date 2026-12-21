package image

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/model"
)

func TestImageRemovalRetriesBusyWarmImage(t *testing.T) {
	if runVMJournalIsolated(t) {
		return
	}
	cache := os.Getenv("MVM_CACHE_DIR")
	t.Setenv("MVM_WARM_POOL", "disk")
	warm := filepath.Join(cache, "images", "ready")
	require.NoError(t, os.MkdirAll(warm, 0700))
	path := filepath.Join(warm, "busy.ext4")
	require.NoError(t, os.WriteFile(path, []byte("retained"), 0600))
	lock, err := os.Create(path + ".lock")
	require.NoError(t, err)
	defer lock.Close()
	require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_EX))
	service := NewService(nil)
	selected := &model.ImageItem{ID: "busy", FSType: "ext4"}
	require.ErrorContains(t, service.RemoveImageFiles(t.Context(), selected), "warm image is busy")
	require.FileExists(t, path)
	require.NoError(t, unix.Flock(int(lock.Fd()), unix.LOCK_UN))
	require.NoError(t, service.RemoveImageFiles(t.Context(), selected))
	require.NoFileExists(t, path)
}
