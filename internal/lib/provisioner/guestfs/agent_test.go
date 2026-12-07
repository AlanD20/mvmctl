package guestfs

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"mvmctl/internal/lib/system"
)

// A fresh or replayed OpenRC install must leave one boot link. systemd keeps its sysinit link.
func TestGuestAgentEnablement(t *testing.T) {
	t.Parallel()
	const initScript = "/etc/init.d/mvm-agent"
	const bootLink = "etc/runlevels/boot/mvm-agent"
	const systemdLink = "etc/systemd/system/sysinit.target.wants/mvm-agent.service"
	for name, tc := range map[string]struct {
		initBinary string
		bootTarget string
		wantLink   string
		wantTarget string
	}{
		"alpine_fresh": {initBinary: "sbin/openrc", wantLink: bootLink, wantTarget: initScript},
		"alpine_reinstall": {
			initBinary: "sbin/openrc", bootTarget: initScript, wantLink: bootLink, wantTarget: initScript,
		},
		"usrmerged_openrc_reinstall": {
			initBinary: "usr/sbin/openrc", bootTarget: "../../init.d/mvm-agent",
			wantLink: bootLink, wantTarget: "../../init.d/mvm-agent",
		},
		"systemd": {
			initBinary: "usr/lib/systemd/systemd", wantLink: systemdLink, wantTarget: "/etc/systemd/system/mvm-agent.service",
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range []string{"etc/init.d", "etc/runlevels/default", "etc/mvmctl", filepath.Dir(tc.initBinary)} {
				require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0755))
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, tc.initBinary), nil, 0755))
			chronyd := filepath.Join(root, "etc/runlevels/default/chronyd")
			require.NoError(t, os.Symlink("/etc/init.d/chronyd", chronyd))
			link := filepath.Join(root, tc.wantLink)
			if tc.bootTarget != "" {
				require.NoError(t, os.MkdirAll(filepath.Dir(link), 0755))
				require.NoError(t, os.Symlink(tc.bootTarget, link))
			}
			commands := guestAgentFixtureCommands(t)
			result, err := runGuestAgentFixture(t, root, commands[2])
			require.NoError(t, err, result.Stderr)
			result, err = runGuestAgentFixture(t, root, commands[len(commands)-3])
			require.NoError(t, err, result.Stderr)
			target, err := os.Readlink(link)
			require.NoError(t, err)
			assert.Equal(t, tc.wantTarget, target)
			target, err = os.Readlink(chronyd)
			require.NoError(t, err)
			assert.Equal(t, "/etc/init.d/chronyd", target)
			otherLink := bootLink
			if tc.wantLink == bootLink {
				otherLink = systemdLink
			}
			for _, path := range []string{otherLink, "etc/runlevels/default/mvm-agent"} {
				_, err := os.Lstat(filepath.Join(root, path))
				assert.ErrorIs(t, err, os.ErrNotExist)
			}
			config, err := os.Stat(filepath.Join(root, "etc/mvmctl"))
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0700), config.Mode().Perm())
		})
	}
}

// Refuse any former default entry, even a dangling link to the managed service.
func TestGuestAgentPreflightRejectsExistingOpenRCEntries(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		level  string
		target string
		want   string
	}{
		"former_default":  {"default", "/etc/init.d/mvm-agent", "OpenRC default-runlevel agent entry exists"},
		"foreign_default": {"default", "/etc/init.d/other", "OpenRC default-runlevel agent entry exists"},
		"regular_default": {"default", "", "OpenRC default-runlevel agent entry exists"},
		"foreign_boot":    {"boot", "/etc/init.d/other", "unexpected OpenRC boot-runlevel agent target"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range []string{"sbin", "etc/init.d", "etc/runlevels/default", "etc/runlevels/boot"} {
				require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0755))
			}
			require.NoError(t, os.WriteFile(filepath.Join(root, "sbin/openrc"), nil, 0755))
			entry := filepath.Join(root, "etc/runlevels", tc.level, "mvm-agent")
			if tc.target == "" {
				require.NoError(t, os.WriteFile(entry, []byte("foreign"), 0644))
			} else {
				require.NoError(t, os.Symlink(tc.target, entry))
			}
			before, err := os.Lstat(entry)
			require.NoError(t, err)
			result, err := runGuestAgentFixture(t, root, guestAgentFixtureCommands(t)[2])
			require.Error(t, err)
			assert.Contains(t, result.Stderr, tc.want)
			after, err := os.Lstat(entry)
			require.NoError(t, err)
			assert.True(t, os.SameFile(before, after))
		})
	}
}

func guestAgentFixtureCommands(t *testing.T) []string {
	t.Helper()
	backend := NewGuestfsBackend("unused", 0, 0, 0, 0)
	require.NoError(t, backend.InjectAgent(t.Context(), []byte("agent"), 1024, "token"))
	commands, err := buildScript(ProvisioningConfig{
		Hostname: "test-vm", agentFiles: backend.agentFiles,
	}, "/dev/sda", true, t.TempDir())
	require.NoError(t, err)
	require.Greater(t, len(commands), 5)
	return commands
}

func runGuestAgentFixture(t *testing.T, root, command string) (*system.RunResult, error) {
	t.Helper()
	args, ok := strings.CutPrefix(command, "sh ")
	require.True(t, ok, "expected a guest shell command, got %q", command)
	script, err := strconv.Unquote(args)
	require.NoError(t, err)
	// Use the temporary root in place of the GuestFS appliance's chroot.
	body, ok := strings.CutPrefix(script, "cd / || exit 1\n")
	require.True(t, ok, "expected a guest-root-relative shell command, got %q", script)
	return system.DefaultRunner.Run(t.Context(), []string{"sh", "-c", body}, system.RunCmdOpts{
		Cwd: root, Capture: true, Check: true,
	})
}
