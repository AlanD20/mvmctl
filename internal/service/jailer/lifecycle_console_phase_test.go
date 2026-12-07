package jailer

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestBlockedLaunchConsoleReleaseAfterSetupEnds(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		release    []byte
		cancel     bool
		closeGate  bool
		wantCause  error
		wantDetail string
	}{
		"authenticated release": {release: []byte{0xa5}},
		"invalid release":       {release: []byte{0}, wantDetail: "invalid console release byte"},
		"parent closed gate":    {closeGate: true, wantCause: unix.EPIPE},
		"parent canceled":       {cancel: true, wantCause: context.Canceled},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			setupCtx, endSetup := context.WithCancelCause(ctx)
			defer endSetup(nil)
			gateFD, gatePeer := newBlockedLaunchGateSocketPair(t)
			t.Cleanup(func() {
				if gatePeer >= 0 {
					assert.NoError(t, unix.Close(gatePeer))
				}
				assert.NoError(t, unix.Close(gateFD))
			})
			setupPair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
			require.NoError(t, err)
			t.Cleanup(func() {
				assert.NoError(t, unix.Close(setupPair[1]))
				assert.NoError(t, unix.Close(setupPair[0]))
			})
			result := make(chan error, 1)
			go func() {
				defer close(result)
				result <- awaitLaunchConsoleRelease(ctx, setupCtx, "vm-test", gateFD, setupPair[0])
			}()
			defer func() {
				cancel()
				<-result
			}()
			var ack [1]byte
			require.NoError(t, readBlockedLaunchGateFull(ctx, setupPair[1], ack[:]))
			assert.Equal(t, byte(1), ack[0])

			// End the setup phase before simulating the parent's decision to release or abort.
			endSetup(context.DeadlineExceeded)
			if test.cancel {
				cancel()
			}
			if test.closeGate {
				err := unix.Close(gatePeer)
				gatePeer = -1
				require.NoError(t, err)
			}
			if len(test.release) != 0 {
				require.NoError(t, writeBlockedLaunchGateFull(ctx, gatePeer, test.release))
			}
			err = <-result
			switch {
			case test.wantCause != nil:
				assert.ErrorIs(t, err, test.wantCause)
			case test.wantDetail != "":
				assert.ErrorContains(t, err, test.wantDetail)
			default:
				assert.NoError(t, err)
			}
		})
	}
}
