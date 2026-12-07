//go:build linux

package agent

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestSourceLoginShellMatchesResolvedAccount(t *testing.T) {
	account := destinationAccount{username: "guest", uid: 1002, gid: 1003, homeDir: "/home/guest"}
	for name, tc := range map[string]struct {
		record string
		shell  string
	}{
		"configured shell": {record: "guest:x:1002:1003::/home/guest:/bin/bash", shell: "/bin/bash"},
		"default shell":    {record: "guest:x:1002:1003::/home/guest:", shell: "/bin/sh"},
		"replaced account": {record: "guest:x:2002:1003::/home/guest:/bin/bash"},
		"relative shell":   {record: "guest:x:1002:1003::/home/guest:bash"},
	} {
		t.Run(name, func(t *testing.T) {
			shell, err := sourceLoginShell(strings.NewReader(tc.record), account)
			if tc.shell == "" {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.shell, shell)
		})
	}
}

func TestSourceLoginCommandCancellationRetiresActualShellGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	home := t.TempDir()
	shell := filepath.Join(home, "guest-shell")
	// A test shell avoids running the test host's login profile. Like a shell
	// handling -c, it runs the supplied command in the launched process.
	require.NoError(t, os.WriteFile(shell, []byte("#!/bin/sh\nexec /bin/sh \"$@\"\n"), 0700))
	account := destinationAccount{
		username: "guest", uid: uint32(os.Geteuid()), gid: uint32(os.Getegid()), homeDir: home,
	}
	process := newSourceLoginCommand(ctx, account, shell, `sleep 30 & printf '%s\n' "$!"; wait`)
	// The production launch installs supplementary groups when it switches
	// accounts. This fixture uses the runner identity without that privilege.
	process.SysProcAttr.Credential.NoSetGroups = true
	pidFD := -1
	configureSourceCommand(process, &pidFD)
	stdout, err := process.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, process.Start())
	t.Cleanup(func() {
		cancel()
		if process.ProcessState == nil {
			_ = process.Wait()
		}
		if pidFD >= 0 {
			_ = unix.Close(pidFD)
		}
	})
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	child, err := strconv.Atoi(strings.TrimSpace(line))
	require.NoError(t, err)
	childFD, err := unix.PidfdOpen(child, 0)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = unix.PidfdSendSignal(childFD, unix.SIGKILL, nil, 0)
		_ = unix.Close(childFD)
	})

	cancel()
	assert.Error(t, process.Wait())
	for name, fd := range map[string]int{"source shell": pidFD, "background command": childFD} {
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		_, err := unix.Poll(fds, 1000)
		require.NoError(t, err)
		assert.NotZero(t, fds[0].Revents&unix.POLLIN, "%s survived source cancellation", name)
	}
}
