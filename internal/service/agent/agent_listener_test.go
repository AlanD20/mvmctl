package agent

import (
	"context"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestVsockListenerClosePreservesAcceptedStream(t *testing.T) {
	t.Parallel()

	// Linux assigns an abstract Unix address. This exercises the same raw
	// accept and poller as vsock without requiring Firecracker or /dev/vsock.
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	require.NoError(t, err)
	listener, err := newVsockListener(fd, 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	require.NoError(t, unix.Bind(fd, &unix.SockaddrUnix{}))
	require.NoError(t, unix.Listen(fd, 1))
	addr, err := unix.Getsockname(fd)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, err := (&net.Dialer{}).DialContext(ctx, "unix", addr.(*unix.SockaddrUnix).Name)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	deadline, _ := ctx.Deadline()
	require.NoError(t, listener.file.SetReadDeadline(deadline))
	accepted, err := listener.Accept()
	require.NoError(t, err)
	t.Cleanup(func() { _ = accepted.Close() })

	result := make(chan error, 1)
	waiting := make(chan struct{}, 1)
	listener.raw = backlogObserver{RawConn: listener.raw, waiting: waiting}
	go func() {
		conn, err := listener.Accept()
		if conn != nil {
			_ = conn.Close()
		}
		result <- err
	}()
	select {
	case <-waiting:
	case err := <-result:
		t.Fatalf("Accept returned before waiting for a peer: %v", err)
	case <-ctx.Done():
		t.Fatal("Accept did not reach an empty backlog")
	}
	require.NoError(t, listener.Close())
	select {
	case err := <-result:
		require.ErrorIs(t, err, net.ErrClosed)
	case <-ctx.Done():
		t.Fatal("Accept did not return after listener closed")
	}

	require.NoError(t, client.SetWriteDeadline(deadline))
	require.NoError(t, accepted.SetReadDeadline(deadline))
	_, err = io.WriteString(client, "ping")
	require.NoError(t, err)
	var got [4]byte
	_, err = io.ReadFull(accepted, got[:])
	require.NoError(t, err)
	require.Equal(t, "ping", string(got[:]))
}

type backlogObserver struct {
	syscall.RawConn
	waiting chan<- struct{}
}

func (observer backlogObserver) Read(consume func(uintptr) bool) error {
	return observer.RawConn.Read(func(fd uintptr) bool {
		done := consume(fd)
		if !done {
			select {
			case observer.waiting <- struct{}{}:
			default:
			}
		}
		return done
	})
}
