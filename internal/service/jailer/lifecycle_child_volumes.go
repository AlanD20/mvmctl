package jailer

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"
)

// mountLaunchChildVolumes consumes only the authenticated parent's ordered SCM_RIGHTS pins.
// CRITICAL: No caller path is opened. Each derived target is exclusive inside the fresh private jail.
func mountLaunchChildVolumes(
	ctx context.Context,
	plan launchChildPlan,
	rootFD int,
	descriptors []int,
	mountDescriptors []int,
) (_ []unix.Stat_t, returnErr error) {
	if len(plan.Volumes) == 0 {
		return nil, nil
	}
	if len(descriptors) != len(plan.Volumes) || len(mountDescriptors) != len(plan.Volumes) {
		return nil, instanceValidationError("launch child volume descriptor count differs from ordered intent")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := unix.Mkdirat(rootFD, "volumes", 0755); err != nil {
		return nil, processAuthorityError(plan.VMID, "create exclusive jailed volume directory", err)
	}
	directory, err := unix.Openat(rootFD, "volumes", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, processAuthorityError(plan.VMID, "pin fresh jailed volume directory", err)
	}
	defer func() { returnErr = errors.Join(returnErr, unix.Close(directory)) }()
	deps := realManagedFirecrackerConfigDeps()
	placeholders := make([]unix.Stat_t, 0, len(plan.Volumes))
	for index, volume := range plan.Volumes {
		if err := volume.Validate(); err != nil {
			return nil, err
		}
		fd := descriptors[index]
		before, err := stableManagedVMConfigStat(ctx, deps, fd)
		if err != nil {
			return nil, err
		}
		mode := uint16(0600)
		if volume.ReadOnly {
			mode = 0400
		}
		if before.uid != 0 || before.gid != 0 || before.size != volume.ExpectedBytes || before.nlink != 1 ||
			before.mode&unix.S_IFMT != unix.S_IFREG || before.mode&mode != mode || before.mode&07107 != 0 {
			return nil, instanceValidationError("launch child pinned volume has unsafe or changed metadata")
		}
		name := plan.GuestDriveIDs[index] + ".raw"
		target, err := unix.Openat(directory, name,
			unix.O_RDONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
		if err != nil {
			return nil, processAuthorityError(plan.VMID, "create exclusive launch volume placeholder", err)
		}
		var placeholder unix.Stat_t
		err = unix.Fstat(target, &placeholder)
		if err == nil && (placeholder.Uid != 0 || placeholder.Gid != 0 || placeholder.Mode != unix.S_IFREG|0600 ||
			placeholder.Nlink != 1 || placeholder.Size != 0 || placeholder.Ino == 0) {
			err = instanceValidationError("launch volume placeholder metadata is unsafe")
		}
		if err == nil {
			err = unix.MoveMount(mountDescriptors[index], "", target, "",
				unix.MOVE_MOUNT_F_EMPTY_PATH|unix.MOVE_MOUNT_T_EMPTY_PATH)
		}
		if err := errors.Join(err, unix.Close(target)); err != nil {
			return nil, processAuthorityError(plan.VMID, "mount admitted raw volume", err)
		}
		placeholders = append(placeholders, placeholder)
		after, err := stableManagedVMConfigStat(ctx, deps, fd)
		if err != nil {
			return nil, err
		}
		if before != after {
			return nil, instanceValidationError("launch child pinned volume changed during mount handoff")
		}
	}
	return placeholders, nil
}
