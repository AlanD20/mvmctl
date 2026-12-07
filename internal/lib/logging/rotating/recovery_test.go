package rotating

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestRotatingFileWriterRestoresFailedAppendAcrossWriters(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"short append", "no space after rotation"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.log")
			first, err := NewRotatingFileWriter(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = first.Close() })
			second := newTestWriter(t, path)
			_, err = first.WriteContext(t.Context(), []byte("earlier\n"))
			require.NoError(t, err)

			var writeErr error
			wantErr := error(io.ErrShortWrite)
			if name == "no space after rotation" {
				first.maxBytes = int64(len("earlier\n"))
				writeErr, wantErr = unix.ENOSPC, unix.ENOSPC
			}
			realWrite := first.deps.write
			first.deps.write = func(ctx context.Context, fd int, p []byte) (int, error) {
				n, err := realWrite(ctx, fd, p[:3])
				require.NoError(t, err)
				assertFileContent(t, path, append(append([]byte(nil), existingLogPrefix(name)...), p[:3]...))
				return n, writeErr
			}

			n, err := first.WriteContext(t.Context(), []byte("failed\n"))
			assert.Equal(t, 3, n)
			require.ErrorIs(t, err, wantErr)
			assertFileContent(t, path, existingLogPrefix(name))
			if name == "no space after rotation" {
				assertFileContent(t, path+".1", []byte("earlier\n"))
			}
			_, err = second.WriteContext(t.Context(), []byte("second\n"))
			require.NoError(t, err)
			reopened := newTestWriter(t, path)
			_, err = reopened.WriteContext(t.Context(), []byte("reopened\n"))
			require.NoError(t, err)
			assertFileContent(t, path, append(existingLogPrefix(name), []byte("second\nreopened\n")...))
		})
	}
}

func existingLogPrefix(testName string) []byte {
	if testName == "no space after rotation" {
		return []byte{}
	}
	return []byte("earlier\n")
}

func TestRotatingFileWriterRetainsEvidenceWhenAppendCannotBeRestored(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"rollback I/O failure", "interrupted append", "unrecognized extent"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.log")
			first, err := NewRotatingFileWriter(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = first.Close() })
			second, err := NewRotatingFileWriter(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = second.Close() })
			_, err = first.WriteContext(t.Context(), []byte("complete\n"))
			require.NoError(t, err)
			realWrite := first.deps.write
			first.deps.write = func(ctx context.Context, fd int, p []byte) (int, error) {
				n, err := realWrite(ctx, fd, p[:3])
				require.NoError(t, err)
				if name == "interrupted append" {
					panic("abrupt writer interruption")
				}
				if name == "unrecognized extent" {
					_, err = realWrite(ctx, fd, []byte("external\n"))
					require.NoError(t, err)
				}
				return n, unix.ENOSPC
			}
			if name == "rollback I/O failure" {
				first.deps.truncate = func(context.Context, int, int64) error { return unix.EIO }
			}
			if name == "interrupted append" {
				require.Panics(t, func() { _, _ = first.WriteContext(t.Context(), []byte("failed\n")) })
			} else {
				_, err = first.WriteContext(t.Context(), []byte("failed\n"))
				require.ErrorIs(t, err, ErrRecoveryRequired)
			}
			_ = first.Close()

			n, err := second.WriteContext(t.Context(), []byte("must not append\n"))
			assert.Zero(t, n)
			require.ErrorIs(t, err, ErrRecoveryRequired)
			reopened, err := NewRotatingFileWriter(t.Context(), path)
			assert.Nil(t, reopened)
			require.ErrorIs(t, err, ErrRecoveryRequired)
			want := "complete\nfai"
			if name == "unrecognized extent" {
				want += "external\n"
			}
			assertFileContent(t, path, []byte(want))
		})
	}
}

func TestRotatingFileWriterRecoversInterruptedRotation(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"stage", "publish", "prune", "unrelated inode"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "audit.log")
			seedRotationHistory(t, path)
			writer := newTestWriter(t, path)
			writer.maxBytes = 1

			realRename, realUnlink := writer.deps.rename, writer.deps.unlink
			writer.deps.rename = func(ctx context.Context, source, destination string) error {
				require.NoError(t, realRename(ctx, source, destination))
				if (name == "stage" && source == path) ||
					((name == "publish" || name == "unrelated inode") && destination == path+".1") {
					panic("abrupt rename interruption")
				}
				return nil
			}
			writer.deps.unlink = func(ctx context.Context, file string) error {
				require.NoError(t, realUnlink(ctx, file))
				if name == "prune" {
					panic("abrupt prune interruption")
				}
				return nil
			}

			require.Panics(t, func() { _, _ = writer.WriteContext(t.Context(), []byte("interrupted\n")) })
			require.NoError(t, writer.Close())
			if name == "unrelated inode" {
				// Replace one held name with an equally private file. The identity, not its mode, controls recovery.
				stage := rotationStagePath(path, 1)
				require.NoError(t, os.Rename(stage, stage+".detached"))
				require.NoError(t, os.WriteFile(stage, []byte("unrelated!\n"), managedFileMode))
				other, err := NewRotatingFileWriter(t.Context(), path)
				assert.Nil(t, other)
				require.ErrorIs(t, err, ErrRecoveryRequired)
				assertFileContent(t, stage, []byte("unrelated!\n"))
				assertFileContent(t, stage+".detached", []byte("backup-one\n"))
				assertFileContent(t, path+".1", []byte("current\n"))
				return
			}

			reopened := newTestWriter(t, path)
			want := originalRotationHistory()
			if name == "prune" {
				want = map[string]string{
					"current": "", ".1": "current\n", ".2": "backup-one\n", ".3": "backup-two\n",
				}
			}
			assertRotationHistory(t, path, want)
			_, err := reopened.WriteContext(t.Context(), []byte("recovered\n"))
			require.NoError(t, err)
			want["current"] += "recovered\n"
			assertRotationHistory(t, path, want)
			for i := 0; i <= 3; i++ {
				_, err = os.Lstat(rotationStagePath(path, i))
				assert.True(t, errors.Is(err, os.ErrNotExist), "rotation stage %d remains: %v", i, err)
			}
		})
	}
}
