package guestfs

import (
	"fmt"
	"strings"

	"mvmctl/internal/infra"
)

// Guestfish upload follows links and can overwrite an existing inode. Check parents
// in order, including both service directories written by BuildAgentOps.
const agentPathChecks = `
agent_owner=0:0
unsafe_path() {
    echo "mvm: unsafe managed agent path: $1" >&2
    exit 1
}
check_owned() {
    metadata=$(stat -c '%u:%g:%a' "$1") || unsafe_path "$1"
    case "$metadata" in
        "$agent_owner":[0-7][0145][0145]) ;;
        *) unsafe_path "$1" ;;
    esac
}
check_dirs() {
    for dir do
        [ ! -L "$dir" ] || unsafe_path "$dir"
        [ -e "$dir" ] || continue
        [ -d "$dir" ] || unsafe_path "$dir"
        check_owned "$dir"
    done
}
check_file() {
    [ ! -L "$1" ] || unsafe_path "$1"
    [ -e "$1" ] || return 0
    [ -f "$1" ] && [ "$(stat -c %h "$1")" = 1 ] || unsafe_path "$1"
    check_owned "$1"
}
check_dirs . etc etc/mvmctl
`

func (cfg ProvisioningConfig) agentPreflight() string {
	if len(cfg.agentFiles) == 0 && len(cfg.GuestControlAgent) == 0 {
		return ""
	}
	script := agentPathChecks
	if len(cfg.GuestControlAgent) != 0 {
		script += "check_file " + strings.TrimPrefix(infra.GuestControlAgentMaterialPath, "/") + "\n"
	}
	if len(cfg.agentFiles) != 0 {
		script += agentPreflightScript
	}
	return guestAgentCommand(script)
}

// Detect init from executables that provisioning does not create. Support both canonical and
// compatibility binary paths so the same layout is selected before and after the agent uploads.
const agentPreflightScript = `
check_dirs usr usr/bin etc/init.d etc/systemd etc/systemd/system
check_file usr/bin/mvm-agent
check_file etc/mvmctl/agent.token
check_file etc/systemd/system/mvm-agent.service
check_file etc/init.d/mvm-agent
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
if [ "$agent_init" = systemd ]; then
    check_dirs etc/systemd/system/sysinit.target.wants
    wants_agent=etc/systemd/system/sysinit.target.wants/mvm-agent.service
    if [ -L "$wants_agent" ]; then
        target=$(readlink -n "$wants_agent" && printf .) || exit 1
        case "$target" in
            /etc/systemd/system/mvm-agent.service.|../mvm-agent.service.) ;;
            *) unsafe_path "$wants_agent" ;;
        esac
    elif [ -e "$wants_agent" ]; then
        unsafe_path "$wants_agent"
    fi
else
    check_dirs etc/runlevels etc/runlevels/default etc/runlevels/boot
    if [ ! -d etc/init.d ] || [ ! -d etc/runlevels/default ]; then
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
var agentEnableScript = agentPathChecks + agentPreflightScript + fmt.Sprintf(`
chmod 0700 %s || exit 1
if [ "$agent_init" = systemd ]; then
    mkdir -p etc/systemd/system/sysinit.target.wants || exit 1
    if [ ! -L "$wants_agent" ]; then
        ln -s /etc/systemd/system/mvm-agent.service "$wants_agent" || exit 1
    fi
elif [ ! -L "$boot_agent" ]; then
    mkdir -p etc/runlevels/boot || exit 1
    ln -s /etc/init.d/mvm-agent etc/runlevels/boot/ || exit 1
fi
`, strings.TrimPrefix(infra.GuestAgentConfigDirectory, "/"))

func guestAgentCommand(script string) string {
	return fmt.Sprintf("sh %q", "cd / || exit 1\n"+script)
}
