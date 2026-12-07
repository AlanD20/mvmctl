package guestfs

import (
	"fmt"
	"strings"

	"mvmctl/internal/infra"
)

// Detect init from executables that provisioning does not create. Support both canonical and
// compatibility binary paths so the same layout is selected before and after the agent uploads.
const agentPreflightScript = `
agent_init=
if [ -f usr/lib/systemd/systemd ] || [ -f lib/systemd/systemd ]; then
    agent_init=systemd
fi
if [ -f sbin/openrc ] || [ -f usr/sbin/openrc ]; then
    if [ -n "$agent_init" ]; then
        echo "mvm: managed guest agent init layout is ambiguous" >&2
        exit 1
    fi
    agent_init=openrc
fi
if [ -z "$agent_init" ]; then
    echo "mvm: unsupported init system; managed agent was not enabled" >&2
    exit 1
fi
if [ "$agent_init" = openrc ]; then
    if [ ! -d etc/init.d ] || [ ! -d etc/runlevels/default ] ||
       [ -L etc/runlevels ] || [ -L etc/runlevels/default ] || [ -L etc/runlevels/boot ] ||
       { [ -e etc/runlevels/boot ] && [ ! -d etc/runlevels/boot ]; }; then
        echo "mvm: invalid OpenRC runlevel directory" >&2
        exit 1
    fi
    default_agent=etc/runlevels/default/mvm-agent
    if [ -e "$default_agent" ] || [ -L "$default_agent" ]; then
        echo "mvm: OpenRC default-runlevel agent entry exists; use a clean guest image" >&2
        exit 1
    fi
    boot_agent=etc/runlevels/boot/mvm-agent
    if [ -L "$boot_agent" ]; then
        target=$(readlink -n "$boot_agent" && printf .) || exit 1
        case "$target" in
            /etc/init.d/mvm-agent.|../../init.d/mvm-agent.) ;;
            *) echo "mvm: unexpected OpenRC boot-runlevel agent target" >&2; exit 1 ;;
        esac
    elif [ -e "$boot_agent" ]; then
        echo "mvm: unexpected OpenRC boot-runlevel agent entry" >&2
        exit 1
    fi
fi
`

// Recheck before enabling. An existing managed boot link is usable after a partial install
// or reinstall, including while its service file is missing.
var agentEnableScript = agentPreflightScript + fmt.Sprintf(`
chmod 0700 %s || exit 1
if [ "$agent_init" = systemd ]; then
    mkdir -p etc/systemd/system/sysinit.target.wants || exit 1
    ln -sf /etc/systemd/system/mvm-agent.service etc/systemd/system/sysinit.target.wants/mvm-agent.service || exit 1
elif [ ! -L "$boot_agent" ]; then
    mkdir -p etc/runlevels/boot || exit 1
    ln -s /etc/init.d/mvm-agent etc/runlevels/boot/ || exit 1
fi
`, strings.TrimPrefix(infra.GuestAgentConfigDirectory, "/"))

func guestAgentCommand(script string) string {
	return fmt.Sprintf("sh %q", "cd / || exit 1\n"+script)
}
