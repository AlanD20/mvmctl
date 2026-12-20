package host

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"os/user"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"mvmctl/internal/infra"
	"mvmctl/internal/lib/model"
)

// reserveAdministratorGroup selects an unused system-range GID before the
// journal authorizes creation. A trusted administrator changing the local
// account databases must coordinate with init/reset.
func reserveAdministratorGroup(ctx context.Context) (string, error) {
	_, err := user.LookupGroup(infra.MVMUnixGroup)
	if err == nil {
		return "", errors.New("unrecorded operator group exists; in an authenticated administrator session, " +
			"verify ownership and prior absence from trusted account database backups or audit records, " +
			"restore the verified pre-init group state, then retry with the original operator")
	}
	var unknown user.UnknownGroupError
	if !errors.As(err, &unknown) {
		return "", err
	}
	localIDs, err := reservedLocalGroupIDs(ctx, "")
	if err != nil {
		return "", err
	}
	minimum, maximum, err := administratorSystemGroupRange(ctx)
	if err != nil {
		return "", err
	}
	return chooseAdministratorGroupID(ctx, minimum, maximum, localIDs, administratorGIDUnused)
}

func chooseAdministratorGroupID(
	ctx context.Context, minimum, maximum uint64, localIDs map[string]bool, unused func(string) (bool, error),
) (string, error) {
	count := maximum - minimum + 1
	start, err := rand.Int(rand.Reader, new(big.Int).SetUint64(count))
	if err != nil {
		return "", err
	}
	for offset := uint64(0); offset < count; offset++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		candidate := minimum + (start.Uint64()+offset)%count
		// Shadow reserves the 16-bit sentinel even on systems with 32-bit GIDs.
		if candidate == 1<<16-1 {
			continue
		}
		gid := strconv.FormatUint(candidate, 10)
		if localIDs[gid] {
			continue
		}
		available, err := unused(gid)
		if err != nil || available {
			return gid, err
		}
	}
	return "", fmt.Errorf("no unused operator group ID in the configured system range %d–%d", minimum, maximum)
}

func administratorSystemGroupRange(ctx context.Context) (minimum, maximum uint64, returnErr error) {
	dir, err := openAdministratorDirectory(ctx, []string{"etc"}, -1)
	if err != nil {
		return 0, 0, err
	}
	defer func() { returnErr = errors.Join(returnErr, dir.Close()) }()
	const name = "login.defs"
	var snapshot unix.Stat_t
	err = unix.Fstatat(int(dir.Fd()), name, &snapshot, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return parseAdministratorSystemGroupRange("")
	}
	if err != nil {
		return 0, 0, err
	}
	mode := snapshot.Mode & 07777
	if mode&^0644 != 0 {
		return 0, 0, errors.New("unsafe system group allocation configuration mode")
	}
	data, err := readAdministratorFile(dir, name, mode)
	if err != nil {
		return 0, 0, err
	}
	return parseAdministratorSystemGroupRange(string(data))
}

// Match groupadd's system allocation bounds and documented fallbacks.
// https://github.com/shadow-maint/shadow/blob/master/lib/find_new_gid.c
func parseAdministratorSystemGroupRange(config string) (uint64, uint64, error) {
	values := make(map[string]uint64, 3)
	for _, line := range strings.Split(config, "\n") {
		content, _, _ := strings.Cut(line, "#")
		fields := strings.Fields(content)
		if len(fields) < 2 {
			continue
		}
		switch fields[0] {
		case "SYS_GID_MIN", "SYS_GID_MAX", "GID_MIN":
			value, err := administratorGroupRangeValue(fields[1])
			if err != nil {
				delete(values, fields[0])
				continue
			}
			values[fields[0]] = value
		}
	}
	minimum, ok := values["SYS_GID_MIN"]
	if !ok {
		minimum = 101
	}
	maximum, ok := values["SYS_GID_MAX"]
	if !ok {
		regularMinimum, ok := values["GID_MIN"]
		if !ok {
			regularMinimum = 1000
		}
		if regularMinimum != 0 {
			maximum = regularMinimum - 1
		}
	}
	minimum = max(1, minimum)
	if maximum < minimum || maximum >= 1<<32-1 {
		return 0, 0, errors.New("invalid system group range in login.defs")
	}
	return minimum, maximum, nil
}

func administratorGroupRangeValue(value string) (uint64, error) {
	value = strings.TrimPrefix(value, "+")
	if strings.HasPrefix(value, "0x") || strings.HasPrefix(value, "0X") {
		return strconv.ParseUint(value[2:], 16, 32)
	}
	if strings.HasPrefix(value, "0") {
		return strconv.ParseUint(value, 8, 32)
	}
	return strconv.ParseUint(value, 10, 32)
}

// A primary GID in /etc/passwd is occupied even when the matching group entry
// is absent. NSS group lookups cannot detect that condition on their own.
func reservedLocalGroupIDs(ctx context.Context, member string) (_ map[string]bool, returnErr error) {
	dir, err := openAdministratorDirectory(ctx, []string{"etc"}, -1)
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, dir.Close()) }()
	reserved := make(map[string]bool)
	for _, database := range [...]struct {
		name       string
		fieldCount int
		gidField   int
	}{{"group", 4, 2}, {"passwd", 7, 3}} {
		data, err := readAdministratorFile(dir, database.name, 0644)
		if err != nil {
			return nil, err
		}
		if database.name == "group" {
			if err := checkAdministratorGroupGrowth(len(data)+administratorGroupRowSize, member); err != nil {
				return nil, err
			}
		}
		for _, line := range strings.Split(string(data), "\n") {
			if line == "" {
				continue
			}
			fields := strings.Split(line, ":")
			if len(fields) != database.fieldCount {
				return nil, errors.New("invalid local group or account database")
			}
			reserved[fields[database.gidField]] = true
		}
	}
	return reserved, nil
}

func administratorGIDUnused(gid string) (bool, error) {
	_, err := user.LookupGroupId(gid)
	if err == nil {
		return false, nil
	}
	var unknown user.UnknownGroupIdError
	if errors.As(err, &unknown) {
		return true, nil
	}
	return false, err
}

func ensureAdministratorGroup(
	ctx context.Context, journal *administratorJournal,
) ([]*model.HostStateChangeItem, error) {
	if journal.GroupGID == nil {
		return nil, errors.New("operator group creation intent is missing")
	}
	if journal.GroupExisted {
		initial := AdministratorOperator{name: journal.Operator, uid: journal.UID, gid: journal.GID}
		_, err := requireAdministratorMembership(initial, journal)
		return nil, err
	}
	return reconcileAdministratorGroup(ctx, *journal.GroupGID, administratorGroupCreation{
		snapshot: resetGroupSnapshot,
		checkAvailable: func(ctx context.Context, gid string) error {
			return checkAdministratorGroupAvailable(ctx, gid, journal.Operator)
		},
		checkIdentity: verifyAdministratorGroupLookups,
		create: func(ctx context.Context, gid string) error {
			return runAdministratorCommand(ctx,
				[]string{"/usr/sbin/groupadd", "--system", "--gid", gid, infra.MVMUnixGroup})
		},
		seal: sealAdministratorGroup,
	})
}

type administratorGroupCreation struct {
	snapshot       func(context.Context) (string, []string, []string, error)
	checkAvailable func(context.Context, string) error
	checkIdentity  func(string) error
	create         func(context.Context, string) error
	seal           func(context.Context) error
}

func reconcileAdministratorGroup(
	ctx context.Context, expectedGID string, effects administratorGroupCreation,
) ([]*model.HostStateChangeItem, error) {
	gid, members, primaries, err := effects.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	var changes []*model.HostStateChangeItem
	if gid == "" {
		if err := effects.checkAvailable(ctx, expectedGID); err != nil {
			return nil, err
		}
		if err := effects.create(ctx, expectedGID); err != nil {
			return nil, err
		}
		changes = administratorChanges(&model.HostStateChangeItem{
			Setting: "group:" + infra.MVMUnixGroup, Mechanism: "groupadd", AppliedValue: infra.MVMUnixGroup,
		})
		gid, members, primaries, err = effects.snapshot(ctx)
		if err != nil {
			return changes, err
		}
	}
	if gid != expectedGID || len(members) != 0 || len(primaries) != 0 {
		return changes, errors.New("local operator group differs from the empty group in the recorded creation intent")
	}
	if err := effects.checkIdentity(expectedGID); err != nil {
		return changes, err
	}
	return changes, effects.seal(ctx)
}

func checkAdministratorGroupAvailable(ctx context.Context, gid, member string) error {
	if _, err := user.LookupGroup(infra.MVMUnixGroup); err == nil {
		return errors.New("unrecorded nonlocal operator group exists")
	} else {
		var unknown user.UnknownGroupError
		if !errors.As(err, &unknown) {
			return err
		}
	}
	localIDs, err := reservedLocalGroupIDs(ctx, member)
	if err != nil {
		return err
	}
	unused, err := administratorGIDUnused(gid)
	if err != nil || !unused || localIDs[gid] {
		return errors.Join(err, errors.New("recorded operator group ID is already in use"))
	}
	return nil
}

func verifyAdministratorGroupLookups(expectedGID string) error {
	group, err := user.LookupGroup(infra.MVMUnixGroup)
	if err != nil || group.Gid != expectedGID {
		return errors.Join(err, errors.New("operator group name does not resolve to the recorded group ID"))
	}
	group, err = user.LookupGroupId(expectedGID)
	if err != nil || group.Name != infra.MVMUnixGroup {
		return errors.Join(err, errors.New("recorded operator group ID does not resolve to the managed name"))
	}
	return nil
}

const administratorGroupRowSize = len("\n" + infra.MVMUnixGroup + ":x:4294967294:,\n")

// Leave room for a new group row, delimiters and the member even when shadow
// must start another row. Reset must still be able to read the changed file.
func checkAdministratorGroupGrowth(size int, member string) error {
	if size > administratorAccountLimit-administratorGroupRowSize-len(member) {
		return errors.New("local group database has insufficient space for a recoverable operator group change")
	}
	return nil
}

func verifyAdministratorGroupAuthority(ctx context.Context, journal *administratorJournal, addMember string) error {
	gid, _, _, err := readAdministratorGroupSnapshot(ctx, addMember)
	if err != nil {
		return err
	}
	if journal.GroupGID == nil || gid != *journal.GroupGID {
		return errors.New("local operator group differs from the recorded group")
	}
	return verifyAdministratorGroupLookups(gid)
}

func requireAdministratorMembership(operator AdministratorOperator, journal *administratorJournal) (bool, error) {
	if journal.GroupGID == nil {
		return false, errors.New("recorded operator group ID is missing")
	}
	exists, member, err := administratorMembership(operator, journal.GroupGID)
	if !exists && err == nil {
		err = errors.New("recorded operator group is missing")
	}
	return member, err
}

func ensureAdministratorMembership(
	ctx context.Context, operator AdministratorOperator, journal *administratorJournal,
) ([]*model.HostStateChangeItem, error) {
	member, err := requireAdministratorMembership(operator, journal)
	if err != nil {
		return nil, err
	}
	var changes []*model.HostStateChangeItem
	if !member {
		if err := verifyAdministratorGroupAuthority(ctx, journal, operator.name); err != nil {
			return nil, err
		}
		if err := runAdministratorCommand(ctx,
			[]string{"/usr/sbin/usermod", "-aG", infra.MVMUnixGroup, operator.name}); err != nil {
			return nil, err
		}
		changes = administratorChanges(&model.HostStateChangeItem{
			Setting: "group_member:" + operator.name, Mechanism: "usermod",
			AppliedValue: operator.name + ":" + infra.MVMUnixGroup,
		})
		member, err = requireAdministratorMembership(operator, journal)
		if err != nil || !member {
			return changes, errors.Join(err, errors.New("operator membership is missing after enrollment"))
		}
	}
	return changes, sealAdministratorGroup(ctx)
}

func sealAdministratorGroup(ctx context.Context) (returnErr error) {
	dir, err := openAdministratorDirectory(ctx, []string{"etc"}, -1)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, dir.Close()) }()
	_, err = readAndSealAdministratorFile(ctx, dir, "group", 0644, nil)
	return err
}
