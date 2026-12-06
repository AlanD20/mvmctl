package jailer

import (
	"encoding/binary"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/kernelprojection"
	"mvmctl/pkg/errs"
)

func TestKernelProjectionPeerRejectsAbandonmentAndReplacement(t *testing.T) {
	root := t.TempDir()
	cacheFD, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(cacheFD)) })
	cache := &managedCacheLease{cacheFD: cacheFD, ownerUID: uint32(os.Geteuid())}
	const id = "kernel-under-test"
	projection, err := kernelprojection.Lock(t.Context(), root, id)
	require.NoError(t, err)
	t.Cleanup(func() { _ = projection.Close() })
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(fds[1])) })
	parent := os.NewFile(uintptr(fds[0]), "kernel-projection-client")
	t.Cleanup(func() { _ = parent.Close() })
	cred, err := unix.GetsockoptUcred(fds[1], unix.SOL_SOCKET, unix.SO_PEERCRED)
	require.NoError(t, err)
	peer := &kernelProjectionPeer{fd: fds[1], pid: cred.Pid}
	admission := peer.bind(cache)

	require.NoError(t, unix.Shutdown(fds[0], unix.SHUT_WR))
	require.NoError(t, admission.requireCurrent(t.Context(), id), "request EOF still permits a reply")

	var marker [4]byte
	binary.LittleEndian.PutUint32(marker[:], uint32(cred.Pid)+1)
	_, err = projection.WriteAt(marker[:], 0)
	require.NoError(t, err)
	var refusal *errs.DomainError
	require.ErrorAs(t, admission.requireCurrent(t.Context(), id), &refusal)
	assert.ErrorContains(t, refusal.Err, "kernel projection lock owner changed")

	binary.LittleEndian.PutUint32(marker[:], uint32(cred.Pid))
	_, err = projection.WriteAt(marker[:], 0)
	require.NoError(t, err)
	require.NoError(t, projection.Close())
	require.ErrorAs(t, admission.requireCurrent(t.Context(), id), &refusal)
	assert.ErrorContains(t, refusal.Err, "kernel projection is not exclusively locked")
	projection, err = kernelprojection.Lock(t.Context(), root, id)
	require.NoError(t, err)

	require.NoError(t, unix.Shutdown(fds[0], unix.SHUT_RDWR))
	assert.ErrorContains(t, admission.requireCurrent(t.Context(), id), "caller cannot receive a response")
	require.NoError(t, parent.Close())
	assert.ErrorContains(t, admission.requireCurrent(t.Context(), id), "caller cannot receive a response")
}
