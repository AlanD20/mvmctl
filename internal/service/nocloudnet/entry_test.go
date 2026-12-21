package nocloudnet

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/system"
	"mvmctl/internal/service/network"
	"mvmctl/pkg/errs"
)

// Rationale: exec hands the child a blocking descriptor, so wrapping an ordinary
// os.Pipe writer directly would miss the failure of both ready and error acknowledgements.
func TestStartupPipeAcknowledgesBlockingInheritedWriter(t *testing.T) {
	tests := map[string]listenerResult{
		"startup_error": {Error: "reserved gateway listener is unavailable"},
		"ready_endpoint": {Endpoint: &network.HostServiceResult{
			NetworkID: strings.Repeat("a", 64), Gateway: "10.81.0.1", Port: 8000,
		}},
	}
	for name, want := range tests {
		t.Run(name, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, reader.Close()) })
			t.Cleanup(func() { assert.NoError(t, writer.Close()) })
			// Fd performs exec's blocking transition; the duplicate has independent close ownership.
			fd, err := unix.Dup(int(writer.Fd()))
			require.NoError(t, err)
			var ready *os.File
			t.Cleanup(func() {
				if ready != nil {
					assert.NoError(t, ready.Close())
				} else {
					assert.NoError(t, unix.Close(fd))
				}
			})
			flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
			require.NoError(t, err)
			require.Zero(t, flags&unix.O_NONBLOCK, "the inherited writer must start blocking")
			ready, err = openStartupPipe(t.Context(), fd)
			require.NoError(t, err)
			require.NoError(t, reader.SetReadDeadline(time.Now().Add(time.Second)))

			require.NoError(t, writeListenerResult(ready, want))
			var got listenerResult
			require.NoError(t, json.NewDecoder(io.LimitReader(reader, 4096)).Decode(&got))
			if diff := cmp.Diff(want, got); diff != "" {
				t.Errorf("startup acknowledgement mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// Rationale: an unavailable inherited descriptor must retain its OS cause and
// fail before a wrapper can falsely represent a usable readiness channel.
func TestStartupPipeRejectsInvalidDescriptor(t *testing.T) {
	_, err := openStartupPipe(t.Context(), -1)
	require.Error(t, err)
	var domainErr *errs.DomainError
	require.ErrorAs(t, err, &domainErr)
	assert.Equal(t, errs.CodeCloudInitNetModeFailed, domainErr.Code)
	assert.Equal(t, errs.ClassInternal, domainErr.Class)
	assert.ErrorIs(t, err, syscall.EBADF)
}

func TestInvalidConfigPreservesLogInBothServiceModes(t *testing.T) {
	seedDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "server.log")
	const previousLog = "previous log contents"
	require.NoError(t, os.WriteFile(logPath, []byte(previousLog), 0600))

	tests := []struct {
		name      string
		singleDir string
		batchDir  string
	}{
		{name: "both", singleDir: seedDir, batchDir: seedDir},
		{name: "neither"},
		{name: "not a directory", singleDir: logPath},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{CloudInitDir: tc.singleDir, BaseDir: tc.batchDir,
				LogFile: logPath, NetworkID: strings.Repeat("a", 64)}
			_, spawnErr := spawn(t.Context(), cfg, func(context.Context, system.SpawnConfig) (*exec.Cmd, error) {
				t.Fatal("invalid configuration reached subprocess spawn")
				return nil, nil
			})
			runErr := Run(t.Context(), cfg)
			require.Error(t, runErr)
			require.Error(t, spawnErr)
			assert.Equal(t, errs.CodeValidationFailed, errs.AsDomainError(runErr).Code)
			assert.Equal(t, runErr.Error(), spawnErr.Error())
			actual, err := os.ReadFile(logPath)
			require.NoError(t, err)
			assert.Equal(t, previousLog, string(actual))
		})
	}
}

func TestSpawnSerializesSelectedMetadataMode(t *testing.T) {
	seedDir := t.TempDir()
	stop := errors.New("stop before launching service")
	for _, tc := range []struct {
		name string
		base bool
		flag string
	}{
		{name: "single", flag: "--cloud-init-dir"},
		{name: "batch", base: true, flag: "--base-dir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{LogFile: filepath.Join(t.TempDir(), "server.log"), NetworkID: strings.Repeat("a", 64)}
			if tc.base {
				cfg.BaseDir = seedDir
			} else {
				cfg.CloudInitDir = seedDir
			}
			_, err := spawn(t.Context(), cfg, func(_ context.Context, request system.SpawnConfig) (*exec.Cmd, error) {
				assert.Equal(t, "nocloudnet", request.Name)
				assert.Equal(t, []string{
					"serve", tc.flag, seedDir, "--network-id", cfg.NetworkID, "--log-file", cfg.LogFile,
					"--kill-after", "0s", "--notify-ready",
				}, request.Args)
				return nil, stop
			})
			require.ErrorIs(t, err, stop)
		})
	}
}

func TestSpawnShutdownWaitsForOwnedChild(t *testing.T) {
	const markerEnv = "MVM_TEST_NOCLOUD_SHUTDOWN_MARKER"
	const omitReleaseEnv = "MVM_TEST_NOCLOUD_OMIT_RELEASE_ACK"
	networkID := strings.Repeat("a", 64)
	if marker := os.Getenv(markerEnv); marker != "" {
		ctx, stop := signal.NotifyContext(t.Context(), syscall.SIGTERM)
		defer stop()
		ready, err := openStartupPipe(ctx, 3)
		require.NoError(t, err)
		require.NoError(t, writeListenerResult(ready, listenerResult{Endpoint: &network.HostServiceResult{
			NetworkID: networkID, Gateway: "10.81.0.1", Port: 8000,
		}}))
		<-ctx.Done()
		require.NoError(t, os.WriteFile(marker, []byte("released"), 0600))
		if os.Getenv(omitReleaseEnv) == "" {
			require.NoError(t, writeListenerResult(ready, listenerResult{Released: true}))
		}
		require.NoError(t, ready.Close())
		return
	}

	for name, acknowledged := range map[string]bool{"confirmed release": true, "exit without release proof": false} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "cleanup")
			cfg := Config{BaseDir: dir, NetworkID: networkID, LogFile: filepath.Join(dir, "nocloud.log")}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var child *os.Process
			result, err := spawn(ctx, cfg, func(_ context.Context, config system.SpawnConfig) (*exec.Cmd, error) {
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSpawnShutdownWaitsForOwnedChild$")
				cmd.Env = append(os.Environ(), markerEnv+"="+marker)
				if !acknowledged {
					cmd.Env = append(cmd.Env, omitReleaseEnv+"=1")
				}
				cmd.ExtraFiles = config.ExtraFiles
				err := cmd.Start()
				child = cmd.Process
				return cmd, err
			})
			require.NoError(t, err)
			require.Equal(t, "http://10.81.0.1:8000/", result.URL)
			_, err = os.Stat(marker)
			require.ErrorIs(t, err, os.ErrNotExist, "readiness must leave the child running")

			result.PID = 0 // The legacy PID projection has no role in shutdown.
			err = result.Shutdown(ctx)
			require.ErrorIs(t, child.Signal(syscall.Signal(0)), os.ErrProcessDone)
			got, readErr := os.ReadFile(marker)
			require.NoError(t, readErr)
			assert.Equal(t, "released", string(got))
			if acknowledged {
				require.NoError(t, err)
				require.NoError(t, result.Shutdown(ctx))
			} else {
				require.ErrorIs(t, err, io.EOF)
			}
		})
	}
}
