package nocloudnet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"mvmctl/internal/lib/system"
	"mvmctl/pkg/errs"
)

// SpawnResult describes a listener acknowledged by the newly spawned child.
type SpawnResult struct {
	URL  string
	Port int
	PID  int

	child *spawnedListener
}

type spawnedListener struct {
	process *os.Process
	done    chan struct{}
	err     error
}

// Shutdown requests graceful shutdown of the exact acknowledged child and waits
// for revocation and socket release. The child retains its socket until revocation.
func (result *SpawnResult) Shutdown(ctx context.Context) error {
	child := result.child
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	// Signal through the handle returned by Start. A concurrently reaped child
	// yields os.ErrProcessDone, even if its numeric PID has been reused.
	if err := child.process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return errs.WrapMsg(errs.CodeCloudInitNetModeFailed, "signal owned NoCloud listener", err)
	}
	select {
	case <-child.done:
		if child.err != nil {
			return errs.WrapMsg(errs.CodeCloudInitNetModeFailed, "NoCloud listener shutdown failed", child.err)
		}
		return nil
	case <-ctx.Done():
		return errs.WrapMsg(errs.CodeCloudInitNetModeFailed, "NoCloud listener shutdown was not confirmed", ctx.Err())
	}
}

// Spawn starts one batch listener and waits for its private readiness acknowledgement.
// An occupied gateway port is an error; existing listeners are never adopted or signalled.
func Spawn(ctx context.Context, cfg Config) (*SpawnResult, error) {
	return spawn(ctx, cfg, system.SpawnService)
}

func spawn(
	ctx context.Context,
	cfg Config,
	start func(context.Context, system.SpawnConfig) (*exec.Cmd, error),
) (*SpawnResult, error) {
	directory, err := cfg.metadataDirectory(ctx)
	if err != nil {
		return nil, err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, errs.Wrap(errs.CodeCloudInitNetModeFailed, err)
	}
	readerTransferred := false
	defer func() {
		if !readerTransferred {
			_ = reader.Close()
		}
	}()
	defer writer.Close()
	dirFlag := "--cloud-init-dir"
	if cfg.BaseDir != "" {
		dirFlag = "--base-dir"
	}
	cmd, err := start(nil, system.SpawnConfig{
		Name: "nocloudnet", ExtraFiles: []*os.File{writer},
		Args: []string{"serve", dirFlag, directory, "--network-id", cfg.NetworkID,
			"--log-file", cfg.LogFile, "--kill-after", cfg.KillAfter.String(), "--notify-ready"},
	})
	if err != nil {
		return nil, errs.Wrap(errs.CodeCloudInitNetModeFailed, err)
	}
	if err := writer.Close(); err != nil {
		return nil, errors.Join(err, cmd.Process.Kill(), cmd.Wait())
	}
	deadline := time.Now().Add(30 * time.Second)
	if earlier, ok := ctx.Deadline(); ok && earlier.Before(deadline) {
		deadline = earlier
	}
	if err := reader.SetReadDeadline(deadline); err != nil {
		return nil, errors.Join(err, cmd.Process.Kill(), cmd.Wait())
	}
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		// Interrupt startup only; the child owns its lifetime after acknowledgement.
		_ = reader.SetReadDeadline(time.Now())
		close(interrupted)
	})
	defer stop()
	decoder := json.NewDecoder(io.LimitReader(reader, 4096))
	var startup listenerResult
	decodeErr := decoder.Decode(&startup)
	if decodeErr == nil && startup.Error == "" && startup.Endpoint != nil && !startup.Released {
		decodeErr = startup.Endpoint.Validate(cfg.NetworkID)
		if !stop() {
			<-interrupted
		}
		if decodeErr == nil {
			decodeErr = reader.SetReadDeadline(time.Time{})
		}
		if decodeErr == nil && ctx.Err() == nil {
			readerTransferred = true
			child := &spawnedListener{process: cmd.Process, done: make(chan struct{})}
			go func() {
				var release listenerResult
				err := decoder.Decode(&release)
				if err == nil {
					switch {
					case release.Error != "" && release.Endpoint == nil && !release.Released:
						err = errors.New(release.Error)
					case !release.Released || release.Endpoint != nil || release.Error != "":
						err = errors.New("invalid NoCloud release acknowledgement")
					}
				}
				child.err = errors.Join(err, reader.Close(), cmd.Wait())
				close(child.done)
			}()
			return &SpawnResult{URL: fmt.Sprintf("http://%s:%d/", startup.Endpoint.Gateway, startup.Endpoint.Port),
				Port: int(startup.Endpoint.Port), PID: cmd.Process.Pid, child: child}, nil
		}
	}
	if startup.Error == "" {
		startup.Error = "NoCloud child did not acknowledge a ready listener"
	}
	// The child is still ours and unreaped, so this cannot target a reused or unrelated PID.
	killErr := cmd.Process.Kill()
	if errors.Is(killErr, os.ErrProcessDone) {
		killErr = nil
	}
	waitErr := cmd.Wait()
	return nil, errs.WrapMsg(errs.CodeCloudInitNetModeFailed, startup.Error,
		errors.Join(decodeErr, ctx.Err(), killErr, waitErr))
}
