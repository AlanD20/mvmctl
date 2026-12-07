package nocloudnet

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"mvmctl/internal/service/network"
	"mvmctl/pkg/errs"
)

// Config selects user-owned metadata content and one root-owned managed network.
type Config struct {
	CloudInitDir string
	BaseDir      string
	NetworkID    string
	LogFile      string
	KillAfter    time.Duration
	// NotifyReady uses inherited FD 3 to acknowledge startup and complete release.
	NotifyReady bool
}

func (cfg Config) metadataDirectory(ctx context.Context) (string, error) {
	if ctx == nil || cfg.LogFile == "" || cfg.KillAfter < 0 ||
		(cfg.BaseDir == "") == (cfg.CloudInitDir == "") {
		return "", errs.New(
			errs.CodeValidationFailed,
			"NoCloud requires one metadata directory, a log path and a nonnegative lifetime",
		)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := (network.HostServiceRequest{NetworkID: cfg.NetworkID}).Validate(); err != nil {
		return "", err
	}
	directory := cfg.CloudInitDir
	if cfg.BaseDir != "" {
		directory = cfg.BaseDir
	}
	info, err := os.Stat(directory)
	if err != nil {
		return "", errs.WrapMsg(errs.CodeCloudInitNetModeFailed, "NoCloud metadata directory is unavailable", err)
	}
	if !info.IsDir() {
		return "", errs.New(errs.CodeValidationFailed, "NoCloud metadata source must be a directory")
	}
	return directory, nil
}

type listenerResult struct {
	Endpoint *network.HostServiceResult `json:"endpoint,omitempty"`
	Error    string                     `json:"error,omitempty"`
	Released bool                       `json:"released,omitempty"`
}

// Run binds one exclusive gateway listener, grants NoCloud access, and revokes it on shutdown.
// CRITICAL: root authorizes the reserved service port, not a particular listener process.
func Run(ctx context.Context, cfg Config) (returnErr error) {
	var ready *os.File
	readySent := false
	if cfg.NotifyReady {
		var err error
		ready, err = openStartupPipe(ctx, 3)
		if err != nil {
			return err
		}
		defer func() {
			if readySent || returnErr != nil {
				// This defer runs after grant revocation and release of the reserved socket.
				result := listenerResult{Released: returnErr == nil}
				if returnErr != nil {
					message := returnErr.Error()
					result.Error = message[:min(len(message), 1024)]
				}
				if err := writeListenerResult(ready, result); !readySent || !errors.Is(err, syscall.EPIPE) {
					returnErr = errors.Join(returnErr, err)
				}
			}
			returnErr = errors.Join(returnErr, ready.Close())
		}()
	}
	directory, err := cfg.metadataDirectory(ctx)
	if err != nil {
		return err
	}
	logFile, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return errs.Wrap(errs.CodeCloudInitNetModeFailed, err)
	}
	defer func() { returnErr = errors.Join(returnErr, logFile.Close()) }()
	logger := slog.New(slog.NewTextHandler(logFile, nil))
	defer func() {
		if returnErr != nil {
			logger.Error("NoCloud server stopped with error", "error", returnErr)
		}
	}()
	runCtx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if cfg.KillAfter > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(runCtx, cfg.KillAfter)
		defer cancel()
	}
	client := network.NewHostServiceClient()
	request := network.HostServiceRequest{NetworkID: cfg.NetworkID}
	endpoint, err := client.InspectHostService(runCtx, request)
	if err != nil {
		return err
	}
	address := net.JoinHostPort(endpoint.Gateway, strconv.Itoa(int(endpoint.Port)))
	listenConfig := net.ListenConfig{}
	listener, err := listenConfig.Listen(runCtx, "tcp4", address)
	if err != nil {
		return errs.WrapMsg(errs.CodeCloudInitNetModeFailed,
			"cannot bind reserved NoCloud gateway port; another batch or service owns it", err)
	}
	// Keep the socket bound after http.Server closes its listener so revocation precedes port reuse.
	reservation, err := listener.(*net.TCPListener).File()
	if err != nil {
		return errors.Join(errs.Wrap(errs.CodeCloudInitNetModeFailed, err), listener.Close())
	}
	defer func() { returnErr = errors.Join(returnErr, reservation.Close()) }()
	defer func() {
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			returnErr = errors.Join(returnErr, err)
		}
	}()
	// The durable root generation retains cleanup intent after a crash or unknown apply outcome.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, err := client.RemoveHostService(cleanup, request)
		returnErr = errors.Join(returnErr, err)
	}()
	applied, err := client.ApplyHostService(runCtx, request)
	if err != nil {
		return err
	}
	if applied != endpoint {
		return errs.New(errs.CodeCloudInitNetModeFailed, "root NoCloud gateway changed during listener admission")
	}
	if err := runCtx.Err(); err != nil {
		return errs.Wrap(errs.CodeCloudInitNetModeFailed, err)
	}
	server := &http.Server{Handler: &cloudInitRequestHandler{baseDir: directory, singleDir: cfg.BaseDir == ""},
		ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second}
	defer func() { returnErr = errors.Join(returnErr, server.Close()) }()
	finished := make(chan error, 1)
	go func() { finished <- server.Serve(listener) }()
	if ready != nil {
		if err := writeListenerResult(ready, listenerResult{Endpoint: &endpoint}); err != nil {
			return errors.Join(err, server.Close(), <-finished)
		}
		readySent = true
	}
	logger.Info("NoCloud server ready", "address", address, "network_id", cfg.NetworkID)
	select {
	case err := <-finished:
		if !errors.Is(err, http.ErrServerClosed) {
			return errs.Wrap(errs.CodeCloudInitNetModeFailed, err)
		}
	case <-runCtx.Done():
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		err := server.Shutdown(shutdown)
		cancel()
		closeErr := server.Close()
		serveErr := <-finished
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
		return errors.Join(err, closeErr, serveErr)
	}
	return nil
}

func openStartupPipe(ctx context.Context, fd int) (*os.File, error) {
	// NOTE: exec makes inherited pipes blocking; NewFile needs nonblocking mode to support deadlines.
	if err := syscall.SetNonblock(fd, true); err != nil {
		return nil, errs.WrapMsg(errs.CodeCloudInitNetModeFailed,
			"configure NoCloud readiness pipe", err, errs.WithClass(errs.ClassInternal))
	}
	syscall.CloseOnExec(fd)
	return os.NewFile(uintptr(fd), "nocloud-ready"), nil
}

func writeListenerResult(pipe *os.File, result listenerResult) error {
	if err := pipe.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	return json.NewEncoder(pipe).Encode(result)
}
