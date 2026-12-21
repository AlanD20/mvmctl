package vsock

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/model"
	"mvmctl/internal/lib/version"
)

func TestExecSetupDeadline(t *testing.T) {
	const budget = 100 * time.Millisecond
	for _, tc := range []struct {
		stage      string
		caller     time.Duration
		wantExpiry time.Duration
	}{
		{stage: "broker reply", caller: time.Second, wantExpiry: budget},
		{stage: "earlier caller deadline", caller: 25 * time.Millisecond, wantExpiry: 25 * time.Millisecond},
		{stage: "CONNECT acknowledgment", caller: time.Second, wantExpiry: budget},
		{stage: "version response", caller: time.Second, wantExpiry: budget},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), tc.caller)
				defer cancel()
				client := NewClient(&model.VsockConfigItem{Port: 1024}, budget)
				if tc.stage == "broker reply" || tc.stage == "earlier caller deadline" {
					// The broker exchange observes cancellation before it reaps the privileged helper.
					// This fake ends the exchange immediately and does not model process cleanup.
					client.dialFn = func(ctx context.Context, _ string, _, _ int) (net.Conn, error) {
						<-ctx.Done()
						return nil, ctx.Err()
					}
				} else {
					host, guest := net.Pipe()
					defer host.Close()
					defer guest.Close()
					received := make(chan error, 1)
					go func() {
						if tc.stage == "CONNECT acknowledgment" {
							_, err := bufio.NewReader(guest).ReadString('\n')
							received <- err
						} else {
							var request execRequest
							received <- readFrameRaw(guest, &request)
						}
					}()
					client.dialFn = func(ctx context.Context, _ string, port, attempt int) (net.Conn, error) {
						// Spend part of the budget before the stalled exchange to detect timer resets.
						time.Sleep(budget / 2)
						if tc.stage == "CONNECT acknowledgment" {
							return connectGuest(ctx, host, client.item.VmID, port, attempt)
						}
						return host, nil
					}
					defer func() {
						host.Close()
						assert.NoError(t, <-received)
					}()
				}
				start := time.Now()
				_, err := client.Exec(ctx, "true", "root", 0, nil, false)
				assert.Equal(t, tc.wantExpiry, time.Since(start))
				assert.ErrorIs(t, err, context.DeadlineExceeded)
			})
		})
	}
}

func TestAgentSetupCancellation(t *testing.T) {
	for _, stage := range []string{
		"CONNECT write", "version response", "exec result", "upgrade result",
		"TTY acknowledgment", "file-transfer acknowledgment",
	} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				host, guest := net.Pipe()
				defer host.Close()
				defer guest.Close()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				client := NewClient(&model.VsockConfigItem{Port: 1024}, time.Minute)
				client.dialFn = mockDialFn(t, host)
				done := make(chan error, 1)
				go func() {
					var err error
					switch stage {
					case "CONNECT write":
						_, err = connectGuest(ctx, host, client.item.VmID, client.item.Port, 1)
					case "version response":
						_, err = client.Exec(ctx, "true", "root", 0, nil, false)
					case "exec result":
						client.skipVersionCheck = true
						_, err = client.Exec(ctx, "true", "root", 0, nil, false)
					case "upgrade result":
						err = client.upgradeExec(ctx, "true", "root", 10)
					case "TTY acknowledgment":
						client.skipVersionCheck = true
						err = client.Shell(ctx, "root")
					case "file-transfer acknowledgment":
						client.skipVersionCheck = true
						_, err = client.FTCopyFromVM(ctx, "/guest", "/host", false, nil)
					}
					done <- err
				}()
				if stage != "CONNECT write" {
					var request execRequest
					require.NoError(t, readFrameRaw(guest, &request))
				}
				synctest.Wait()
				cancel()
				start := time.Now()
				err := <-done
				assert.Equal(t, time.Duration(0), time.Since(start))
				assert.ErrorIs(t, err, context.Canceled)
			})
		})
	}
}

func TestExecSessionOutlivesSetupDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = 100 * time.Millisecond
		host, guest := net.Pipe()
		defer host.Close()
		defer guest.Close()
		client := NewClient(&model.VsockConfigItem{Port: 1024}, budget)
		client.dialFn = mockDialFn(t, host)
		reports := make(chan error, 2)
		client.OnVersionKnown = func(ctx context.Context, _ string) {
			// Slow bookkeeping must neither expire nor consume the probe budget.
			time.Sleep(2 * budget)
			reports <- ctx.Err()
		}
		done := make(chan error, 1)
		go func() {
			_, err := client.Exec(t.Context(), "true", "root", 0, nil, false)
			done <- err
		}()
		var request execRequest
		require.NoError(t, readFrameRaw(guest, &request))
		require.Equal(t, "version", request.Type)
		hostVersion := version.BuildVersion
		if hostVersion == "" {
			hostVersion = "0.0.0"
		}
		data, err := json.Marshal(map[string]string{"agent_version": hostVersion})
		require.NoError(t, err)
		require.NoError(t, SendFrame(guest, execResponse{Type: "version", Data: string(data)}))
		require.NoError(t, readFrameRaw(guest, &request))
		require.Equal(t, "exec", request.Type)
		time.Sleep(2 * budget)
		require.NoError(t, SendFrame(guest, execResponse{Type: "result"}))
		assert.NoError(t, <-done)
		require.Len(t, reports, 1)
		assert.NoError(t, <-reports)
	})
}
