package agent

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Agent manages the vsock listener and dispatches incoming connections.
type Agent struct {
	port        int
	token       string
	localSocket string

	sourceMu        sync.Mutex
	pendingSources  map[string]*sourceTransport
	sourceBindings  map[string]*sourceBinding
	sourceChanged   chan struct{}
	sourceAdmission chan struct{}
	sourceProcesses sourceProcessEffects

	destinationExecution destinationExecutionEffect
}

// New creates a new Agent with the given configuration.
// localSocket is the path to the local Unix socket for in-VM IPC
// (e.g., /var/run/mvm-agent.sock). If empty, defaults to
// /var/run/mvm-agent.sock.
func New(port int, token string, localSocket string) *Agent {
	if localSocket == "" {
		localSocket = "/var/run/mvm-agent.sock"
	}
	return &Agent{
		port:                 port,
		token:                token,
		localSocket:          localSocket,
		pendingSources:       make(map[string]*sourceTransport),
		sourceBindings:       make(map[string]*sourceBinding),
		sourceChanged:        make(chan struct{}),
		sourceAdmission:      make(chan struct{}, maxSourceAdmissions),
		sourceProcesses:      newSourceProcessEffects(),
		destinationExecution: newDestinationExecutionEffect(),
	}
}

// Run starts the vsock listener and local UDS listener, accepting connections
// until ctx is cancelled. This is a blocking call. It returns nil on clean
// shutdown.
func (a *Agent) Run(ctx context.Context) error {
	vsockListener, err := listenVsock(a.port)
	if err != nil {
		return fmt.Errorf("cannot listen on vsock port %d: %w", a.port, err)
	}

	// Clean up stale local socket file before listening.
	if err := os.Remove(a.localSocket); err != nil && !os.IsNotExist(err) {
		slog.Warn("failed to remove stale local socket", "path", a.localSocket, "error", err)
	}

	localListener, err := net.Listen("unix", a.localSocket)
	if err != nil {
		_ = vsockListener.Close()
		return fmt.Errorf("cannot listen on local socket %s: %w", a.localSocket, err)
	}
	// CRITICAL: Target commands run as non-root users. Process-tree binding,
	// not filesystem possession, authorizes a connection after this broad mode.
	if err := os.Chmod(a.localSocket, 0o666); err != nil {
		_ = localListener.Close()
		_ = vsockListener.Close()
		return fmt.Errorf("set local socket permissions: %w", err)
	}

	slog.Info("guest agent started", "port", a.port, "local_socket", a.localSocket)

	var wg sync.WaitGroup

	wg.Go(func() { a.runGuestControl(ctx) })

	// Vsock acceptor goroutine.
	wg.Go(func() {
		for {
			conn, err := vsockListener.Accept()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				slog.Error("vsock accept failed", "error", err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
				continue
			}
			if ctx.Err() != nil {
				_ = conn.Close()
				return
			}

			wg.Go(func() {
				a.handleConnection(ctx, conn)
			})
		}
	})

	// Local UDS acceptor goroutine.
	wg.Go(func() {
		for {
			conn, err := localListener.Accept()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				slog.Error("local accept failed", "error", err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
				continue
			}

			wg.Go(func() {
				a.handleLocalConnection(ctx, conn)
			})
		}
	})

	// Block until context is cancelled, then wait for all goroutines.
	<-ctx.Done()
	slog.Info("shutting down agent")
	_ = vsockListener.Close()
	_ = localListener.Close()
	a.closeAllSourceSessions()
	wg.Wait()
	return nil
}

// --- vsock types ---

// vsockListener implements net.Listener for AF_VSOCK sockets (Firecracker vsock).
type vsockListener struct {
	file      *os.File
	raw       syscall.RawConn
	port      int
	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

// listenVsock creates and binds a vsock listener on the given port.
func listenVsock(port int) (*vsockListener, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("socket(AF_VSOCK): %w", err)
	}

	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("setsockopt(SO_REUSEADDR): %w", err)
	}

	addr := &unix.SockaddrVM{
		CID:  unix.VMADDR_CID_ANY,
		Port: uint32(port),
	}
	if err := unix.Bind(fd, addr); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("bind(port=%d): %w", port, err)
	}

	if err := unix.Listen(fd, 10); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("listen(port=%d): %w", port, err)
	}

	return newVsockListener(fd, port)
}

func newVsockListener(fd int, port int) (*vsockListener, error) {
	file := os.NewFile(uintptr(fd), "vsock listener")
	raw, err := file.SyscallConn()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return &vsockListener{file: file, raw: raw, port: port}, nil
}

// Accept accepts an incoming vsock connection.
func (l *vsockListener) Accept() (net.Conn, error) {
	var connFd int
	var sa unix.Sockaddr
	var acceptErr error
	// Wait in the Go poller on an empty backlog so Close can wake Accept and
	// the descriptor stays pinned through each nonblocking syscall.
	if err := l.raw.Read(func(fd uintptr) bool {
		for {
			connFd, sa, acceptErr = unix.Accept4(int(fd), unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
			if acceptErr != unix.EINTR {
				return acceptErr != unix.EAGAIN
			}
		}
	}); err != nil {
		if l.closed.Load() {
			return nil, net.ErrClosed
		}
		return nil, err
	}
	if acceptErr != nil {
		return nil, acceptErr
	}

	var remoteCID, remotePort uint32
	if vmAddr, ok := sa.(*unix.SockaddrVM); ok {
		remoteCID = vmAddr.CID
		remotePort = vmAddr.Port
	}

	return newVSockConn(connFd, remoteCID, remotePort), nil
}

// Close closes the vsock listener.
func (l *vsockListener) Close() error {
	l.closeOnce.Do(func() {
		l.closed.Store(true)
		l.closeErr = l.file.Close()
	})
	return l.closeErr
}

// Addr returns the listener's network address.
func (l *vsockListener) Addr() net.Addr {
	return &vsockAddr{
		net:  "vsock",
		cid:  unix.VMADDR_CID_ANY,
		port: l.port,
	}
}

// vsockConn implements net.Conn for an accepted vsock stream.
type vsockConn struct {
	fd         int
	file       *os.File
	remoteCID  uint32
	remotePort uint32
	closeOnce  sync.Once
	closeErr   error
}

func newVSockConn(fd int, remoteCID, remotePort uint32) *vsockConn {
	return &vsockConn{
		fd:         fd,
		file:       os.NewFile(uintptr(fd), "vsock"),
		remoteCID:  remoteCID,
		remotePort: remotePort,
	}
}

func (c *vsockConn) Read(b []byte) (int, error)  { return c.file.Read(b) }
func (c *vsockConn) Write(b []byte) (int, error) { return c.file.Write(b) }

// Close performs a graceful vsock shutdown before closing the fd.
// A raw close(fd) on virtio-vsock may not reliably transmit the
// VIRTIO_VSOCK_OP_SHUTDOWN packet to the Firecracker proxy, leaving
// the host-side UDS connection open and causing the host's conn.Read()
// to block indefinitely. shutdown(SHUT_RDWR) ensures the shutdown
// packet is sent before the socket is freed.
func (c *vsockConn) Close() error {
	c.closeOnce.Do(func() {
		_ = unix.Shutdown(c.fd, unix.SHUT_RDWR) // best-effort: ensure clean SHUTDOWN
		c.closeErr = c.file.Close()
	})
	return c.closeErr
}

func (c *vsockConn) LocalAddr() net.Addr {
	return &vsockAddr{net: "vsock", cid: unix.VMADDR_CID_ANY, port: 0}
}

func (c *vsockConn) RemoteAddr() net.Addr {
	return &vsockAddr{net: "vsock", cid: c.remoteCID, port: int(c.remotePort)}
}

func (c *vsockConn) SetDeadline(t time.Time) error { return c.file.SetDeadline(t) }

func (c *vsockConn) SetReadDeadline(t time.Time) error { return c.file.SetReadDeadline(t) }

func (c *vsockConn) SetWriteDeadline(t time.Time) error { return c.file.SetWriteDeadline(t) }

// vsockAddr implements net.Addr for vsock addresses.
type vsockAddr struct {
	net  string
	cid  uint32
	port int
}

func (a *vsockAddr) Network() string { return a.net }
func (a *vsockAddr) String() string  { return fmt.Sprintf("cid=%d,port=%d", a.cid, a.port) }

// VMADDR_CID_ANY (0xffffffff) accepts connections from any guest CID.
// The unix package constant is the canonical value.
