package jailer

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestProtectedRecordPublicationRecoversAbandonedStage(t *testing.T) {
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		t.Skip("protected metadata writes require the disposable root-test VM")
	}
	for name, data := range map[string][]byte{"empty": nil, "partial": []byte(`{"version":1,"phase":`)} {
		t.Run(name, func(t *testing.T) {
			path := t.TempDir()
			require.NoError(t, os.Chmod(path, 0700))
			fd := openProtectedBranchTestFD(t, path)
			t.Cleanup(func() { require.NoError(t, unix.Close(fd)) })
			lock, err := acquireProtectedLock(t.Context(), fd)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, unix.Close(lock)) })

			original := protectedBackingRecord{Version: 1, Kind: "volume", Phase: "ready"}
			require.NoError(t, writeProtectedRecord(t.Context(), fd, "record.json", original))
			next := filepath.Join(path, "record.json.next")
			require.NoError(t, os.WriteFile(next, data, 0600))
			var observed protectedBackingRecord
			require.NoError(t, readProtectedRecord(t.Context(), fd, "record.json", &observed))
			if diff := cmp.Diff(original, observed); diff != "" {
				t.Fatalf("unpublished bytes changed the current record (-want +got):\n%s", diff)
			}

			wanted := protectedBackingRecord{Version: 1, Kind: "volume", Phase: "removing"}
			require.NoError(t, writeProtectedRecord(t.Context(), fd, "record.json", wanted))
			require.NoError(t, readProtectedRecord(t.Context(), fd, "record.json", &observed))
			if diff := cmp.Diff(wanted, observed); diff != "" {
				t.Errorf("record after replay (-want +got):\n%s", diff)
			}
			_, err = os.Lstat(next)
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestProtectedRecordPublicationPreservesForeignStage(t *testing.T) {
	if os.Geteuid() != 0 || os.Getegid() != 0 {
		t.Skip("protected metadata writes require the disposable root-test VM")
	}
	for _, kind := range []string{"symlink", "hard link"} {
		t.Run(kind, func(t *testing.T) {
			path := t.TempDir()
			require.NoError(t, os.Chmod(path, 0700))
			fd := openProtectedBranchTestFD(t, path)
			t.Cleanup(func() { require.NoError(t, unix.Close(fd)) })
			lock, err := acquireProtectedLock(t.Context(), fd)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, unix.Close(lock)) })

			const record = "record.json"
			original := protectedBackingRecord{Version: 1, Kind: "volume", Phase: "ready"}
			require.NoError(t, writeProtectedRecord(t.Context(), fd, record, original))
			current, next := filepath.Join(path, record), filepath.Join(path, record+".next")
			if kind == "symlink" {
				require.NoError(t, os.Symlink(record, next))
			} else {
				require.NoError(t, os.Link(current, next))
			}
			before := protectedCacheTestTree(t, path)
			wanted := protectedBackingRecord{Version: 1, Kind: "volume", Phase: "removing"}
			require.Error(t, writeProtectedRecord(t.Context(), fd, record, wanted))
			if diff := cmp.Diff(before, protectedCacheTestTree(t, path)); diff != "" {
				t.Errorf("rejected stage changed retained evidence (-want +got):\n%s", diff)
			}
		})
	}
}
