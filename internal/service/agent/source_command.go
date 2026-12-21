package agent

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"mvmctl/pkg/errs"
)

func newSourceCommand(
	ctx context.Context,
	command string,
	username string,
	boundAccount sourceAccount,
	pidFD *int,
) (*exec.Cmd, error) {
	if username == "" || username == "root" {
		process := exec.CommandContext(ctx, "sh", "-c", command)
		configureSourceCommand(process, pidFD)
		return process, nil
	}

	account, err := (systemDestinationAccountResolver{}).Resolve(ctx, username)
	if err != nil {
		return nil, err
	}
	if account.uid != boundAccount.UID || account.gid != boundAccount.GID {
		return nil, errs.New(errs.CodeProcessError, "source account changed before command launch")
	}
	process, err := loginCommand(ctx, account, command)
	if err != nil {
		return nil, err
	}
	configureSourceCommand(process, pidFD)
	return process, nil
}

func loginCommand(ctx context.Context, account destinationAccount, command string) (*exec.Cmd, error) {
	// The static guest agent resolves local accounts from /etc/passwd. os/user
	// omits the login shell, so match the shell to the exact resolved account.
	passwd, err := os.Open("/etc/passwd")
	if err != nil {
		return nil, errs.WrapMsg(errs.CodeProcessError, "open source account database", err)
	}
	defer passwd.Close()
	shell, err := sourceLoginShell(passwd, account)
	if err != nil {
		return nil, err
	}
	return newSourceLoginCommand(ctx, account, shell, command), nil
}

func sourceLoginShell(passwd io.Reader, account destinationAccount) (string, error) {
	scanner := bufio.NewScanner(passwd)
	for scanner.Scan() {
		fields := strings.Split(scanner.Text(), ":")
		if len(fields) != 7 || fields[0] != account.username {
			continue
		}
		uid, uidErr := parseDestinationID(fields[2])
		gid, gidErr := parseDestinationID(fields[3])
		if uidErr != nil || gidErr != nil || uid != account.uid || gid != account.gid || fields[5] != account.homeDir {
			break
		}
		shell := fields[6]
		if shell == "" {
			// A blank login shell uses the standard su default.
			return "/bin/sh", nil
		}
		if filepath.IsAbs(shell) && !strings.ContainsRune(shell, 0) {
			return shell, nil
		}
		break
	}
	if err := scanner.Err(); err != nil {
		return "", errs.WrapMsg(errs.CodeProcessError, "read source account database", err)
	}
	return "", errs.New(errs.CodeProcessError, "resolve exact source account login shell")
}

func newSourceLoginCommand(ctx context.Context, account destinationAccount, shell, command string) *exec.Cmd {
	// Execute the login shell directly. su can create a second session, which
	// would put the actual shell outside the process group owned by the agent.
	process := exec.CommandContext(ctx, shell, "-c", command)
	process.Args[0] = "-" + filepath.Base(shell)
	process.Dir = account.homeDir
	process.Env = []string{
		"HOME=" + account.homeDir,
		"LOGNAME=" + account.username,
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"SHELL=" + shell,
		"USER=" + account.username,
	}
	process.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: account.uid, Gid: account.gid, Groups: account.groups},
	}
	return process
}
