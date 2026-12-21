package jailer

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"

	"golang.org/x/sys/unix"

	"mvmctl/internal/lib/instancerecord"
)

const (
	jailTreeReadyPacket  = "mvm-jail-tree-ready-v1"
	jailTreeCommitPacket = "mvm-jail-tree-commit-v1"
	jailTreeStagePrefix  = ".mvm-jail-"
)

func (lease *launchLease) reserveJailTree(ctx context.Context) error {
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.released || state.record.lifecycle != instanceLifecycleLaunching ||
		state.record.launch == nil || state.record.launch.jailTree != nil || state.preparedJailDestination == nil {
		return instanceStateError(state.record.vmID, "jail tree reservation requires prepared launch authority")
	}
	parent, err := state.preparedJailDestination.lockForHandoff(ctx)
	if err != nil {
		return err
	}
	defer parent.mu.Unlock()
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return processAuthorityError(state.record.vmID, "create jail tree reservation token", err)
	}
	return state.writeJailTreeReceipt(ctx, instancerecord.JailTree{
		Token: hex.EncodeToString(token[:]), Parent: instanceObjectIdentityToWire(parent.parent.identity),
	})
}

// CALLER MUST HOLD state.mu and the VM launch lock. The old receipt remains usable until the record is replaced.
func (state *launchLeaseState) writeJailTreeReceipt(ctx context.Context, tree instancerecord.JailTree) error {
	record := state.record
	launch := *record.launch
	launch.jailTree = &tree
	record.launch = &launch
	err := state.directories.writeRecord(ctx, record)
	if err == nil || instanceRecordWasReplaced(err) {
		state.record = record
	}
	return err
}

// commitChildJailTree authenticates the blocked child and binds its tree descriptor before allowing publication.
func (lease *launchLease) commitChildJailTree(ctx context.Context, session *launchChildSession) (returnErr error) {
	state := lease.state
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.released || state.record.lifecycle != instanceLifecycleLaunching || state.record.launch == nil ||
		state.preparedJailDestination == nil || state.processes == nil || session == nil {
		return instanceStateError(state.record.vmID, "jail tree commit requires the retained launch and child")
	}
	tree := state.record.launch.jailTree
	prepared := state.preparedJailDestination.state
	child := session.state
	processes := state.processes.state
	prepared.mu.Lock()
	defer prepared.mu.Unlock()
	child.mu.Lock()
	defer child.mu.Unlock()
	processes.mu.Lock()
	defer processes.mu.Unlock()
	if tree == nil || tree.Directory != nil || prepared.status != preparedJailDestinationHandoff ||
		child.released || !child.sent || child.vmID != state.record.vmID || child.pid != state.record.launch.process.pid ||
		processes.status != blockedLaunchProcessesReleasedToJailer ||
		tree.Parent != instanceObjectIdentityToWire(prepared.parent.identity) {
		return instanceStateError(state.record.vmID, "jail tree commit phase or parent binding differs")
	}
	ctx, cancel := context.WithTimeout(ctx, launchChildSetupBudget)
	defer cancel()
	fd, err := receiveChildJailTree(ctx, child.fd, child.pid)
	if err != nil {
		return processAuthorityError(state.record.vmID, "receive exact launch child jail tree", err)
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(fd)) }()
	identity, err := inspectLaunchJailTree(prepared.parent.fd, jailTreeStagePrefix+tree.Token, fd)
	if err != nil {
		return processAuthorityError(state.record.vmID, "inspect child-owned jail tree stage", err)
	}
	deps := realProcessIdentityVerifierDeps()
	if err := requireProcessAlive(
		ctx, deps.pidfdAlive, processes.firecracker.pidfd, state.record.vmID, "Firecracker",
	); err != nil {
		return err
	}
	if err := requireExactPIDFDLocator(
		ctx, deps, processes.firecracker.pidfd, state.record.launch.process, state.record.vmID, "Firecracker",
	); err != nil {
		return err
	}
	updated := *tree
	updated.Directory = &identity
	if err := state.writeJailTreeReceipt(ctx, updated); err != nil {
		return err
	}
	prepared.treeIdentity = instanceObjectIdentityFromWire(identity)
	return sendLaunchTreePacket(ctx, child.fd, jailTreeCommitPacket, nil)
}

func publishLaunchChildJailTree(ctx context.Context, parent int, plan launchChildPlan) (_ int, returnErr error) {
	stage := jailTreeStagePrefix + plan.JailTreeToken
	// The root child creates the stage exclusively, and the parent records its exact identity before rename.
	if err := unix.Mkdirat(parent, stage, 0700); err != nil {
		return -1, processAuthorityError(plan.VMID, "create exclusive jail tree stage", err)
	}
	fd, err := unix.Openat2(parent, stage, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return -1, err
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, unix.Close(fd))
		}
	}()
	if err := unix.Fsync(fd); err != nil {
		return -1, err
	}
	if err := syncLaunchJailParent(parent); err != nil {
		return -1, err
	}
	if err := sendLaunchTreePacket(ctx, launchChildSetupFD, jailTreeReadyPacket, unix.UnixRights(fd)); err != nil {
		return -1, err
	}
	if _, err := receiveLaunchTreePacket(ctx, launchChildSetupFD, jailTreeCommitPacket, nil); err != nil {
		return -1, err
	}
	if _, err := inspectLaunchJailTree(parent, stage, fd); err != nil {
		return -1, err
	}
	if err := unix.Renameat2(parent, stage, parent, plan.VMID, unix.RENAME_NOREPLACE); err != nil {
		return -1, processAuthorityError(plan.VMID, "publish exclusive jail tree", err)
	}
	if _, err := inspectLaunchJailTree(parent, plan.VMID, fd); err != nil {
		return -1, err
	}
	if err := syncLaunchJailParent(parent); err != nil {
		return -1, err
	}
	return fd, nil
}

func inspectLaunchJailTree(parent int, name string, treeFD int) (instancerecord.ObjectIdentity, error) {
	var pinned, visible unix.Stat_t
	if err := unix.Fstat(treeFD, &pinned); err != nil {
		return instancerecord.ObjectIdentity{}, err
	}
	fd, err := unix.Openat2(parent, name, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW,
		Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV,
	})
	if err != nil {
		return instancerecord.ObjectIdentity{}, err
	}
	statErr := unix.Fstat(fd, &visible)
	if err := errors.Join(statErr, unix.Close(fd)); err != nil {
		return instancerecord.ObjectIdentity{}, err
	}
	if pinned.Mode != unix.S_IFDIR|0700 || pinned.Uid != 0 || pinned.Gid != 0 ||
		pinned.Dev != visible.Dev || pinned.Ino != visible.Ino || pinned.Mode != visible.Mode ||
		pinned.Uid != visible.Uid || pinned.Gid != visible.Gid {
		return instancerecord.ObjectIdentity{}, instanceValidationError(
			"jail tree descriptor differs from the private entry",
		)
	}
	return instancerecord.ObjectIdentity{Device: uint64(pinned.Dev), Inode: pinned.Ino}, nil
}

func syncLaunchJailParent(parent int) error {
	fd, err := unix.Openat(parent, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	return errors.Join(unix.Fsync(fd), unix.Close(fd))
}

func sendLaunchTreePacket(ctx context.Context, fd int, packet string, control []byte) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		count, err := unix.SendmsgN(fd, []byte(packet), control, nil, unix.MSG_DONTWAIT|unix.MSG_NOSIGNAL)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EAGAIN) {
			if err := waitBlockedLaunchGate(ctx, fd, unix.POLLOUT); err != nil {
				return err
			}
			continue
		}
		if err == nil && count != len(packet) {
			return io.ErrShortWrite
		}
		return err
	}
}

func receiveLaunchTreePacket(ctx context.Context, fd int, packet string, control []byte) (int, error) {
	payload := make([]byte, len(packet)+1)
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		count, controlN, flags, _, err := unix.Recvmsg(fd, payload, control, unix.MSG_DONTWAIT|unix.MSG_CMSG_CLOEXEC)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EAGAIN) {
			if err := waitBlockedLaunchGate(ctx, fd, unix.POLLIN); err != nil {
				return 0, err
			}
			continue
		}
		if err != nil {
			return controlN, err
		}
		if flags&(unix.MSG_CTRUNC|unix.MSG_TRUNC) != 0 || string(payload[:count]) != packet {
			return controlN, instanceValidationError("invalid jail tree protocol packet")
		}
		return controlN, nil
	}
}

func receiveChildJailTree(ctx context.Context, fd, pid int) (_ int, returnErr error) {
	control := make([]byte, unix.CmsgSpace(unix.SizeofUcred)+unix.CmsgSpace(4))
	count, recvErr := receiveLaunchTreePacket(ctx, fd, jailTreeReadyPacket, control)
	messages, parseErr := unix.ParseSocketControlMessage(control[:count])
	var rights []int
	var credentials *unix.Ucred
	defer func() {
		if returnErr != nil {
			for _, right := range rights {
				returnErr = errors.Join(returnErr, unix.Close(right))
			}
		}
	}()
	for _, message := range messages {
		switch {
		case message.Header.Level == unix.SOL_SOCKET && message.Header.Type == unix.SCM_RIGHTS:
			received, err := unix.ParseUnixRights(&message)
			parseErr = errors.Join(parseErr, err)
			rights = append(rights, received...)
		case message.Header.Level == unix.SOL_SOCKET && message.Header.Type == unix.SCM_CREDENTIALS &&
			credentials == nil:
			var err error
			credentials, err = unix.ParseUnixCredentials(&message)
			parseErr = errors.Join(parseErr, err)
		default:
			parseErr = errors.Join(parseErr, instanceValidationError("unexpected child jail tree ancillary message"))
		}
	}
	if err := errors.Join(recvErr, parseErr); err != nil {
		return -1, err
	}
	if len(messages) != 2 || len(rights) != 1 || credentials == nil || credentials.Pid != int32(pid) ||
		credentials.Uid != 0 || credentials.Gid != 0 {
		return -1, instanceValidationError("jail tree descriptor did not originate from the exact root launch child")
	}
	return rights[0], nil
}
